package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/doctor"
	"github.com/Samibgh/ecluse/internal/engine"
)

func TestVersionCommand(t *testing.T) {
	var out bytes.Buffer
	code := run(context.Background(), []string{"version"}, &out, io.Discard)
	if code != 0 || !strings.Contains(out.String(), "ecluse dev") {
		t.Fatalf("got %d %q", code, out.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	var errb bytes.Buffer
	if code := run(context.Background(), []string{"nope"}, io.Discard, &errb); code != 2 {
		t.Fatal(code)
	}
	if !strings.Contains(errb.String(), "usage: ecluse") {
		t.Fatal(errb.String())
	}
}

// syncBuf is a goroutine-safe buffer for the server's stderr.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type running struct {
	addr   string
	reload func()
	stop   func() int
	stderr *syncBuf
}

// startServe runs `serve` in the background and waits until it listens.
func startServe(t *testing.T, cfgPath string, env map[string]string) *running {
	t.Helper()
	return startServeHooks(t, cfgPath, env, hooks{})
}

func startServeHooks(t *testing.T, cfgPath string, env map[string]string, h hooks) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{stderr: &syncBuf{}}
	addrCh := make(chan string, 1)
	reloadCh := make(chan func(), 1)
	done := make(chan int, 1)
	h.onListen = func(a string) { addrCh <- a }
	h.onReload = func(f func()) { reloadCh <- f }
	go func() {
		done <- runEnv(ctx, []string{"serve", "--config", cfgPath}, io.Discard, r.stderr,
			func(k string) string { return env[k] },
			h)
	}()
	select {
	case r.addr = <-addrCh:
	case code := <-done:
		cancel()
		t.Fatalf("serve exited early with %d: %s", code, r.stderr.String())
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("serve did not start")
	}
	r.reload = <-reloadCh
	var once sync.Once
	var code int
	r.stop = func() int {
		once.Do(func() {
			cancel()
			select {
			case code = <-done:
			case <-time.After(30 * time.Second):
				t.Error("serve did not stop")
				code = -1
			}
		})
		return code
	}
	t.Cleanup(func() { r.stop() })
	return r
}

func writeCfg(t *testing.T, body string) (cfgPath, dir string) {
	t.Helper()
	dir = t.TempDir()
	epDir := filepath.Join(dir, "endpoints")
	if err := os.Mkdir(epDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("testdata/dix_lignes.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(epDir, "dix_lignes.sql"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(dir, "ecluse.yaml")
	body += fmt.Sprintf("server:\n  addr: 127.0.0.1:0\nendpoints:\n  dir: %s\nstore:\n  path: %s\n",
		epDir, filepath.Join(dir, "ecluse.db"))
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dir
}

func get(t *testing.T, url, bearer string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func waitEndpoints(t *testing.T, base, bearer string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if code, b := get(t, base+"/api/v1/endpoints", bearer); code == 200 && strings.Contains(string(b), "dix_lignes") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("endpoints never loaded")
}

func TestServeStartsAndStops(t *testing.T) {
	cfg, _ := writeCfg(t, "dev: true\n")
	s := startServe(t, cfg, nil)
	waitEndpoints(t, "http://"+s.addr, "")
	if code := s.stop(); code != 0 {
		t.Fatalf("exit code %d: %s", code, s.stderr.String())
	}
	if !strings.Contains(s.stderr.String(), "authentication is disabled") {
		t.Errorf("missing dev warning: %s", s.stderr.String())
	}
}

func TestKeysCreateThenAuth(t *testing.T) {
	// Minimal OIDC discovery document so that non-dev start-up succeeds.
	var oidc *httptest.Server
	oidc = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": oidc.URL, "jwks_uri": oidc.URL + "/keys"})
			return
		}
		http.NotFound(w, r)
	}))
	defer oidc.Close()
	cfg, _ := writeCfg(t, fmt.Sprintf("auth:\n  oidc:\n    issuer: %s\n    audience: ecluse\n    client_id: cid\n    client_secret_env: CS\n  session_secret_env: SESS\n", oidc.URL))
	env := map[string]string{"SESS": strings.Repeat("s", 40), "CS": "client-secret", "ECLUSE_PUBLIC_URL": "http://localhost:8080"}
	getenv := func(k string) string { return env[k] }

	var out, errb bytes.Buffer
	code := runEnv(context.Background(), []string{"keys", "create", "--name", "ci", "--roles", "admin", "--config", cfg}, &out, &errb, getenv, hooks{})
	if code != 0 {
		t.Fatalf("keys create: %d %s", code, errb.String())
	}
	key := strings.TrimSpace(out.String())
	if !strings.HasPrefix(key, "ecl_") || strings.Contains(errb.String(), key) {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	var list bytes.Buffer
	if code := runEnv(context.Background(), []string{"keys", "list", "--config", cfg}, &list, &errb, getenv, hooks{}); code != 0 || strings.Contains(list.String(), key) || !strings.Contains(list.String(), "ci") {
		t.Fatalf("list: %d %q", code, list.String())
	}

	s := startServe(t, cfg, env)
	base := "http://" + s.addr
	if code, _ := get(t, base+"/api/v1/endpoints", ""); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	waitEndpoints(t, base, key)
	checkUIMounted(t, base)

	// Revoke through the CLI: the key stops working.
	id := strings.Fields(strings.Split(list.String(), "\n")[1])[0]
	if code := runEnv(context.Background(), []string{"keys", "revoke", id, "--config", cfg}, io.Discard, &errb, getenv, hooks{}); code != 0 {
		t.Fatalf("revoke: %d %s", code, errb.String())
	}
	if code, _ := get(t, base+"/api/v1/endpoints", key); code != 401 {
		t.Fatalf("revoked key: %d", code)
	}
}

