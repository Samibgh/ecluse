package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/engine"
)

// oidcYAML is a production config whose issuer is given.
func oidcYAML(issuer string) string {
	return `
server:
  public_url: https://ecluse.example.com
auth:
  oidc:
    issuer: ` + issuer + `
    client_id: ui
    audience: api
  session_secret_env: ECLUSE_SESSION_SECRET
`
}

func runOIDC(t *testing.T, issuer string, hc *http.Client) Result {
	t.Helper()
	cfg := loadConfig(t, oidcYAML(issuer), unityEnv)
	return find(t, Run(context.Background(), &State{Cfg: cfg, HTTP: hc}, []Check{configCheck(), oidcCheck()}), "oidc")
}

func TestOIDCv1IssuerFails(t *testing.T) {
	res := runOIDC(t, "https://sts.windows.net/tenant-id/", nil)
	if res.Status != StatusFail || !strings.Contains(res.Fix, "requestedAccessTokenVersion") {
		t.Fatalf("oidc = %+v, want fail asking for v2 tokens", res)
	}
}

func TestOIDCSkippedInDev(t *testing.T) {
	cfg := loadConfig(t, "dev: true\n", nil)
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{configCheck(), oidcCheck()}), "oidc")
	if res.Status != StatusSkip {
		t.Fatalf("oidc = %+v, want skip in dev mode", res)
	}
}

func TestOIDCDiscoveryOK(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tenant/v2.0/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL + "/tenant/v2.0",
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/keys",
		})
	}))
	t.Cleanup(srv.Close)
	if res := runOIDC(t, srv.URL+"/tenant/v2.0", srv.Client()); res.Status != StatusOK {
		t.Fatalf("oidc = %+v, want ok", res)
	}
}

func TestOIDCDiscoveryFails(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	res := runOIDC(t, srv.URL+"/tenant/v2.0", srv.Client())
	if res.Status != StatusFail || res.Fix == "" {
		t.Fatalf("oidc = %+v, want fail with a fix", res)
	}
}

// fakeReader answers ReadOne with err and records the tables read.
type fakeReader struct {
	err  error
	read []string
}

func (f *fakeReader) ReadOne(_ context.Context, source, schema, table string) error {
	f.read = append(f.read, source+"."+schema+"."+table)
	return f.err
}

// fakeProbe records the storage hosts probed; hosts in down are unreachable.
type fakeProbe struct {
	down   map[string]bool
	probed []string
}

func (p *fakeProbe) probe(_ context.Context, host string) error {
	p.probed = append(p.probed, host)
	if p.down[host] {
		return errors.New("dial tcp: i/o timeout")
	}
	return nil
}

// runRead runs the default checks on a healthy fake workspace with reader;
// every storage host is reachable.
func runRead(t *testing.T, reader TableReader, databricks bool, auth string) Report {
	t.Helper()
	return runReadProbe(t, reader, databricks, auth, &fakeProbe{})
}

func runReadProbe(t *testing.T, reader TableReader, databricks bool, auth string, p *fakeProbe) Report {
	t.Helper()
	srv := healthy().serve(t, databricks)
	cfg := loadConfig(t, sourceYAML(srv.URL, auth, `"abfss://tables@acc.dfs.core.windows.net/"`), unityEnv)
	return Run(context.Background(), &State{Cfg: cfg, HTTP: srv.Client(), Reader: reader, ProbeHost: p.probe}, Default())
}

// The Parquet files are read through the blob host even for abfss:// paths,
// so both hosts of the table's account are probed before the read.
func TestReadProbesDFSAndBlobHosts(t *testing.T) {
	p := &fakeProbe{}
	if res := find(t, runReadProbe(t, &fakeReader{}, true, oauthAuth, p), "read"); res.Status != StatusOK {
		t.Fatalf("read = %+v, want ok", res)
	}
	if got := strings.Join(p.probed, ","); got != "acc.dfs.core.windows.net,acc.blob.core.windows.net" {
		t.Fatalf("hosts probed: %s", got)
	}
}

func TestReadBlobHostUnreachable(t *testing.T) {
	fr := &fakeReader{}
	p := &fakeProbe{down: map[string]bool{"acc.blob.core.windows.net": true}}
	res := find(t, runReadProbe(t, fr, true, oauthAuth, p), "read")
	if res.Status != StatusFail || !strings.Contains(res.Message, "acc.blob.core.windows.net") ||
		!strings.Contains(res.Fix, "privatelink.blob.core.windows.net") || strings.Contains(res.Message, "i/o timeout") {
		t.Fatalf("read = %+v, want fail naming the blob host and its private DNS zone", res)
	}
	if len(fr.read) != 0 {
		t.Fatalf("read attempted although the blob host is unreachable: %v", fr.read)
	}
}

