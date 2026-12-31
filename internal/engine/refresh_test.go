package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

func anySecret(string) (string, error) { return "static-token", nil }

// fakeClock is a settable clock shared by the engine and the test.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

var t0 = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

// oauthRig drives an engine with one OAuth source, a fake clock, a fake
// token endpoint (tokens t1, t2, ... valid one hour from the clock) and a
// fake attach that records the token it receives.
type oauthRig struct {
	e         *Embedded
	clock     *fakeClock
	fetchErr  atomic.Bool
	attachErr atomic.Bool
	fetches   atomic.Int32
	opened    atomic.Int32 // generations opened and closed so far
	closed    atomic.Int32
	fetchCode atomic.Int32 // when set, the token endpoint answers this status
	mu        sync.Mutex
	attached  []string
	hook      atomic.Pointer[func(s config.SourceConfig, token string) error] // optional, runs first in attach
	fetchFail atomic.Pointer[string]                                          // source whose token requests fail
}

func newOAuthRig(t *testing.T, src config.SourceConfig) *oauthRig {
	t.Helper()
	return newRig(t, []config.SourceConfig{src}, 10*time.Millisecond, nil, nil)
}

// newRig is newOAuthRig with several sources, a chosen maintenance interval
// an optional attach hook installed before the first attach, and optional
// changes to the configuration.
func newRig(t *testing.T, srcs []config.SourceConfig, interval time.Duration, hook func(config.SourceConfig, string) error, tune func(*config.EngineConfig, *embeddedOpts)) *oauthRig {
	t.Helper()
	r := &oauthRig{clock: &fakeClock{t: t0}}
	if hook != nil {
		r.hook.Store(&hook)
	}
	opts := embeddedOpts{
		retryInterval:  interval,
		loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		now:            r.clock.Now,
		fetchToken: func(_ context.Context, s config.SourceConfig) (dbxoauth.Token, error) {
			if n := r.fetchFail.Load(); n != nil && *n == s.Name {
				return dbxoauth.Token{}, errors.New("token endpoint down for " + s.Name)
			}
			if c := r.fetchCode.Load(); c != 0 {
				return dbxoauth.Token{}, &dbxoauth.StatusError{Code: int(c), Msg: "token endpoint refused"}
			}
			if r.fetchErr.Load() {
				return dbxoauth.Token{}, errors.New("token endpoint down")
			}
			n := r.fetches.Add(1)
			return dbxoauth.Token{AccessToken: "t" + string(rune('0'+n)), ExpiresAt: r.clock.Now().Add(time.Hour)}, nil
		},
		attach: func(_ context.Context, _ *sql.Conn, s config.SourceConfig, token string) error {
			if h := r.hook.Load(); h != nil {
				if err := (*h)(s, token); err != nil {
					return err
				}
			}
			if r.attachErr.Load() {
				return errors.New("unity unreachable")
			}
			r.mu.Lock()
			r.attached = append(r.attached, token)
			r.mu.Unlock()
			return nil
		},
	}
	cfg := config.EngineConfig{QueryTimeout: 5 * time.Second, MaxConnections: 4, MemoryLimit: "512MB"}
	opts.onOpen = func(int) { r.opened.Add(1) }
	opts.onClose = func(int) { r.closed.Add(1) }
	if tune != nil {
		tune(&cfg, &opts)
	}
	e, err := openEmbedded(context.Background(), cfg, srcs, anySecret, testLogger(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	r.e = e
	return r
}

func oauthSource() config.SourceConfig {
	return config.SourceConfig{Name: "demo", Type: "unity_catalog", Endpoint: "https://127.0.0.1:1", Catalog: "demo",
		OAuth: config.OAuthConfig{ClientIDEnv: "CI", ClientSecretEnv: "CS"}}
}

func (r *oauthRig) tokens() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.attached...)
}

// eventually polls cond for up to 2 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// steady waits a few maintenance ticks and checks cond still holds.
func steady(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 10; i++ {
		time.Sleep(5 * time.Millisecond)
		if !cond() {
			t.Fatalf("%s no longer holds", what)
		}
	}
}

