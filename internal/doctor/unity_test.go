package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// reply is one canned answer: an HTTP status and a file of testdata/.
type reply struct {
	status int
	file   string
}

// fakeDBX replays testdata/ for the Databricks endpoints the doctor calls.
type fakeDBX struct {
	token, schemas, creds reply
	tables                map[string]reply // by schema name, then "schema@page_token" for later pages
	credsByTable          map[string]reply // by table_id; creds otherwise
	mu                    sync.Mutex
	credCalls             int
	gotAuth               []string
}

// serve starts the fake: over TLS it stands for Databricks (https), in clear
// for the Unity OSS lab (http).
func (f *fakeDBX) serve(t *testing.T, tls bool) *httptest.Server {
	t.Helper()
	newServer := httptest.NewServer
	if tls {
		newServer = httptest.NewTLSServer
	}
	srv := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var rp reply
		switch {
		case r.URL.Path == "/oidc/v1/token":
			rp = f.token
		case r.URL.Path == "/api/2.1/unity-catalog/schemas":
			f.gotAuth = append(f.gotAuth, r.Header.Get("Authorization"))
			rp = f.schemas
		case r.URL.Path == "/api/2.1/unity-catalog/tables":
			key := r.URL.Query().Get("schema_name")
			if pt := r.URL.Query().Get("page_token"); pt != "" {
				key += "@" + pt
			}
			rp = f.tables[key]
		case r.URL.Path == "/api/2.1/unity-catalog/temporary-table-credentials" && r.Method == http.MethodPost:
			f.credCalls++
			var body struct {
				TableID string `json:"table_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rp = f.creds
			if byID, ok := f.credsByTable[body.TableID]; ok {
				rp = byID
			}
		}
		if rp.file == "" {
			http.NotFound(w, r)
			return
		}
		b, err := os.ReadFile(filepath.Join("testdata", rp.file))
		if err != nil {
			t.Errorf("fixture: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rp.status)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// healthy returns a fake where every call succeeds.
func healthy() *fakeDBX {
	return &fakeDBX{
		token:   reply{200, "token_ok.json"},
		schemas: reply{200, "schemas.json"},
		tables:  map[string]reply{"ventes": {200, "tables_ventes.json"}},
		creds:   reply{200, "creds_ok.json"},
	}
}

var unityEnv = map[string]string{
	"ECLUSE_SESSION_SECRET": "session-value-0123456789abcdef0123456789",
	"DBX_CLIENT_ID":         "client-id-value-42",
	"DBX_CLIENT_SECRET":     "client-secret-value-42",
	"UC_TOKEN":              "static-token-value-42",
}

// sourceYAML builds a non-dev config with one source on endpoint. auth is the
// YAML for the source's authentication block.
func sourceYAML(endpoint, auth, prefixes string) string {
	return `
dev: true
sources:
  - name: dbx
    type: unity_catalog
    endpoint: ` + endpoint + `
    catalog: main
` + auth + `    allowed_prefixes: [` + prefixes + `]
`
}

const oauthAuth = `    oauth:
      client_id_env: DBX_CLIENT_ID
      client_secret_env: DBX_CLIENT_SECRET
      scope: unity-catalog
`

const tokenAuth = "    token_env: UC_TOKEN\n"

// runUnity runs the default checks against the fake: https (Databricks)
// when databricks is true, http (the Unity OSS lab) otherwise.
func runUnity(t *testing.T, f *fakeDBX, auth string, databricks bool) Report {
	t.Helper()
	srv := f.serve(t, databricks)
	cfg := loadConfig(t, sourceYAML(srv.URL, auth, `"abfss://tables@acc.dfs.core.windows.net/"`), unityEnv)
	return Run(context.Background(), &State{Cfg: cfg, HTTP: srv.Client()}, Default())
}

func TestTokenScopeDenied(t *testing.T) {
	f := healthy()
	f.token = reply{403, "token_access_denied.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "token")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "unity-catalog") {
		t.Fatalf("token = %+v, want fail naming the unity-catalog scope", res)
	}
}

func TestTokenInvalidClient(t *testing.T) {
	f := healthy()
	f.token = reply{401, "token_invalid_client.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "token")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "new Databricks OAuth secret") {
		t.Fatalf("token = %+v, want fail asking for a new secret", res)
	}
}

func TestUnityEntitlementMissing(t *testing.T) {
	f := healthy()
	f.schemas = reply{403, "unity_entitlement.json"}
	r := runUnity(t, f, oauthAuth, true)
	res := find(t, r, "unity-access")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "workspace-consume") {
		t.Fatalf("unity-access = %+v, want fail naming workspace-consume", res)
	}
	if got := find(t, r, "catalog").Status; got != StatusSkip {
		t.Fatalf("catalog status = %s, want skip", got)
	}
}

func TestCatalogMissing(t *testing.T) {
	f := healthy()
	f.schemas = reply{404, "catalog_missing.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "catalog")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "USE CATALOG") {
		t.Fatalf("catalog = %+v, want fail asking for USE CATALOG", res)
	}
}

func TestExternalAccessDisabled(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_external_disabled.json"}
	r := runUnity(t, f, oauthAuth, true)
	res := find(t, r, "external-access")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "metastore admin") {
		t.Fatalf("external-access = %+v, want fail asking a metastore admin", res)
	}
	if got := find(t, r, "credentials").Status; got != StatusSkip {
		t.Fatalf("credentials status = %s, want skip", got)
	}
}

func TestCredentialsPermissionDenied(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_permission_denied.json"}
	r := runUnity(t, f, oauthAuth, true)
	if ext := find(t, r, "external-access"); ext.Status != StatusWarn || !strings.Contains(ext.Message, "not confirmed") {
		t.Fatalf("external-access = %+v, want warn: not confirmed when no credentials were issued", ext)
	}
	res := find(t, r, "credentials")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "EXTERNAL USE SCHEMA") || !strings.Contains(res.Fix, "ventes") {
		t.Fatalf("credentials = %+v, want fail asking EXTERNAL USE SCHEMA on ventes", res)
	}
	if f.credCalls != 1 {
		t.Fatalf("temporary credentials requested %d times, want 1 (result reused)", f.credCalls)
	}
}

// Answer recorded on Azure (2026-12-27) for a table under a tag policy.
func TestCredentialsTagPolicy(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_abac.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "credentials")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "databricks_only") || strings.Contains(res.Fix, "EXTERNAL USE SCHEMA") {
		t.Fatalf("credentials = %+v, want fail naming databricks_only, not a grant", res)
	}
}

func TestCredentialsDefaultStorage(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_default_storage.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "credentials")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "default storage") {
		t.Fatalf("credentials = %+v, want fail about default storage", res)
	}
}

func TestCredentialsScopeTooNarrow(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_scope.json"}
	res := find(t, runUnity(t, f, oauthAuth, true), "credentials")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "unity-catalog") {
		t.Fatalf("credentials = %+v, want fail about the unity-catalog scope", res)
	}
}

func TestPrefixMissingProposesValue(t *testing.T) {
	f := healthy()
	srv := f.serve(t, true)
	cfg := loadConfig(t, sourceYAML(srv.URL, oauthAuth, `"abfss://other@acc.dfs.core.windows.net/"`), unityEnv)
	r := Run(context.Background(), &State{Cfg: cfg, HTTP: srv.Client()}, Default())
	res := find(t, r, "prefixes")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "abfss://tables@acc.dfs.core.windows.net/") {
		t.Fatalf("prefixes = %+v, want fail proposing the table's container", res)
	}
}

func TestHealthyDatabricksAllOK(t *testing.T) {
	r := runUnity(t, healthy(), oauthAuth, true)
	for _, id := range []string{"token", "unity-access", "catalog", "external-access", "credentials", "prefixes"} {
		if res := find(t, r, id); res.Status != StatusOK {
			t.Errorf("%s = %+v, want ok", id, res)
		}
	}
}

func TestStaticTokenSkipsScope(t *testing.T) {
	f := healthy()
	r := runUnity(t, f, tokenAuth, true)
	tok := find(t, r, "token")
	if tok.Status != StatusSkip || tok.Message != "static token: scope not checked" {
		t.Fatalf("token = %+v, want skip for a static token", tok)
	}
	if res := find(t, r, "unity-access"); res.Status != StatusOK {
		t.Fatalf("unity-access = %+v, want ok with the static token", res)
	}
	if len(f.gotAuth) == 0 || f.gotAuth[0] != "Bearer static-token-value-42" {
		t.Fatalf("Unity called with Authorization %v, want the static token", f.gotAuth)
	}
}

func TestLabHTTPEndpointSkipsDatabricksChecks(t *testing.T) {
	f := healthy()
	r := runUnity(t, f, tokenAuth, false)
	for _, id := range []string{"external-access", "credentials"} {
		if res := find(t, r, id); res.Status != StatusSkip {
			t.Errorf("%s = %+v, want skip on a lab endpoint", id, res)
		}
	}
	for _, res := range r.Results {
		if res.Status == StatusFail {
			t.Errorf("false failure on the lab: %+v", res)
		}
	}
	if f.credCalls != 0 {
		t.Fatalf("temporary credentials requested on the lab")
	}
}

func TestSchemaWithoutTablesWarns(t *testing.T) {
	f := healthy()
	f.tables = map[string]reply{"ventes": {200, "tables_empty.json"}}
	r := runUnity(t, f, oauthAuth, true)
	res := find(t, r, "catalog")
	if res.Status != StatusWarn || !strings.Contains(res.Message, "ventes") {
		t.Fatalf("catalog = %+v, want warn naming the empty schema", res)
	}
	for _, res := range r.Results {
		if res.Status == StatusFail {
			t.Errorf("unexpected failure: %+v", res)
		}
	}
}

func TestNoServerMessageCopied(t *testing.T) {
	cases := map[string]func(*fakeDBX){
		"token":     func(f *fakeDBX) { f.token = reply{401, "token_invalid_client.json"} },
		"scope":     func(f *fakeDBX) { f.token = reply{403, "token_access_denied.json"} },
		"entitle":   func(f *fakeDBX) { f.schemas = reply{403, "unity_entitlement.json"} },
		"catalog":   func(f *fakeDBX) { f.schemas = reply{404, "catalog_missing.json"} },
		"external":  func(f *fakeDBX) { f.creds = reply{403, "creds_external_disabled.json"} },
		"denied":    func(f *fakeDBX) { f.creds = reply{403, "creds_permission_denied.json"} },
		"storage":   func(f *fakeDBX) { f.creds = reply{403, "creds_default_storage.json"} },
		"scope-tmp": func(f *fakeDBX) { f.creds = reply{403, "creds_scope.json"} },
		"ip-acl":    func(f *fakeDBX) { f.schemas = reply{403, "unity_ip_acl.json"} },
		"proxy":     func(f *fakeDBX) { f.schemas = reply{403, "unity_proxy_403.json"} },
		"cat-deny":  func(f *fakeDBX) { f.schemas = reply{403, "catalog_denied.json"} },
		"ok":        func(*fakeDBX) {},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := healthy()
			mutate(f)
			for _, res := range runUnity(t, f, oauthAuth, true).Results {
				for _, s := range []string{res.Message, res.Fix, res.Doc} {
					if strings.Contains(s, "SECRET-MARKER") || strings.Contains(s, "dbx-access-token-value") {
						t.Fatalf("result %+v copies server text or a token", res)
					}
				}
			}
		})
	}
}

// External access is confirmed by any table whose credentials are issued,
// not only the first one.
func TestExternalAccessConfirmedByAnotherTable(t *testing.T) {
	f := healthy()
	f.schemas = reply{200, "schemas_two.json"}
	f.tables["achats"] = reply{200, "tables_achats.json"}
	f.creds = reply{200, "creds_ok.json"}
	f.credsByTable = map[string]reply{"tid-1": {403, "creds_permission_denied.json"}}
	r := runUnity(t, f, oauthAuth, true)
	if ext := find(t, r, "external-access"); ext.Status != StatusOK {
		t.Fatalf("external-access = %+v, want ok: tid-2 got credentials", ext)
	}
	if res := find(t, r, "credentials"); res.Status != StatusFail || !strings.Contains(res.Fix, "ventes") {
		t.Fatalf("credentials = %+v, want fail on ventes", res)
	}
}

// A 403 that does not come from Unity Catalog (IP access list, proxy) is a
// network refusal: it never gets the "grant USE CATALOG" fix.
func TestUnityForbiddenOutsideUnity(t *testing.T) {
	for file, want := range map[string]string{"unity_ip_acl.json": "IP access list", "unity_proxy_403.json": "IP access list"} {
		f := healthy()
		f.schemas = reply{403, file}
		r := runUnity(t, f, oauthAuth, true)
		res := find(t, r, "unity-access")
		if res.Status != StatusFail || !strings.Contains(res.Fix, want) {
			t.Fatalf("%s: unity-access = %+v, want fail naming the %s", file, res, want)
		}
		if cat := find(t, r, "catalog"); cat.Status != StatusSkip || strings.Contains(cat.Fix, "USE CATALOG") {
			t.Fatalf("%s: catalog = %+v, want skip without a grant fix", file, cat)
		}
	}
}

func TestCatalogNotGranted(t *testing.T) {
	f := healthy()
	f.schemas = reply{403, "catalog_denied.json"}
	r := runUnity(t, f, oauthAuth, true)
	if res := find(t, r, "unity-access"); res.Status != StatusOK {
		t.Fatalf("unity-access = %+v, want ok: Unity answered", res)
	}
	if res := find(t, r, "catalog"); res.Status != StatusFail || !strings.Contains(res.Fix, "USE CATALOG") {
		t.Fatalf("catalog = %+v, want fail asking for USE CATALOG", res)
	}
}

// Views come first on some schemas: the listing goes on to the next pages
// until a table with storage is found.
func TestTablesFoundAfterAPageOfViews(t *testing.T) {
	f := healthy()
	f.tables = map[string]reply{"ventes": {200, "tables_views_page1.json"}, "ventes@p2": {200, "tables_ventes.json"}}
	r := runUnity(t, f, oauthAuth, true)
	if res := find(t, r, "catalog"); res.Status != StatusOK {
		t.Fatalf("catalog = %+v, want ok: the table is on page 2", res)
	}
	if res := find(t, r, "credentials"); res.Status != StatusOK {
		t.Fatalf("credentials = %+v, want ok on the page-2 table", res)
	}
}

// Only the first 50 schemas are probed, and the result says so.
func TestCatalogSaysWhenSchemasAreNotAllProbed(t *testing.T) {
	f := healthy()
	f.schemas = reply{200, "schemas_51.json"}
	f.tables = map[string]reply{}
	for i := 0; i < 51; i++ {
		f.tables[fmt.Sprintf("s%02d", i)] = reply{200, "tables_ventes.json"}
	}
	res := find(t, runUnity(t, f, oauthAuth, true), "catalog")
	if res.Status != StatusOK || !strings.Contains(res.Message, "first 50 of 51 schemas") {
		t.Fatalf("catalog = %+v, want ok saying only the first 50 of 51 schemas were probed", res)
	}
}

// Seen on Azure: an IP access list that starts refusing between two calls
// (propagation) refuses the table listing after the schemas were listed. The
// fix is the IP access list, not the grants.
func TestCatalogTablesRefusedByIPACL(t *testing.T) {
	f := healthy()
	f.tables = map[string]reply{"ventes": {403, "unity_ip_acl_numeric.json"}}
	res := find(t, runUnity(t, f, oauthAuth, true), "catalog")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "IP access list") || strings.Contains(res.Fix, "USE CATALOG") {
		t.Fatalf("catalog = %+v, want fail naming the IP access list, without the grant fix", res)
	}
	if strings.Contains(res.Message, "SECRET-MARKER") || strings.Contains(res.Message, "203.0.113.7") {
		t.Fatalf("catalog message leaks the body: %q", res.Message)
	}
}
