package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/prometheus/client_golang/prometheus"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
)

const duckdbDetail = "Catalog Error: Table with name secretsauce does not exist"

// fakeEngine overrides Ready and/or Query of a real engine.
type fakeEngine struct {
	engine.Engine
	notReady bool
	queryErr error
	// userErr fails every query except the guard's own parse call.
	userErr error
}

func (f *fakeEngine) Ready() bool { return !f.notReady }

func (f *fakeEngine) Health() engine.Health { return engine.Health{Ready: !f.notReady} }

func (f *fakeEngine) Query(ctx context.Context, q engine.Query) (*engine.Result, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	if f.userErr != nil && !strings.Contains(q.SQL, "json_serialize_sql") {
		return nil, f.userErr
	}
	return f.Engine.Query(ctx, q)
}

type env struct {
	reg      *endpoints.Registry
	eng      engine.Engine // the real one
	cache    *cache.Cache
	h        http.Handler
	st       store.Store
	logs     *bytes.Buffer
	metrics  *Metrics
	consumer string
	analyst  string
	admin    string
}

type opts struct {
	notLoaded bool // leave the registry as at start-up
	maxRows   int
	dev       bool
	wrap      func(engine.Engine) engine.Engine
	// adHoc gives the ad hoc engine from the bare one (default: the engine
	// serving the endpoints); returning nil turns ad hoc SQL off.
	adHoc func(engine.Engine) engine.Engine
	// wrapStore wraps the store given to the server; env.st stays the real one.
	wrapStore func(store.Store) store.Store
	// endpointsDir overrides the endpoints directory (default "testdata").
	endpointsDir string
	maxStale     time.Duration
	sources      []string         // names of configured sources; nothing is attached
	now          func() time.Time // clock of the cache and the server
	databricks   DatabricksRunner
	only         []string // databricks_only of every source
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	if o.maxRows == 0 {
		o.maxRows = 1000
	}
	if o.now == nil {
		o.now = time.Now
	}
	ctx := context.Background()
	eng, err := engine.OpenEmbedded(ctx, config.EngineConfig{
		QueryTimeout: 10 * time.Second, MaxConnections: 4, MemoryLimit: "512MB",
	}, nil, func(string) (string, error) { return "", errors.New("no secret") }, slog.New(slog.NewTextHandler(io.Discard, nil)), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	if o.endpointsDir == "" {
		o.endpointsDir = "testdata"
	}
	reg := endpoints.NewRegistry(o.endpointsDir, time.Minute, nil)
	reg.SetRules(endpoints.Rules{Databricks: o.databricks != nil})
	if !o.notLoaded {
		if err := reg.Load(ctx, eng); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var e engine.Engine = eng
	if o.wrap != nil {
		e = o.wrap(eng)
	}
	adHoc := e
	if o.adHoc != nil {
		adHoc = o.adHoc(eng)
	}
	var srvStore store.Store = st
	if o.wrapStore != nil {
		srvStore = o.wrapStore(st)
	}
	logs := &bytes.Buffer{}
	cfg := &config.Config{Dev: o.dev, Server: config.ServerConfig{MaxRows: o.maxRows}, Cache: config.CacheConfig{MaxStale: o.maxStale}}
	for _, n := range o.sources {
		cfg.Sources = append(cfg.Sources, config.SourceConfig{Name: n, DatabricksOnly: o.only})
	}
	results := cache.New(1<<20, o.now)
	metrics := NewMetrics(prometheus.NewRegistry())
	srv := NewServer(Deps{
		Cfg: cfg, Engine: e, AdHoc: adHoc, Registry: reg, Cache: results, Store: srvStore, Now: o.now,
		Auth:    auth.NewAuthenticator(config.AuthConfig{}, st, nil, nil, o.dev),
		Log:     slog.New(slog.NewTextHandler(logs, nil)),
		Metrics: metrics, Databricks: o.databricks,
	})
	consumer, _, err := st.CreateAPIKey(ctx, "c", []string{auth.RoleConsumer}, nil)
	if err != nil {
		t.Fatal(err)
	}
	analyst, _, err := st.CreateAPIKey(ctx, "a", []string{auth.RoleAnalyst}, nil)
	if err != nil {
		t.Fatal(err)
	}
	admin, _, err := st.CreateAPIKey(ctx, "adm", []string{auth.RoleAdmin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &env{reg: reg, eng: eng, cache: results, h: srv, st: st, logs: logs, metrics: metrics, consumer: consumer, analyst: analyst, admin: admin}
}

func (e *env) do(t *testing.T, method, target, token, accept, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

type jsonResult struct {
	Columns []struct{ Name, Type string } `json:"columns"`
	Rows    [][]any                       `json:"rows"`
	Meta    struct {
		Cached     bool  `json:"cached"`
		DurationMs int64 `json:"duration_ms"`
		RowCount   int   `json:"row_count"`
	} `json:"meta"`
}

func decodeResult(t *testing.T, rec *httptest.ResponseRecorder) jsonResult {
	t.Helper()
	var r jsonResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return r
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) (code, msg string) {
	t.Helper()
	var b struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return b.Error.Code, b.Error.Message
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	if code != "" {
		if got, _ := errCode(t, rec); got != code {
			t.Fatalf("code = %q, want %q", got, code)
		}
	}
}

const ventes = "/api/v1/endpoints/ventes_par_region"

func TestListEndpointsFiltersByRole(t *testing.T) {
	e := newEnv(t, opts{})
	names := func(tok string) []string {
		rec := e.do(t, "GET", "/api/v1/endpoints", tok, "", "")
		wantStatus(t, rec, 200, "")
		var b struct {
			Endpoints []struct{ Name string } `json:"endpoints"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, x := range b.Endpoints {
			out = append(out, x.Name)
		}
		return out
	}
	if got := strings.Join(names(e.consumer), ","); got != "dix_lignes,ventes_par_region" {
		t.Fatalf("consumer sees %q", got)
	}
	if got := strings.Join(names(e.analyst), ","); got != "analyst_only,dix_lignes,ventes_par_region" {
		t.Fatalf("analyst sees %q", got)
	}
}

func TestExecuteEndpointJSON(t *testing.T) {
	e := newEnv(t, opts{})
	url := ventes + "?pays=FR"
	rec := e.do(t, "GET", url, e.consumer, "", "")
	wantStatus(t, rec, 200, "")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	r := decodeResult(t, rec)
	if len(r.Columns) != 2 || r.Columns[0].Name != "region" || r.Columns[1].Name != "ca" {
		t.Fatalf("columns = %+v", r.Columns)
	}
	if len(r.Rows) != 2 || r.Rows[0][0] != "Nord" || r.Rows[0][1] != float64(10) || r.Rows[1][0] != "Sud" {
		t.Fatalf("rows = %v", r.Rows)
	}
	if r.Meta.Cached || r.Meta.RowCount != 2 {
		t.Fatalf("meta = %+v", r.Meta)
	}
	if !decodeResult(t, e.do(t, "GET", url, e.consumer, "", "")).Meta.Cached {
		t.Fatal("second call not cached")
	}
}

func TestExecuteEndpointCSV(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "text/csv", "")
	wantStatus(t, rec, 200, "")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content-type = %q", ct)
	}
	if got, want := rec.Body.String(), "region,ca\nNord,10\nSud,5\n"; got != want {
		t.Fatalf("csv = %q, want %q", got, want)
	}
	if rec.Header().Get("X-Ecluse-Row-Count") != "2" {
		t.Fatalf("headers = %v", rec.Header())
	}
}

func TestExecuteEndpointArrow(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "application/vnd.apache.arrow.stream", "")
	wantStatus(t, rec, 200, "")
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apache.arrow.stream" {
		t.Fatalf("content-type = %q", ct)
	}
	rd, err := ipc.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Release()
	if n := rd.Schema().NumFields(); n != 2 {
		t.Fatalf("fields = %d", n)
	}
	var rows int64
	for rd.Next() {
		rows += rd.RecordBatch().NumRows()
	}
	if rd.Err() != nil || rows != 2 {
		t.Fatalf("rows = %d, err = %v", rows, rd.Err())
	}
}

func TestEndpointInjectionIsValue(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "GET", ventes+"?pays=FR'%3BDROP%20TABLE%20t%3B--", e.consumer, "", "")
	wantStatus(t, rec, 200, "")
	if n := len(decodeResult(t, rec).Rows); n != 0 {
		t.Fatalf("injection returned %d rows", n)
	}
	rec = e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", "")
	wantStatus(t, rec, 200, "")
	if n := len(decodeResult(t, rec).Rows); n != 2 {
		t.Fatalf("rows after injection = %d", n)
	}
}

func TestNotReady(t *testing.T) {
	e := newEnv(t, opts{notLoaded: true, wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, notReady: true, queryErr: engine.ErrNotReady}
	}})
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 503, "not_ready")
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT 1"}`), 503, "not_ready")
	wantStatus(t, e.do(t, "GET", "/api/v1/catalog", e.analyst, "", ""), 503, "not_ready")
	// Never attached: the endpoints are not loaded, so none is "unknown" yet.
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/pas_encore_charge", e.consumer, "", ""), 503, "not_ready")
}

func TestEndpointBadParam(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "GET", ventes+"?pays=FR&depuis=hier", e.consumer, "", "")
	wantStatus(t, rec, 400, "bad_param")
	if _, msg := errCode(t, rec); !strings.Contains(msg, "depuis") {
		t.Fatalf("message %q does not name the parameter", msg)
	}
}

func TestEndpointNotFound(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/nope", e.consumer, "", ""), 404, "not_found")
}

func TestEndpointForbidden(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/analyst_only", e.consumer, "", ""), 403, "forbidden")
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/analyst_only", e.analyst, "", ""), 200, "")
}

func TestUnauthenticated(t *testing.T) {
	e := newEnv(t, opts{})
	for _, tc := range [][2]string{{"GET", "/api/v1/endpoints"}, {"GET", ventes + "?pays=FR"}, {"POST", "/api/v1/query"}, {"GET", "/api/v1/catalog"}} {
		rec := e.do(t, tc[0], tc[1], "", "", "")
		wantStatus(t, rec, 401, "unauthorized")
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("content-type = %q", ct)
		}
	}
}

func TestQueryRequiresAnalyst(t *testing.T) {
	e := newEnv(t, opts{})
	body := `{"sql":"SELECT 1 AS x"}`
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.consumer, "", body), 403, "forbidden")
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", body)
	wantStatus(t, rec, 200, "")
	if r := decodeResult(t, rec); len(r.Rows) != 1 || r.Meta.Cached {
		t.Fatalf("result = %+v", r)
	}
}

func TestQueryParamsAndBadBody(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT $n::BIGINT + 1 AS x","params":{"n":41}}`)
	wantStatus(t, rec, 200, "")
	if r := decodeResult(t, rec); r.Rows[0][0] != float64(42) {
		t.Fatalf("rows = %v", r.Rows)
	}
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT $n","params":{"n":[1]}}`), 400, "bad_param")
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT 1","extra":1}`), 400, "bad_request")
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `not json`), 400, "bad_request")
}

