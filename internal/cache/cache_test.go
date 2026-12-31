package cache

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/engine"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func result(payload string) *engine.Result {
	return &engine.Result{
		Columns: []engine.Column{{Name: "v", Type: "VARCHAR"}},
		Rows:    [][]any{{payload}},
	}
}

// do calls Do with no stale period.
func do(c *Cache, ctx context.Context, key string, ttl time.Duration, fn func(context.Context) (*engine.Result, error)) (*engine.Result, bool, error) {
	o, err := c.Do(ctx, key, Policy{TTL: ttl}, fn)
	return o.Res, o.Cached, err
}

func TestHitAndMiss(t *testing.T) {
	c := New(1<<20, newClock().Now)
	var calls int
	fn := func(context.Context) (*engine.Result, error) { calls++; return result("x"), nil }

	r1, cached, err := do(c, context.Background(), "k", time.Minute, fn)
	if err != nil || cached {
		t.Fatalf("first call: cached=%v err=%v", cached, err)
	}
	r2, cached, err := do(c, context.Background(), "k", time.Minute, fn)
	if err != nil || !cached {
		t.Fatalf("second call: cached=%v err=%v", cached, err)
	}
	if calls != 1 {
		t.Fatalf("fn called %d times, want 1", calls)
	}
	if r1 != r2 {
		t.Fatal("expected the same shared result")
	}
	hits, misses, bytes := c.Stats()
	if hits != 1 || misses != 1 || bytes <= 0 {
		t.Fatalf("stats = %d/%d/%d", hits, misses, bytes)
	}
}

func TestTTLExpiry(t *testing.T) {
	clk := newClock()
	c := New(1<<20, clk.Now)
	var calls int
	fn := func(context.Context) (*engine.Result, error) { calls++; return result("x"), nil }

	_, _, _ = do(c, context.Background(), "k", time.Minute, fn)
	clk.Advance(time.Minute + time.Second)
	_, cached, _ := do(c, context.Background(), "k", time.Minute, fn)
	if cached || calls != 2 {
		t.Fatalf("cached=%v calls=%d, want recompute", cached, calls)
	}
}

func TestEvictionBySize(t *testing.T) {
	size := entrySize(result("x"))
	c := New(size*4, newClock().Now) // each entry is within maxBytes/4; four fit
	var calls int
	fn := func(context.Context) (*engine.Result, error) { calls++; return result("x"), nil }

	for _, k := range []string{"a", "b", "c", "d", "e"} {
		_, _, _ = do(c, context.Background(), k, time.Hour, fn)
	}
	if _, _, bytes := c.Stats(); bytes > size*4 {
		t.Fatalf("bytes %d exceed max %d", bytes, size*4)
	}
	before := calls
	if _, cached, _ := do(c, context.Background(), "a", time.Hour, fn); cached {
		t.Fatal("oldest key should have been evicted")
	}
	if calls != before+1 {
		t.Fatal("evicted key should recompute")
	}
	if _, cached, _ := do(c, context.Background(), "e", time.Hour, fn); !cached {
		t.Fatal("newest key should still be cached")
	}
}

func TestEvictionIsLRU(t *testing.T) {
	size := entrySize(result("x"))
	c := New(size*4, newClock().Now)
	fn := func(context.Context) (*engine.Result, error) { return result("x"), nil }

	for _, k := range []string{"a", "b", "c", "d"} {
		_, _, _ = do(c, context.Background(), k, time.Hour, fn)
	}
	_, _, _ = do(c, context.Background(), "a", time.Hour, fn) // touch a
	_, _, _ = do(c, context.Background(), "e", time.Hour, fn) // evicts b
	if _, cached, _ := do(c, context.Background(), "a", time.Hour, fn); !cached {
		t.Fatal("recently used key a should survive")
	}
	if _, cached, _ := do(c, context.Background(), "b", time.Hour, fn); cached {
		t.Fatal("least recently used key b should be evicted")
	}
}

func TestErrorsNotCached(t *testing.T) {
	c := New(1<<20, newClock().Now)
	var calls int
	boom := errors.New("boom")
	fn := func(context.Context) (*engine.Result, error) { calls++; return nil, boom }

	for i := 0; i < 2; i++ {
		if _, cached, err := do(c, context.Background(), "k", time.Minute, fn); !errors.Is(err, boom) || cached {
			t.Fatalf("cached=%v err=%v", cached, err)
		}
	}
	if calls != 2 {
		t.Fatalf("fn called %d times, want 2", calls)
	}
}

func TestDoCollapsesConcurrentCalls(t *testing.T) {
	c := New(1<<20, newClock().Now)
	var calls atomic.Int32
	fn := func(context.Context) (*engine.Result, error) {
		calls.Add(1)
		time.Sleep(100 * time.Millisecond)
		return result("x"), nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := do(c, context.Background(), "k", time.Minute, fn); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("fn called %d times, want 1", n)
	}
}

