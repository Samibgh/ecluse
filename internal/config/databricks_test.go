package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const databricksYAML = `databricks:
  endpoint: https://adb-1.2.azuredatabricks.net
  warehouse_id: abcdef0123456789
  oauth: {client_id_env: DBX_ID, client_secret_env: DBX_SECRET}
`

func TestDatabricksDefaults(t *testing.T) {
	d := load(t, databricksYAML).Databricks
	if d == nil {
		t.Fatal("databricks block ignored")
	}
	if d.OAuth.Scope != "sql:restricted-query" || d.Timeout != 50*time.Second || d.MaxConcurrent != 4 {
		t.Errorf("defaults: %+v", d)
	}
}

func TestDatabricksAbsent(t *testing.T) {
	if c := load(t, ""); c.Databricks != nil {
		t.Errorf("databricks = %+v, want nil", c.Databricks)
	}
}

func TestDatabricksInvalid(t *testing.T) {
	const notDev = "auth: {oidc: {issuer: https://login.example/v2.0}}\nserver: {public_url: https://ecluse.example}\n"
	for name, tc := range map[string]struct{ old, new, want string }{
		"no endpoint":       {"https://adb-1.2.azuredatabricks.net", `""`, "databricks.endpoint"},
		"http outside dev":  {"https://adb", "http://adb", "databricks.endpoint"},
		"credentials":       {"https://adb", "https://u:p@adb", "databricks.endpoint"},
		"query":             {"databricks.net", "databricks.net/?a=b", "databricks.endpoint"},
		"no warehouse":      {"abcdef0123456789", `""`, "databricks.warehouse_id"},
		"warehouse path":    {"abcdef0123456789", "../x", "databricks.warehouse_id"},
		"one oauth var":     {", client_secret_env: DBX_SECRET", "", "databricks.oauth"},
		"scope":             {"client_secret_env: DBX_SECRET", `client_secret_env: DBX_SECRET, scope: "a  b"`, "databricks.oauth.scope"},
		"timeout low":       {"  oauth:", "  timeout: 4s\n  oauth:", "databricks.timeout"},
		"timeout high":      {"  oauth:", "  timeout: 51s\n  oauth:", "databricks.timeout"},
		"timeout fraction":  {"  oauth:", "  timeout: 5500ms\n  oauth:", "databricks.timeout"},
		"negative parallel": {"  oauth:", "  max_concurrent: -1\n  oauth:", "databricks.max_concurrent"},
		"huge parallel":     {"  oauth:", "  max_concurrent: 101\n  oauth:", "databricks.max_concurrent"},
	} {
		t.Run(name, func(t *testing.T) {
			y := notDev + strings.Replace(databricksYAML, tc.old, tc.new, 1)
			_, err := Load(writeYAML(t, y), envFn(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to name %s", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "u:p") {
				t.Errorf("credentials in the error: %v", err)
			}
		})
	}
}

func TestDatabricksHTTPAllowedInDev(t *testing.T) {
	load(t, strings.Replace(databricksYAML, "https://", "http://", 1))
}

func sourceYAML(name, endpoint, catalog, only string) string {
	y := "  - {name: " + name + ", type: unity_catalog, endpoint: \"" + endpoint + "\", catalog: " + catalog + ", token_env: T"
	if only != "" {
		y += ", databricks_only: " + only
	}
	return y + "}\n"
}

func TestDatabricksOnlyPatterns(t *testing.T) {
	c := load(t, "sources:\n"+sourceYAML("uc", "https://h.example", "prod", `[RH.Salaries, "paie.*"]`))
	for table, want := range map[string]bool{
		"uc.rh.salaries": true, "UC.RH.SALARIES": true, "uc.paie.primes": true,
		"uc.rh.salaries2": false, "uc.paie2.primes": false, "autre.rh.salaries": false, "rh.salaries": false,
	} {
		if got := c.DatabricksOnly(table); got != want {
			t.Errorf("DatabricksOnly(%s) = %v, want %v", table, got, want)
		}
	}
}

// The same catalog attached under another name is the same data.
func TestDatabricksOnlyCoversEverySourceOfTheCatalog(t *testing.T) {
	c := load(t, "sources:\n"+
		sourceYAML("a", "https://h.example/", "prod", "[rh.salaries]")+
		sourceYAML("b", "https://H.example", "PROD", "")+
		sourceYAML("other", "https://h2.example", "prod", "")+
		sourceYAML("port", "https://h.example:443", "prod", ""))
	for table, want := range map[string]bool{
		"a.rh.salaries": true, "b.rh.salaries": true, "port.rh.salaries": true, "other.rh.salaries": false,
	} {
		if got := c.DatabricksOnly(table); got != want {
			t.Errorf("DatabricksOnly(%s) = %v, want %v", table, got, want)
		}
	}
}

func TestDatabricksOnlyInvalidPattern(t *testing.T) {
	for _, p := range []string{"salaries", "a.b.c", "*.x", "rh.sal*", "", "rh.", ".x"} {
		_, err := Load(writeYAML(t, minimalDev+"sources:\n"+sourceYAML("uc", "https://h.example", "prod", `["`+p+`"]`)), envFn(nil))
		if err == nil || !strings.Contains(err.Error(), "databricks_only") {
			t.Errorf("pattern %q: err = %v", p, err)
		}
	}
}

func TestDatabricksSecretValues(t *testing.T) {
	c, err := Load(writeYAML(t, minimalDev+databricksYAML), envFn(map[string]string{"DBX_ID": "the-id", "DBX_SECRET": "the-secret"}))
	if err != nil {
		t.Fatal(err)
	}
	if v := c.SecretValues(); !slices.Contains(v, "the-id") || !slices.Contains(v, "the-secret") {
		t.Error("the Databricks credentials are not redacted from logs")
	}
}

// A quoted or padded name would never match a table: the protection would be
// silently off.
func TestDatabricksOnlyRefusesQuotedNames(t *testing.T) {
	src := func(p string) SourceConfig { return SourceConfig{Name: "uc", DatabricksOnly: []string{p}} }
	for _, p := range []string{"`hr`.`pay`", `"hr"."pay"`, "hr. pay", "hr .pay", " hr.pay", "hr.pay ", "'hr'.pay", "hr.", "hr.a.b"} {
		if err := validateDatabricksOnly(0, src(p)); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	for _, p := range []string{"hr.pay", "hr.*", "h.p", "RH.Paie-2026", "hr.my table"} {
		if err := validateDatabricksOnly(0, src(p)); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
}
