package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
)

const endlessSQL = "SELECT count(*) FROM range(100000000) a(i), range(1000000) b(j) WHERE i*j % 7 = 3"

// hold starts a query that runs until release is called, and returns once
// it has been admitted.
func hold(t *testing.T, e *Embedded) (release func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	g := e.cur.Load()
	before := g.running()
	done := make(chan error, 1)
	go func() {
		_, err := e.Query(ctx, Query{SQL: endlessSQL})
		done <- err
	}()
	eventually(t, "held query admitted", func() bool { return g.running() == before+1 })
	var once sync.Once
	var err error
	release = func() error { once.Do(func() { cancel(); err = <-done }); return err }
	t.Cleanup(func() { _ = release() })
	return release
}

func select42(e *Embedded) error {
	res, err := e.Query(context.Background(), Query{SQL: "SELECT 42"})
	if err != nil {
		return err
	}
	if len(res.Rows) != 1 {
		return errors.New("no row")
	}
	return nil
}

func TestSwapDoesNotBlockQueries(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, _ *embeddedOpts) {
		c.QueryTimeout = time.Minute
	})
	eventually(t, "ready", r.e.Ready)
	release := hold(t, r.e)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "second generation", func() bool { return r.e.cur.Load().n == 2 })
	start := time.Now()
	if err := select42(r.e); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("a query waited %v for the swap", d)
	}
	if got := r.tokens(); got[len(got)-1] != "t2" {
		t.Errorf("tokens = %v", got)
	}
	steady(t, "first generation open while its query runs", func() bool { return r.closed.Load() == 0 })
	if err := release(); !errors.Is(err, context.Canceled) {
		t.Errorf("the held query ended with %v, want only its own cancellation", err)
	}
	eventually(t, "first generation closed", func() bool { return r.closed.Load() == 1 })
}

func TestSwapUnderLoad(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	var wg sync.WaitGroup
	var stop atomic.Bool
	var failed atomic.Pointer[string]
	for range 8 {
		wg.Go(func() {
			for !stop.Load() {
				if err := select42(r.e); err != nil {
					s := err.Error()
					failed.CompareAndSwap(nil, &s)
				}
			}
		})
	}
	now := t0
	for i := 2; i <= 6; i++ {
		now = now.Add(46 * time.Minute)
		r.clock.Set(now)
		eventually(t, "next generation", func() bool { return r.e.cur.Load().n >= i })
	}
	stop.Store(true)
	wg.Wait()
	if s := failed.Load(); s != nil {
		t.Errorf("a query failed during a swap: %s", *s)
	}
	eventually(t, "old generations closed", func() bool { return r.opened.Load()-r.closed.Load() == 1 })
}

func TestRenewalFailureKeepsServing(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.fetchCode.Store(503)
	r.clock.Set(t0.Add(46 * time.Minute))
	steady(t, "ready after a failed renewal", r.e.Ready)
	r.clock.Set(t0.Add(59*time.Minute + time.Second))
	h := r.e.Health()
	if h.Ready || !h.EverReady || h.Cause != FailureUnavailable || !h.Since.Equal(t0.Add(59*time.Minute)) {
		t.Errorf("health = %+v", h)
	}
	err := select42(r.e)
	if !errors.Is(err, ErrNotReady) || FailureOf(err) != FailureUnavailable {
		t.Errorf("query: %v (%v)", err, FailureOf(err))
	}
	r.fetchCode.Store(0)
	eventually(t, "ready after recovery", r.e.Ready)
}

func TestAttachFailureKeepsServing(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.attachErr.Store(true)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "renewal attempted", func() bool { return r.fetches.Load() > 2 })
	if err := select42(r.e); err != nil {
		t.Fatalf("query after a failed attach: %v", err)
	}
	r.attachErr.Store(false)
	eventually(t, "renewed", func() bool { return r.e.cur.Load().n > 1 })
	eventually(t, "failed generations closed", func() bool { return r.opened.Load()-r.closed.Load() == 1 })
}

func TestNotReadyCauseDenied(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.fetchCode.Store(401)
	r.clock.Set(t0.Add(2 * time.Hour))
	eventually(t, "denied", func() bool { h := r.e.Health(); return !h.Ready && h.Cause == FailureDenied })
}

