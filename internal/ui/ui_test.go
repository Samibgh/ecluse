package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/api"
	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/doctor"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
)

type env struct {
	h    http.Handler
	st   store.Store
	a    *auth.Authenticator
	logs *bytes.Buffer
}

type opts struct {
	dev  bool
	oidc *OIDCLogin
	cfg  config.AuthConfig
	// endpointsDir overrides the endpoint files directory (default testdata).
	endpointsDir string
	noAdHoc      bool                              // ad hoc SQL turned off
	wrap         func(engine.Engine) engine.Engine // the engine serving the endpoints
	now          func() time.Time
	maxStale     time.Duration
	// doctor is Deps.Doctor (nil: diagnostic unavailable).
	doctor func(context.Context) doctor.Report
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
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
	dir := "testdata"
	if o.endpointsDir != "" {
		dir = o.endpointsDir
	}
	reg := endpoints.NewRegistry(dir, time.Minute, nil)
	reg.SetRules(endpoints.Rules{Databricks: true})
	if err := reg.Load(ctx, eng); err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logs := &bytes.Buffer{}
	a := auth.NewAuthenticator(o.cfg, st, nil, []byte(strings.Repeat("k", 32)), o.dev)
	var dash engine.Engine = eng
	if o.wrap != nil {
		dash = o.wrap(eng)
	}
	d := api.Deps{
		Now: o.now,
		Cfg: &config.Config{Dev: o.dev, Server: config.ServerConfig{MaxRows: 1000}, Cache: config.CacheConfig{MaxStale: o.maxStale}}, Engine: dash, Registry: reg,
		Cache: cache.New(1<<20, o.now), Store: st, Auth: a, Log: slog.New(slog.NewTextHandler(logs, nil)),
		Doctor: o.doctor,
	}
	if !o.noAdHoc {
		d.AdHoc = eng
	}
	srv := api.NewServer(d)
	srv.Mount("/", New(d, o.oidc))
	return &env{h: Protect(srv, ""), st: st, a: a, logs: logs}
}

// session returns a valid session cookie for a principal with role.
func (e *env) session(t *testing.T, subject, role string) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	e.a.IssueSession(w, auth.Principal{Subject: subject, Name: subject, Kind: "user", Roles: []string{role}})
	cs := w.Result().Cookies()
	if len(cs) != 1 {
		t.Fatal("no session cookie")
	}
	return cs[0]
}

func (e *env) do(method, target string, c *http.Cookie, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, target, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if c != nil {
		r.AddCookie(c)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func TestHomeListsEndpoints(t *testing.T) {
	e := newEnv(t, opts{dev: true})
	w := e.do("GET", "/", nil, nil, nil)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "ventes_par_region") || !strings.Contains(body, "st.cache_data") {
		t.Fatalf("code=%d body=%s", w.Code, body)
	}
	if !strings.Contains(body, "curl") || !strings.Contains(body, "$ECLUSE_KEY") || !strings.Contains(body, "/api/v1/endpoints/ventes_par_region") {
		t.Fatalf("missing curl example: %s", body)
	}
}

func TestHomeHidesEndpointsAboveRole(t *testing.T) {
	e := newEnv(t, opts{})
	w := e.do("GET", "/", e.session(t, "c1", auth.RoleConsumer), nil, nil)
	if strings.Contains(w.Body.String(), "analyst_only") || !strings.Contains(w.Body.String(), "ventes_par_region") {
		t.Fatalf("visibility wrong: %s", w.Body.String())
	}
}

func TestEditorRequiresAnalyst(t *testing.T) {
	e := newEnv(t, opts{})
	if w := e.do("GET", "/editor", e.session(t, "c1", auth.RoleConsumer), nil, nil); w.Code != 403 {
		t.Fatalf("consumer: %d", w.Code)
	}
	w := e.do("GET", "/editor", e.session(t, "a1", auth.RoleAnalyst), nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<textarea") {
		t.Fatalf("analyst: %d", w.Code)
	}
	if w := e.do("POST", "/ui/query", e.session(t, "c1", auth.RoleConsumer), url.Values{"sql": {"SELECT 1"}}, nil); w.Code != 403 {
		t.Fatalf("consumer query: %d", w.Code)
	}
}

func TestEditorRunsQueryIntoTable(t *testing.T) {
	e := newEnv(t, opts{})
	w := e.do("POST", "/ui/query", e.session(t, "a1", auth.RoleAnalyst), url.Values{"sql": {"SELECT 42 AS answer, '<b>x</b>' AS s"}}, nil)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "<table") || !strings.Contains(b, "answer") || !strings.Contains(b, "42") || !strings.Contains(b, "&lt;b&gt;x&lt;/b&gt;") {
		t.Fatalf("code=%d body=%s", w.Code, b)
	}
	// Errors from the API (here: not read-only) are shown, escaped.
	w = e.do("POST", "/ui/query", e.session(t, "a1", auth.RoleAnalyst), url.Values{"sql": {"DROP TABLE x"}}, nil)
	if !strings.Contains(w.Body.String(), "error") || strings.Contains(w.Body.String(), "<table") {
		t.Fatalf("body=%s", w.Body.String())
	}
	qs, _ := e.st.ListQueries(context.Background(), "a1", 10)
	if len(qs) != 2 {
		t.Fatalf("history entries = %d, want 2 (UI queries go through the API path)", len(qs))
	}
}

