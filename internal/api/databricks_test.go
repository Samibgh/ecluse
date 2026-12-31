package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/engine"
)

type fakeWarehouse struct {
	calls []dbxsql.Statement
	err   error
}

func (f *fakeWarehouse) Query(_ context.Context, st dbxsql.Statement) (*engine.Result, error) {
	f.calls = append(f.calls, st)
	if f.err != nil {
		return nil, f.err
	}
	return &engine.Result{Columns: []engine.Column{{Name: "n", Type: "INTEGER"}}, Rows: [][]any{{int32(len(f.calls))}}}, nil
}

const staff = "/api/v1/endpoints/staff?annee=2026"

type dbxRig struct {
	*env
	wh   *fakeWarehouse
	duck *countingEngine
	now  time.Time
}

func newDbxRig(t *testing.T, header string, o opts) *dbxRig {
	t.Helper()
	dir := t.TempDir()
	body := "-- name: staff\n-- engine: databricks\n" + header + "-- params:\n--   annee: {type: integer, required: true}\n--   day: {type: date}\n" +
		"SELECT * EXCEPT (salary) FROM prod.hr.staff WHERE year = :annee AND d = :day"
	if err := os.WriteFile(filepath.Join(dir, "staff.sql"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &dbxRig{wh: &fakeWarehouse{}, now: time.Now()}
	o.endpointsDir, o.databricks = dir, r.wh
	o.now = func() time.Time { return r.now }
	inner := o.wrap
	o.wrap = func(e engine.Engine) engine.Engine {
		if inner != nil {
			e = inner(e)
		}
		r.duck = &countingEngine{Engine: e}
		return r.duck
	}
	r.env = newEnv(t, o)
	return r
}

func (r *dbxRig) noDuckDB(t *testing.T) {
	t.Helper()
	if n := r.duck.calls.Load(); n != 0 {
		t.Errorf("DuckDB ran %d queries", n)
	}
}

func TestDatabricksEndpoint(t *testing.T) {
	r := newDbxRig(t, "", opts{maxRows: 7})
	for accept, want := range map[string]string{"": mimeJSON, mimeCSV: mimeCSV, mimeArrow: mimeArrow} {
		rec := r.do(t, "GET", staff, r.consumer, accept, "")
		wantStatus(t, rec, 200, "")
		if got := rec.Header().Get("Content-Type"); got != want {
			t.Errorf("content type %q, want %q", got, want)
		}
	}
	r.noDuckDB(t)
	st := r.wh.calls[0]
	want := []dbxsql.Param{{Name: "annee", Type: "integer", Value: int32(2026)}, {Name: "day", Type: "date"}}
	if !reflect.DeepEqual(st.Params, want) || st.Endpoint != "staff" || st.MaxRows != 7 || !strings.Contains(st.SQL, ":annee") {
		t.Errorf("statement %+v", st)
	}
	h, err := r.st.ListQueries(context.Background(), "", 1)
	if err != nil || len(h) != 1 || h[0].Kind != "endpoint" || h[0].Status != "ok" || !strings.HasPrefix(h[0].Subject, "apikey:") {
		t.Errorf("history %+v, %v", h, err)
	}
}

func TestDatabricksRoleChecked(t *testing.T) {
	r := newDbxRig(t, "-- roles: [admin]\n", opts{})
	wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 403, "forbidden")
	wantStatus(t, r.do(t, "GET", "/api/v1/endpoints/staff?annee=x", r.admin, "", ""), 400, "bad_param")
	if len(r.wh.calls) != 0 {
		t.Error("Databricks was called")
	}
}

type deniedEngine struct{ engine.Engine }

func (deniedEngine) Ready() bool           { return false }
func (deniedEngine) Health() engine.Health { return engine.Health{Cause: engine.FailureDenied} }

func TestDatabricksWithoutDuckDB(t *testing.T) {
	for name, wrap := range map[string]func(engine.Engine) engine.Engine{
		"not ready": func(e engine.Engine) engine.Engine { return &fakeEngine{Engine: e, notReady: true} },
		"denied":    func(e engine.Engine) engine.Engine { return deniedEngine{e} },
	} {
		r := newDbxRig(t, "", opts{wrap: wrap})
		if rec := r.do(t, "GET", staff, r.consumer, "", ""); rec.Code != 200 {
			t.Errorf("DuckDB %s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestDatabricksErrors(t *testing.T) {
	dbx := func(f engine.Failure) error {
		return &dbxsql.Error{HTTP: 200, SQLState: "22018", StatementID: "st-9", Cause: f}
	}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"denied":      {dbx(engine.FailureDenied), 503, "not_ready"},
		"unavailable": {dbx(engine.FailureUnavailable), 503, "not_ready"},
		"other":       {dbx(engine.FailureOther), 500, "internal"},
		"timeout":     {engine.ErrTimeout, 504, "timeout"},
		"busy":        {engine.ErrBusy, 429, "busy"},
		"too large":   {&dbxsql.Error{Err: engine.ErrTooManyRows}, 422, "too_many_rows"},
		"unexpected":  {errors.New("x"), 500, "internal"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDbxRig(t, "", opts{})
			r.wh.err = tc.err
			rec := r.do(t, "GET", staff, r.consumer, "", "")
			wantStatus(t, rec, tc.status, tc.code)
			r.noDuckDB(t)
			if tc.code == "busy" && rec.Header().Get("Retry-After") == "" {
				t.Error("no Retry-After")
			}
			if strings.Contains(rec.Body.String(), "22018") || strings.Contains(rec.Body.String(), "attached") {
				t.Errorf("body %s", rec.Body)
			}
			var de *dbxsql.Error
			if errors.As(tc.err, &de) && de.SQLState != "" {
				if l := r.logs.String(); !strings.Contains(l, "22018") || !strings.Contains(l, "st-9") || !strings.Contains(l, "staff") || strings.Contains(l, "2026") && strings.Contains(l, "annee") {
					t.Errorf("log %q: want the statement and no parameter", l)
				}
			}
		})
	}
}

func TestDatabricksNotCachedByDefault(t *testing.T) {
	r := newDbxRig(t, "", opts{maxStale: time.Hour})
	for range 2 {
		wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 200, "")
	}
	if len(r.wh.calls) != 2 {
		t.Errorf("%d calls, want 2", len(r.wh.calls))
	}

	r = newDbxRig(t, "-- cache_ttl: 10m\n", opts{maxStale: time.Hour})
	for range 2 {
		wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 200, "")
	}
	if len(r.wh.calls) != 1 {
		t.Errorf("%d calls with cache_ttl, want 1", len(r.wh.calls))
	}
	r.now = r.now.Add(11 * time.Minute)
	r.wh.err = &dbxsql.Error{Cause: engine.FailureUnavailable}
	wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 503, "not_ready") // never stale
}