func TestKeysUsageErrors(t *testing.T) {
	cfg, _ := writeCfg(t, "dev: true\n")
	for _, args := range [][]string{
		{"keys"}, {"keys", "bogus"},
		{"keys", "create", "--roles", "admin", "--config", cfg},
		{"keys", "create", "--name", "x", "--roles", "root", "--config", cfg},
		{"keys", "revoke", "--config", cfg},
	} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestSessionSecretRequired(t *testing.T) {
	var oidc *httptest.Server
	oidc = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": oidc.URL, "jwks_uri": oidc.URL + "/keys"})
	}))
	defer oidc.Close()
	cfg, _ := writeCfg(t, fmt.Sprintf("auth:\n  oidc:\n    issuer: %s\n    audience: a\n  session_secret_env: MY_SESSION\n", oidc.URL))
	for name, env := range map[string]map[string]string{
		"missing": {"ECLUSE_PUBLIC_URL": "http://localhost:8080"},
		"short":   {"MY_SESSION": "tooshort-secret-value", "ECLUSE_PUBLIC_URL": "http://localhost:8080"},
	} {
		var errb bytes.Buffer
		code := runEnv(context.Background(), []string{"serve", "--config", cfg}, io.Discard, &errb,
			func(k string) string { return env[k] }, hooks{})
		if code == 0 || !strings.Contains(errb.String(), "MY_SESSION") || strings.Contains(errb.String(), "tooshort") {
			t.Errorf("%s: code %d stderr %q", name, code, errb.String())
		}
	}
}

func TestLogRedaction(t *testing.T) {
	const secret = "s3cr3t-value-123"
	var buf bytes.Buffer
	log := slog.New(newRedactHandler(slog.NewJSONHandler(&buf, nil), []string{secret, ""}))
	log.With("pre", secret).Error("failed with "+secret, "err", fmt.Errorf("boom %s", secret),
		"g", slog.Group("in", "k", "x"+secret), "plain", "ok", "any", []string{secret})
	out := buf.String()
	if strings.Contains(out, secret) || !strings.Contains(out, "[REDACTED]") || !strings.Contains(out, `"plain":"ok"`) {
		t.Fatal(out)
	}
}

