package dbxsql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
)

const okBody = `{"statement_id":"st-1","status":{"state":"SUCCEEDED"},
"manifest":{"schema":{"columns":[{"name":"c","type_name":"STRING","type_text":"STRING"}]},"total_chunk_count":1,"total_row_count":1,"truncated":false},
"result":{"data_array":[["v"]]}}`

// workspace plays a Databricks workspace.
type workspace struct {
	*httptest.Server
	tokens, statements atomic.Int32
	expiresIn          int
	token              http.HandlerFunc // nil: token-1, token-2...
	statement          http.HandlerFunc // nil: okBody

	mu     sync.Mutex
	bodies []map[string]any
	auths  []string
	other  []string
}

func newWorkspace(t *testing.T) *workspace {
	t.Helper()
	w := &workspace{expiresIn: 3600}
	w.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /oidc/v1/token":
			n := w.tokens.Add(1)
			if w.token != nil {
				w.token(rw, r)
				return
			}
			_, _ = fmt.Fprintf(rw, `{"access_token":"token-%d","token_type":"Bearer","expires_in":%d}`, n, w.expiresIn)
		case "POST /api/2.0/sql/statements/":
			w.statements.Add(1)
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			w.mu.Lock()
			w.bodies = append(w.bodies, b)
			w.auths = append(w.auths, r.Header.Get("Authorization"))
			w.mu.Unlock()
			if w.statement != nil {
				w.statement(rw, r)
				return
			}
			_, _ = io.WriteString(rw, okBody)
		default:
			w.mu.Lock()
			w.other = append(w.other, r.Method+" "+r.URL.Path)
			w.mu.Unlock()
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(w.Close)
	return w
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func failed(code, state, msg string) string {
	b, _ := json.Marshal(map[string]any{"statement_id": "st-9", "status": map[string]any{
		"state": "FAILED", "sql_state": state, "error": map[string]string{"error_code": code, "message": msg}}})
	return string(b)
}

func newClient(w *workspace, o Options) *Client {
	return New(config.DatabricksConfig{Endpoint: w.URL + "/", WarehouseID: "wh1", Timeout: 50 * time.Second, MaxConcurrent: 4,
		OAuth: config.OAuthConfig{ClientIDEnv: "ID", ClientSecretEnv: "SECRET", Scope: "sql:restricted-query"}},
		func(n string) (string, error) { return "value-of-" + n, nil }, o)
}

var simple = Statement{SQL: "SELECT 1", MaxRows: 100, Endpoint: "ep"}

func TestQueryRequestBody(t *testing.T) {
	w := newWorkspace(t)
	res, err := newClient(w, Options{}).Query(context.Background(), simple)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "v" || res.Columns[0].Name != "c" {
		t.Errorf("result: %+v", res)
	}
	want := map[string]any{"statement": "SELECT 1", "warehouse_id": "wh1", "disposition": "INLINE", "format": "JSON_ARRAY",
		"wait_timeout": "50s", "on_wait_timeout": "CANCEL", "row_limit": float64(101),
		"query_tags": []any{map[string]any{"key": "ecluse_endpoint", "value": "ep"}}}
	if !reflect.DeepEqual(w.bodies[0], want) {
		t.Errorf("body = %v\nwant   %v", w.bodies[0], want)
	}
	if w.auths[0] != "Bearer token-1" {
		t.Errorf("Authorization = %q", w.auths[0])
	}
	if len(w.other) != 0 {
		t.Errorf("unexpected calls: %v", w.other)
	}
}

func TestQueryParameters(t *testing.T) {
	w := newWorkspace(t)
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	st := Statement{SQL: "SELECT :s", MaxRows: 1, Params: []Param{
		{"s", "varchar", "x' OR 1=1 --"}, {"i", "integer", int32(4)}, {"l", "bigint", int64(5)}, {"d", "double", 1.5},
		{"b", "boolean", true}, {"day", "date", day}, {"ts", "timestamp", day.Add(90*time.Minute + time.Microsecond)}, {"n", "integer", nil}}}
	if _, err := newClient(w, Options{}).Query(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	p := func(name, typ, v string) any { return map[string]any{"name": name, "type": typ, "value": v} }
	want := []any{p("s", "STRING", "x' OR 1=1 --"), p("i", "INT", "4"), p("l", "BIGINT", "5"), p("d", "DOUBLE", "1.5"),
		p("b", "BOOLEAN", "true"), p("day", "DATE", "2026-01-02"), p("ts", "TIMESTAMP", "2026-01-02T01:30:00.000001Z"),
		map[string]any{"name": "n", "type": "INT"}}
	if got := w.bodies[0]["parameters"]; !reflect.DeepEqual(got, want) {
		t.Errorf("parameters = %v\nwant         %v", got, want)
	}
	if w.bodies[0]["statement"] != "SELECT :s" {
		t.Errorf("statement changed: %v", w.bodies[0]["statement"])
	}
}

func TestQueryTooLarge(t *testing.T) {
	rows := strings.TrimSuffix(strings.Repeat(`["v"],`, 101), ",")
	for name, body := range map[string]string{
		"truncated":   strings.Replace(okBody, `"truncated":false`, `"truncated":true`, 1),
		"two chunks":  strings.Replace(okBody, `"total_chunk_count":1`, `"total_chunk_count":2`, 1),
		"rows":        strings.NewReplacer(`[["v"]]`, "["+rows+"]", `"total_row_count":1`, `"total_row_count":101`).Replace(okBody),
		"inline size": failed("BAD_REQUEST", "", "Inline byte limit exceeded. Statements executed with..."),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorkspace(t)
			w.statement = reply(200, body)
			res, err := newClient(w, Options{}).Query(context.Background(), simple)
			if !errors.Is(err, engine.ErrTooManyRows) || res != nil {
				t.Errorf("res = %v, err = %v", res, err)
			}
			if bySize := name == "two chunks" || name == "inline size"; errors.Is(err, ErrTooLarge) != bySize {
				t.Errorf("err = %v, too large in bytes: want %v", err, bySize)
			}
		})
	}
}

