package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
)

const keysURL = "/api/v1/admin/api-keys"

// auditStore records audit events and can fail them.
type auditStore struct {
	store.Store
	mu     sync.Mutex
	events []store.AuditEvent
	fail   bool
}

func (a *auditStore) RecordAudit(ctx context.Context, e store.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("audit down")
	}
	a.events = append(a.events, e)
	return a.Store.RecordAudit(ctx, e)
}

func (a *auditStore) snapshot() []store.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]store.AuditEvent(nil), a.events...)
}

func auditEnv(t *testing.T, o opts) (*env, *auditStore) {
	t.Helper()
	as := &auditStore{}
	o.wrapStore = func(s store.Store) store.Store { as.Store = s; return as }
	return newEnv(t, o), as
}

func createKey(t *testing.T, e *env, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, "POST", keysURL, e.admin, "", body)
}

func TestCreateListRevokeKey(t *testing.T) {
	e := newEnv(t, opts{})
	rec := createKey(t, e, `{"name":"ci","roles":["consumer"]}`)
	wantStatus(t, rec, 201, "")
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	key, _ := created["key"].(string)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(key, "ecl_") || id == "" || created["prefix"] == "" || created["name"] != "ci" {
		t.Fatalf("created = %v", created)
	}
	if rec := e.do(t, "GET", "/api/v1/endpoints", key, "", ""); rec.Code != 200 {
		t.Fatalf("new key rejected: %d", rec.Code)
	}

	rec = e.do(t, "GET", keysURL, e.admin, "", "")
	wantStatus(t, rec, 200, "")
	body := rec.Body.String()
	if strings.Contains(body, key) || strings.Contains(strings.ToLower(body), "hash") || strings.Contains(body, `"key"`) {
		t.Fatalf("list leaks secret material: %s", body)
	}
	var list struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range list.Keys {
		if k["id"] == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("created key missing from list: %s", body)
	}

	wantStatus(t, e.do(t, "DELETE", keysURL+"/"+id, e.admin, "", ""), 204, "")
	if rec := e.do(t, "GET", "/api/v1/endpoints", key, "", ""); rec.Code != 401 {
		t.Fatalf("revoked key still works: %d", rec.Code)
	}
	wantStatus(t, e.do(t, "DELETE", keysURL+"/nope", e.admin, "", ""), 404, "not_found")
}

func TestCreateKeyValidation(t *testing.T) {
	e := newEnv(t, opts{})
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	for name, body := range map[string]string{
		"empty":         ``,
		"not json":      `{`,
		"no name":       `{"roles":["consumer"]}`,
		"long name":     `{"name":"` + strings.Repeat("x", 101) + `","roles":["consumer"]}`,
		"no roles":      `{"name":"a"}`,
		"empty roles":   `{"name":"a","roles":[]}`,
		"bad role":      `{"name":"a","roles":["root"]}`,
		"dup role":      `{"name":"a","roles":["admin","admin"]}`,
		"unknown field": `{"name":"a","roles":["admin"],"x":1}`,
		"expired":       `{"name":"a","roles":["admin"],"expires_at":"` + past + `"}`,
		"bad expiry":    `{"name":"a","roles":["admin"],"expires_at":"tomorrow"}`,
		"trailing":      `{"name":"a","roles":["admin"]}{}`,
		"too big":       `{"name":"a","roles":["admin"],"pad":"` + strings.Repeat("x", 70<<10) + `"}`,
	} {
		rec := createKey(t, e, body)
		if rec.Code != 400 {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		} else if code, _ := errCode(t, rec); code != "bad_request" {
			t.Errorf("%s: code %q", name, code)
		}
	}
}

func TestAdminRequiresAdmin(t *testing.T) {
	e := newEnv(t, opts{})
	for _, r := range [][2]string{{"GET", keysURL}, {"POST", keysURL}, {"DELETE", keysURL + "/x"}, {"POST", "/api/v1/admin/reload"}} {
		wantStatus(t, e.do(t, r[0], r[1], e.analyst, "", `{}`), 403, "forbidden")
		wantStatus(t, e.do(t, r[0], r[1], "", "", `{}`), 401, "unauthorized")
	}
}

