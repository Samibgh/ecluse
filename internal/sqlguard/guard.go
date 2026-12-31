// Package sqlguard decides whether SQL is a pure read of attached catalogs.
// It is defence in depth on top of the engine sandbox: the statement is
// parsed by DuckDB itself (json_serialize_sql) and its whole AST is walked.
//
// Known limit: a name qualified with an attached catalog that does not exist
// there (e.g. FROM uc.s.csv) falls back to a replacement scan of the relative
// local path "uc.s.csv". This is not detectable at parse time; the path is
// relative and starts with "<catalog>.", and the engine sandbox (no local
// directory allowed) blocks it.
package sqlguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Samibgh/ecluse/internal/engine"
)

// ErrNotReadOnly is returned when SQL is not a pure read of attached catalogs.
var ErrNotReadOnly = errors.New("sqlguard: statement is not a read-only query on attached catalogs")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrNotReadOnly, fmt.Sprintf(format, args...))
}

// nameError is ErrNotReadOnly for a table named outside the sources: the
// statement may well be read-only, so the text says what to write instead.
type nameError string

func (e nameError) Error() string        { return string(e) }
func (e nameError) Is(target error) bool { return target == ErrNotReadOnly }

func refuseName(catalog, schema, table string, sources map[string]bool) error {
	parts := slices.DeleteFunc([]string{catalog, schema, table}, func(s string) bool { return s == "" })
	known := "none"
	if len(sources) > 0 {
		known = strings.Join(slices.Sorted(maps.Keys(sources)), ", ")
	}
	what := "write the full name, <source>.<schema>.<table>"
	if catalog != "" {
		what = fmt.Sprintf("%q is not a source", catalog)
	}
	return nameError(fmt.Sprintf("table %q: %s (sources: %s)", strings.Join(parts, "."), what, known))
}

// CheckReadOnly returns nil when sql is exactly one statement that only reads
// from the attached catalogs (or from CTEs defined in the statement itself).
// Engine errors are returned unchanged; every other refusal wraps
// ErrNotReadOnly. Anything unexpected is refused.
func CheckReadOnly(ctx context.Context, e engine.Engine, sql string, catalogs []string) error {
	_, err := Check(ctx, e, sql, catalogs)
	return err
}

// Check is CheckReadOnly returning also the tables the statement reads, as
// sorted lower-case catalog.schema.table names.
func Check(ctx context.Context, e engine.Engine, sql string, catalogs []string) ([]string, error) {
	root, err := parse(ctx, e, sql)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(catalogs))
	for _, c := range catalogs {
		allowed[strings.ToLower(c)] = true
	}
	if err := walk(root, allowed, nil); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	collectTables(root, seen)
	return slices.Sorted(maps.Keys(seen)), nil
}

// collectTables adds the tables of an accepted statement to seen. A reference
// without a catalog is a CTE, whose own definition is visited too.
func collectTables(v any, seen map[string]bool) {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			collectTables(item, seen)
		}
	case map[string]any:
		if x["type"] == "BASE_TABLE" {
			if c, _ := x["catalog_name"].(string); c != "" {
				seen[strings.ToLower(fmt.Sprintf("%s.%s.%s", c, x["schema_name"], x["table_name"]))] = true
			}
		}
		for _, child := range x {
			collectTables(child, seen)
		}
	}
}

