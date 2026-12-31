package endpoints

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/cache"
)

func parseSample(t *testing.T) *Endpoint {
	t.Helper()
	src, err := os.ReadFile("testdata/ventes_par_region.sql")
	if err != nil {
		t.Fatal(err)
	}
	ep, err := Parse("ventes_par_region", src, time.Minute)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return ep
}

func TestParseHeader(t *testing.T) {
	ep := parseSample(t)
	if ep.Name != "ventes_par_region" || ep.Description != "CA mensuel par région" {
		t.Fatalf("name/description: %q %q", ep.Name, ep.Description)
	}
	if len(ep.Params) != 2 {
		t.Fatalf("params: %+v", ep.Params)
	}
	byName := map[string]Param{}
	for _, p := range ep.Params {
		byName[p.Name] = p
	}
	if p := byName["pays"]; !p.Required || p.Type != "varchar" || p.Default != nil {
		t.Fatalf("pays: %+v", p)
	}
	if p := byName["depuis"]; p.Required || p.Type != "date" || p.Default == nil || *p.Default != "2026-01-01" {
		t.Fatalf("depuis: %+v", p)
	}
	if !reflect.DeepEqual(ep.Roles, []string{"consumer", "analyst"}) {
		t.Fatalf("roles: %v", ep.Roles)
	}
	if ep.CacheTTL != 10*time.Minute {
		t.Fatalf("ttl: %v", ep.CacheTTL)
	}
	if !strings.HasPrefix(ep.SQL, "SELECT region") || strings.Contains(ep.SQL, "-- name") {
		t.Fatalf("sql: %q", ep.SQL)
	}
}

func TestParseDefaults(t *testing.T) {
	ep, err := Parse("a", []byte("-- name: a\nSELECT 1"), 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ep.Roles, []string{"consumer"}) || ep.CacheTTL != 7*time.Second {
		t.Fatalf("got %v %v", ep.Roles, ep.CacheTTL)
	}
}

func TestParseNameMismatch(t *testing.T) {
	if _, err := Parse("ventes", []byte("-- name: autre\nSELECT 1"), 0); err == nil {
		t.Fatal("want error")
	}
}

func TestParseUndeclaredParam(t *testing.T) {
	_, err := Parse("a", []byte("-- name: a\nSELECT $x"), 0)
	if err == nil || !strings.Contains(err.Error(), "x") {
		t.Fatalf("got %v", err)
	}
}

func TestParseUnknownType(t *testing.T) {
	_, err := Parse("a", []byte("-- name: a\n-- params:\n--   p: { type: money }\nSELECT $p"), 0)
	if err == nil {
		t.Fatal("want error")
	}
}

func bindErr(t *testing.T, ep *Endpoint, q url.Values, param string) {
	t.Helper()
	_, err := ep.Bind(q)
	var pe *ParamError
	if !errors.As(err, &pe) || pe.Param != param {
		t.Fatalf("want ParamError for %q, got %v", param, err)
	}
}

func TestBindRequiredMissing(t *testing.T) {
	bindErr(t, parseSample(t), url.Values{}, "pays")
}