func TestTryEndpointFragment(t *testing.T) {
	e := newEnv(t, opts{})
	w := e.do("GET", "/ui/run/ventes_par_region?pays=FR", e.session(t, "c1", auth.RoleConsumer), nil, nil)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "<table") || !strings.Contains(b, "Nord") || strings.Contains(b, "<html") {
		t.Fatalf("code=%d body=%s", w.Code, b)
	}
	w = e.do("GET", "/ui/run/ventes_par_region", e.session(t, "c1", auth.RoleConsumer), nil, nil) // missing required param
	if !strings.Contains(w.Body.String(), "pays") || strings.Contains(w.Body.String(), "<table") {
		t.Fatalf("body=%s", w.Body.String())
	}
	w = e.do("GET", "/ui/run/analyst_only", e.session(t, "c1", auth.RoleConsumer), nil, nil)
	if strings.Contains(w.Body.String(), "<table") {
		t.Fatal("consumer ran analyst endpoint")
	}
}

func TestKeysPageAdminOnly(t *testing.T) {
	e := newEnv(t, opts{})
	if w := e.do("GET", "/keys", e.session(t, "a1", auth.RoleAnalyst), nil, nil); w.Code != 403 {
		t.Fatalf("analyst: %d", w.Code)
	}
	if w := e.do("POST", "/keys", e.session(t, "a1", auth.RoleAnalyst), url.Values{"name": {"x"}, "role": {"admin"}}, nil); w.Code != 403 {
		t.Fatalf("analyst create: %d", w.Code)
	}
	if w := e.do("GET", "/keys", e.session(t, "adm", auth.RoleAdmin), nil, nil); w.Code != 200 {
		t.Fatalf("admin: %d", w.Code)
	}
}

func TestKeysCreateAndRevoke(t *testing.T) {
	e := newEnv(t, opts{})
	adm := e.session(t, "adm", auth.RoleAdmin)
	w := e.do("POST", "/keys", adm, url.Values{"name": {"mon <robot>"}, "role": {"consumer"}}, nil)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "ecl_") || !strings.Contains(b, "mon &lt;robot&gt;") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("code=%d cc=%q body=%s", w.Code, w.Header().Get("Cache-Control"), b)
	}
	keys, err := e.st.ListAPIKeys(context.Background())
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys=%v err=%v", keys, err)
	}
	// The plaintext is shown once: the listing never has it.
	w = e.do("GET", "/keys", adm, nil, nil)
	if strings.Contains(w.Body.String(), "ecl_") && !strings.Contains(w.Body.String(), keys[0].Prefix) {
		t.Fatal("unexpected key material")
	}
	if !strings.Contains(w.Body.String(), keys[0].Prefix) {
		t.Fatalf("key not listed: %s", w.Body.String())
	}
	if w := e.do("POST", "/keys", adm, url.Values{"name": {""}, "role": {"consumer"}}, nil); !strings.Contains(w.Body.String(), "name") || w.Code != 400 {
		t.Fatalf("empty name: %d %s", w.Code, w.Body.String())
	}
	w = e.do("POST", "/keys/"+keys[0].ID+"/revoke", adm, url.Values{}, nil)
	if w.Code != 303 || w.Header().Get("Location") != "/keys" {
		t.Fatalf("revoke: %d %s", w.Code, w.Header().Get("Location"))
	}
	keys, _ = e.st.ListAPIKeys(context.Background())
	if keys[0].RevokedAt == nil {
		t.Fatal("not revoked")
	}
}

func TestHistoryShowsOwnQueriesOnly(t *testing.T) {
	e := newEnv(t, opts{})
	ctx := context.Background()
	_ = e.st.RecordQuery(ctx, store.QueryLog{At: time.Now(), Subject: "c1", Kind: "endpoint", Target: "mine_<b>", Status: "ok"})
	_ = e.st.RecordQuery(ctx, store.QueryLog{At: time.Now(), Subject: "other", Kind: "endpoint", Target: "theirs", Status: "ok"})
	w := e.do("GET", "/history", e.session(t, "c1", auth.RoleConsumer), nil, nil)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "mine_&lt;b&gt;") || strings.Contains(b, "theirs") {
		t.Fatalf("code=%d body=%s", w.Code, b)
	}
}