func TestDatabricksRefusalForgetsResults(t *testing.T) {
	r := newDbxRig(t, "-- cache_ttl: 10m\n", opts{})
	wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 200, "")
	r.wh.err = &dbxsql.Error{Cause: engine.FailureDenied}
	wantStatus(t, r.do(t, "GET", "/api/v1/endpoints/staff?annee=2025", r.consumer, "", ""), 503, "not_ready")
	wantStatus(t, r.do(t, "GET", staff, r.consumer, "", ""), 503, "not_ready")
}

func TestAdHocRefusesDatabricksOnly(t *testing.T) {
	var counted *countingEngine
	e := newEnv(t, opts{sources: []string{"uc"}, only: []string{"rh.*"}, adHoc: func(e engine.Engine) engine.Engine {
		counted = &countingEngine{Engine: e}
		return counted
	}})
	for _, q := range []string{"SELECT * FROM uc.rh.paie", `SELECT 1 FROM \"UC\".\"Rh\".\"Paie\"`, "WITH x AS (SELECT * FROM uc.rh.paie) SELECT * FROM x"} {
		counted.calls.Store(0)
		wantStatus(t, e.do(t, "POST", "/api/v1/query", e.admin, "", `{"sql":"`+q+`"}`), 403, "databricks_only")
		if n := counted.calls.Load(); n != 1 {
			t.Errorf("%d queries on DuckDB, want the parsing only", n)
		}
	}
	h, _ := e.st.ListQueries(context.Background(), "", 1)
	if len(h) != 1 || h[0].Status != "denied" {
		t.Errorf("history %+v", h)
	}
}

func TestDatabricksMetrics(t *testing.T) {
	e := newEnv(t, opts{})
	e.metrics.Databricks("ok", 2*time.Second)
	body := e.do(t, "GET", "/metrics", e.admin, "", "").Body.String()
	for _, want := range []string{`ecluse_databricks_queries_total{result="ok"} 1`, "ecluse_databricks_query_duration_seconds_count 1"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics has no %s", want)
		}
	}
}

// Only these endpoints can answer 429: they wait for a slot on the warehouse.
func TestOpenAPIDatabricksBusy(t *testing.T) {
	e := newDbxRig(t, "", opts{})
	if b := e.do(t, "GET", "/api/v1/openapi.json", e.consumer, "", "").Body.String(); !strings.Contains(b, `"429"`) {
		t.Error("429 is not documented")
	}
	if b := newEnv(t, opts{}).do(t, "GET", "/api/v1/openapi.json", e.admin, "", "").Body.String(); strings.Contains(b, `"429"`) {
		t.Error("429 is documented for an endpoint run by DuckDB")
	}
}

func TestDatabricksTooLargeMessage(t *testing.T) {
	for err, want := range map[error]string{dbxsql.ErrTooLarge: "about 6 MB", engine.ErrTooManyRows: "row limit"} {
		r := newDbxRig(t, "", opts{})
		r.wh.err = err
		rec := r.do(t, "GET", staff, r.consumer, "", "")
		wantStatus(t, rec, 422, "too_many_rows")
		if _, msg := errCode(t, rec); !strings.Contains(msg, want) {
			t.Errorf("%v: message %q, want %q", err, msg, want)
		}
	}
}