// The default probe counts any HTTP answer as reachable, and sends no
// credentials.
func TestDefaultProbe(t *testing.T) {
	var auth []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusForbidden)
	}))
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := defaultProbe(context.Background(), srv.Client(), host); err != nil {
		t.Fatalf("probe of a server answering 403: %v", err)
	}
	if len(auth) != 1 || auth[0] != "" {
		t.Fatalf("probe sent Authorization %q", auth)
	}
	srv.Close()
	if err := defaultProbe(context.Background(), srv.Client(), host); err == nil {
		t.Fatal("probe of a closed server succeeded")
	}
}

func TestReadOK(t *testing.T) {
	fr := &fakeReader{}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusOK || len(fr.read) != 1 || fr.read[0] != "dbx.ventes.commandes" {
		t.Fatalf("read = %+v, tables read %v", res, fr.read)
	}
}

func TestReadRunsOnLab(t *testing.T) {
	fr := &fakeReader{}
	res := find(t, runRead(t, fr, false, tokenAuth), "read")
	if res.Status != StatusOK || len(fr.read) != 1 {
		t.Fatalf("read = %+v, want ok on the lab (tables read %v)", res, fr.read)
	}
}

func TestReadClassifiesDelegation(t *testing.T) {
	fr := &fakeReader{err: errors.New("IO Error: PERMISSION_DENIED: Request for user delegation key is not authorized")}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "Storage Blob Delegator") {
		t.Fatalf("read = %+v, want fail naming Storage Blob Delegator", res)
	}
}

func TestReadClassifiesFirewall(t *testing.T) {
	fr := &fakeReader{err: errors.New("HTTP 403 (AuthorizationFailure) on list request for abfss://x")}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "firewall") {
		t.Fatalf("read = %+v, want fail about the storage firewall", res)
	}
}

func TestReadClassifiesSandbox(t *testing.T) {
	fr := &fakeReader{err: errors.New(`Permission Error: Cannot access file "abfss://x" - file system operations are disabled by configuration`)}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusFail || !strings.Contains(res.Fix, "allowed_prefixes") {
		t.Fatalf("read = %+v, want fail pointing at allowed_prefixes", res)
	}
}

func TestReadNotReady(t *testing.T) {
	fr := &fakeReader{err: engine.ErrNotReady}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusFail || !strings.Contains(res.Message, "not attached") {
		t.Fatalf("read = %+v, want fail saying the sources are not attached", res)
	}
}

func TestReadUnknownDoesNotEchoError(t *testing.T) {
	fr := &fakeReader{err: errors.New("weird failure at https://acc.blob.core.windows.net/x?sig=SECRET&se=1 token SECRETTOKEN")}
	res := find(t, runRead(t, fr, true, oauthAuth), "read")
	if res.Status != StatusFail || !strings.Contains(res.Message, "unknown") {
		t.Fatalf("read = %+v, want fail classified unknown", res)
	}
	for _, s := range []string{res.Message, res.Fix, res.Doc} {
		if strings.Contains(s, "SECRET") || strings.Contains(s, "weird failure") {
			t.Fatalf("read result echoes the engine error: %+v", res)
		}
	}
}

func TestReadSkipsTableWithoutCredentials(t *testing.T) {
	f := healthy()
	f.creds = reply{403, "creds_permission_denied.json"}
	srv := f.serve(t, true)
	cfg := loadConfig(t, sourceYAML(srv.URL, oauthAuth, `"abfss://tables@acc.dfs.core.windows.net/"`), unityEnv)
	fr := &fakeReader{}
	r := Run(context.Background(), &State{Cfg: cfg, HTTP: srv.Client(), Reader: fr}, Default())
	if res := find(t, r, "read"); res.Status != StatusSkip || len(fr.read) != 0 {
		t.Fatalf("read = %+v (tables read %v), want skip when credentials were refused", res, fr.read)
	}
}

// sqlEngine records the SQL it is asked to run.
type sqlEngine struct {
	engine.Engine
	sql string
}

func (e *sqlEngine) Query(_ context.Context, q engine.Query) (*engine.Result, error) {
	e.sql = q.SQL
	return &engine.Result{}, nil
}

func TestEngineReaderQuotesIdentifiers(t *testing.T) {
	e := &sqlEngine{}
	if err := (EngineReader{E: e}).ReadOne(context.Background(), "src", "sch", `a"b`); err != nil {
		t.Fatal(err)
	}
	if e.sql != `SELECT 1 FROM "src"."sch"."a""b" LIMIT 1` {
		t.Fatalf("SQL = %q", e.sql)
	}
}