// What was received must be the whole result.
func TestQueryIncomplete(t *testing.T) {
	for name, body := range map[string]string{
		"rows missing":  strings.Replace(okBody, `"total_row_count":1`, `"total_row_count":10`, 1),
		"cells missing": strings.Replace(okBody, `[["v"]]`, `[[]]`, 1),
		"not JSON":      `{"status":`,
		"no manifest":   `{"status":{"state":"SUCCEEDED"}}`,
		"still running": `{"status":{"state":"RUNNING"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorkspace(t)
			w.statement = reply(200, body)
			if res, err := newClient(w, Options{}).Query(context.Background(), simple); err == nil {
				t.Errorf("accepted: %+v", res)
			}
		})
	}
}

func TestQueryEmptyResult(t *testing.T) {
	w := newWorkspace(t)
	w.statement = reply(200, `{"status":{"state":"SUCCEEDED"},"manifest":{"schema":{"columns":[{"name":"c","type_name":"INT"}]},"total_chunk_count":0,"total_row_count":0},"result":{}}`)
	res, err := newClient(w, Options{}).Query(context.Background(), simple)
	if err != nil || len(res.Rows) != 0 || len(res.Columns) != 1 {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}

func TestQueryFailures(t *testing.T) {
	api := func(code string) string { return `{"error_code":"` + code + `","message":"m"}` }
	for name, tc := range map[string]struct {
		status int
		body   string
		want   engine.Failure
	}{
		"401":          {401, api("UNAUTHENTICATED"), engine.FailureDenied},
		"403":          {403, api("PERMISSION_DENIED"), engine.FailureDenied},
		"privilege":    {200, failed("BAD_REQUEST", "42501", "m"), engine.FailureDenied},
		"408":          {408, "", engine.FailureUnavailable},
		"429":          {429, api("RESOURCE_EXHAUSTED"), engine.FailureUnavailable},
		"500":          {500, "<html>", engine.FailureUnavailable},
		"503":          {503, "", engine.FailureUnavailable},
		"unavailable":  {200, failed("TEMPORARILY_UNAVAILABLE", "", "m"), engine.FailureUnavailable},
		"workspace":    {200, failed("WORKSPACE_TEMPORARILY_UNAVAILABLE", "", "m"), engine.FailureUnavailable},
		"exhausted":    {200, failed("RESOURCE_EXHAUSTED", "", "m"), engine.FailureUnavailable},
		"maintenance":  {200, failed("SERVICE_UNDER_MAINTENANCE", "", "m"), engine.FailureUnavailable},
		"no warehouse": {404, api("NOT_FOUND"), engine.FailureOther},
		"no table":     {200, failed("BAD_REQUEST", "42P01", "m"), engine.FailureOther},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorkspace(t)
			w.statement = reply(tc.status, tc.body)
			_, err := newClient(w, Options{}).Query(context.Background(), simple)
			var de *Error
			if !errors.As(err, &de) {
				t.Fatalf("err = %v (%T)", err, err)
			}
			if got := engine.FailureOf(err); got != tc.want {
				t.Errorf("FailureOf(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		w := newWorkspace(t)
		w.statement = reply(200, `{"status":{"state":"CANCELED"}}`)
		if _, err := newClient(w, Options{}).Query(context.Background(), simple); !errors.Is(err, engine.ErrTimeout) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		w := newWorkspace(t)
		c := newClient(w, Options{})
		w.Close()
		_, err := c.Query(context.Background(), simple)
		if engine.FailureOf(err) != engine.FailureUnavailable {
			t.Errorf("err = %v", err)
		}
	})
}

func TestErrorHidesMessage(t *testing.T) {
	w := newWorkspace(t)
	long := strings.Repeat("Z", 5000)
	w.statement = reply(200, failed(long, "22018", "The value 'SECRETVAL' of the type STRING cannot be cast"))
	_, err := newClient(w, Options{}).Query(context.Background(), simple)
	if err == nil {
		t.Fatal("no error")
	}
	msg := fmt.Sprintf("%v %+v", err, err)
	if strings.Contains(msg, "SECRETVAL") || strings.Contains(msg, "ZZZ") {
		t.Errorf("leaks the Databricks answer: %.200s", msg)
	}
	if !strings.Contains(msg, "22018") || !strings.Contains(msg, "st-9") {
		t.Errorf("does not help to find the statement: %s", msg)
	}
}

func TestTokenReuseAndRenewal(t *testing.T) {
	w := newWorkspace(t)
	now := time.Now()
	var mu sync.Mutex
	c := newClient(w, Options{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Query(context.Background(), simple); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := w.tokens.Load(); n != 1 {
		t.Errorf("%d token requests for ten concurrent queries, want 1", n)
	}
	for _, step := range []struct {
		after time.Duration
		want  int32
	}{{44 * time.Minute, 1}, {2 * time.Minute, 2}} {
		mu.Lock()
		now = now.Add(step.after)
		mu.Unlock()
		if _, err := c.Query(context.Background(), simple); err != nil {
			t.Fatal(err)
		}
		if n := w.tokens.Load(); n != step.want {
			t.Errorf("%d token requests, want %d", n, step.want)
		}
	}
}

func TestUnauthorizedRetriesOnce(t *testing.T) {
	w := newWorkspace(t)
	w.statement = func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-1" {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(rw, okBody)
	}
	if _, err := newClient(w, Options{}).Query(context.Background(), simple); err != nil {
		t.Errorf("a revoked token is not replaced: %v", err)
	}
	if w.tokens.Load() != 2 {
		t.Errorf("%d token requests, want 2", w.tokens.Load())
	}

	w = newWorkspace(t)
	w.statement = reply(401, "")
	if _, err := newClient(w, Options{}).Query(context.Background(), simple); engine.FailureOf(err) != engine.FailureDenied {
		t.Errorf("err = %v", err)
	}
	if w.statements.Load() != 2 {
		t.Errorf("%d statements, want 2", w.statements.Load())
	}
}

func TestTokenRefused(t *testing.T) {
	for status, want := range map[int]engine.Failure{400: engine.FailureDenied, 503: engine.FailureUnavailable} {
		w := newWorkspace(t)
		w.token = reply(status, `{"error":"invalid_client","error_description":"value-of-SECRET"}`)
		_, err := newClient(w, Options{}).Query(context.Background(), simple)
		var de *Error
		if !errors.As(err, &de) || engine.FailureOf(err) != want || strings.Contains(err.Error(), "value-of-SECRET") {
			t.Errorf("HTTP %d: err = %v", status, err)
		}
		if w.statements.Load() != 0 {
			t.Error("a statement was sent without a token")
		}
	}
}

func TestNoRedirect(t *testing.T) {
	var hits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer elsewhere.Close()
	w := newWorkspace(t)
	w.statement = func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}
	if _, err := newClient(w, Options{}).Query(context.Background(), simple); err == nil {
		t.Error("no error")
	}
	if hits.Load() != 0 {
		t.Error("the redirect was followed")
	}
}

func TestConcurrencyLimit(t *testing.T) {
	w := newWorkspace(t)
	release, started := make(chan struct{}), make(chan struct{}, 1)
	w.statement = func(rw http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		rw.WriteHeader(http.StatusInternalServerError)
	}
	var mu sync.Mutex
	var seen []string
	c := newClient(w, Options{Observe: func(result string, _ time.Duration) { mu.Lock(); seen = append(seen, result); mu.Unlock() }})
	c.slots = make(chan struct{}, 1)
	c.slotWait = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := c.Query(context.Background(), simple); done <- err }()
	<-started
	if _, err := c.Query(context.Background(), simple); !errors.Is(err, engine.ErrBusy) {
		t.Errorf("err = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Error("no error from the failed statement")
	}
	w.statement = nil
	if _, err := c.Query(context.Background(), simple); err != nil {
		t.Errorf("the slot of a failed statement is not released: %v", err)
	}
	if want := []string{"busy", "unavailable", "ok"}; !reflect.DeepEqual(seen, want) {
		t.Errorf("observed %v, want %v", seen, want)
	}
}

func TestContextCancelled(t *testing.T) {
	w := newWorkspace(t)
	ctx, cancel := context.WithCancel(context.Background())
	w.statement = func(_ http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() }
	if _, err := newClient(w, Options{}).Query(ctx, simple); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// The cache detaches the caller's context: the client bounds the call itself.
func TestOverallDeadline(t *testing.T) {
	w := newWorkspace(t)
	w.statement = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	c := newClient(w, Options{})
	c.overall = 50 * time.Millisecond
	if _, err := c.Query(context.Background(), simple); !errors.Is(err, engine.ErrTimeout) {
		t.Errorf("err = %v", err)
	}
}

// Databricks may answer 403 to a token it no longer accepts. The next call
// gets a new one, but a missing right does not cost a token per call.
func TestForbiddenRenewsOldToken(t *testing.T) {
	w := newWorkspace(t)
	w.statement = reply(403, "")
	now := time.Now()
	c := newClient(w, Options{Now: func() time.Time { return now }})
	query := func(tokens int32) {
		t.Helper()
		if _, err := c.Query(context.Background(), simple); engine.FailureOf(err) != engine.FailureDenied {
			t.Errorf("err = %v", err)
		}
		if n := w.tokens.Load(); n != tokens {
			t.Errorf("%d token requests, want %d", n, tokens)
		}
	}
	query(1)
	query(1)
	now = now.Add(2 * time.Minute)
	query(1) // refused: the token is dropped
	query(2)
	query(2)
	if n := w.statements.Load(); n != 5 {
		t.Errorf("%d statements, want 5: a 403 is not retried", n)
	}
}