func TestQueryRejectsWrite(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"DROP TABLE t"}`), 400, "not_read_only")
}

func TestQueryRejectsFileRead(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT * FROM read_csv('/etc/passwd')"}`), 400, "not_read_only")
}

func TestTooManyRows(t *testing.T) {
	e := newEnv(t, opts{maxRows: 5})
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/dix_lignes", e.consumer, "", ""), 422, "too_many_rows")
}

func TestInternalErrorHidesDetail(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, queryErr: errors.New(duckdbDetail)}
	}})
	rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", "")
	wantStatus(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "Catalog Error") || strings.Contains(rec.Body.String(), "secretsauce") {
		t.Fatalf("body leaks detail: %s", rec.Body)
	}
	if !strings.Contains(e.logs.String(), "secretsauce") {
		t.Fatalf("detail not logged: %s", e.logs)
	}
}

func TestAdHocSQLMistakeIsReported(t *testing.T) {
	e := newEnv(t, opts{})
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT nope"}`)
	wantStatus(t, rec, 400, "bad_sql")
	if !strings.Contains(rec.Body.String(), "nope") {
		t.Fatalf("message lacks the DuckDB detail: %s", rec.Body)
	}
}

func TestSourceRefusal(t *testing.T) {
	denied := &duckdb.Error{Type: duckdb.ErrorTypeIO, Msg: "IO Error: Request to 'https://adb-1.azuredatabricks.net/x' failed (HTTP 403): Forbidden secretsauce"}
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, userErr: denied}
	}})
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT 1"}`)
	wantStatus(t, rec, 403, "source_denied")
	if b := rec.Body.String(); strings.Contains(b, "secretsauce") || strings.Contains(b, "adb-1") {
		t.Fatalf("body leaks detail: %s", b)
	}
	if !strings.Contains(e.logs.String(), "secretsauce") {
		t.Fatalf("detail not logged: %s", e.logs)
	}
	// Published endpoints keep the generic error.
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 500, "internal")
}