// parse returns the AST of the single statement in sql.
func parse(ctx context.Context, e engine.Engine, sql string) (any, error) {
	if strings.TrimSpace(sql) == "" {
		return nil, refuse("empty statement")
	}
	res, err := e.Query(ctx, engine.Query{SQL: "SELECT json_serialize_sql(?)", Args: []any{sql}})
	if err != nil {
		return nil, err
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 {
		return nil, refuse("unexpected parser result")
	}
	root, err := decode(res.Rows[0][0])
	if err != nil {
		return nil, err
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return nil, refuse("unexpected parser result")
	}
	if failed, ok := obj["error"].(bool); !ok || failed {
		return nil, refuse("statement rejected by the parser")
	}
	stmts, ok := obj["statements"].([]any)
	if !ok || len(stmts) != 1 {
		return nil, refuse("exactly one statement is required")
	}
	return root, nil
}

// decode turns the driver value (parsed map or JSON text) into generic JSON.
func decode(v any) (any, error) {
	var raw []byte
	switch x := v.(type) {
	case map[string]any:
		return x, nil
	case string:
		raw = []byte(x)
	case []byte:
		raw = x
	default:
		return nil, refuse("unexpected parser result type %T", v)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, refuse("unreadable parser result")
	}
	return out, nil
}

// walk visits every object and array. ctes holds the lower-cased names of the
// CTEs in scope. A node's cte_map is ordered: while walking definition i only
// the enclosing scope plus definitions 0..i-1 are visible (never definition i
// itself nor later ones, as DuckDB resolves those names to real tables or
// replacement scans). The rest of the node sees every definition. Consequently
// a genuinely recursive CTE (WITH RECURSIVE r AS (... UNION ALL FROM r)) is
// refused: accepted fail-closed v0 behaviour.
func walk(v any, catalogs map[string]bool, ctes map[string]bool) error {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if err := walk(item, catalogs, ctes); err != nil {
				return err
			}
		}
	case map[string]any:
		if err := checkNode(x, catalogs, ctes); err != nil {
			return err
		}
		inner := ctes
		if raw, present := x["cte_map"]; present {
			var err error
			if inner, err = walkCTEMap(raw, catalogs, ctes); err != nil {
				return err
			}
		}
		for k, child := range x {
			if k == "cte_map" {
				continue
			}
			if err := walk(child, catalogs, inner); err != nil {
				return err
			}
		}
	}
	return nil
}

// walkCTEMap walks the definitions in order and returns the scope extended
// with all of their names.
func walkCTEMap(raw any, catalogs, scope map[string]bool) (map[string]bool, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, refuse("unexpected cte_map shape")
	}
	entries, ok := m["map"].([]any)
	if !ok {
		return nil, refuse("unexpected cte_map shape")
	}
	cur := make(map[string]bool, len(scope)+len(entries))
	for k := range scope {
		cur[k] = true
	}
	for _, entry := range entries {
		obj, ok := entry.(map[string]any)
		key, isStr := "", false
		if ok {
			key, isStr = obj["key"].(string)
		}
		if !isStr {
			return nil, refuse("unexpected cte_map entry")
		}
		if err := walk(obj, catalogs, cur); err != nil {
			return nil, err
		}
		cur[strings.ToLower(key)] = true
	}
	return cur, nil
}

// pathLike reports whether an identifier contains path or URL syntax.
func pathLike(name string) bool {
	return strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..")
}

func checkNode(node map[string]any, catalogs, ctes map[string]bool) error {
	typ, present := node["type"]
	if !present {
		return nil
	}
	switch typ {
	case "TABLE_FUNCTION":
		fn, _ := node["function"].(map[string]any)
		name, _ := fn["function_name"].(string)
		return refuse("table function %q not allowed", name)
	case "BASE_TABLE":
		catalog, ok1 := node["catalog_name"].(string)
		schema, ok2 := node["schema_name"].(string)
		table, ok3 := node["table_name"].(string)
		if !ok1 || !ok2 || !ok3 {
			return refuse("unexpected table reference shape")
		}
		if catalogs[strings.ToLower(catalog)] && catalog != "" {
			// Unity names never look like paths: refuse them so a path-like
			// identifier cannot reach DuckDB's replacement-scan fallback.
			if pathLike(schema) || pathLike(table) {
				return refuse("table %q has a path-like name", table)
			}
			return nil
		}
		if catalog == "" && schema == "" && ctes[strings.ToLower(table)] {
			return nil
		}
		return refuseName(catalog, schema, table, catalogs)
	}
	return nil
}