func TestSuspendedHostIsNotReadyUnknownCause(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, time.Hour, nil, nil) // no tick: nothing tried yet
	eventually(t, "ready", r.e.Ready)
	r.clock.Set(t0.Add(2 * time.Hour))
	if h := r.e.Health(); h.Ready || h.Cause != FailureOther {
		t.Errorf("health = %+v", h)
	}
}

// A token that expired while the other sources were attaching must not make
// the engine ready, even for an instant.
func TestSlowOpenDoesNotServeExpiredToken(t *testing.T) {
	var slow atomic.Bool
	slow.Store(true)
	var r *oauthRig
	ready := make(chan struct{})
	r = newRig(t, twoSources(), 10*time.Millisecond, func(s config.SourceConfig, _ string) error {
		<-ready
		if s.Name == "other" && slow.Load() {
			r.clock.Set(r.clock.Now().Add(2 * time.Hour))
		}
		return nil
	}, nil)
	close(ready)
	steady(t, "not ready", func() bool { return !r.e.Ready() })
	slow.Store(false)
	eventually(t, "ready", r.e.Ready)
}

func TestRenewalsNeverOverlap(t *testing.T) {
	var gate sync.Mutex
	var open, peak atomic.Int32
	tune := func(c *config.EngineConfig, o *embeddedOpts) {
		c.QueryTimeout = time.Minute
		o.RenewGate = &gate
		o.onOpen = func(int) {
			n := open.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
		}
		o.onClose = func(int) { open.Add(-1) }
	}
	a := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, tune)
	b := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, tune)
	eventually(t, "both ready", func() bool { return a.e.Ready() && b.e.Ready() })
	relA, relB := hold(t, a.e), hold(t, b.e)
	a.clock.Set(t0.Add(46 * time.Minute))
	b.clock.Set(t0.Add(46 * time.Minute))
	steady(t, "at most three generations", func() bool { return peak.Load() <= 3 })
	_, _ = relA(), relB()
	eventually(t, "both renewed", func() bool { return a.e.cur.Load().n == 2 && b.e.cur.Load().n == 2 })
	if peak.Load() != 3 {
		t.Errorf("peak = %d generations, want 3", peak.Load())
	}
}

func oneConnection(c *config.EngineConfig, o *embeddedOpts) {
	c.MaxConnections, c.QueryTimeout = 1, time.Minute
	o.QueueWait = 50 * time.Millisecond
}

func TestQueueWaitBusy(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, oneConnection)
	eventually(t, "ready", r.e.Ready)
	release := hold(t, r.e)
	if err := select42(r.e); !errors.Is(err, ErrBusy) {
		t.Errorf("err = %v, want ErrBusy", err)
	}
	if _, err := r.e.Query(context.Background(), Query{SQL: "SELECT 1", Internal: true}); err != nil {
		t.Errorf("internal query refused: %v", err)
	}
	_ = release()
	if err := select42(r.e); err != nil {
		t.Errorf("after release: %v", err)
	}
}

func TestQueueCancelDoesNotLeakSlot(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, o *embeddedOpts) {
		oneConnection(c, o)
		o.QueueWait = 5 * time.Second
	})
	eventually(t, "ready", r.e.Ready)
	release := hold(t, r.e)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := r.e.Query(ctx, Query{SQL: "SELECT 1"}); err == nil {
		t.Fatal("a cancelled caller got a result")
	}
	_ = release()
	for range 3 {
		if err := select42(r.e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCloseDuringDrain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, _ *embeddedOpts) {
		c.QueryTimeout, c.TempDir = time.Minute, dir
	})
	eventually(t, "ready", r.e.Ready)
	_ = hold(t, r.e)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "second generation", func() bool { return r.e.cur.Load().n == 2 })
	start := time.Now()
	if err := r.e.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("close took %v", d)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left in temp dir: %v", left)
	}
	if err := select42(r.e); !errors.Is(err, ErrNotReady) {
		t.Errorf("query after close: %v", err)
	}
}

func TestSwapKeepsRunningSpill(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, _ *embeddedOpts) {
		c.QueryTimeout, c.TempDir = time.Minute, dir
	})
	eventually(t, "ready", r.e.Ready)
	release := hold(t, r.e)
	spill := filepath.Join(dir, "ecluse-gen-dashboards-1", "duckdb_temp_x")
	if err := os.WriteFile(spill, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "second generation", func() bool { return r.e.cur.Load().n == 2 })
	if _, err := os.Stat(spill); err != nil {
		t.Errorf("spill file of a running query: %v", err)
	}
	_ = release()
	eventually(t, "directory removed", func() bool { _, err := os.Stat(filepath.Dir(spill)); return os.IsNotExist(err) })
}

