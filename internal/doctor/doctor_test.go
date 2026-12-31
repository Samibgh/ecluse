package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/config"
)

// loadConfig writes yaml to a temporary file and loads it with env as the
// only environment.
func loadConfig(t *testing.T, yaml string, env map[string]string) *config.Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ecluse.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

const prodYAML = `
server:
  public_url: https://ecluse.example.com
auth:
  oidc:
    issuer: https://login.microsoftonline.com/t/v2.0
    client_id: ui
    audience: api
  session_secret_env: ECLUSE_SESSION_SECRET
sources:
  - name: dbx
    type: unity_catalog
    endpoint: https://adb-1.2.azuredatabricks.net
    catalog: main
    oauth:
      client_id_env: DBX_CLIENT_ID
      client_secret_env: DBX_CLIENT_SECRET
`

func find(t *testing.T, r Report, id string) Result {
	t.Helper()
	for _, res := range r.Results {
		if res.ID == id {
			return res
		}
	}
	t.Fatalf("no result with id %q in %+v", id, r.Results)
	return Result{}
}

func TestRunSkipsDependents(t *testing.T) {
	bRan := false
	checks := []Check{
		{ID: "a", Title: "A", Run: func(context.Context, *State) Result { return Result{Status: StatusFail, Message: "broken"} }},
		{ID: "b", Title: "B", Needs: []string{"a"}, Run: func(context.Context, *State) Result {
			bRan = true
			return Result{Status: StatusOK}
		}},
	}
	r := Run(context.Background(), &State{}, checks)
	if bRan {
		t.Fatal("dependent check ran although its dependency failed")
	}
	b := find(t, r, "b")
	if b.Status != StatusSkip || b.Message != "skipped: a failed" || b.Title != "B" {
		t.Fatalf("b = %+v, want skip with dependency message", b)
	}
	if r.OK {
		t.Fatal("Report.OK = true with a failing check")
	}
}

func TestRunWarnSatisfiesDependency(t *testing.T) {
	checks := []Check{
		{ID: "a", Run: func(context.Context, *State) Result { return Result{Status: StatusWarn} }},
		{ID: "b", Needs: []string{"a"}, Run: func(context.Context, *State) Result { return Result{Status: StatusOK} }},
	}
	r := Run(context.Background(), &State{}, checks)
	if got := find(t, r, "b").Status; got != StatusOK {
		t.Fatalf("b status = %s, want ok after a warning", got)
	}
	if !r.OK {
		t.Fatal("Report.OK = false with only ok and warn results")
	}
}

func TestConfigCheckReportsMissingSecretWithoutValue(t *testing.T) {
	env := map[string]string{
		"ECLUSE_SESSION_SECRET": "session-value-0123456789abcdef0123456789",
		"DBX_CLIENT_ID":         "client-id-value-42",
		// DBX_CLIENT_SECRET deliberately empty.
	}
	cfg := loadConfig(t, prodYAML, env)
	r := Run(context.Background(), &State{Cfg: cfg}, []Check{configCheck()})
	res := find(t, r, "config")
	if res.Status != StatusFail {
		t.Fatalf("status = %s, want fail", res.Status)
	}
	if !strings.Contains(res.Fix, "DBX_CLIENT_SECRET") {
		t.Fatalf("Fix %q does not name the missing variable", res.Fix)
	}
	for _, v := range env {
		if strings.Contains(res.Message, v) || strings.Contains(res.Fix, v) {
			t.Fatalf("result %+v contains an environment value", res)
		}
	}
}

func TestConfigCheckShortSessionSecret(t *testing.T) {
	env := map[string]string{
		"ECLUSE_SESSION_SECRET": "short-session-value",
		"DBX_CLIENT_ID":         "client-id-value-42",
		"DBX_CLIENT_SECRET":     "client-secret-value-42",
	}
	cfg := loadConfig(t, prodYAML, env)
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{configCheck()}), "config")
	if res.Status != StatusFail || !strings.Contains(res.Message, "ECLUSE_SESSION_SECRET") || !strings.Contains(res.Message, "too short") {
		t.Fatalf("result %+v, want fail naming the short session secret", res)
	}
	if strings.Contains(res.Message, "short-session-value") || strings.Contains(res.Fix, "short-session-value") {
		t.Fatal("session secret value leaked")
	}
}

func TestConfigCheckOK(t *testing.T) {
	env := map[string]string{
		"ECLUSE_SESSION_SECRET": "session-value-0123456789abcdef0123456789",
		"DBX_CLIENT_ID":         "client-id-value-42",
		"DBX_CLIENT_SECRET":     "client-secret-value-42",
	}
	cfg := loadConfig(t, prodYAML, env)
	if res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{configCheck()}), "config"); res.Status != StatusOK {
		t.Fatalf("result %+v, want ok", res)
	}
}

func TestWarningsAzureBlockOnDatabricks(t *testing.T) {
	yaml := prodYAML + `    azure:
      account_name: acc
`
	cfg := loadConfig(t, yaml, nil)
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{warningsCheck()}), "warnings")
	if res.Status != StatusWarn || !strings.Contains(res.Message, "dbx") || !strings.Contains(res.Message, "no effect on Databricks reads") {
		t.Fatalf("result %+v, want warn about the azure block on source dbx", res)
	}
}

