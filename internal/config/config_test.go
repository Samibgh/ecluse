package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeYAML(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ecluse.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func envFn(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const minimalDev = "dev: true\n"

func TestDefaults(t *testing.T) {
	c, err := Load(writeYAML(t, minimalDev), envFn(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Addr != ":8080" || c.Server.MaxRows != 100000 {
		t.Errorf("server defaults: %+v", c.Server)
	}
	if c.Engine.QueryTimeout != 30*time.Second || c.Engine.MemoryLimit != "2GB" ||
		c.Engine.MaxConnections != 8 || c.Engine.TempDir != "/tmp/ecluse" || c.Engine.MaxTempSize != "10GB" || c.Engine.ExtensionDir != "/opt/ecluse/extensions" {
		t.Errorf("engine defaults: %+v", c.Engine)
	}
	if c.Endpoints.Dir != "endpoints" || c.Endpoints.DefaultCacheTTL != 5*time.Minute {
		t.Errorf("endpoints defaults: %+v", c.Endpoints)
	}
	if c.Store.Path != "ecluse.db" || c.Store.HistoryRetention != 720*time.Hour {
		t.Errorf("store defaults: %+v", c.Store)
	}
	if c.Cache.MaxBytes != 268435456 {
		t.Errorf("cache defaults: %+v", c.Cache)
	}
}

func TestEmptyFileWithDevEnv(t *testing.T) {
	c, err := Load("/dev/null", envFn(map[string]string{"ECLUSE_DEV": "true"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Dev || c.Server.Addr != ":8080" {
		t.Errorf("unexpected: %+v", c)
	}
}

func TestYAMLKeysAndDurations(t *testing.T) {
	y := `
dev: true
server: {addr: ":1", public_url: "http://x", max_rows: 5}
engine: {memory_limit: 1GB, query_timeout: 45s, max_connections: 2}
endpoints: {default_cache_ttl: 10m}
store: {history_retention: 24h}
cache: {max_bytes: 10}
sources:
  - name: lake
    type: unity_catalog
    endpoint: "http://uc:8080"
    token_env: UC_TOKEN
    allowed_prefixes: ["a/"]
    azure: {account_name: acc}
`
	c, err := Load(writeYAML(t, y), envFn(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.PublicURL != "http://x" || c.Server.MaxRows != 5 || c.Engine.QueryTimeout != 45*time.Second ||
		c.Endpoints.DefaultCacheTTL != 10*time.Minute || c.Store.HistoryRetention != 24*time.Hour ||
		c.Cache.MaxBytes != 10 || c.Sources[0].Azure.AccountName != "acc" || c.Sources[0].AllowedPrefixes[0] != "a/" {
		t.Errorf("unexpected: %+v", c)
	}
}

func TestEnvOverride(t *testing.T) {
	env := map[string]string{
		"ECLUSE_ADDR": ":9090", "ECLUSE_DEV": "true", "ECLUSE_PUBLIC_URL": "https://e",
		"ECLUSE_ENDPOINTS_DIR": "eps", "ECLUSE_STORE_PATH": "s.db", "ECLUSE_MEMORY_LIMIT": "4GB",
	}
	c, err := Load(writeYAML(t, "server: {addr: \":1\"}\n"), envFn(env))
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Addr != ":9090" || !c.Dev || c.Server.PublicURL != "https://e" ||
		c.Endpoints.Dir != "eps" || c.Store.Path != "s.db" || c.Engine.MemoryLimit != "4GB" {
		t.Errorf("unexpected: %+v", c)
	}
}

func TestInvalidDevEnv(t *testing.T) {
	_, err := Load(writeYAML(t, ""), envFn(map[string]string{"ECLUSE_DEV": "maybe"}))
	if err == nil || !strings.Contains(err.Error(), "ECLUSE_DEV") {
		t.Fatalf("want ECLUSE_DEV error, got %v", err)
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	_, err := Load(writeYAML(t, "dev: true\nsourcez: []\n"), envFn(nil))
	if err == nil || !strings.Contains(err.Error(), "sourcez") {
		t.Fatalf("want error naming sourcez, got %v", err)
	}
}

func TestSourceValidation(t *testing.T) {
	cases := map[string]string{
		"no endpoint":  "dev: true\nsources:\n  - {name: a, type: unity_catalog}\n",
		"bad type":     "dev: true\nsources:\n  - {name: a, type: postgres}\n",
		"duplicate":    "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x'}\n  - {name: a, type: unity_catalog, endpoint: 'http://x'}\n",
		"bad name":     "dev: true\nsources:\n  - {name: Bad-Name, type: unity_catalog, endpoint: 'http://x'}\n",
		"digit prefix": "dev: true\nsources:\n  - {name: 1a, type: unity_catalog, endpoint: 'http://x'}\n",
	}
	for name, y := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeYAML(t, y), envFn(nil)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	if _, err := Load(writeYAML(t, "dev: true\nsources:\n  - {name: a_1, type: unity_catalog, endpoint: 'http://x', token_env: T}\n"), envFn(nil)); err != nil {
		t.Fatalf("valid source rejected: %v", err)
	}
}

func TestAuthRequiredUnlessDev(t *testing.T) {
	_, err := Load(writeYAML(t, ""), envFn(nil))
	if err == nil || !strings.Contains(err.Error(), "auth.oidc.issuer") {
		t.Fatalf("want auth.oidc.issuer error, got %v", err)
	}
}

func loadWithSecret(t *testing.T, env map[string]string) *Config {
	t.Helper()
	y := "dev: true\nsources:\n  - {name: uc, type: unity_catalog, endpoint: 'http://x', token_env: UC_TOKEN}\n"
	c, err := Load(writeYAML(t, y), envFn(env))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSecretFromEnv(t *testing.T) {
	c := loadWithSecret(t, map[string]string{"UC_TOKEN": "s3cret"})
	if v, err := c.Secret("UC_TOKEN"); err != nil || v != "s3cret" {
		t.Fatalf("got %q, %v", v, err)
	}
	c = loadWithSecret(t, nil)
	_, err := c.Secret("UC_TOKEN")
	if err == nil || !strings.Contains(err.Error(), "UC_TOKEN") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("bad error: %v", err)
	}
}

func TestSecretValues(t *testing.T) {
	c := loadWithSecret(t, map[string]string{"UC_TOKEN": "s3cret"})
	found := false
	for _, v := range c.SecretValues() {
		if v == "s3cret" {
			found = true
		}
	}
	if !found {
		t.Errorf("SecretValues missing secret: %v", c.SecretValues())
	}
	if len(loadWithSecret(t, nil).SecretValues()) != 0 {
		t.Error("expected no secret values when env unset")
	}
}

func TestUnknownRoleKeyRejected(t *testing.T) {
	_, err := Load(writeYAML(t, "dev: true\nauth:\n  roles:\n    superuser: [g1]\n"), envFn(nil))
	if err == nil || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("want error naming the key, got %v", err)
	}
	if _, err := Load(writeYAML(t, "dev: true\nauth:\n  roles:\n    admin: [g1]\n    analyst: [g2]\n    consumer: [g3]\n"), envFn(nil)); err != nil {
		t.Fatal(err)
	}
}

func TestPublicURLRequiredUnlessDev(t *testing.T) {
	base := "auth:\n  oidc:\n    issuer: https://issuer.example\n"
	_, err := Load(writeYAML(t, base), envFn(nil))
	if err == nil || !strings.Contains(err.Error(), "server.public_url") {
		t.Fatalf("want server.public_url error, got %v", err)
	}
	for _, bad := range []string{"ecluse.example", "ftp://x", "https://"} {
		if _, err := Load(writeYAML(t, base), envFn(map[string]string{"ECLUSE_PUBLIC_URL": bad})); err == nil {
			t.Fatalf("public_url %q accepted", bad)
		}
	}
	if _, err := Load(writeYAML(t, base), envFn(map[string]string{"ECLUSE_PUBLIC_URL": "https://ecluse.example"})); err != nil {
		t.Fatalf("valid public_url rejected: %v", err)
	}
	if _, err := Load(writeYAML(t, minimalDev), envFn(nil)); err != nil {
		t.Fatalf("dev without public_url rejected: %v", err)
	}
}

// A negative limit must never silently disable a safety limit.
func TestNegativeLimitsRejected(t *testing.T) {
	cases := map[string]string{
		"server.max_rows":             "server: {max_rows: -1}",
		"engine.query_timeout":        "engine: {query_timeout: -30s}",
		"engine.max_connections":      "engine: {max_connections: -1}",
		"engine.threads":              "engine: {threads: -2}",
		"endpoints.default_cache_ttl": "endpoints: {default_cache_ttl: -1m}",
		"store.history_retention":     "store: {history_retention: -1h}",
		"cache.max_bytes":             "cache: {max_bytes: -1}",
	}
	for want, frag := range cases {
		t.Run(want, func(t *testing.T) {
			_, err := Load(writeYAML(t, "dev: true\n"+frag+"\n"), envFn(nil))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want error naming %s, got %v", want, err)
			}
		})
	}
}

func TestReservedSourceNamesRejected(t *testing.T) {
	for _, n := range []string{"memory", "system", "temp", "main"} {
		y := "dev: true\nsources:\n  - {name: " + n + ", type: unity_catalog, endpoint: 'http://x'}\n"
		if _, err := Load(writeYAML(t, y), envFn(nil)); err == nil {
			t.Errorf("reserved name %q accepted", n)
		}
	}
}

func TestTempDirValidation(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "state", "ecluse.db")
	bad := map[string]string{
		"equals store dir":   dir + "/state",
		"parent of store":    dir,
		"root":               "/",
		"relative to parent": dir + "/state/../state",
	}
	for name, td := range bad {
		t.Run(name, func(t *testing.T) {
			y := "dev: true\nstore: {path: " + store + "}\nengine: {temp_dir: " + td + "}\n"
			_, err := Load(writeYAML(t, y), envFn(nil))
			if err == nil || !strings.Contains(err.Error(), "temp_dir") {
				t.Fatalf("want temp_dir error, got %v", err)
			}
		})
	}
	for _, td := range []string{dir + "/tmp", dir + "/state-tmp", "/tmp/ecluse"} {
		y := "dev: true\nstore: {path: " + store + "}\nengine: {temp_dir: " + td + "}\n"
		if _, err := Load(writeYAML(t, y), envFn(nil)); err != nil {
			t.Errorf("temp_dir %s rejected: %v", td, err)
		}
	}
	// The ECLUSE_STORE_PATH override is validated too.
	y := "dev: true\nengine: {temp_dir: " + dir + "}\n"
	if _, err := Load(writeYAML(t, y), envFn(map[string]string{"ECLUSE_STORE_PATH": store})); err == nil {
		t.Error("store path from env inside temp_dir accepted")
	}
}

func TestMaxTempSizeValidation(t *testing.T) {
	for _, v := range []string{"10GB", "500MB", "1.5GiB", "2 TB"} {
		if _, err := Load(writeYAML(t, "dev: true\nengine: {max_temp_size: '"+v+"'}\n"), envFn(nil)); err != nil {
			t.Errorf("%q rejected: %v", v, err)
		}
	}
	for _, v := range []string{"-1GB", "lots", "10", "1GB; DROP", "'x'"} {
		if _, err := Load(writeYAML(t, "dev: true\nengine: {max_temp_size: \""+strings.ReplaceAll(v, `"`, "")+"\"}\n"), envFn(nil)); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestSourceAuthMode(t *testing.T) {
	const head = "server: {public_url: 'https://e'}\nauth: {oidc: {issuer: 'https://i'}}\n"
	cases := []struct {
		name, yaml, wantErr string
	}{
		{"token only", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', token_env: T}\n", ""},
		{"oauth only", head + "sources:\n  - {name: a, type: unity_catalog, endpoint: 'https://x', oauth: {client_id_env: CI, client_secret_env: CS}}\n", ""},
		{"neither", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x'}\n", "token_env or oauth"},
		{"both", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', token_env: T, oauth: {client_id_env: CI, client_secret_env: CS}}\n", "not both"},
		{"oauth id only", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI}}\n", "client_id_env and oauth.client_secret_env"},
		{"oauth secret only", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_secret_env: CS}}\n", "client_id_env and oauth.client_secret_env"},
		{"oauth http outside dev", head + "sources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS}}\n", "https"},
		{"oauth http in dev", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS}}\n", ""},
		{"oauth scope", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: 'unity-catalog:read'}}\n", ""},
		{"oauth scopes", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: 'unity-catalog:read sql'}}\n", ""},
		{"oauth bad scope", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: 'all-apis&x=1'}}\n", "oauth.scope"},
		{"oauth blank scope", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: ' '}}\n", "oauth.scope"},
		{"oauth long scope", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: '" + strings.Repeat("a", 257) + "'}}\n", "oauth.scope"},
		{"scope with token", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', token_env: T, oauth: {scope: 'all-apis'}}\n", "not both"},
		{"scope only", "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {scope: 'all-apis'}}\n", "client_id_env and oauth.client_secret_env"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeYAML(t, c.yaml), envFn(nil))
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestOAuthScopeDefault(t *testing.T) {
	y := "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS}}\n" +
		"  - {name: b, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS, scope: 'unity-catalog:read'}}\n" +
		"  - {name: c, type: unity_catalog, endpoint: 'http://x', token_env: T}\n"
	c, err := Load(writeYAML(t, y), envFn(nil))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"all-apis", "unity-catalog:read", ""} {
		if got := c.Sources[i].OAuth.Scope; got != want {
			t.Errorf("sources[%d].oauth.scope = %q, want %q", i, got, want)
		}
	}
}

func TestSecretValuesIncludesOAuth(t *testing.T) {
	y := "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: 'http://x', oauth: {client_id_env: CI, client_secret_env: CS}}\n"
	c, err := Load(writeYAML(t, y), envFn(map[string]string{"CI": "the-id", "CS": "the-secret"}))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(c.SecretValues(), ",")
	if !strings.Contains(got, "the-id") || !strings.Contains(got, "the-secret") {
		t.Fatalf("SecretValues = %q", got)
	}
}

func TestQueryTimeoutCapped(t *testing.T) {
	if _, err := Load(writeYAML(t, "dev: true\nengine: {query_timeout: 10m}\n"), envFn(nil)); err != nil {
		t.Fatalf("10m rejected: %v", err)
	}
	_, err := Load(writeYAML(t, "dev: true\nengine: {query_timeout: 11m}\n"), envFn(nil))
	if err == nil || !strings.Contains(err.Error(), "query_timeout") || !strings.Contains(err.Error(), "10m") {
		t.Fatalf("err = %v", err)
	}
}

func TestSourceEndpointShape(t *testing.T) {
	for _, ep := range []string{"https://h/?x=1", "https://h/#frag", "https://user:pw@h/", "ftp://h/", "h.example.com", "https:///path"} {
		y := "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: '" + ep + "', token_env: T}\n"
		_, err := Load(writeYAML(t, y), envFn(nil))
		if err == nil || !strings.Contains(err.Error(), "endpoint") {
			t.Errorf("endpoint %q: err = %v", ep, err)
		}
	}
	for _, ep := range []string{"https://adb-1.7.azuredatabricks.net", "http://unitycatalog:8080", "https://h/base/"} {
		y := "dev: true\nsources:\n  - {name: a, type: unity_catalog, endpoint: '" + ep + "', token_env: T}\n"
		if _, err := Load(writeYAML(t, y), envFn(nil)); err != nil {
			t.Errorf("endpoint %q rejected: %v", ep, err)
		}
	}
}