func TestOAuthAttachUsesFetchedToken(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	if got := r.tokens(); len(got) != 1 || got[0] != "t1" {
		t.Fatalf("attached with %v, want [t1]", got)
	}
}

func TestOAuthRefreshAt75Percent(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.clock.Set(t0.Add(44 * time.Minute))
	steady(t, "single attach before 75%", func() bool { return len(r.tokens()) == 1 })
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "re-attach with t2", func() bool { got := r.tokens(); return len(got) == 2 && got[1] == "t2" })
	if !r.e.Ready() {
		t.Fatal("not ready after refresh")
	}
}

func TestOAuthFetchFailureKeepsServingUntilExpiry(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.fetchErr.Store(true)
	r.clock.Set(t0.Add(58*time.Minute + 30*time.Second))
	steady(t, "ready before expiry margin", r.e.Ready)
	r.clock.Set(t0.Add(59*time.Minute + 30*time.Second))
	eventually(t, "not ready inside the expiry margin", func() bool { return !r.e.Ready() })
	if _, err := r.e.Query(context.Background(), Query{SQL: "SELECT 1"}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Query err = %v, want ErrNotReady", err)
	}
	r.fetchErr.Store(false)
	eventually(t, "ready after recovery", r.e.Ready)
	if got := r.tokens(); got[len(got)-1] != "t2" {
		t.Fatalf("attached with %v", got)
	}
}

func TestPATSourceNeverRefreshed(t *testing.T) {
	src := config.SourceConfig{Name: "demo", Type: "unity_catalog", Endpoint: "http://127.0.0.1:1", Catalog: "demo", TokenEnv: "UC"}
	r := newOAuthRig(t, src)
	eventually(t, "ready", r.e.Ready)
	r.clock.Set(t0.Add(10 * time.Hour))
	steady(t, "single attach with the static token", func() bool {
		got := r.tokens()
		return len(got) == 1 && got[0] == "static-token" && r.e.Ready()
	})
	if r.fetches.Load() != 0 {
		t.Fatal("OAuth endpoint called for a PAT source")
	}
}

func TestRedactIncludesFetchedToken(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	if got := r.e.redact("x t1 y", oauthSource()); got != "x *** y" {
		t.Fatalf("redact = %q", got)
	}
}