func TestKeyOrderIndependent(t *testing.T) {
	a := Key("e", "v1", url.Values{"pays": {"FR"}, "depuis": {"X"}})
	b := Key("e", "v1", url.Values{"depuis": {"X"}, "pays": {"FR"}})
	if a != b || a != "e@v1?depuis=X&pays=FR" {
		t.Fatalf("keys: %q %q", a, b)
	}
	if k := Key("e", "v1", nil); k != "e@v1" {
		t.Fatalf("empty key = %q", k)
	}
}

func TestCancelledCallerDoesNotFailOthers(t *testing.T) {
	c := New(1<<20, newClock().Now)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	fn := func(context.Context) (*engine.Result, error) {
		once.Do(func() { close(started) })
		<-release
		return result("x"), nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, _, err := do(c, ctx1, "k", time.Minute, fn)
		err1 <- err
	}()
	<-started

	type out struct {
		res *engine.Result
		err error
	}
	other := make(chan out, 1)
	go func() {
		r, _, err := do(c, context.Background(), "k", time.Minute, fn)
		other <- out{r, err}
	}()
	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v", err)
	}
	close(release)
	o := <-other
	if o.err != nil || o.res == nil {
		t.Fatalf("other caller: %+v", o)
	}
}

func TestTooBigEntryNotStored(t *testing.T) {
	c := New(entrySize(result("x"))*4-1, newClock().Now)
	var calls int
	fn := func(context.Context) (*engine.Result, error) { calls++; return result("x"), nil }

	_, _, _ = do(c, context.Background(), "k", time.Hour, fn)
	if _, cached, _ := do(c, context.Background(), "k", time.Hour, fn); cached || calls != 2 {
		t.Fatalf("cached=%v calls=%d", cached, calls)
	}
	if _, _, b := c.Stats(); b != 0 {
		t.Fatalf("bytes = %d", b)
	}
}

func TestNotStored(t *testing.T) {
	for name, tc := range map[string]struct {
		max int64
		ttl time.Duration
	}{
		"ttl zero":       {1 << 20, 0},
		"negative ttl":   {1 << 20, -time.Second},
		"cache disabled": {0, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			c := New(tc.max, newClock().Now)
			var calls int
			fn := func(context.Context) (*engine.Result, error) { calls++; return result("x"), nil }
			_, _, _ = do(c, context.Background(), "k", tc.ttl, fn)
			if _, cached, _ := do(c, context.Background(), "k", tc.ttl, fn); cached || calls != 2 {
				t.Fatalf("cached=%v calls=%d", cached, calls)
			}
		})
	}
}

func TestPanicBecomesError(t *testing.T) {
	c := New(1<<20, newClock().Now)
	release := make(chan struct{})
	fn := func(context.Context) (*engine.Result, error) {
		<-release
		panic("kaboom")
	}

	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() {
			_, _, err := do(c, context.Background(), "k", time.Minute, fn)
			errs <- err
		}()
	}
	time.Sleep(20 * time.Millisecond) // let callers join; correctness does not depend on it
	close(release)
	for i := 0; i < 3; i++ {
		if err := <-errs; err == nil {
			t.Fatal("expected an error from the panicking computation")
		}
	}

	var calls int
	res, cached, err := do(c, context.Background(), "k", time.Minute, func(context.Context) (*engine.Result, error) {
		calls++
		return result("x"), nil
	})
	if err != nil || cached || res == nil || calls != 1 {
		t.Fatalf("after panic: res=%v cached=%v err=%v calls=%d", res, cached, err, calls)
	}
}

func TestBytesAccounting(t *testing.T) {
	clk := newClock()
	c := New(1<<20, clk.Now)
	fn := func(context.Context) (*engine.Result, error) { return result("x"), nil }
	size := entrySize(result("x"))

	_, _, _ = do(c, context.Background(), "k", time.Minute, fn)
	if _, _, b := c.Stats(); b != size {
		t.Fatalf("bytes = %d, want %d", b, size)
	}
	c.store("k", result("x"), Policy{TTL: time.Minute}) // replacement
	if _, _, b := c.Stats(); b != size {
		t.Fatalf("bytes after replace = %d, want %d", b, size)
	}
	clk.Advance(time.Hour)
	_, _, _ = do(c, context.Background(), "other", 0, fn) // ttl 0: not stored
	_, _, _ = do(c, context.Background(), "k", 0, fn)     // expired entry dropped on access
	if _, _, b := c.Stats(); b != 0 {
		t.Fatalf("bytes after expiry = %d, want 0", b)
	}
}