func TestAdHocSQLErrorMessageIsRedactedAndCapped(t *testing.T) {
	long := "Binder Error: " + strings.Repeat("x", 2000)
	cases := map[string]string{
		"url masked": "Catalog Error: table at https://acct.blob.core.windows.net/c/t?sig=TOPSECRET missing",
		"capped":     long,
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
				return &fakeEngine{Engine: en, userErr: &engine.SQLError{Msg: msg}}
			}})
			rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT 1"}`)
			wantStatus(t, rec, 400, "bad_sql")
			body := rec.Body.String()
			if strings.Contains(body, "TOPSECRET") || strings.Contains(body, "blob.core") || len(body) > 700 {
				t.Fatalf("body not sanitised (%d bytes): %s", len(body), body)
			}
		})
	}
}

// IO, HTTP and storage errors can embed tokens: they stay a generic 500.
func TestAdHocNonSQLErrorStaysOpaque(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, userErr: errors.New("IO Error: GET https://acct.blob.core.windows.net/c?sig=TOPSECRET failed")}
	}})
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT 1"}`)
	wantStatus(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "TOPSECRET") {
		t.Fatalf("body leaks detail: %s", rec.Body)
	}
}

// Published endpoints keep the generic 500 even for a statement error.
func TestEndpointSQLErrorStaysOpaque(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, queryErr: &engine.SQLError{Msg: duckdbDetail}}
	}})
	rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", "")
	wantStatus(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "secretsauce") {
		t.Fatalf("body leaks detail: %s", rec.Body)
	}
}