// ATTACH on an unreachable endpoint was seen to ignore its context for
// minutes: such an attempt is given up, and neither the next one nor Close
// waits for it.
func TestHungAttachIsAbandoned(t *testing.T) {
	var calls atomic.Int32
	unblock := make(chan struct{})
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, func(config.SourceConfig, string) error {
		if calls.Add(1) == 1 {
			<-unblock
		}
		return nil
	}, func(_ *config.EngineConfig, o *embeddedOpts) {
		o.attachTimeout, o.openGrace = 30*time.Millisecond, 30*time.Millisecond
	})
	eventually(t, "ready through a second attempt", r.e.Ready)
	start := time.Now()
	_ = r.e.Close()
	if d := time.Since(start); d > time.Second {
		t.Errorf("close took %v", d)
	}
	close(unblock)
	eventually(t, "abandoned generation closed", func() bool { return r.closed.Load() == r.opened.Load() })
}

func TestAllAttachesHungIsUnavailable(t *testing.T) {
	unblock := make(chan struct{})
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, func(config.SourceConfig, string) error {
		<-unblock
		return nil
	}, func(_ *config.EngineConfig, o *embeddedOpts) {
		o.attachTimeout, o.openGrace = 10*time.Millisecond, 10*time.Millisecond
	})
	t.Cleanup(func() { close(unblock) })
	eventually(t, "unavailable", func() bool { return r.e.Health().Cause == FailureUnavailable })
	time.Sleep(300 * time.Millisecond)
	if n := r.opened.Load(); n > maxAbandoned {
		t.Errorf("%d attempts pile up, want at most %d", n, maxAbandoned)
	}
}

func TestOnRenewal(t *testing.T) {
	var ok, failed atomic.Int32
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(_ *config.EngineConfig, o *embeddedOpts) {
		o.OnRenewal = func(success bool) {
			if success {
				ok.Add(1)
			} else {
				failed.Add(1)
			}
		}
	})
	eventually(t, "ready", r.e.Ready)
	if ok.Load() != 0 {
		t.Error("the first attach counted as a renewal")
	}
	r.fetchErr.Store(true)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "failure reported", func() bool { return failed.Load() > 0 })
	r.fetchErr.Store(false)
	eventually(t, "success reported", func() bool { return ok.Load() == 1 })
}

func TestGenerationDirNameIsEngineName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, o *embeddedOpts) {
		c.TempDir, o.Name = dir, "adhoc"
	})
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 || !strings.HasPrefix(entries[0].Name(), "ecluse-gen-adhoc-") {
		t.Errorf("entries = %v, %v", entries, err)
	}
}

func (g *generation) running() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refs
}

// Access was refused, then Databricks became unreachable: the refusal stands
// until an attach succeeds, so that no stale data is served.
func TestDeniedStandsUntilSuccess(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.fetchCode.Store(401)
	r.clock.Set(t0.Add(2 * time.Hour))
	eventually(t, "denied", func() bool { return r.e.Health().Cause == FailureDenied })
	r.fetchCode.Store(503)
	n := r.opened.Load()
	eventually(t, "further attempts", func() bool { return r.opened.Load() > n+2 })
	if c := r.e.Health().Cause; c != FailureDenied {
		t.Errorf("cause = %v, want denied", c)
	}
	r.fetchCode.Store(0)
	eventually(t, "ready again", r.e.Ready)
	r.fetchCode.Store(503)
	r.clock.Set(t0.Add(4 * time.Hour))
	eventually(t, "unavailable after a success", func() bool { return r.e.Health().Cause == FailureUnavailable })
}

// A token shorter than four minutes enters its expiry margin before 75 % of
// its life: it is due at that moment, not later.
func TestShortTokenIsDueWhenItStopsServing(t *testing.T) {
	g := &generation{tokens: []tokenSpan{{issued: t0, expires: t0.Add(125 * time.Second)}}}
	if g.due(t0.Add(64 * time.Second)) {
		t.Error("due while still serving")
	}
	if now := t0.Add(65 * time.Second); g.valid(now) || !g.due(now) {
		t.Errorf("valid=%v due=%v at the margin", g.valid(now), g.due(now))
	}
}