func TestNoAuthRedirectsToLogin(t *testing.T) {
	e := newEnv(t, opts{})
	for _, p := range []string{"/", "/editor", "/history", "/keys"} {
		w := e.do("GET", p, nil, nil, nil)
		if w.Code != 302 || w.Header().Get("Location") != "/login" {
			t.Fatalf("%s: %d %q", p, w.Code, w.Header().Get("Location"))
		}
	}
	if w := e.do("GET", "/api/v1/endpoints", nil, nil, nil); w.Code != 401 {
		t.Fatalf("api: %d", w.Code)
	}
	if w := e.do("GET", "/ui/run/ventes_par_region?pays=FR", nil, nil, nil); w.Code != 401 {
		t.Fatalf("fragment: %d", w.Code)
	}
}

func TestDevLoginRedirectsHome(t *testing.T) {
	e := newEnv(t, opts{dev: true})
	w := e.do("GET", "/login", nil, nil, nil)
	if w.Code != 302 || w.Header().Get("Location") != "/" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestLogout(t *testing.T) {
	e := newEnv(t, opts{})
	c := e.session(t, "c1", auth.RoleConsumer)
	if w := e.do("GET", "/logout", c, nil, nil); w.Code != 405 {
		t.Fatalf("GET /logout: %d", w.Code)
	}
	w := e.do("POST", "/logout", c, url.Values{}, nil)
	if w.Code != 303 || w.Header().Get("Location") != "/signed-out" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Location"))
	}
	if cs := w.Result().Cookies(); len(cs) != 1 || cs[0].MaxAge >= 0 {
		t.Fatalf("cookies = %+v", cs)
	}
	// Cross-site logout is refused by the CSRF protection.
	if w := e.do("POST", "/logout", c, url.Values{}, map[string]string{"Sec-Fetch-Site": "cross-site"}); w.Code != 403 {
		t.Fatalf("cross-site logout: %d", w.Code)
	}
}

func TestEscaping(t *testing.T) {
	e := newEnv(t, opts{dev: true})
	w := e.do("GET", "/", nil, nil, nil)
	b := w.Body.String()
	if strings.Contains(b, "<script>alert(1)") || !strings.Contains(b, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("description not escaped: %s", b)
	}
	w = e.do("GET", "/ui/run/xss_demo", nil, nil, nil)
	if strings.Contains(w.Body.String(), "<img") || !strings.Contains(w.Body.String(), "&lt;img") {
		t.Fatalf("cell not escaped: %s", w.Body.String())
	}
}

func TestCSPHeader(t *testing.T) {
	e := newEnv(t, opts{})
	for _, p := range []string{"/", "/login", "/static/htmx.min.js", "/nope"} {
		w := e.do("GET", p, nil, nil, nil)
		h := w.Header()
		if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'self'") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "base-uri 'none'") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self'") ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s (%d): headers %v", p, w.Code, h)
		}
	}
}

func TestStaticAssets(t *testing.T) {
	e := newEnv(t, opts{})
	for path, ct := range map[string]string{"/static/htmx.min.js": "javascript", "/static/style.css": "text/css"} {
		w := e.do("GET", path, nil, nil, nil)
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), ct) || w.Body.Len() == 0 {
			t.Fatalf("%s: %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestPagesHaveNoInlineScriptOrStyle(t *testing.T) {
	e := newEnv(t, opts{dev: true})
	for _, p := range []string{"/", "/editor", "/history", "/keys"} {
		b := e.do("GET", p, nil, nil, nil).Body.String()
		for _, bad := range []string{"<style", " style=", " onclick=", " onsubmit=", "javascript:", `src="http`, `href="http`, `action="http`} {
			if strings.Contains(b, bad) {
				t.Fatalf("%s contains %q", p, bad)
			}
		}
		if strings.Count(b, "<script") != strings.Count(b, "<script src=") {
			t.Fatalf("%s has an inline script", p)
		}
		if !strings.Contains(b, `"includeIndicatorStyles":false`) {
			t.Fatalf("%s lacks the htmx-config meta", p)
		}
	}
}

func TestCrossSiteCookieRequestsRejected(t *testing.T) {
	e := newEnv(t, opts{})
	c := e.session(t, "a1", auth.RoleAnalyst)
	body := `{"sql":"SELECT 1"}`
	post := func(hdr map[string]string) int {
		r := httptest.NewRequest("POST", "http://ecluse.test/api/v1/query", strings.NewReader(body))
		r.AddCookie(c)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	if got := post(map[string]string{"Sec-Fetch-Site": "cross-site"}); got != 403 {
		t.Fatalf("cross-site: %d", got)
	}
	if got := post(map[string]string{"Origin": "https://evil.example"}); got != 403 {
		t.Fatalf("foreign origin: %d", got)
	}
	if got := post(map[string]string{"Sec-Fetch-Site": "same-origin"}); got != 200 {
		t.Fatalf("same-origin: %d", got)
	}
	if got := post(map[string]string{"Origin": "http://ecluse.test"}); got != 200 {
		t.Fatalf("same origin header: %d", got)
	}
	if got := post(nil); got != 200 { // non-browser client
		t.Fatalf("no browser headers: %d", got)
	}
}
