package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/engine"
)

func TestEndpointsPageStructure(t *testing.T) {
	e := newEnv(t, opts{})
	b := e.do("GET", "/", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String()
	for _, want := range []string{
		`class="page-header"`, `class="lead"`, `class="badge badge-info"`,
		`hx-indicator="#ind-ventes_par_region"`, `id="ind-ventes_par_region"`, `class="htmx-indicator"`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("endpoints page lacks %s", want)
		}
	}
}

func TestEndpointsEmptyState(t *testing.T) {
	e := newEnv(t, opts{endpointsDir: t.TempDir()})
	b := e.do("GET", "/", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String()
	if !strings.Contains(b, `class="empty"`) || !strings.Contains(b, "No endpoint") {
		t.Fatal("no empty state")
	}
}

// downEngine is ready until down is set, then unreachable.
type downEngine struct {
	engine.Engine
	down *atomic.Bool
}

func (d downEngine) Query(ctx context.Context, q engine.Query) (*engine.Result, error) {
	if d.down.Load() {
		return nil, &engine.NotReadyError{Cause: engine.FailureUnavailable}
	}
	return d.Engine.Query(ctx, q)
}

func TestResultFragmentShowsStale(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var down atomic.Bool
	e := newEnv(t, opts{
		maxStale: time.Hour, now: func() time.Time { return now },
		wrap: func(en engine.Engine) engine.Engine { return downEngine{en, &down} },
	})
	run := func() string {
		return e.do("GET", "/ui/run/ventes_par_region?pays=FR", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String()
	}
	if b := run(); !strings.Contains(b, "Nord") || strings.Contains(b, "Source unavailable") {
		t.Fatalf("fresh result: %s", b)
	}
	down.Store(true)
	now = now.Add(25 * time.Minute)
	b := run()
	if !strings.Contains(b, "Nord") || !strings.Contains(b, `role="status"`) ||
		!strings.Contains(b, "Source unavailable: showing data from 2026-12-19 10:00 UTC") {
		t.Fatalf("stale result: %s", b)
	}
	if h := e.do("GET", "/history", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String(); !strings.Contains(h, "badge-stale") {
		t.Error("the history does not mark the stale answer")
	}
}

func TestEndpointsPageDatabricks(t *testing.T) {
	page := func(header string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "staff.sql"), []byte("-- name: staff\n"+header+"SELECT 1 AS n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newEnv(t, opts{endpointsDir: dir})
		return e.do("GET", "/", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String()
	}
	for name, tc := range map[string]struct {
		header        string
		want, without []string
	}{
		"databricks": {"-- engine: databricks\n",
			[]string{"Run by Databricks", "not cached", "timeout=120"}, []string{"st.cache_data", "cache 0s", "timeout=30"}},
		"databricks, cached": {"-- engine: databricks\n-- cache_ttl: 10m\n",
			[]string{"Run by Databricks", "cache 10m0s", "st.cache_data(ttl=600)", "timeout=120"}, []string{"not cached"}},
		"duckdb": {"", []string{"cache 1m0s", "st.cache_data(ttl=60)", "timeout=30"}, []string{"Databricks", "not cached"}},
		"duckdb, not cached": {"-- cache_ttl: 0s\n",
			[]string{"cache 0s", "st.cache_data(ttl=0)"}, []string{"Databricks", "not cached"}},
	} {
		b := page(tc.header)
		for _, w := range tc.want {
			if !strings.Contains(b, w) {
				t.Errorf("%s: the page lacks %q", name, w)
			}
		}
		for _, w := range tc.without {
			if strings.Contains(b, w) {
				t.Errorf("%s: the page has %q", name, w)
			}
		}
	}
}