func TestReloadKeepsOldOnError(t *testing.T) {
	cfg, dir := writeCfg(t, "dev: true\n")
	s := startServe(t, cfg, nil)
	base := "http://" + s.addr
	waitEndpoints(t, base, "")

	if err := os.WriteFile(filepath.Join(dir, "endpoints", "broken.sql"), []byte("-- name: broken\nSELEC nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.reload()
	code, b := get(t, base+"/api/v1/endpoints", "")
	if code != 200 || !strings.Contains(string(b), "dix_lignes") || strings.Contains(string(b), "broken") {
		t.Fatalf("%d %s", code, b)
	}
	if !strings.Contains(s.stderr.String(), "endpoint files refused") {
		t.Errorf("reload error not logged: %s", s.stderr.String())
	}
}

type secretHolder struct{ Token string }
type byteHolder struct{ Blob []byte }

func TestLogRedactionAnyValues(t *testing.T) {
	const secret = "s3cr3t-value-123"
	var buf bytes.Buffer
	log := slog.New(newRedactHandler(slog.NewJSONHandler(&buf, nil), []string{secret}))
	log.Error("x", "ptr", &secretHolder{Token: secret}, "raw", []byte(secret), "bh", &byteHolder{Blob: []byte(secret)},
		"m", map[string][]byte{"k": []byte(secret)}, "n", 3)
	out := buf.String()
	var rec map[string]any
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["raw"] != redacted {
		t.Errorf("raw = %v", rec["raw"])
	}
	for _, k := range []string{"ptr", "bh", "m"} {
		if s, _ := rec[k].(string); !strings.Contains(s, redacted) {
			t.Errorf("%s = %v", k, rec[k])
		}
	}
	for _, leak := range []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret))} {
		if strings.Contains(out, leak) {
			t.Errorf("leak %q in %s", leak, out)
		}
	}
}

func TestHTTPServerErrorLogRedacted(t *testing.T) {
	const secret = "s3cr3t-value-123"
	var buf bytes.Buffer
	log := slog.New(newRedactHandler(slog.NewJSONHandler(&buf, nil), []string{secret}))
	l := slog.NewLogLogger(log.Handler(), slog.LevelError)
	l.Printf("http: panic serving x: %s", secret)
	if strings.Contains(buf.String(), secret) || !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatal(buf.String())
	}
}

func TestInterruptDuringStartupExitsZero(t *testing.T) {
	cfg, _ := writeCfg(t, "dev: true\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var errb bytes.Buffer
	if code := runEnv(ctx, []string{"serve", "--config", cfg}, io.Discard, &errb, func(string) string { return "" }, hooks{}); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
}

// checkUIMounted verifies the UI is served next to the API and that the
// server is wrapped by the CSRF protection.
func checkUIMounted(t *testing.T, base string) {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/login" {
		t.Fatalf("GET / without session: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if code, _ := get(t, base+"/static/htmx.min.js", ""); code != 200 {
		t.Fatalf("static asset: %d", code)
	}
	req, _ := http.NewRequest("POST", base+"/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("cross-site POST: %d", resp.StatusCode)
	}
}

func TestOIDCClientSecretRequired(t *testing.T) {
	var oidc *httptest.Server
	oidc = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": oidc.URL, "jwks_uri": oidc.URL + "/keys"})
	}))
	defer oidc.Close()
	cfg, _ := writeCfg(t, fmt.Sprintf("auth:\n  oidc:\n    issuer: %s\n    audience: a\n    client_id: cid\n    client_secret_env: MY_CS\n  session_secret_env: SESS\n", oidc.URL))
	var errb bytes.Buffer
	code := runEnv(context.Background(), []string{"serve", "--config", cfg}, io.Discard, &errb,
		func(k string) string {
			return map[string]string{"SESS": strings.Repeat("s", 40), "ECLUSE_PUBLIC_URL": "http://localhost:8080"}[k]
		}, hooks{})
	if code == 0 || !strings.Contains(errb.String(), "MY_CS") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

func TestExtensionsInstallArgs(t *testing.T) {
	var gotDir string
	installExtensions = func(_ context.Context, dir string) error { gotDir = dir; return nil }
	t.Cleanup(func() { installExtensions = engine.InstallExtensions })

	for _, args := range [][]string{
		{"extensions"}, {"extensions", "bogus"}, {"extensions", "install"},
		{"extensions", "install", "--dir", "x", "extra"}, {"extensions", "install", "--nope"},
	} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code := run(context.Background(), []string{"extensions", "install", "--dir", "/x"}, io.Discard, io.Discard); code != 0 || gotDir != "/x" {
		t.Fatalf("exit %d dir %q", code, gotDir)
	}
	installExtensions = func(context.Context, string) error { return fmt.Errorf("boom") }
	if code := run(context.Background(), []string{"extensions", "install", "--dir", "/x"}, io.Discard, io.Discard); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
}

// doctorCfg is a dev config with one OAuth source; DBX_CLIENT_SECRET is the
// variable the tests leave empty.
func doctorCfg(t *testing.T) string {
	t.Helper()
	cfg, _ := writeCfg(t, `dev: true
sources:
  - name: dbx
    type: unity_catalog
    endpoint: https://adb-1.2.azuredatabricks.net
    catalog: main
    oauth:
      client_id_env: DBX_CLIENT_ID
      client_secret_env: DBX_CLIENT_SECRET
      scope: unity-catalog
`)
	return cfg
}