func TestQueryIsLogged(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/analyst_only", e.consumer, "", ""), 403, "")
	got, err := e.st.ListQueries(context.Background(), "", 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("queries = %+v, err = %v", got, err)
	}
	if q := got[1]; q.Kind != "endpoint" || q.Status != "ok" || q.Rows != 2 || !strings.HasPrefix(q.Target, "ventes_par_region") {
		t.Fatalf("ok entry = %+v", q)
	}
	if q := got[0]; q.Kind != "endpoint" || q.Status != "denied" {
		t.Fatalf("denied entry = %+v", q)
	}
}

func TestMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.CacheHits.Inc()
	mfs, err := reg.Gather()
	if err != nil || len(mfs) == 0 {
		t.Fatalf("gather: %v %v", mfs, err)
	}
}

func TestQueryFloatNaNInfAsStrings(t *testing.T) {
	e := newEnv(t, opts{})
	for sql, want := range map[string]string{
		"SELECT 'nan'::FLOAT AS f": "NaN", "SELECT 'inf'::FLOAT AS f": "+Inf", "SELECT '-inf'::DOUBLE AS f": "-Inf",
	} {
		b, _ := json.Marshal(map[string]string{"sql": sql})
		rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", string(b))
		wantStatus(t, rec, 200, "")
		if got := decodeResult(t, rec).Rows[0][0]; got != want {
			t.Fatalf("%s -> %v, want %q", sql, got, want)
		}
	}
}

func TestQueryUUIDIsCanonical(t *testing.T) {
	e := newEnv(t, opts{})
	const id = "123e4567-e89b-12d3-a456-426614174000"
	body := `{"sql":"SELECT '` + id + `'::UUID AS u"}`
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", body)
	wantStatus(t, rec, 200, "")
	if got := decodeResult(t, rec).Rows[0][0]; got != id {
		t.Fatalf("json uuid = %v", got)
	}
	rec = e.do(t, "POST", "/api/v1/query", e.analyst, "text/csv", body)
	if got := rec.Body.String(); got != "u\n"+id+"\n" {
		t.Fatalf("csv = %q", got)
	}
	rec = e.do(t, "POST", "/api/v1/query", e.analyst, mimeArrow, body)
	wantStatus(t, rec, 200, "")
}

func TestClientCancelIsQuiet(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, queryErr: context.Canceled}
	}})
	rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", "")
	if rec.Code != 499 || rec.Body.Len() != 0 {
		t.Fatalf("status = %d body %q", rec.Code, rec.Body)
	}
	if strings.Contains(e.logs.String(), "level=ERROR") {
		t.Fatalf("cancel logged as error: %s", e.logs)
	}
	got, _ := e.st.ListQueries(context.Background(), "", 1)
	if len(got) != 1 || got[0].Status != "error" {
		t.Fatalf("history = %+v", got)
	}
}

func TestHandlerPanicRecovered(t *testing.T) {
	e := newEnv(t, opts{})
	srv := e.h.(*Server)
	srv.Mount("GET /boom", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("kaboom") }))
	rec := e.do(t, "GET", "/boom", "", "", "")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"internal"`) || strings.Contains(rec.Body.String(), "kaboom") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(e.logs.String(), "kaboom") || !strings.Contains(e.logs.String(), "goroutine") {
		t.Fatalf("panic not logged with stack: %s", e.logs)
	}
}

func TestPanicAfterPartialWriteAbortsConnection(t *testing.T) {
	e := newEnv(t, opts{})
	e.h.(*Server).Mount("GET /partial", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		_ = http.NewResponseController(w).Flush()
		panic("late")
	}))
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/partial")
	if err != nil {
		return // aborted before headers: also acceptable
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("truncated body read as complete")
	}
}

func TestAPIResponsesAreNotCacheableNorSniffable(t *testing.T) {
	e := newEnv(t, opts{})
	for _, c := range []struct {
		method, path, tok, body string
	}{
		{"GET", ventes + "?pays=FR", e.consumer, ""},
		{"GET", "/api/v1/endpoints", e.consumer, ""},
		{"GET", "/api/v1/endpoints", "", ""}, // 401 too
		{"POST", "/api/v1/query", e.analyst, `{"sql":"SELECT 1"}`},
	} {
		rec := e.do(t, c.method, c.path, c.tok, "", c.body)
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s (%d): headers = %v", c.method, c.path, rec.Code, rec.Header())
		}
	}
}
