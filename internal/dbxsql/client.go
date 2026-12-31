// Package dbxsql runs read-only statements on a Databricks SQL warehouse,
// through the Statement Execution API, so that Databricks itself applies the
// row filters and the column masks of the tables.
//
// One statement is one HTTP call that waits for the whole result: the
// sql:restricted-query scope allows neither polling a statement, nor
// cancelling it, nor reading the next chunk of a result.
package dbxsql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
)

const (
	// maxBody is well above the 25 MiB Databricks allows for an inline result.
	maxBody = 64 << 20
	// defaultSlotWait is how long a query waits for a free slot.
	defaultSlotWait = 5 * time.Second
	// overhead is what a call may take on top of the statement: the token
	// request and the network.
	overhead = 15 * time.Second

	// forbiddenTokenAge is the age from which a token answered 403 is replaced:
	// a missing right must not cost a token request per call.
	forbiddenTokenAge = time.Minute

	// tooLargePrefix starts the only message that tells a result over 25 MiB
	// from a mistake in the SQL: it has no SQLSTATE of its own.
	tooLargePrefix = "Inline byte limit exceeded"
)

// ErrTooLarge is a result with too many bytes for a single answer.
var ErrTooLarge = fmt.Errorf("databricks: result too large for one answer: %w", engine.ErrTooManyRows)

// Statement is one query of a published endpoint.
type Statement struct {
	SQL      string // Databricks SQL, with :name markers
	Params   []Param
	MaxRows  int
	Endpoint string // recorded by Databricks as a query tag
}

// Param is the value of a :name marker. Type is the type declared by the
// endpoint (varchar, integer...); a nil Value is NULL.
type Param struct {
	Name, Type string
	Value      any
}

// Options are the collaborators of a Client; every field is optional.
type Options struct {
	HTTP *http.Client
	Now  func() time.Time
	// Observe is called after each query with its result: ok, denied,
	// unavailable, timeout, busy, too_large, canceled or error.
	Observe func(result string, d time.Duration)
}

// Client runs statements on one warehouse. It is safe for concurrent use.
type Client struct {
	cfg      config.DatabricksConfig
	hc       *http.Client
	tokens   *tokenSource
	observe  func(string, time.Duration)
	slots    chan struct{}
	slotWait time.Duration
	overall  time.Duration // of one call, the wait for a slot excluded
}

// New returns a client for the warehouse of cfg. It sends nothing yet.
func New(cfg config.DatabricksConfig, secret engine.SecretFunc, o Options) *Client {
	if o.HTTP == nil {
		// No redirect: the token only ever goes to the configured workspace.
		o.HTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Observe == nil {
		o.Observe = func(string, time.Duration) {}
	}
	return &Client{
		cfg: cfg, hc: o.HTTP, observe: o.Observe,
		tokens: &tokenSource{endpoint: cfg.Endpoint, oauth: cfg.OAuth, secret: secret, hc: o.HTTP, now: o.Now,
			lock: make(chan struct{}, 1)},
		slots: make(chan struct{}, cfg.MaxConcurrent), slotWait: defaultSlotWait, overall: cfg.Timeout + overhead,
	}
}

// MaxDuration is the longest time Query takes with cfg.
func MaxDuration(cfg config.DatabricksConfig) time.Duration {
	return defaultSlotWait + cfg.Timeout + overhead
}

// Query runs st and returns its whole result, or an error: never a part of it.
func (c *Client) Query(ctx context.Context, st Statement) (*engine.Result, error) {
	start := time.Now()
	res, err := c.query(ctx, st)
	c.observe(outcome(err), time.Since(start))
	return res, err
}

func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, engine.ErrBusy):
		return "busy"
	case errors.Is(err, engine.ErrTimeout):
		return "timeout"
	case errors.Is(err, engine.ErrTooManyRows):
		return "too_large"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	if f := engine.FailureOf(err); f != engine.FailureOther {
		return f.String()
	}
	return "error"
}

func (c *Client) query(ctx context.Context, st Statement) (*engine.Result, error) {
	body, err := c.request(st)
	if err != nil {
		return nil, err
	}
	wait := time.NewTimer(c.slotWait)
	defer wait.Stop()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-wait.C:
		return nil, engine.ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// The context may come from the cache, detached from the caller.
	cctx, cancel := context.WithTimeout(ctx, c.overall)
	defer cancel()
	res, err := c.send(cctx, body, st.MaxRows)
	switch {
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case cctx.Err() != nil:
		return nil, engine.ErrTimeout
	}
	return nil, err
}

// send posts the statement, once more with a new token when the first one is
// refused: statements only read.
func (c *Client) send(ctx context.Context, body []byte, maxRows int) (*engine.Result, error) {
	for try := 0; ; try++ {
		token, err := c.tokens.get(ctx)
		if err != nil {
			return nil, err
		}
		status, answer, err := c.post(ctx, token, body)
		if err != nil {
			return nil, &Error{Err: err, Cause: engine.FailureOf(err)}
		}
		if status == http.StatusUnauthorized && try == 0 {
			c.tokens.drop(token, 0)
			continue
		}
		if status == http.StatusForbidden {
			// A missing right, most often; a token no longer accepted, perhaps.
			c.tokens.drop(token, forbiddenTokenAge)
		}
		return read(status, answer, maxRows)
	}
}

type parameter struct {
	Name  string  `json:"name"`
	Type  string  `json:"type"`
	Value *string `json:"value,omitempty"`
}

type tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (c *Client) request(st Statement) ([]byte, error) {
	r := struct {
		Statement     string      `json:"statement"`
		WarehouseID   string      `json:"warehouse_id"`
		Parameters    []parameter `json:"parameters,omitempty"`
		Disposition   string      `json:"disposition"`
		Format        string      `json:"format"`
		WaitTimeout   string      `json:"wait_timeout"`
		OnWaitTimeout string      `json:"on_wait_timeout"`
		RowLimit      int         `json:"row_limit"`
		QueryTags     []tag       `json:"query_tags,omitempty"`
	}{
		Statement: st.SQL, WarehouseID: c.cfg.WarehouseID, Disposition: "INLINE", Format: "JSON_ARRAY",
		WaitTimeout: strconv.Itoa(int(c.cfg.Timeout/time.Second)) + "s", OnWaitTimeout: "CANCEL",
		RowLimit: st.MaxRows + 1, // one more, to tell a full result from a cut one
	}
	if st.Endpoint != "" {
		r.QueryTags = []tag{{"ecluse_endpoint", st.Endpoint}}
	}
	for _, p := range st.Params {
		w, err := p.wire()
		if err != nil {
			return nil, err
		}
		r.Parameters = append(r.Parameters, w)
	}
	return json.Marshal(r)
}

var parameterTypes = map[string]string{
	"varchar": "STRING", "integer": "INT", "bigint": "BIGINT", "double": "DOUBLE",
	"boolean": "BOOLEAN", "date": "DATE", "timestamp": "TIMESTAMP",
}

func (p Param) wire() (parameter, error) {
	w := parameter{Name: p.Name, Type: parameterTypes[p.Type]}
	if w.Type == "" {
		return w, fmt.Errorf("databricks: parameter %q has no Databricks type for %q", p.Name, p.Type)
	}
	var s string
	switch v := p.Value.(type) {
	case nil:
		return w, nil
	case float64:
		s = strconv.FormatFloat(v, 'g', -1, 64)
	case time.Time:
		if p.Type == "date" {
			s = v.Format(time.DateOnly)
		} else {
			s = v.UTC().Format(time.RFC3339Nano)
		}
	default: // string, int32, int64, bool
		s = fmt.Sprint(v)
	}
	w.Value = &s
	return w, nil
}

func (c *Client) post(ctx context.Context, token string, body []byte) (int, []byte, error) {
	u := strings.TrimRight(c.cfg.Endpoint, "/") + "/api/2.0/sql/statements/"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("invalid endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, err // a url.Error: the URL, never the body nor the headers
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, fmt.Errorf("reading the result: %w", err)
	}
	if len(b) > maxBody {
		return 0, nil, ErrTooLarge
	}
	return resp.StatusCode, b, nil
}

type answer struct {
	ErrorCode   string `json:"error_code"`
	StatementID string `json:"statement_id"`
	Status      struct {
		State    string `json:"state"`
		SQLState string `json:"sql_state"`
		Error    struct {
			Code    string `json:"error_code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"status"`
	Manifest *struct {
		Schema struct {
			Columns []struct {
				Name     string `json:"name"`
				TypeName string `json:"type_name"`
				TypeText string `json:"type_text"`
			} `json:"columns"`
		} `json:"schema"`
		Chunks    int  `json:"total_chunk_count"`
		Rows      int  `json:"total_row_count"`
		Truncated bool `json:"truncated"`
	} `json:"manifest"`
	Result struct {
		Data [][]*string `json:"data_array"`
	} `json:"result"`
}

// read turns an answer of the API into a result.
func read(status int, body []byte, maxRows int) (*engine.Result, error) {
	var a answer
	jsonErr := json.Unmarshal(body, &a)
	fail := func(code string) *Error {
		code, state := identifier(code), identifier(a.Status.SQLState)
		return &Error{HTTP: status, Code: code, SQLState: state, StatementID: identifier(a.StatementID), Cause: causeOf(status, code, state)}
	}
	if status != http.StatusOK {
		return nil, fail(a.ErrorCode)
	}
	if jsonErr != nil {
		return nil, fail("INVALID_JSON")
	}
	switch a.Status.State {
	case "SUCCEEDED":
	case "CANCELED":
		return nil, engine.ErrTimeout
	case "FAILED":
		if strings.HasPrefix(a.Status.Error.Message, tooLargePrefix) {
			return nil, ErrTooLarge
		}
		return nil, fail(a.Status.Error.Code)
	default:
		return nil, fail("UNEXPECTED_STATE")
	}
	m := a.Manifest
	if m == nil {
		return nil, fail("NO_MANIFEST")
	}
	if m.Truncated || m.Rows > maxRows {
		return nil, engine.ErrTooManyRows
	}
	if m.Chunks > 1 {
		return nil, ErrTooLarge
	}
	if len(a.Result.Data) != m.Rows {
		return nil, fail("INCOMPLETE_RESULT")
	}
	res := &engine.Result{Columns: make([]engine.Column, len(m.Schema.Columns)), Rows: make([][]any, len(a.Result.Data))}
	for j, col := range m.Schema.Columns {
		res.Columns[j] = engine.Column{Name: col.Name, Type: columnType(col.TypeName, col.TypeText)}
	}
	for i, cells := range a.Result.Data {
		if len(cells) != len(res.Columns) {
			return nil, fail("INCOMPLETE_RESULT")
		}
		row := make([]any, len(cells))
		for j, cell := range cells {
			if cell == nil {
				continue
			}
			col := m.Schema.Columns[j]
			v, err := convert(col.TypeName, *cell)
			if err != nil { // err quotes the value: do not keep it
				e := fail("UNREADABLE_VALUE")
				e.Column = j + 1
				return nil, e
			}
			row[j] = v
		}
		res.Rows[i] = row
	}
	return res, nil
}
