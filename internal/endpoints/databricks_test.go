package endpoints

import (
	"context"
	"strings"
	"testing"
	"time"
)

const dbxSQL = "-- engine: databricks\n-- params:\n--   annee: {type: integer, required: true}\n" +
	"SELECT * EXCEPT (salary) FROM prod.hr.staff WHERE year = :annee"

func parseBody(body string) (*Endpoint, error) {
	return Parse("ep", []byte("-- name: ep\n"+body), 5*time.Minute)
}

func TestParseDatabricks(t *testing.T) {
	ep, err := parseBody(dbxSQL)
	if err != nil {
		t.Fatal(err)
	}
	if ep.Engine != EngineDatabricks || ep.CacheTTL != 0 || ep.StaleLimit(time.Hour) != 0 {
		t.Errorf("engine %q, ttl %v, stale %v", ep.Engine, ep.CacheTTL, ep.StaleLimit(time.Hour))
	}
	ep, err = parseBody("-- cache_ttl: 10m\n" + dbxSQL)
	if err != nil {
		t.Fatal(err)
	}
	if ep.CacheTTL != 10*time.Minute || ep.StaleLimit(time.Hour) != 0 {
		t.Errorf("ttl %v, stale %v: a cached result is never served stale", ep.CacheTTL, ep.StaleLimit(time.Hour))
	}
}

func TestParseDefaultEngine(t *testing.T) {
	for _, h := range []string{"", "-- engine: duckdb\n"} {
		ep, err := parseBody(h + "SELECT 1")
		if err != nil || ep.Engine != EngineDuckDB || ep.CacheTTL != 5*time.Minute || ep.StaleLimit(time.Hour) != time.Hour {
			t.Errorf("%q: %+v, %v", h, ep, err)
		}
	}
}

func TestParseDatabricksErrors(t *testing.T) {
	const head = "-- engine: databricks\n"
	const param = "-- params:\n--   annee: {type: integer}\n"
	for name, tc := range map[string]struct{ body, want string }{
		"unknown engine":   {"-- engine: spark\nSELECT 1", "engine"},
		"max_stale":        {head + "-- max_stale: 1h\nSELECT 1", "max_stale"},
		"undeclared":       {head + "SELECT :x", "x"},
		"upper case":       {head + param + "SELECT :annee, :Annee", "Annee"},
		"duckdb marker":    {head + param + "SELECT $annee", ":annee"},
		"databricks style": {param + "SELECT :annee", "annee"},
	} {
		if _, err := parseBody(tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %q", name, err, tc.want)
		}
	}
}

func TestDatabricksParamScan(t *testing.T) {
	got := colonParams("SELECT a::int, d:champ, b[0]:x, f(a):y, `c`:z, '12:mm' FROM t WHERE x=:p AND y IN (:q,:r) AND z>:p")
	if strings.Join(got, ",") != "p,q,r" {
		t.Errorf("params = %v, want p, q, r", got)
	}
}

func TestLoadDatabricks(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "staff", dbxSQL) // not valid DuckDB SQL
	r := NewRegistry(dir, time.Minute, nil)
	if err := r.Load(context.Background(), openEngine(t)); err == nil || !strings.Contains(err.Error(), "databricks is not configured") {
		t.Errorf("err = %v", err)
	}
	r.SetRules(Rules{Databricks: true})
	if err := r.Load(context.Background(), openEngine(t)); err != nil {
		t.Fatal(err)
	}
	if ep, ok := r.Get("staff"); !ok || len(ep.Tables) != 0 {
		t.Errorf("endpoint %+v", ep)
	}
}

func TestLoadRefusesDatabricksOnlyTable(t *testing.T) {
	eng := openEngine(t)
	for name, q := range map[string]string{
		"direct":   "SELECT * FROM uc.rh.paie",
		"quoted":   `SELECT * FROM "UC"."RH"."Paie"`,
		"cte":      "WITH x AS (SELECT * FROM uc.rh.paie) SELECT * FROM x",
		"subquery": "SELECT (SELECT max(a) FROM uc.rh.paie)",
		"join":     "SELECT * FROM (VALUES (1)) v(a) JOIN uc.rh.paie p ON true",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeEP(t, dir, "before", okSQL)
			r := NewRegistry(dir, time.Minute, []string{"uc"})
			r.SetRules(Rules{DatabricksOnly: func(table string) bool { return table == "uc.rh.paie" }})
			if err := r.Load(context.Background(), eng); err != nil {
				t.Fatal(err)
			}
			writeEP(t, dir, "bad", q)
			err := r.Load(context.Background(), eng)
			if err == nil || !strings.Contains(err.Error(), "uc.rh.paie") || !strings.Contains(err.Error(), "engine: databricks") {
				t.Errorf("err = %v", err)
			}
			if _, ok := r.Get("before"); !ok {
				t.Error("the previous endpoints are lost")
			}
		})
	}
}

func TestDatabricksParamScanSkipsLiterals(t *testing.T) {
	got := colonParams(`SELECT ' :a', "it\" :b", 'don\'t :c', r'\', :p, ` + "`x :d`" + ` -- see :e
		/* :f /* nested */ :g */ , date_format(t, 'HH:mm :ss'), 'a''b :h' FROM t WHERE x = :q`)
	if strings.Join(got, ",") != "p,q" {
		t.Errorf("params = %v, want p, q", got)
	}
}

func TestLoadRefusesEmptyDatabricksSQL(t *testing.T) {
	for _, body := range []string{"", "-- nothing yet", "/* later */ ;"} {
		dir := t.TempDir()
		writeEP(t, dir, "staff", "-- engine: databricks\n\n"+body)
		r := NewRegistry(dir, time.Minute, nil)
		r.SetRules(Rules{Databricks: true})
		if err := r.Load(context.Background(), openEngine(t)); err == nil || !strings.Contains(err.Error(), "staff.sql") {
			t.Errorf("%q: err = %v", body, err)
		}
	}
}
