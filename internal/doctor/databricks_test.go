package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const marker = "SECRET-MARKER"

// fakeWorkspace serves the schema main.hr and a SQL warehouse.
type fakeWorkspace struct {
	tokenStatus int // 0: 200
	token       string
	stStatus    int
	statement   string

	list   string            // tables of hr, as JSON objects
	tables map[string]string // by full name: JSON of one table; 404 otherwise
	creds  map[string]int    // status by table_id; 403 otherwise

	mu                     sync.Mutex
	statements, credsAsked []string
}

const statementOK = `{"status":{"state":"SUCCEEDED"},"manifest":{"schema":{"columns":[{"name":"1","type_name":"INT"}]},"total_chunk_count":1,"total_row_count":1},"result":{"data_array":[["1"]]}}`

func (f *fakeWorkspace) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	send := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	const unity = "/api/2.1/unity-catalog/"
	switch p := r.URL.Path; {
	case p == "/oidc/v1/token":
		if f.tokenStatus != 0 && strings.Contains(r.FormValue("scope"), "sql") {
			send(f.tokenStatus, f.token)
			return
		}
		send(200, `{"access_token":"t","token_type":"Bearer","expires_in":3600}`)
	case p == "/api/2.0/sql/statements/":
		var b struct{ Statement string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.statements = append(f.statements, b.Statement)
		if f.stStatus == 0 {
			send(200, statementOK)
			return
		}
		send(f.stStatus, f.statement)
	case p == unity+"schemas":
		send(200, `{"schemas":[{"name":"hr"}]}`)
	case p == unity+"tables":
		send(200, `{"tables":[`+f.list+`]}`)
	case strings.HasPrefix(p, unity+"tables/"):
		if t, ok := f.tables[strings.TrimPrefix(p, unity+"tables/")]; ok {
			send(200, t)
			return
		}
		send(404, `{"error_code":"TABLE_DOES_NOT_EXIST","message":"`+marker+`"}`)
	case p == unity+"temporary-table-credentials":
		var b struct {
			ID string `json:"table_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.credsAsked = append(f.credsAsked, b.ID)
		if s, ok := f.creds[b.ID]; ok {
			send(s, `{"error_code":"X","message":"`+marker+`"}`)
			return
		}
		send(403, `{"error_code":"PERMISSION_DENIED","message":"`+marker+`"}`)
	default:
		send(404, `{}`)
	}
}

func tableJSON(name, extra string) string {
	return fmt.Sprintf(`{"name":%q,"table_id":"id-%s","storage_location":"abfss://tables@acc.dfs.core.windows.net/hr/%s"%s}`, name, name, name, extra)
}

const warehouseBlock = "databricks:\n  endpoint: %s\n  warehouse_id: wh1\n  oauth: { client_id_env: DBX_CLIENT_ID, client_secret_env: DBX_CLIENT_SECRET }\n"

// run starts f and runs the default checks; only is the databricks_only list.
func (f *fakeWorkspace) run(t *testing.T, only string, warehouse, tls bool, s *State) Report {
	t.Helper()
	start := httptest.NewServer
	if tls {
		start = httptest.NewTLSServer
	}
	srv := start(f)
	t.Cleanup(srv.Close)
	yaml := sourceYAML(srv.URL, oauthAuth, `"abfss://tables@acc.dfs.core.windows.net/"`) + "    databricks_only: [" + only + "]\n"
	if warehouse {
		yaml += fmt.Sprintf(warehouseBlock, srv.URL)
	}
	s.Cfg, s.HTTP = loadConfig(t, yaml, unityEnv), srv.Client()
	s.ProbeHost = (&fakeProbe{}).probe
	rep := Run(context.Background(), s, Default())
	for _, res := range rep.Results {
		if strings.Contains(res.Message+res.Fix, marker) {
			t.Errorf("%+v copies the answer of Databricks", res)
		}
	}
	return rep
}

func TestDatabricksCheck(t *testing.T) {
	f := &fakeWorkspace{}
	if res := find(t, f.run(t, "", false, true, &State{}), "databricks"); res.Status != StatusSkip || len(f.statements) != 0 {
		t.Errorf("without a databricks block: %+v, statements %v", res, f.statements)
	}
	res := find(t, f.run(t, "", true, true, &State{}), "databricks")
	if res.Status != StatusOK || !strings.Contains(res.Message, "starts the warehouse") || strings.Join(f.statements, ";") != "SELECT 1" {
		t.Errorf("healthy: %+v, statements %v", res, f.statements)
	}

	refused := func(code string) string { return `{"error_code":"` + code + `","message":"` + marker + `"}` }
	for name, tc := range map[string]struct {
		f   *fakeWorkspace
		fix string
	}{
		"secret":      {&fakeWorkspace{tokenStatus: 401, token: `{"error":"invalid_client"}`}, "DBX_CLIENT_SECRET"},
		"secret 400":  {&fakeWorkspace{tokenStatus: 400, token: `{"error":"invalid_client"}`}, "DBX_CLIENT_SECRET"},
		"scope":       {&fakeWorkspace{tokenStatus: 403, token: `{"error":"access_denied"}`}, "sql:restricted-query"},
		"entitlement": {&fakeWorkspace{stStatus: 403, statement: refused("PERMISSION_DENIED")}, "workspace-consume"},
		"warehouse":   {&fakeWorkspace{stStatus: 404, statement: refused("NOT_FOUND")}, "warehouse_id"},
		"timeout":     {&fakeWorkspace{stStatus: 200, statement: `{"status":{"state":"CANCELED"}}`}, "serverless"},
		"unavailable": {&fakeWorkspace{stStatus: 503, statement: marker}, "retry"},
		"unexpected":  {&fakeWorkspace{stStatus: 400, statement: refused("INVALID_PARAMETER_VALUE")}, "databricks block"},
	} {
		res := find(t, tc.f.run(t, "", true, true, &State{}), "databricks")
		if res.Status != StatusFail || !strings.Contains(res.Fix, tc.fix) {
			t.Errorf("%s: %+v, want a fix about %q", name, res, tc.fix)
		}
	}
}

func TestSensitiveTablesCheck(t *testing.T) {
	plain := tableJSON("pay", "")
	for name, tc := range map[string]struct {
		f         *fakeWorkspace
		only      string
		endpoints []string // nil: command line
		status    Status
		want      string // in the message or the fix
	}{
		"exposed":         {&fakeWorkspace{tables: map[string]string{"main.hr.pay": plain}, creds: map[string]int{"id-pay": 200}}, "hr.pay", nil, StatusWarn, "revoke SELECT"},
		"exposed, schema": {&fakeWorkspace{list: plain, creds: map[string]int{"id-pay": 200}}, `"hr.*"`, nil, StatusWarn, "main.hr.pay"},
		"denied":          {&fakeWorkspace{tables: map[string]string{"main.hr.pay": plain}}, "hr.pay", nil, StatusOK, "Diagnostic page"},
		"filtered":        {&fakeWorkspace{tables: map[string]string{"main.hr.pay": plain}, creds: map[string]int{"id-pay": 400}}, "hr.pay", nil, StatusOK, ""},
		"not visible":     {&fakeWorkspace{}, "hr.pay", nil, StatusOK, ""},
		"not checked":     {&fakeWorkspace{tables: map[string]string{"main.hr.pay": plain}, creds: map[string]int{"id-pay": 500}}, "hr.pay", nil, StatusWarn, "not verified"},
		"row filter": {&fakeWorkspace{tables: map[string]string{"main.hr.staff": tableJSON("staff", `,"row_filter":{"function_name":"f"}`)}},
			"", []string{"dbx.hr.staff"}, StatusWarn, "databricks_only"},
		"mask": {&fakeWorkspace{tables: map[string]string{"main.hr.staff": tableJSON("staff", `,"columns":[{"name":"a"},{"name":"b","mask":{"function_name":"m"}}]`)}},
			"", []string{"dbx.hr.staff"}, StatusWarn, "main.hr.staff"},
		"plain endpoint table": {&fakeWorkspace{tables: map[string]string{"main.hr.staff": tableJSON("staff", `,"columns":[{"name":"a"}]`)}},
			"", []string{"dbx.hr.staff", "other.hr.x"}, StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := &State{}
			if tc.endpoints != nil {
				s.EndpointTables = func() []string { return tc.endpoints }
			}
			res := find(t, tc.f.run(t, tc.only, true, true, s), "sensitive-tables")
			if res.Status != tc.status || !strings.Contains(res.Message+" "+res.Fix, tc.want) {
				t.Errorf("%+v, want %s with %q", res, tc.status, tc.want)
			}
		})
	}

	if res := find(t, (&fakeWorkspace{}).run(t, "hr.pay", true, false, &State{}), "sensitive-tables"); res.Status != StatusSkip {
		t.Errorf("lab: %+v", res)
	}
	if res := find(t, (&fakeWorkspace{}).run(t, "", false, true, &State{}), "sensitive-tables"); res.Status != StatusSkip {
		t.Errorf("not configured: %+v", res)
	}
}

func TestSensitiveTablesLimit(t *testing.T) {
	f := &fakeWorkspace{tables: map[string]string{}}
	var names []string
	for i := range 25 {
		n := fmt.Sprintf("t%02d", i)
		names = append(names, "hr."+n)
		f.tables["main.hr."+n] = tableJSON(n, "")
	}
	res := find(t, f.run(t, strings.Join(names, ", "), true, true, &State{}), "sensitive-tables")
	asked := 0
	for _, id := range f.credsAsked {
		if strings.HasPrefix(id, "id-t") {
			asked++
		}
	}
	if asked != 20 || !strings.Contains(res.Message, "first 20 of 25") {
		t.Errorf("%d tables checked, %+v", asked, res)
	}
}

func TestCatalogCheckSkipsDatabricksOnly(t *testing.T) {
	f := &fakeWorkspace{list: tableJSON("Pay", "") + "," + tableJSON("staff", ""), creds: map[string]int{"id-Pay": 200, "id-staff": 200}}
	reader := &fakeReader{}
	rep := f.run(t, "hr.pay", false, true, &State{Reader: reader})
	if got := strings.Join(reader.read, ","); got != "dbx.hr.staff" {
		t.Errorf("read %q, want the table DuckDB may read", got)
	}
	if res := find(t, rep, "catalog"); res.Status != StatusOK {
		t.Errorf("catalog %+v", res)
	}

	// A schema whose tables are all protected is not a fault.
	reader = &fakeReader{}
	rep = f.run(t, `"hr.*"`, false, true, &State{Reader: reader})
	if res := find(t, rep, "catalog"); res.Status != StatusOK || len(reader.read) != 0 {
		t.Errorf("catalog %+v, read %v", res, reader.read)
	}
}

func TestSensitiveTablesNotFound(t *testing.T) {
	res := find(t, (&fakeWorkspace{}).run(t, "hr.payy", true, true, &State{}), "sensitive-tables")
	if res.Status != StatusOK || !strings.Contains(res.Message, "check the spelling: main.hr.payy") || strings.Contains(res.Message, "no access") {
		t.Errorf("%+v, want a note about the entry that matches no table", res)
	}
}

func TestSensitiveTablesChecksWholeSchema(t *testing.T) {
	f := &fakeWorkspace{list: tableJSON("a", "") + "," + tableJSON("pay", ""), creds: map[string]int{"id-pay": 200}}
	res := find(t, f.run(t, `"hr.*"`, true, true, &State{}), "sensitive-tables")
	if res.Status != StatusWarn || !strings.Contains(res.Message, "main.hr.pay") {
		t.Errorf("second table of the schema: %+v", res)
	}

	var list []string
	for i := range 25 {
		list = append(list, tableJSON(fmt.Sprintf("t%02d", i), ""))
	}
	f = &fakeWorkspace{list: strings.Join(list, ",")}
	res = find(t, f.run(t, `"hr.*"`, true, true, &State{}), "sensitive-tables")
	if res.Status != StatusOK || !strings.Contains(res.Message, "only the first 20 tables of main.hr.*") || !strings.Contains(res.Message, "20 tables") {
		t.Errorf("large schema: %+v", res)
	}
}
