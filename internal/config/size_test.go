package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, y string) *Config {
	t.Helper()
	c, err := Load(writeYAML(t, minimalDev+y), envFn(nil))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"1B": 1, "512MB": 512_000_000, "2GB": 2_000_000_000, "1.5GB": 1_500_000_000,
		"1 GiB": 1 << 30, "3KiB": 3072, "1TB": 1_000_000_000_000} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "80%", "beaucoup", "-1GB", "12", "99999999999TB"} {
		if got, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestAdHocDefaults(t *testing.T) {
	threads := max(1, runtime.GOMAXPROCS(0)/2)
	for name, y := range map[string]string{"absent": "", "partial": "engine:\n  adhoc:\n    memory_limit: 1GB\n"} {
		t.Run(name, func(t *testing.T) {
			c := load(t, y)
			want := "512MB"
			if name == "partial" {
				want = "1GB"
			}
			a := c.Engine.ForAdHoc()
			if !c.Engine.AdHocEnabled() || a.MemoryLimit != want || a.MaxConnections != 2 || a.Threads != threads ||
				a.QueryTimeout != 30*time.Second || a.TempDir != "/tmp/ecluse" || a.ExtensionDir != "/opt/ecluse/extensions" {
				t.Errorf("ad hoc = %+v", a)
			}
			if d := c.Engine.Dashboards(); d.MemoryLimit != "2GB" || d.MaxConnections != 8 || d.Threads != 0 {
				t.Errorf("dashboards = %+v", d)
			}
		})
	}
	if c := load(t, ""); c.Cache.MaxStale != 0 {
		t.Errorf("max_stale = %v, want disabled", c.Cache.MaxStale)
	}
}

func TestTempSizeShares(t *testing.T) {
	c := load(t, "")
	if d, a := c.Engine.Dashboards().MaxTempSize, c.Engine.ForAdHoc().MaxTempSize; d != "4000000000B" || a != "1000000000B" {
		t.Errorf("shares = %s, %s", d, a)
	}
	c = load(t, "engine:\n  adhoc:\n    enabled: false\n")
	if d := c.Engine.Dashboards().MaxTempSize; c.Engine.AdHocEnabled() || d != "5000000000B" {
		t.Errorf("without ad hoc: %v, %s", c.Engine.AdHocEnabled(), d)
	}
}

func TestMaxQueryTimeout(t *testing.T) {
	c := load(t, "engine:\n  adhoc:\n    query_timeout: 2m\n")
	if got := c.Engine.MaxQueryTimeout(); got != 2*time.Minute {
		t.Errorf("got %v", got)
	}
	c = load(t, "engine:\n  adhoc:\n    enabled: false\n    query_timeout: 2m\n")
	if got := c.Engine.MaxQueryTimeout(); got != 30*time.Second {
		t.Errorf("disabled ad hoc still counts: %v", got)
	}
}

const oauthYAML = `sources:
  - name: lake
    type: unity_catalog
    endpoint: "https://h"
    oauth: { client_id_env: A, client_secret_env: B }
`

func TestWorstCaseMemory(t *testing.T) {
	for _, c := range []struct {
		name, yaml string
		want       int64
	}{
		{"defaults", oauthYAML, 5_792_435_456},
		{"no ad hoc", "engine: { adhoc: { enabled: false } }\n" + oauthYAML, 4_768_435_456},
		{"no source, never replaced", "", 3_280_435_456},
		{"ad hoc larger", "engine: { adhoc: { memory_limit: 3GB } }\n" + oauthYAML, 10_768_435_456},
		{"limit in a form Écluse cannot read", "engine: { memory_limit: \"80%\" }\n", 0},
	} {
		if got := load(t, c.yaml).WorstCaseMemory(); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestAdHocAndStaleValidation(t *testing.T) {
	for y, want := range map[string]string{
		"engine: { adhoc: { query_timeout: 11m } }\n":     "engine.adhoc.query_timeout",
		"engine: { adhoc: { query_timeout: -1s } }\n":     "engine.adhoc.query_timeout",
		"engine: { adhoc: { max_connections: -1 } }\n":    "engine.adhoc.max_connections",
		"engine: { adhoc: { threads: -1 } }\n":            "engine.adhoc.threads",
		"engine: { adhoc: { memory_limit: beaucoup } }\n": "engine.adhoc.memory_limit",
		"cache: { max_stale: 25h }\n":                     "cache.max_stale",
		"cache: { max_stale: -1s }\n":                     "cache.max_stale",
	} {
		_, err := Load(writeYAML(t, minimalDev+y), envFn(nil))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one naming %s", strings.TrimSpace(y), err, want)
		}
	}
	if c := load(t, "cache: { max_stale: 24h }\n"); c.Cache.MaxStale != 24*time.Hour {
		t.Errorf("max_stale = %v", c.Cache.MaxStale)
	}
}

func TestShippedConfigsLoad(t *testing.T) {
	env := envFn(map[string]string{"ECLUSE_DEV": "true"})
	for _, f := range []string{"ecluse.example.yaml", "lab/ecluse.yaml"} {
		if _, err := Load(filepath.Join("..", "..", f), env); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestMemoryWarning(t *testing.T) {
	c := load(t, oauthYAML)
	if w := c.MemoryWarning(3 << 30); !strings.Contains(w, "5.8 GB") || !strings.Contains(w, "3.2 GB") {
		t.Errorf("3 GiB: %q", w)
	}
	for _, limit := range []int64{6 << 30, 0} {
		if w := c.MemoryWarning(limit); w != "" {
			t.Errorf("%d: %q", limit, w)
		}
	}
	if w := load(t, "engine: { memory_limit: \"80%\" }\n").MemoryWarning(1 << 30); w != "" {
		t.Errorf("unknown worst case: %q", w)
	}
}
