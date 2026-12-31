package sqlguard

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
)

func openEngine(t *testing.T) *engine.Embedded {
	t.Helper()
	cfg := config.EngineConfig{QueryTimeout: 10 * time.Second, MaxConnections: 2, MemoryLimit: "512MB"}
	noSecret := func(string) (string, error) { return "", errors.New("no secret") }
	e, err := engine.OpenEmbedded(context.Background(), cfg, nil, noSecret, slog.New(slog.NewTextHandler(io.Discard, nil)), engine.Options{})
	if err != nil {
		t.Fatalf("OpenEmbedded: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestCheckReadOnly(t *testing.T) {
	e := openEngine(t)
	catalogs := []string{"uc"}
	accepted := []string{
		"SELECT 1",
		"WITH t AS (SELECT 1) SELECT * FROM t",
		"SELECT * FROM uc.ventes.commandes",
		"SELECT * FROM (VALUES (1),(2)) v(a)",
		"DESCRIBE uc.ventes.commandes",
		"summarize uc.ventes.commandes",
		"SELECT unnest(range(3))",
		"WITH a AS (SELECT * FROM uc.s.t) SELECT * FROM a JOIN uc.s.u USING (id)",
		"SELECT * FROM UC.s.t",
		"WITH T AS (SELECT 1) SELECT * FROM t",
		"WITH a AS (SELECT 1), b AS (FROM a) FROM b",
		"WITH a AS (SELECT 1) SELECT * FROM (WITH b AS (FROM a) FROM b)",
		"WITH a AS (SELECT 1) SELECT * FROM a WHERE EXISTS (WITH c AS (FROM a) FROM c)",
	}
	refused := []string{
		"INSERT INTO t VALUES (1)", "SELECT 1; SELECT 2", "COPY t TO 'x.csv'", "ATTACH 'x.db'",
		"SET threads=1", "CREATE TABLE t(a INT)", "PRAGMA version", "DESCRIBE t; DROP TABLE t", "", "  \n",
		"FROM range(3)", "SELECT * FROM read_csv('/etc/passwd')",
		"SELECT * FROM read_text('http://127.0.0.1:8080/api/2.1/unity-catalog/catalogs')",
		"SELECT * FROM 'http://h/x.csv'", "SELECT * FROM t", "SELECT * FROM other.s.t", "SELECT * FROM ventes.commandes",
		"DESCRIBE \"x.csv\"", "DESCRIBE 'http://h/x.csv'", "DESCRIBE SELECT * FROM read_text('http://h/x')",
		"SUMMARIZE SELECT * FROM read_text('http://h/x')", "SELECT (SELECT count(*) FROM read_blob('/x'))",
		"SELECT * FROM uc.s.t WHERE id IN (SELECT id FROM glob('/x/*'))",
		"SELECT 1 FROM",
		`SELECT * FROM uc."x/../..".t`, `SELECT * FROM uc.s."a:b"`, `SELECT * FROM uc.s."a\b"`,
		`SELECT * FROM uc."a..b".t`, `SELECT * FROM uc.s."../t"`,
		"EXPLAIN SELECT 1", "CALL pragma_version()",
		`WITH "x.csv" AS (FROM "x.csv") FROM "x.csv"`,
		`WITH "/etc/passwd" AS (FROM "/etc/passwd") FROM "/etc/passwd"`,
		`WITH "x.csv" AS MATERIALIZED (FROM "x.csv") FROM "x.csv"`,
		`WITH "x.csv" AS NOT MATERIALIZED (FROM "x.csv") FROM "x.csv"`,
		`WITH RECURSIVE "x.csv" AS (FROM "x.csv") FROM "x.csv"`,
		`WITH b AS (FROM "x.csv"), "x.csv" AS (SELECT 1) FROM b`,
		`SELECT * FROM uc.s.t, (WITH "x.csv" AS (FROM "x.csv") FROM "x.csv")`,
		"WITH RECURSIVE r AS (SELECT 1 UNION ALL FROM r) FROM r",
		"WITH a AS (SELECT 1) SELECT * FROM a, b",
		"WITH a AS (SELECT 1) SELECT * FROM main.a",
	}
	for _, sql := range accepted {
		t.Run("ok/"+sql, func(t *testing.T) {
			if err := CheckReadOnly(context.Background(), e, sql, catalogs); err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
		})
	}
	for _, sql := range refused {
		t.Run("refused/"+sql, func(t *testing.T) {
			if err := CheckReadOnly(context.Background(), e, sql, catalogs); !errors.Is(err, ErrNotReadOnly) {
				t.Fatalf("want ErrNotReadOnly, got %v", err)
			}
		})
	}
}

type failingEngine struct {
	engine.Engine
	err error
}

func (f failingEngine) Query(context.Context, engine.Query) (*engine.Result, error) {
	return nil, f.err
}

func TestEngineErrorsPropagate(t *testing.T) {
	for _, want := range []error{engine.ErrNotReady, engine.ErrTimeout} {
		err := CheckReadOnly(context.Background(), failingEngine{err: want}, "SELECT 1", nil)
		if !errors.Is(err, want) || errors.Is(err, ErrNotReadOnly) {
			t.Fatalf("err = %v, want %v and not ErrNotReadOnly", err, want)
		}
	}
}

type fakeEngine struct {
	engine.Engine
	val any
}

func (f fakeEngine) Query(context.Context, engine.Query) (*engine.Result, error) {
	return &engine.Result{Rows: [][]any{{f.val}}}, nil
}

func TestResultShapes(t *testing.T) {
	ok := `{"error":false,"statements":[{"node":{"type":"SELECT_NODE","from_table":{"type":"EMPTY"}}}]}`
	cases := []struct {
		name string
		val  any
		ok   bool
	}{
		{"string", ok, true},
		{"bytes", []byte(ok), true},
		{"map", map[string]any{"error": false, "statements": []any{map[string]any{"node": map[string]any{}}}}, true},
		{"table function in string", `{"error":false,"statements":[{"node":{"from_table":{"type":"TABLE_FUNCTION"}}}]}`, false},
		{"unknown type", 42, false},
		{"nil", nil, false},
		{"bad json", "{", false},
		{"missing error flag", `{"statements":[{}]}`, false},
		{"error true", `{"error":true}`, false},
		{"statements not array", `{"error":false,"statements":{}}`, false},
		{"zero statements", `{"error":false,"statements":[]}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckReadOnly(context.Background(), fakeEngine{val: c.val}, "SELECT 1", []string{"uc"})
			if c.ok && err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
			if !c.ok && !errors.Is(err, ErrNotReadOnly) {
				t.Fatalf("want ErrNotReadOnly, got %v", err)
			}
		})
	}
}

func TestRefusalNamesTableFunction(t *testing.T) {
	e := openEngine(t)
	err := CheckReadOnly(context.Background(), e, "SELECT * FROM read_text('/x')", []string{"uc"})
	if !errors.Is(err, ErrNotReadOnly) || !strings.Contains(err.Error(), `table function "read_text" not allowed`) {
		t.Fatalf("err = %v", err)
	}
}