func TestBindDefaultApplied(t *testing.T) {
	args, err := parseSample(t).Bind(url.Values{"pays": {"FR"}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, a := range args {
		n := a.(sql.NamedArg)
		got[n.Name] = n.Value
	}
	if got["pays"] != "FR" {
		t.Fatalf("pays: %v", got["pays"])
	}
	if d, ok := got["depuis"].(time.Time); !ok || !d.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("depuis: %v", got["depuis"])
	}
}

func TestBindBadDate(t *testing.T) {
	bindErr(t, parseSample(t), url.Values{"pays": {"FR"}, "depuis": {"hier"}}, "depuis")
}

func TestBindUnknownParam(t *testing.T) {
	bindErr(t, parseSample(t), url.Values{"pays": {"FR"}, "foo": {"1"}}, "foo")
}

func TestBindRepeated(t *testing.T) {
	bindErr(t, parseSample(t), url.Values{"pays": {"FR", "DE"}}, "pays")
}

func TestBindInjectionIsValue(t *testing.T) {
	const evil = "FR';DROP TABLE x;--"
	args, err := parseSample(t).Bind(url.Values{"pays": {evil}})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range args {
		if n := a.(sql.NamedArg); n.Name == "pays" && n.Value != evil {
			t.Fatalf("value altered: %v", n.Value)
		}
	}
}

func TestBindTypes(t *testing.T) {
	src := "-- name: a\n-- params:\n--   i: {type: integer}\n--   b: {type: bigint}\n--   d: {type: double}\n--   o: {type: boolean}\n--   t: {type: timestamp}\nSELECT $i, $b, $d, $o, $t"
	ep, err := Parse("a", []byte(src), 0)
	if err != nil {
		t.Fatal(err)
	}
	args, err := ep.Bind(url.Values{"i": {"1"}, "b": {"2"}, "d": {"1.5"}, "o": {"true"}, "t": {"2026-01-02T03:04:05Z"}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, a := range args {
		n := a.(sql.NamedArg)
		got[n.Name] = n.Value
	}
	if got["i"] != int32(1) || got["b"] != int64(2) || got["d"] != 1.5 || got["o"] != true {
		t.Fatalf("got %#v", got)
	}
	if _, ok := got["t"].(time.Time); !ok {
		t.Fatalf("t: %#v", got["t"])
	}
	bindErr(t, ep, url.Values{"i": {"x"}}, "i")
}

func TestParseUnknownHeaderKey(t *testing.T) {
	if _, err := Parse("a", []byte("-- name: a\n-- bogus: 1\nSELECT 1"), 0); err == nil {
		t.Fatal("want error")
	}
}

func TestParseInvalidRoles(t *testing.T) {
	for _, roles := range []string{"[analist]", "[consumer, consumer]", `[""]`} {
		_, err := Parse("a", []byte("-- name: a\n-- roles: "+roles+"\nSELECT 1"), 0)
		if err == nil {
			t.Fatalf("roles %s: want error", roles)
		}
		if roles == "[analist]" && !strings.Contains(err.Error(), "analist") {
			t.Fatalf("error should name the role: %v", err)
		}
	}
}

func parseText(t *testing.T, src string, ttl time.Duration) *Endpoint {
	t.Helper()
	ep, err := Parse("a", []byte(src), ttl)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestVersionChangesWithDefault(t *testing.T) {
	src := "-- name: a\n-- params:\n--   n: {type: integer, default: \"1\"}\nSELECT $n"
	one, same := parseText(t, src, time.Minute), parseText(t, src, time.Minute)
	two := parseText(t, strings.Replace(src, `"1"`, `"2"`, 1), time.Minute)
	if one.SQL != two.SQL || one.Version == two.Version {
		t.Errorf("versions %q and %q", one.Version, two.Version)
	}
	if len(one.Version) != 16 || one.Version != same.Version {
		t.Errorf("version %q, then %q", one.Version, same.Version)
	}
	if cache.Key("a", one.Version, nil) == cache.Key("a", two.Version, nil) {
		t.Error("a changed default keeps the cache key")
	}
}

func TestParseMaxStale(t *testing.T) {
	for _, c := range []struct {
		header            string
		ttl, global, want time.Duration
	}{
		{"", time.Minute, time.Hour, time.Hour},
		{"-- max_stale: 0s\n", time.Minute, time.Hour, 0},
		{"-- max_stale: 10m\n", time.Minute, time.Hour, 10 * time.Minute},
		{"-- max_stale: 10m\n", time.Minute, time.Minute, time.Minute},
		{"-- max_stale: 10m\n", time.Minute, 0, 0},
		{"-- max_stale: 10m\n", 0, time.Hour, 0},
	} {
		ep := parseText(t, "-- name: a\n"+c.header+"SELECT 1", c.ttl)
		if got := ep.StaleLimit(c.global); got != c.want {
			t.Errorf("%q, ttl %v, global %v: %v, want %v", c.header, c.ttl, c.global, got, c.want)
		}
	}
	for _, bad := range []string{"-1s", "abc"} {
		if _, err := Parse("a", []byte("-- name: a\n-- max_stale: "+bad+"\nSELECT 1"), 0); err == nil || !strings.Contains(err.Error(), "max_stale") {
			t.Errorf("max_stale %s: %v", bad, err)
		}
	}
}