func TestWarningsDevMode(t *testing.T) {
	cfg := loadConfig(t, "dev: true\n", nil)
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{warningsCheck()}), "warnings")
	if res.Status != StatusWarn || !strings.Contains(res.Message, "dev") {
		t.Fatalf("result %+v, want warn about dev mode", res)
	}
}

func TestWarningsNone(t *testing.T) {
	cfg := loadConfig(t, prodYAML, nil)
	if res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{warningsCheck()}), "warnings"); res.Status != StatusOK {
		t.Fatalf("result %+v, want ok", res)
	}
}

func TestScrubRemovesSASAndBearer(t *testing.T) {
	in := "GET https://a.blob.core.windows.net/x?sv=1&sig=abc%2F== Bearer eyJ.x.y"
	out := scrub(in, nil)
	if strings.Contains(out, "abc") || strings.Contains(out, "eyJ") {
		t.Fatalf("scrub left a credential: %q", out)
	}
}

func TestScrubRemovesKnownSecrets(t *testing.T) {
	out := scrub("token is s3cr3t-value here", []string{"", "s3cr3t-value"})
	if strings.Contains(out, "s3cr3t-value") || !strings.Contains(out, "[redacted]") {
		t.Fatalf("scrub(%q) did not redact the secret", out)
	}
}

func TestRunScrubsResults(t *testing.T) {
	env := map[string]string{"DBX_CLIENT_SECRET": "client-secret-value-42"}
	cfg := loadConfig(t, prodYAML, env)
	checks := []Check{{ID: "leak", Run: func(context.Context, *State) Result {
		return Result{Status: StatusFail, Message: "got client-secret-value-42", Fix: "see ?sig=zzz"}
	}}}
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, checks), "leak")
	if strings.Contains(res.Message, "client-secret-value-42") || strings.Contains(res.Fix, "zzz") {
		t.Fatalf("Run did not scrub the result: %+v", res)
	}
}

func TestReportJSONShape(t *testing.T) {
	r := Report{Results: []Result{{ID: "config", Title: "Configuration", Status: StatusOK, Message: "ok"}}, OK: true}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	if got := keys(top); strings.Join(got, ",") != "ok,results" {
		t.Fatalf("report keys = %v", got)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(top["results"], &results); err != nil {
		t.Fatal(err)
	}
	if got := keys(results[0]); strings.Join(got, ",") != "id,message,status,title" {
		t.Fatalf("result keys = %v", got)
	}
}

func TestDefaultOrder(t *testing.T) {
	var ids []string
	for _, c := range Default() {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "config,oidc,token,unity-access,catalog,external-access,credentials,prefixes,read,databricks,sensitive-tables,warnings" {
		t.Fatalf("Default() ids = %v", ids)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// A check whose dependency was itself skipped says so, not that it failed.
func TestRunSkipOfSkippedDependency(t *testing.T) {
	checks := []Check{
		{ID: "a", Run: func(context.Context, *State) Result { return Result{Status: StatusSkip, Message: "not Databricks"} }},
		{ID: "b", Needs: []string{"a"}, Run: func(context.Context, *State) Result { return Result{Status: StatusOK} }},
	}
	r := Run(context.Background(), &State{}, checks)
	if b := find(t, r, "b"); b.Status != StatusSkip || b.Message != "skipped: a was skipped" {
		t.Fatalf("b = %+v, want skip saying a was skipped", b)
	}
	if !r.OK {
		t.Fatal("Report.OK = false although nothing failed")
	}
}

func TestWarningsContainerMemory(t *testing.T) {
	cfg := loadConfig(t, prodYAML, nil)
	for limit, want := range map[int64]bool{3 << 30: true, 6 << 30: false, 0: false} {
		res := warningsCheck().Run(context.Background(), &State{Cfg: cfg, ContainerMemory: limit})
		if got := strings.Contains(res.Message, "3.2 GB"); got != want {
			t.Errorf("limit %d: %s %q", limit, res.Status, res.Message)
		}
	}
}

func TestConfigCheckDatabricksSecretMissing(t *testing.T) {
	cfg := loadConfig(t, `dev: true
databricks:
  endpoint: https://adb-1.2.azuredatabricks.net
  warehouse_id: abc
  oauth: {client_id_env: DBX_ID, client_secret_env: DBX_SECRET}
`, map[string]string{"DBX_ID": "id"})
	res := find(t, Run(context.Background(), &State{Cfg: cfg}, []Check{configCheck()}), "config")
	if res.Status != StatusFail || !strings.Contains(res.Message, "DBX_SECRET") || strings.Contains(res.Message, "DBX_ID") {
		t.Errorf("%+v", res)
	}
}

func TestWarnsAboutRefusedEndpoints(t *testing.T) {
	s := &State{Cfg: &config.Config{}, RefusedEndpoints: func() []string { return []string{"ventes"} }}
	if res := warningsCheck().Run(context.Background(), s); res.Status != StatusWarn || !strings.Contains(res.Message, "ventes") {
		t.Fatalf("result = %+v", res)
	}
}