func TestDoctorUsage(t *testing.T) {
	var errb bytes.Buffer
	if code := runEnv(context.Background(), []string{"doctor"}, io.Discard, &errb, func(string) string { return "" }, hooks{}); code != 2 || !strings.Contains(errb.String(), "doctor: --config is required") {
		t.Fatalf("doctor without --config: code %d, want 2 (stderr %q)", code, errb.String())
	}
}

func TestDoctorJSONOnMissingSecret(t *testing.T) {
	var out, errb bytes.Buffer
	env := map[string]string{"DBX_CLIENT_ID": "client-id-value"}
	code := runEnv(context.Background(), []string{"doctor", "--config", doctorCfg(t), "--json"}, &out, &errb,
		func(k string) string { return env[k] }, hooks{})
	if code != 1 {
		t.Fatalf("code %d, want 1 (stderr %q)", code, errb.String())
	}
	var rep struct {
		OK      bool `json:"ok"`
		Results []struct {
			ID, Status, Fix string
		} `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out.String())
	}
	if rep.OK || len(rep.Results) == 0 || rep.Results[0].ID != "config" || rep.Results[0].Status != "fail" ||
		!strings.Contains(rep.Results[0].Fix, "DBX_CLIENT_SECRET") {
		t.Fatalf("report %+v, want config fail naming DBX_CLIENT_SECRET", rep)
	}
}

func TestDoctorTextNeverPrintsSecret(t *testing.T) {
	var out, errb bytes.Buffer
	env := map[string]string{"DBX_CLIENT_ID": "s3cr3t-value"}
	code := runEnv(context.Background(), []string{"doctor", "--config", doctorCfg(t)}, &out, &errb,
		func(k string) string { return env[k] }, hooks{})
	if code != 1 || !strings.Contains(out.String(), "[FAIL] Configuration and secrets") || !strings.Contains(out.String(), "fix:") {
		t.Fatalf("code %d stdout %q", code, out.String())
	}
	if strings.Contains(out.String()+errb.String(), "s3cr3t-value") {
		t.Fatal("doctor printed a secret value")
	}
}

func TestDoctorBadConfigFile(t *testing.T) {
	var out, errb bytes.Buffer
	code := runEnv(context.Background(), []string{"doctor", "--config", filepath.Join(t.TempDir(), "absent.yaml"), "--json"}, &out, &errb,
		func(string) string { return "" }, hooks{})
	if code != 1 || !strings.Contains(out.String(), `"status": "fail"`) {
		t.Fatalf("code %d stdout %q, want a failing JSON report", code, out.String())
	}
}

func TestInitNonInteractiveMissingFlags(t *testing.T) {
	var errb bytes.Buffer
	code := runEnv(context.Background(), []string{"init", "--target", "compose", "--out", t.TempDir(), "--non-interactive",
		"--public-url", "https://ecluse.example.com"}, io.Discard, &errb, func(string) string { return "" }, hooks{})
	if code != 2 || !strings.Contains(errb.String(), "--tenant-id") || !strings.Contains(errb.String(), "--prefix") {
		t.Fatalf("code %d stderr %q, want 2 listing the missing flags", code, errb.String())
	}
}

func TestInitNonInteractiveWrites(t *testing.T) {
	dir := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	var out, errb bytes.Buffer
	code := runEnv(context.Background(), []string{"init", "--target", "kubernetes", "--out", dir, "--non-interactive",
		"--public-url", "https://ecluse.example.com", "--tenant-id", id, "--ui-client-id", id, "--api-client-id", id,
		"--group-consumer", id, "--group-analyst", id, "--group-admin", id,
		"--workspace-url", "https://adb-1.2.azuredatabricks.net", "--catalog", "main", "--sp-client-id", id,
		"--prefix", "abfss://a@acc.dfs.core.windows.net/", "--prefix", "abfss://b@acc.dfs.core.windows.net/",
		"--image", "ghcr.io/samibgh/ecluse:v0.1.0", "--access", "private",
		"--keyvault-cert-uri", "https://kv-test.vault.azure.net/certificates/tls", "--tls-identity-client-id", id}, &out, &errb, func(string) string { return "" }, hooks{})
	if code != 0 {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	if !strings.Contains(out.String(), "/auth/callback") {
		t.Fatalf("no next steps in %q", out.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "ecluse.yaml"))
	if err != nil || !strings.Contains(string(b), "abfss://b@acc.dfs.core.windows.net/") {
		t.Fatalf("ecluse.yaml: %v\n%s", err, b)
	}
}

func TestInitRejectsInvalidFlag(t *testing.T) {
	var errb bytes.Buffer
	code := runEnv(context.Background(), []string{"init", "--target", "compose", "--out", t.TempDir(), "--non-interactive",
		"--public-url", "http://insecure"}, io.Discard, &errb, func(string) string { return "" }, hooks{})
	if code != 2 || !strings.Contains(errb.String(), "--public-url") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

// Doctor may run next to a live server (kubectl exec, compose run sharing
// /tmp): its engine must leave the server's spill files alone and use a
// small, separate budget.
func TestDoctorEngineLeavesServerTempDirAlone(t *testing.T) {
	serverTmp := t.TempDir()
	if err := os.Chmod(serverTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	spill := filepath.Join(serverTmp, "duckdb_temp_storage-0.tmp")
	if err := os.WriteFile(spill, []byte("in-flight"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Engine: config.EngineConfig{TempDir: serverTmp, MemoryLimit: "2GB", MaxTempSize: "10GB", MaxConnections: 8}}
	r := &lazyReader{cfg: cfg, log: slog.New(slog.DiscardHandler), timeout: 5 * time.Second}
	_ = r.ReadOne(context.Background(), "nosrc", "s", "t") // opens the engine; the read itself fails
	ecfg := r.engCfg
	r.close()
	if _, err := os.Stat(spill); err != nil {
		t.Fatalf("server spill file removed by doctor: %v", err)
	}
	if ecfg.TempDir == "" || ecfg.TempDir == serverTmp || strings.HasPrefix(ecfg.TempDir, serverTmp+"/") {
		t.Fatalf("doctor temp dir %q must be its own, outside %q", ecfg.TempDir, serverTmp)
	}
	if ecfg.MemoryLimit != "512MB" || ecfg.MaxTempSize != "1GB" || ecfg.MaxConnections != 1 {
		t.Fatalf("doctor engine budget = %s/%s/%d, want 512MB/1GB/1", ecfg.MemoryLimit, ecfg.MaxTempSize, ecfg.MaxConnections)
	}
	if _, err := os.Stat(ecfg.TempDir); !os.IsNotExist(err) {
		t.Fatalf("doctor temp dir %q not removed on close: %v", ecfg.TempDir, err)
	}
}

// Unity Catalog names reach the text report as-is: a table named with an
// escape sequence must not drive the operator's terminal.
func TestDoctorTextEscapesControlCharacters(t *testing.T) {
	var out bytes.Buffer
	printReport(&out, doctor.Report{Results: []doctor.Result{{
		ID: "read", Title: "Read\x1b]0;pwned\x07", Status: doctor.StatusFail,
		Message: "table ventes.\x1b[2Jcmd\u009b31m read failed\u202e\r", Fix: "grant\x00 SELECT on \"ventes\"", Doc: "docs/x.md\xff",
	}}})
	got := out.String()
	for _, bad := range []string{"\x1b", "\x07", "\u009b", "\u202e", "\r", "\x00", "\xff"} {
		if strings.Contains(got, bad) {
			t.Fatalf("report contains raw %q: %q", bad, got)
		}
	}
	for _, want := range []string{`\x1b[2Jcmd`, `\u202e`, `grant\x00 SELECT on "ventes"`, `docs/x.md\xff`, "[FAIL] Read"} {
		if !strings.Contains(got, want) {
			t.Fatalf("report %q lacks %q", got, want)
		}
	}
}

// A configuration error can quote a value of the file: it goes through the
// same scrubbing as every other result (SAS signatures, bearer tokens).
func TestDoctorConfigErrorScrubbed(t *testing.T) {
	cfg, _ := writeCfg(t, `dev: true
sources:
  - name: "x?sig=SASVALUE42 Bearer TOKENVALUE42"
    type: unity_catalog
    endpoint: https://adb-1.2.azuredatabricks.net
    catalog: main
    token_env: UC_TOKEN
`)
	for _, args := range [][]string{{"doctor", "--config", cfg}, {"doctor", "--config", cfg, "--json"}} {
		var out, errb bytes.Buffer
		code := runEnv(context.Background(), args, &out, &errb, func(string) string { return "" }, hooks{})
		if code != 1 || !strings.Contains(out.String(), "sources[0].name") {
			t.Fatalf("%v: code %d stdout %q, want the config error", args, code, out.String())
		}
		if s := out.String() + errb.String(); strings.Contains(s, "SASVALUE42") || strings.Contains(s, "TOKENVALUE42") {
			t.Fatalf("%v: config error not scrubbed: %q", args, s)
		}
	}
}

func postQuery(t *testing.T, base string) (int, string) {
	t.Helper()
	resp, err := http.Post(base+"/api/v1/query", "application/json", strings.NewReader(`{"sql":"SELECT current_setting('memory_limit') AS m"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestServeAdHocEngineHasItsOwnLimits(t *testing.T) {
	cfg, _ := writeCfg(t, "dev: true\nengine: { memory_limit: 1GiB, adhoc: { memory_limit: 256MiB } }\n")
	s := startServe(t, cfg, nil)
	if code, body := postQuery(t, "http://"+s.addr); code != 200 || !strings.Contains(body, "256.0 MiB") {
		t.Errorf("ad hoc query: %d %s", code, body)
	}
}

func TestServeAdHocDisabled(t *testing.T) {
	cfg, _ := writeCfg(t, "dev: true\nengine: { adhoc: { enabled: false } }\n")
	s := startServe(t, cfg, nil)
	waitEndpoints(t, "http://"+s.addr, "")
	if code, body := postQuery(t, "http://"+s.addr); code != 403 || !strings.Contains(body, "adhoc_disabled") {
		t.Errorf("ad hoc query: %d %s", code, body)
	}
	if code, _ := get(t, "http://"+s.addr+"/readyz", ""); code != 200 {
		t.Errorf("readyz = %d", code)
	}
}

func TestServeWarnsAboutContainerMemory(t *testing.T) {
	for limit, want := range map[int64]bool{2 << 30: true, 6 << 30: false} {
		cfg, _ := writeCfg(t, "dev: true\n")
		r := startServeHooks(t, cfg, nil, hooks{memoryLimit: func() (int64, bool) { return limit, true }})
		r.stop()
		if got := strings.Contains(r.stderr.String(), "container is limited to"); got != want {
			t.Errorf("limit %d: warned=%v", limit, got)
		}
	}
}

// The first load of the endpoints can meet a passing failure of the source:
// it is tried again without waiting for a SIGHUP.
func TestFirstEndpointsLoadIsRetried(t *testing.T) {
	cfgPath, dir := writeCfg(t, "dev: true\n")
	file := filepath.Join(dir, "endpoints", "dix_lignes.sql")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("SELECT pas_une_colonne;"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := startServeHooks(t, cfgPath, nil, hooks{loadRetry: 20 * time.Millisecond})
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s: %s", what, r.stderr)
			}
		}
	}
	wait("a failed load", func() bool { return strings.Contains(r.stderr.String(), "endpoint files refused") })
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	wait("the endpoint", func() bool {
		code, _ := get(t, "http://"+r.addr+"/api/v1/endpoints/dix_lignes", "")
		return code == 200
	})
}

// One refused file at start-up: the others answer, and the refusal shows.
func TestServeStartsWithARefusedEndpoint(t *testing.T) {
	cfgPath, dir := writeCfg(t, "dev: true\n")
	if err := os.WriteFile(filepath.Join(dir, "endpoints", "a_refused.sql"), []byte("SELECT pas_une_colonne;"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := startServe(t, cfgPath, nil)
	base := "http://" + r.addr
	waitEndpoints(t, base, "")
	if code, body := get(t, base+"/api/v1/endpoints/dix_lignes", ""); code != 200 {
		t.Errorf("valid endpoint: %d %s", code, body)
	}
	if code, body := get(t, base+"/api/v1/endpoints/a_refused", ""); code != 503 || !strings.Contains(string(body), "refused") {
		t.Errorf("refused endpoint: %d %s", code, body)
	}
	if code, _ := get(t, base+"/readyz", ""); code != 200 {
		t.Errorf("readyz = %d", code)
	}
	if _, body := get(t, base+"/metrics", ""); !strings.Contains(string(body), "ecluse_endpoints_refused 1") {
		t.Error("ecluse_endpoints_refused is not 1")
	}
}