// stuckRig is an engine whose queries containing "bloque" ignore their
// context until unblock is closed, as DuckDB does on a silent connection.
func stuckRig(t *testing.T, conns int, tune func(*config.EngineConfig, *embeddedOpts)) (*oauthRig, func()) {
	t.Helper()
	return stuckRigWith(t, oauthSource(), conns, tune)
}

func stuckRigWith(t *testing.T, src config.SourceConfig, conns int, tune func(*config.EngineConfig, *embeddedOpts)) (*oauthRig, func()) {
	t.Helper()
	unblock := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblock) }) }
	r := newRig(t, []config.SourceConfig{src}, 10*time.Millisecond, nil, func(c *config.EngineConfig, o *embeddedOpts) {
		c.MaxConnections, c.QueryTimeout = conns, 50*time.Millisecond
		o.queryGrace = 20 * time.Millisecond
		o.onQuery = func(sql string) {
			if strings.Contains(sql, "bloque") {
				<-unblock
			}
		}
		if tune != nil {
			tune(c, o)
		}
	})
	t.Cleanup(release)
	eventually(t, "ready", r.e.Ready)
	return r, release
}

func TestStuckQueryTimesOut(t *testing.T) {
	r, release := stuckRig(t, 1, nil)
	start := time.Now()
	_, err := r.e.Query(context.Background(), Query{SQL: "SELECT 'bloque'"})
	if !errors.Is(err, ErrTimeout) || FailureOf(err) != FailureUnavailable {
		t.Fatalf("err = %v", err)
	}
	if err := r.e.Prepare(context.Background(), "SELECT 'bloque'"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("prepare: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
	release()
	eventually(t, "references released", func() bool { return r.e.cur.Load().running() == 0 })
	if err := select42(r.e); err != nil {
		t.Errorf("after the blocked queries ended: %v", err)
	}
}

// Blocked queries give their connection back, up to max_connections of them;
// beyond that they keep it, so that they cannot pile up without limit.
func TestStuckQueriesAreBounded(t *testing.T) {
	r, release := stuckRig(t, 2, nil)
	stuck := func() { _, _ = r.e.Query(context.Background(), Query{SQL: "SELECT 'bloque'"}) }
	stuck()
	stuck()
	if err := select42(r.e); err != nil {
		t.Fatalf("with two blocked queries: %v", err)
	}
	for range 6 {
		stuck()
	}
	if n := r.e.cur.Load().running(); n != 4 {
		t.Errorf("%d queries inside DuckDB, want 4", n)
	}
	release()
	eventually(t, "all ended", func() bool { return r.e.cur.Load().running() == 0 })
	for range 3 {
		if err := select42(r.e); err != nil {
			t.Fatal(err)
		}
	}
}

// A query blocked in the old generation must not keep the other engine from
// renewing.
func TestStuckQueryReleasesRenewGate(t *testing.T) {
	var gate sync.Mutex
	r, _ := stuckRig(t, 2, func(_ *config.EngineConfig, o *embeddedOpts) { o.RenewGate = &gate })
	_, _ = r.e.Query(context.Background(), Query{SQL: "SELECT 'bloque'"})
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "renewed", func() bool { return r.e.cur.Load().n == 2 })
	eventually(t, "gate free", func() bool {
		if !gate.TryLock() {
			return false
		}
		gate.Unlock()
		return true
	})
	if r.closed.Load() != 0 {
		t.Error("the generation closed under its blocked query")
	}
}

// An engine that finds the gate busy tries again soon, not at its next tick.
func TestBusyGateIsRetriedSoon(t *testing.T) {
	var gate sync.Mutex
	r := newRig(t, []config.SourceConfig{oauthSource()}, 600*time.Millisecond, nil, func(_ *config.EngineConfig, o *embeddedOpts) {
		o.RenewGate, o.gateRetry = &gate, 10*time.Millisecond
	})
	eventually(t, "ready", r.e.Ready)
	gate.Lock()
	r.clock.Set(t0.Add(46 * time.Minute))
	time.Sleep(650 * time.Millisecond) // one tick, gate busy
	gate.Unlock()
	start := time.Now()
	eventually(t, "renewed", func() bool { return r.e.cur.Load().n == 2 })
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("renewed %v after the gate was free", d)
	}
}

