package config

import (
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Shares of engine.max_temp_size, a total for the process: both engines can
// briefly exist twice while tokens are renewed.
const (
	dashboardsTempShare     = 40
	adHocTempShare          = 10
	dashboardsOnlyTempShare = 50
)

// processOverhead is what Écluse uses besides DuckDB and the result cache.
const processOverhead = 500_000_000

var sizeUnits = map[string]float64{
	"B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
	"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
}

// ParseSize reads a size such as 512MB (base 1000) or 1GiB (base 1024).
func ParseSize(s string) (int64, error) {
	if !sizeRE.MatchString(s) {
		return 0, fmt.Errorf("%q must be a size such as 10GB or 500MB", s)
	}
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	n, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("%q: %w", s, err)
	}
	n *= sizeUnits[strings.TrimSpace(s[i:])]
	if n >= math.MaxInt64 {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return int64(n), nil
}

// tempShare is percent of max_temp_size, in bytes. The size was validated at
// load; an unreadable one is kept as is.
func (c EngineConfig) tempShare(percent int64) string {
	total, err := ParseSize(c.MaxTempSize)
	if err != nil {
		return c.MaxTempSize
	}
	return strconv.FormatInt(total/100*percent, 10) + "B"
}

// AdHocEnabled reports whether ad hoc SQL is served.
func (c EngineConfig) AdHocEnabled() bool { return c.AdHoc.Enabled == nil || *c.AdHoc.Enabled }

// Dashboards is the configuration of the engine serving published endpoints.
func (c EngineConfig) Dashboards() EngineConfig {
	share := int64(dashboardsTempShare)
	if !c.AdHocEnabled() {
		share = dashboardsOnlyTempShare
	}
	c.MaxTempSize = c.tempShare(share)
	return c
}

// ForAdHoc is the configuration of the engine serving ad hoc SQL.
func (c EngineConfig) ForAdHoc() EngineConfig {
	c.MaxTempSize = c.tempShare(adHocTempShare)
	c.MemoryLimit = c.AdHoc.MemoryLimit
	c.MaxConnections = c.AdHoc.MaxConnections
	c.QueryTimeout = c.AdHoc.QueryTimeout
	c.Threads = c.AdHoc.Threads
	if c.Threads == 0 {
		c.Threads = max(1, runtime.GOMAXPROCS(0)/2)
	}
	return c
}

// MaxQueryTimeout is the longest time a query of either engine may take.
func (c EngineConfig) MaxQueryTimeout() time.Duration {
	if !c.AdHocEnabled() {
		return c.QueryTimeout
	}
	return max(c.QueryTimeout, c.AdHoc.QueryTimeout)
}

// WorstCaseMemory is what the process may use when every limit is reached:
// both engines, the result cache and a second instance of each engine, which
// exists while a token is renewed or a query is blocked on a silent source
// (both engines can be blocked at once). 0 means unknown (a memory_limit that only
// DuckDB can read, such as a percentage).
func (c *Config) WorstCaseMemory() int64 {
	dash, err := ParseSize(c.Engine.MemoryLimit)
	if err != nil {
		return 0
	}
	var adhoc int64
	if c.Engine.AdHocEnabled() {
		if adhoc, err = ParseSize(c.Engine.AdHoc.MemoryLimit); err != nil {
			return 0
		}
	}
	total := dash + adhoc + c.Cache.MaxBytes + processOverhead
	if len(c.Sources) > 0 {
		total += dash + adhoc
	}
	return total
}

// MemoryWarning compares WorstCaseMemory to the memory limit of the
// container, in bytes; "" when it fits or either is unknown (0).
func (c *Config) MemoryWarning(limit int64) string {
	worst := c.WorstCaseMemory()
	if limit <= 0 || worst <= limit {
		return ""
	}
	gb := func(n int64) string { return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + " GB" }
	return fmt.Sprintf("Écluse may use up to %s (twice engine.memory_limit and engine.adhoc.memory_limit, because an engine "+
		"is doubled while it is renewed, plus cache.max_bytes, plus about 500 MB) but the container is limited to %s: "+
		"raise the container's limit or lower these settings", gb(worst), gb(limit))
}