// Every generation runs real attach statements in a fresh database and is
// locked down. No network.
func TestRenewalWithRealStatements(t *testing.T) {
	clock := &fakeClock{t: t0}
	var fetches, attaches atomic.Int32
	opts := embeddedOpts{
		retryInterval:  10 * time.Millisecond,
		loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		now:            clock.Now,
		fetchToken: func(context.Context, config.SourceConfig) (dbxoauth.Token, error) {
			n := fetches.Add(1)
			return dbxoauth.Token{AccessToken: "tok" + string(rune('0'+n)), ExpiresAt: clock.Now().Add(time.Hour)}, nil
		},
		attach: func(ctx context.Context, conn *sql.Conn, s config.SourceConfig, token string) error {
			err := execAll(ctx, conn, []string{
				"CREATE OR REPLACE SECRET " + quoteIdent("uc_"+s.Name) + " (TYPE http, BEARER_TOKEN " + quoteLit(token) + ")",
				"ATTACH ':memory:' AS " + quoteIdent(s.Name),
			})
			if err == nil {
				attaches.Add(1)
			}
			return err
		},
	}
	cfg := config.EngineConfig{QueryTimeout: 5 * time.Second, MaxConnections: 4, MemoryLimit: "512MB"}
	e, err := openEmbedded(context.Background(), cfg, []config.SourceConfig{oauthSource()}, anySecret, testLogger(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	eventually(t, "ready", e.Ready)
	if _, err := e.Query(context.Background(), Query{SQL: "SET memory_limit='1GB'"}); err == nil {
		t.Fatal("sandbox not locked")
	}
	clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "re-attach after lockdown", func() bool { return attaches.Load() == 2 })
	steady(t, "ready after re-attach", e.Ready)
	eventually(t, "second generation serving", func() bool { return e.cur.Load().n == 2 })
	if _, err := e.Query(context.Background(), Query{SQL: "SET memory_limit='1GB'"}); err == nil {
		t.Fatal("renewed engine not locked")
	}
	if _, err := e.Query(context.Background(), Query{SQL: "SELECT * FROM read_text('/etc/passwd')"}); err == nil {
		t.Fatal("renewed engine can read local files")
	}
}

// Expiry is enforced on every query, not only when the maintenance loop
// runs (review finding 2).
func TestExpiredTokenRefusedBetweenTicks(t *testing.T) {
	r := newRig(t, []config.SourceConfig{oauthSource()}, time.Hour, nil, nil)
	eventually(t, "ready", r.e.Ready)
	r.clock.Set(t0.Add(59*time.Minute + 30*time.Second))
	if _, err := r.e.Query(context.Background(), Query{SQL: "SELECT 1"}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Query err = %v, want ErrNotReady", err)
	}
	if err := r.e.Prepare(context.Background(), "SELECT 1"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Prepare err = %v, want ErrNotReady", err)
	}
	if r.e.Ready() {
		t.Fatal("Ready() true with an expired token")
	}
}

func twoSources() []config.SourceConfig {
	b := oauthSource()
	b.Name = "other"
	return []config.SourceConfig{oauthSource(), b}
}

// An attached OAuth source is renewed even while another source is still
// pending (review finding 3).
func TestOAuthRefreshedWhileOtherSourcePending(t *testing.T) {
	var otherUp atomic.Bool
	r := newRig(t, twoSources(), 10*time.Millisecond, func(s config.SourceConfig, _ string) error {
		if s.Name == "other" && !otherUp.Load() {
			return errors.New("other unreachable")
		}
		return nil
	}, nil)
	eventually(t, "demo attached", func() bool { return len(r.tokens()) >= 1 })
	r.clock.Set(t0.Add(46 * time.Minute))
	n := len(r.tokens())
	eventually(t, "demo attached again with a fresh token", func() bool { return len(r.tokens()) > n })
	if r.e.Ready() {
		t.Fatal("ready while a source is pending")
	}
	otherUp.Store(true)
	eventually(t, "ready", r.e.Ready)
}

// Tokens never leave the engine in an error, the previous one included
// (review finding 4).
func TestQueryErrorsScrubTokens(t *testing.T) {
	r := newOAuthRig(t, oauthSource())
	eventually(t, "ready", r.e.Ready)
	r.clock.Set(t0.Add(46 * time.Minute))
	eventually(t, "renewed", func() bool { return len(r.tokens()) == 2 })
	_, err := r.e.Query(context.Background(), Query{SQL: "SELECT error('leak t1 and t2')"})
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "t1") || strings.Contains(err.Error(), "t2") {
		t.Fatalf("token in error: %q", err.Error())
	}
	var se *SQLError
	if errors.As(err, &se) && (strings.Contains(se.Msg, "t2") || strings.Contains(se.Err.Error(), "t2")) {
		t.Fatalf("token in SQLError: %+v", se)
	}
	if err := r.e.Prepare(context.Background(), "SELECT * FROM t2_missing_table"); err == nil || strings.Contains(err.Error(), "t2") {
		t.Fatalf("Prepare err = %v", err)
	}
}

// A token counts as expired as soon as either the wall clock or the
// monotonic clock says so: the monotonic clock stops while the host is
// suspended, the wall clock can be set back.
func TestBeforeDeadlineUsesWallClockToo(t *testing.T) {
	start := time.Now() // carries a monotonic reading
	deadline := start.Add(time.Hour)
	if !BeforeDeadline(start, deadline) {
		t.Fatal("start is before the deadline")
	}
	// Go cannot build a time whose wall and monotonic readings diverge (as
	// after a suspend); a wall-only reading past the deadline stands for it.
	wallLater := start.Add(2 * time.Hour).Round(0)
	if BeforeDeadline(wallLater, deadline) {
		t.Fatal("wall clock past the deadline must count as expired")
	}
	if BeforeDeadline(start.Add(2*time.Hour), deadline) {
		t.Fatal("monotonic clock past the deadline must count as expired")
	}
}