func TestAdminActionsAudited(t *testing.T) {
	e, as := auditEnv(t, opts{})
	rec := createKey(t, e, `{"name":"ci","roles":["consumer"],"expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
	wantStatus(t, rec, 201, "")
	var c struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	wantStatus(t, e.do(t, "DELETE", keysURL+"/"+c.ID, e.admin, "", ""), 204, "")
	wantStatus(t, e.do(t, "POST", "/api/v1/admin/reload", e.admin, "", ""), 200, "")

	ev := as.snapshot()
	if len(ev) != 3 {
		t.Fatalf("events = %+v", ev)
	}
	want := [][2]string{{"key.create", c.ID}, {"key.revoke", c.ID}, {"reload", "endpoints"}}
	for i, w := range want {
		if ev[i].Action != w[0] || ev[i].Target != w[1] || ev[i].Actor == "" || ev[i].At.IsZero() {
			t.Errorf("event %d = %+v, want %v", i, ev[i], w)
		}
	}
	// The actor is the subject of the caller (the admin key), not the new key.
	if ev[0].Actor != ev[1].Actor {
		t.Errorf("actors differ: %+v", ev)
	}
}

func TestCreateKeyAuditFailureWithholdsKey(t *testing.T) {
	e, as := auditEnv(t, opts{})
	as.fail = true
	rec := createKey(t, e, `{"name":"ci","roles":["admin"]}`)
	wantStatus(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "ecl_") {
		t.Fatalf("key returned despite audit failure: %s", rec.Body)
	}
	// The key that may have been created is revoked.
	keys, err := e.st.ListAPIKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.Name == "ci" && k.RevokedAt == nil {
			t.Fatalf("key left active: %+v", k)
		}
	}
}

func TestReloadFailure(t *testing.T) {
	dir := t.TempDir()
	good, err := os.ReadFile("testdata/ventes_par_region.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ventes_par_region.sql"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	e, as := auditEnv(t, opts{endpointsDir: dir})
	if err := os.WriteFile(filepath.Join(dir, "broken.sql"), []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.do(t, "POST", "/api/v1/admin/reload", e.admin, "", ""), 422, "reload_failed")
	if rec := e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""); rec.Code != 200 {
		t.Fatalf("old set lost: %d", rec.Code)
	}
	if ev := as.snapshot(); len(ev) != 1 || ev[0].Action != "reload" {
		t.Fatalf("events = %+v", ev)
	}
	// Fix the file: reload succeeds and reports the count.
	if err := os.Remove(filepath.Join(dir, "broken.sql")); err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, "POST", "/api/v1/admin/reload", e.admin, "", "")
	wantStatus(t, rec, 200, "")
	var b struct{ Endpoints int }
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if b.Endpoints != 1 {
		t.Fatalf("endpoints = %d", b.Endpoints)
	}
}

func TestReloadNotReady(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine { return &fakeEngine{Engine: en, notReady: true} }})
	wantStatus(t, e.do(t, "POST", "/api/v1/admin/reload", e.admin, "", ""), 503, "not_ready")
}

func TestHealthz(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine { return &fakeEngine{Engine: en, notReady: true} }})
	wantStatus(t, e.do(t, "GET", "/healthz", "", "", ""), 200, "")
}

func TestMetricsExposed(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
	rec := e.do(t, "GET", "/metrics", "", "", "")
	wantStatus(t, rec, 200, "")
	body := rec.Body.String()
	for _, name := range []string{"ecluse_requests_total", "ecluse_duckdb_memory_bytes"} {
		if !strings.Contains(body, name) {
			t.Errorf("metrics lack %s", name)
		}
	}
	if strings.Contains(body, "ventes_par_region") || strings.Contains(body, "pays=FR") {
		t.Errorf("metrics leak endpoint names or params")
	}
}

func TestEngineMetrics(t *testing.T) {
	names := []string{"dashboards", "adhoc"}
	for _, off := range []bool{false, true} {
		o := opts{}
		if off {
			o.adHoc = func(engine.Engine) engine.Engine { return nil }
		}
		e := newEnv(t, o)
		body := e.do(t, "GET", "/metrics", "", "", "").Body.String()
		if !strings.Contains(body, "ecluse_cache_stale_total 0\n") {
			t.Error("ecluse_cache_stale_total missing")
		}
		for _, n := range names {
			for _, want := range []string{
				`ecluse_engine_ready{engine="` + n + `"} 1`,
				`ecluse_engine_renewals_total{engine="` + n + `",result="ok"} 0`,
				`ecluse_engine_renewals_total{engine="` + n + `",result="error"} 0`,
				`ecluse_duckdb_memory_bytes{engine="` + n + `"} `,
			} {
				if got, expect := strings.Contains(body, want), n == "dashboards" || !off; got != expect {
					t.Errorf("ad hoc off=%v: %s present=%v", off, want, got)
				}
			}
		}
	}
	m := NewMetrics(prometheus.NewRegistry())
	m.Renewal("adhoc", true)
	m.Renewal("adhoc", false)
	m.Renewal("adhoc", false)
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	for _, want := range []string{`{engine="adhoc",result="ok"} 1`, `{engine="adhoc",result="error"} 2`} {
		if !strings.Contains(rec.Body.String(), "ecluse_engine_renewals_total"+want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestMemoryGaugeZeroWhenNotReady(t *testing.T) {
	e := newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine { return &fakeEngine{Engine: en, notReady: true} }})
	body := e.do(t, "GET", "/metrics", "", "", "").Body.String()
	if !strings.Contains(body, `ecluse_duckdb_memory_bytes{engine="dashboards"} 0`+"\n") {
		t.Fatalf("gauge not 0 when not ready")
	}
}

// The memory query must run on the real DuckDB (a wrong column name would
// silently leave the gauge at 0, since errors are only logged at DEBUG) and
// its HUGEINT result must convert to a float.
func TestMemoryGaugeQuery(t *testing.T) {
	var real engine.Engine
	newEnv(t, opts{wrap: func(en engine.Engine) engine.Engine { real = en; return en }})
	res, err := real.Query(context.Background(), engine.Query{SQL: "SELECT sum(memory_usage_bytes) FROM duckdb_memory()"})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{d: Deps{Engine: &stubEngine{Engine: real, res: res}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	if got := s.duckdbMemory(s.d.Engine); got < 0 {
		t.Fatalf("gauge = %v", got)
	}
	big42 := &engine.Result{Rows: [][]any{{big.NewInt(42)}}}
	s.d.Engine = &stubEngine{Engine: real, res: big42}
	if got := s.duckdbMemory(s.d.Engine); got != 42 {
		t.Fatalf("gauge = %v, want 42", got)
	}
}

type stubEngine struct {
	engine.Engine
	res *engine.Result
}

func (s *stubEngine) Ready() bool { return true }
func (s *stubEngine) Query(_ context.Context, q engine.Query) (*engine.Result, error) {
	if !q.Internal {
		return nil, errors.New("the gauge must not wait for a connection")
	}
	return s.res, nil
}

func TestOpenAPI(t *testing.T) {
	e := newEnv(t, opts{})
	wantStatus(t, e.do(t, "GET", "/api/v1/openapi.json", "", "", ""), 401, "")
	rec := e.do(t, "GET", "/api/v1/openapi.json", e.consumer, "", "")
	wantStatus(t, rec, 200, "")
	var doc struct {
		OpenAPI string `json:"openapi"`
		Paths   map[string]struct {
			Get struct {
				Parameters []struct {
					Name     string         `json:"name"`
					In       string         `json:"in"`
					Required bool           `json:"required"`
					Schema   map[string]any `json:"schema"`
				} `json:"parameters"`
				Responses map[string]any `json:"responses"`
			} `json:"get"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{`"stale"`, `"age_seconds"`} {
		if !strings.Contains(rec.Body.String(), f) {
			t.Errorf("the result schema lacks %s", f)
		}
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.1") {
		t.Fatalf("openapi = %q", doc.OpenAPI)
	}
	if _, ok := doc.Paths["/api/v1/endpoints/analyst_only"]; ok {
		t.Fatal("consumer sees analyst_only")
	}
	op, ok := doc.Paths["/api/v1/endpoints/ventes_par_region"]
	if !ok {
		t.Fatalf("path missing: %s", rec.Body)
	}
	for _, c := range []string{"200", "400", "401", "403", "404", "422", "503", "504"} {
		if _, ok := op.Get.Responses[c]; !ok {
			t.Errorf("response %s missing", c)
		}
	}
	for _, p := range op.Get.Parameters {
		switch p.Name {
		case "pays":
			if !p.Required || p.In != "query" || p.Schema["type"] != "string" {
				t.Errorf("pays = %+v", p)
			}
		case "depuis":
			if p.Required || p.Schema["format"] != "date" || p.Schema["default"] != "2026-01-01" {
				t.Errorf("depuis = %+v", p)
			}
		default:
			t.Errorf("unexpected param %s", p.Name)
		}
	}
	rec = e.do(t, "GET", "/api/v1/openapi.json", e.analyst, "", "")
	if !strings.Contains(rec.Body.String(), "analyst_only") {
		t.Fatal("analyst should see analyst_only")
	}
}

// The engine is attached before the endpoints are loaded: until then the
// server is not ready, and an endpoint is not "unknown".
func TestReadyOnlyOnceEndpointsAreLoaded(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "un.sql")
	write := func(sql string) {
		if err := os.WriteFile(file, []byte("-- name: un\n-- roles: [consumer]\n"+sql), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := newEnv(t, opts{endpointsDir: dir, notLoaded: true})
	const un = "/api/v1/endpoints/un"
	wantStatus(t, e.do(t, "GET", "/readyz", "", "", ""), 503, "not_ready")
	rec := e.do(t, "GET", un, e.consumer, "", "")
	wantStatus(t, rec, 503, "not_ready")
	if _, msg := errCode(t, rec); msg != "endpoints are not loaded yet" {
		t.Fatalf("before the first load: message = %q", msg)
	}

	// A failed load must not keep ad hoc SQL and the admin API out of traffic.
	write("SELECT pas_une_colonne;")
	if err := e.reg.Load(context.Background(), e.eng); err == nil {
		t.Fatal("bad endpoint accepted")
	}
	wantStatus(t, e.do(t, "GET", "/readyz", "", "", ""), 200, "")
	rec = e.do(t, "GET", un, e.consumer, "", "")
	wantStatus(t, rec, 503, "not_ready")
	// The sources are attached: the message must not send the operator to them.
	if _, msg := errCode(t, rec); msg != "this endpoint was refused when it was loaded, see the server log" {
		t.Fatalf("message = %q", msg)
	}

	write("SELECT 1 AS n;")
	if err := e.reg.Load(context.Background(), e.eng); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.do(t, "GET", un, e.consumer, "", ""), 200, "")
	wantStatus(t, e.do(t, "GET", "/api/v1/endpoints/autre", e.consumer, "", ""), 404, "not_found")
}