// The renewal is refused while the old token still serves: the refusal is
// visible, so that no stale result is served.
func TestRefusalIsVisibleWhileReady(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.fetchCode.Store(401)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "refusal visible", func() bool { h := r.e.Health(); return h.Ready && h.Cause == FailureDenied })
}

// The guard and the query of one request share the 5 s, instead of waiting
// 5 s each.
func TestQueueWaitIsSharedByTheRequest(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, nil, func(c *config.EngineConfig, o *embeddedOpts) {
		oneConnection(c, o)
		o.QueueWait = 400 * time.Millisecond
	})
	eventually(t, "ready", r.e.Ready)
	_ = hold(t, r.e)
	ctx := ShareQueueWait(context.Background())
	start := time.Now()
	for range 3 {
		if _, err := r.e.Query(ctx, Query{SQL: "SELECT 1"}); !errors.Is(err, ErrBusy) {
			t.Fatalf("err = %v", err)
		}
	}
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Errorf("waited %v in all, want about 400 ms", d)
	}
}

// Stopping during an attach leaves no directory, even if DuckDB is blocked.
func TestCloseDuringAttachRemovesDirs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	unblock := make(chan struct{})
	entered := make(chan struct{}, 10)
	r := newRig(t, []config.SourceConfig{oauthSource()}, 10*time.Millisecond, func(config.SourceConfig, string) error {
		entered <- struct{}{}
		<-unblock
		return nil
	}, func(c *config.EngineConfig, _ *embeddedOpts) { c.TempDir = dir })
	t.Cleanup(func() { close(unblock) })
	<-entered
	_ = r.e.Close()
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// DuckDB holds locks while it waits for a silent source: one blocked query
// was seen to block the others, long after the source was back. The engine
// must get a new database, whatever the kind of token, and its connections.
func TestBlockedEngineIsReplaced(t *testing.T) {
	static := oauthSource()
	static.OAuth, static.TokenEnv = config.OAuthConfig{}, "T"
	for name, src := range map[string]config.SourceConfig{"oauth": oauthSource(), "static token": static} {
		t.Run(name, func(t *testing.T) {
			r, _ := stuckRigWith(t, src, 2, func(_ *config.EngineConfig, o *embeddedOpts) { o.blockedRetry = time.Second })
			for range 4 { // the last two keep both connections
				_, _ = r.e.Query(context.Background(), Query{SQL: "SELECT 'bloque'"})
			}
			if err := select42(r.e); !errors.Is(err, ErrTimeout) {
				t.Fatalf("a connection is still free: %v", err)
			}
			eventually(t, "replaced", func() bool { return r.e.cur.Load().n > 1 })
			if err := select42(r.e); err != nil {
				t.Errorf("after the replacement: %v", err)
			}
			if r.closed.Load() != 0 {
				t.Error("a database closed under its blocked queries")
			}
		})
	}
}

// Blocked databases cannot be closed: their number and memory are bounded.
func TestBlockedReplacementsAreBounded(t *testing.T) {
	for _, c := range []struct {
		name   string
		memory int64
		opened int32
	}{{"by number", 0, maxBlocked + 1}, {"by memory", 60 << 20, 2}} {
		t.Run(c.name, func(t *testing.T) {
			r, release := stuckRigWith(t, oauthSource(), 2, func(cfg *config.EngineConfig, o *embeddedOpts) {
				cfg.MemoryLimit = "100MB"
				o.blockedRetry = time.Millisecond
				o.memory = func(*generation) int64 { return c.memory }
			})
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				_, _ = r.e.Query(context.Background(), Query{SQL: "SELECT 'bloque'"})
			}
			if n := r.opened.Load(); n != c.opened {
				t.Errorf("%d databases opened, want %d", n, c.opened)
			}
			release()
			eventually(t, "replaced again or unblocked", func() bool { return select42(r.e) == nil })
			eventually(t, "blocked databases closed", func() bool { return r.opened.Load()-r.closed.Load() == 1 })
		})
	}
}

func TestBlockedDelayGrows(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 30 * time.Second, 1: time.Minute, 3: 4 * time.Minute, 7: 15 * time.Minute, 40: 15 * time.Minute} {
		if got := blockedDelay(defaultBlockedRetry, n); got != want {
			t.Errorf("after %d: %v, want %v", n, got, want)
		}
	}
}
