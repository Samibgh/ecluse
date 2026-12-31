package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/engine"
)

var (
	errDown   error = &engine.NotReadyError{Cause: engine.FailureUnavailable}
	errDenied error = &engine.NotReadyError{Cause: engine.FailureDenied}
)

// staleRig is a cache holding "old" for one key, and a source that can fail.
type staleRig struct {
	c     *Cache
	clk   *fakeClock
	calls atomic.Int32
	err   error // returned by the source when set
	slow  time.Duration
}

var hourStale = Policy{TTL: time.Minute, MaxStale: time.Hour}

func newStaleRig(t *testing.T, p Policy) *staleRig {
	t.Helper()
	r := &staleRig{clk: newClock()}
	r.c = New(1<<20, r.clk.Now)
	if _, err := r.c.Do(context.Background(), "k", p, func(context.Context) (*engine.Result, error) { return result("old"), nil }); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *staleRig) do(p Policy) (Outcome, error) {
	return r.c.Do(context.Background(), "k", p, func(context.Context) (*engine.Result, error) {
		r.calls.Add(1)
		time.Sleep(r.slow)
		if r.err != nil {
			return nil, r.err
		}
		return result("new"), nil
	})
}

func TestStaleOnUnavailable(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err = errDown
	r.clk.Advance(2 * time.Minute)
	o, err := r.do(hourStale)
	if err != nil || !o.Stale || !o.Cached || o.Age != 2*time.Minute || o.Res.Rows[0][0] != "old" {
		t.Fatalf("outcome %+v, %v", o, err)
	}
	if hits, misses, _ := r.c.Stats(); hits != 0 || misses != 2 {
		t.Errorf("stats: %d hits, %d misses; a stale answer is a miss", hits, misses)
	}
}

func TestNoStaleOnDeniedOrOther(t *testing.T) {
	for name, e := range map[string]error{"denied": errDenied, "other": errors.New("Binder Error")} {
		t.Run(name, func(t *testing.T) {
			r := newStaleRig(t, hourStale)
			r.err = e
			r.clk.Advance(2 * time.Minute)
			if o, err := r.do(hourStale); !errors.Is(err, e) || o.Res != nil {
				t.Fatalf("outcome %+v, %v", o, err)
			}
		})
	}
}

// Once the source has refused access, an outage must not bring the data back.
func TestDeniedForgetsTheResult(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.clk.Advance(2 * time.Minute)
	r.err = errDenied
	_, _ = r.do(hourStale)
	r.err = errDown
	if o, err := r.do(hourStale); err == nil {
		t.Fatalf("served after a refusal: %+v", o)
	}
	if _, _, b := r.c.Stats(); b != 0 {
		t.Errorf("bytes = %d", b)
	}
}

func TestStaleBackoff(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err = errDown
	r.clk.Advance(2 * time.Minute)
	for i := range 10 {
		if o, err := r.do(hourStale); err != nil || !o.Stale {
			t.Fatalf("call %d: %+v, %v", i, o, err)
		}
		if i < 9 {
			r.clk.Advance(29 * time.Second / 9)
		}
	}
	if n := r.calls.Load(); n != 1 {
		t.Errorf("source called %d times in 29 s, want 1", n)
	}
	r.clk.Advance(2 * time.Second)
	if _, err := r.do(hourStale); err != nil || r.calls.Load() != 2 {
		t.Errorf("after 31 s: %d calls, %v", r.calls.Load(), err)
	}
}

func TestStaleLimit(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err = errDown
	r.clk.Advance(61*time.Minute - time.Second)
	if o, err := r.do(hourStale); err != nil || !o.Stale {
		t.Fatalf("just before the limit: %+v, %v", o, err)
	}
	r.clk.Advance(time.Second) // within the 30 s of direct stale answers
	if o, err := r.do(hourStale); !errors.Is(err, errDown) {
		t.Fatalf("at the limit: %+v, %v", o, err)
	}
	if _, _, b := r.c.Stats(); b != 0 {
		t.Errorf("bytes = %d, want 0", b)
	}
}

// The source may take long to fail: the limit counts when the answer is made.
func TestStaleLimitPassedDuringTheAttempt(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.clk.Advance(61*time.Minute - time.Second)
	_, err := r.c.Do(context.Background(), "k", hourStale, func(context.Context) (*engine.Result, error) {
		r.clk.Advance(10 * time.Second)
		return nil, errDown
	})
	if !errors.Is(err, errDown) {
		t.Fatalf("err = %v", err)
	}
}

func TestStaleThenRecovery(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err = errDown
	r.clk.Advance(2 * time.Minute)
	_, _ = r.do(hourStale)
	r.err = nil
	r.clk.Advance(31 * time.Second)
	if o, err := r.do(hourStale); err != nil || o.Stale || o.Cached || o.Res.Rows[0][0] != "new" {
		t.Fatalf("after recovery: %+v, %v", o, err)
	}
	if o, err := r.do(hourStale); err != nil || o.Stale || !o.Cached || o.Age != 0 {
		t.Fatalf("then: %+v, %v", o, err)
	}
}

func TestStaleConcurrentCallers(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err, r.slow = errDown, 100*time.Millisecond
	r.clk.Advance(2 * time.Minute)
	var wg sync.WaitGroup
	var stale atomic.Int32
	for range 20 {
		wg.Go(func() {
			if o, err := r.do(hourStale); err == nil && o.Stale {
				stale.Add(1)
			}
		})
	}
	wg.Wait()
	if r.calls.Load() != 1 || stale.Load() != 20 {
		t.Errorf("%d executions, %d stale answers; want 1 and 20", r.calls.Load(), stale.Load())
	}
}

func TestMaxStaleZeroKeepsTTLBehaviour(t *testing.T) {
	p := Policy{TTL: time.Minute}
	r := newStaleRig(t, p)
	r.err = errDown
	r.clk.Advance(time.Minute)
	if _, err := r.do(p); !errors.Is(err, errDown) {
		t.Fatalf("err = %v", err)
	}
	if _, _, b := r.c.Stats(); b != 0 {
		t.Errorf("bytes = %d, want 0", b)
	}
}

// A newer result too big to be stored must not leave the older one behind.
func TestTooBigResultReplacesStale(t *testing.T) {
	size := entrySize(result("old"))
	clk := newClock()
	c := New(size*4, clk.Now)
	ret := func(res *engine.Result, err error) func(context.Context) (*engine.Result, error) {
		return func(context.Context) (*engine.Result, error) { return res, err }
	}
	_, _ = c.Do(context.Background(), "k", hourStale, ret(result("old"), nil))
	clk.Advance(2 * time.Minute)
	_, _ = c.Do(context.Background(), "k", hourStale, ret(result("much bigger than before"), nil))
	if o, err := c.Do(context.Background(), "k", hourStale, ret(nil, errDown)); err == nil {
		t.Fatalf("an older result came back: %+v", o)
	}
}

// A refusal concerns the endpoint, not only the parameters that met it.
func TestDeniedForgetsTheWholeEndpoint(t *testing.T) {
	clk := newClock()
	c := New(1<<20, clk.Now)
	do := func(key string, err error) (Outcome, error) {
		return c.Do(context.Background(), key, hourStale, func(context.Context) (*engine.Result, error) {
			if err != nil {
				return nil, err
			}
			return result("old"), nil
		})
	}
	fr, de, other := Key("ventes", "v1", map[string][]string{"pays": {"FR"}}), Key("ventes", "v1", map[string][]string{"pays": {"DE"}}), Key("ventes_2", "v1", nil)
	for _, k := range []string{fr, de, other} {
		_, _ = do(k, nil)
	}
	clk.Advance(2 * time.Minute)
	_, _ = do(fr, errDenied)
	if o, err := do(de, errDown); err == nil {
		t.Errorf("served for other parameters after a refusal: %+v", o)
	}
	if o, err := do(other, errDown); err != nil || !o.Stale {
		t.Errorf("another endpoint lost its result: %+v, %v", o, err)
	}
}

// The caller can forbid stale answers for a call, whatever was stored.
func TestCallerForbidsStale(t *testing.T) {
	r := newStaleRig(t, hourStale)
	r.err = errDown
	r.clk.Advance(2 * time.Minute)
	if o, err := r.do(hourStale); err != nil || !o.Stale {
		t.Fatalf("%+v, %v", o, err)
	}
	if o, err := r.do(Policy{TTL: time.Minute}); err == nil {
		t.Errorf("stale served: %+v", o)
	}
}

// Endpoints reading a table that was refused lose their results too.
func TestDeniedForgetsEndpointsOnTheSameTable(t *testing.T) {
	clk := newClock()
	c := New(1<<20, clk.Now)
	do := func(key string, err error, tables ...string) (Outcome, error) {
		p := hourStale
		p.Tables = tables
		return c.Do(context.Background(), key, p, func(context.Context) (*engine.Result, error) {
			if err != nil {
				return nil, err
			}
			return result("old"), nil
		})
	}
	_, _ = do("a@1", nil, "uc.s.t", "uc.s.u")
	_, _ = do("b@1", nil, "uc.s.u")
	_, _ = do("c@1", nil, "uc.s.v")
	_, _ = do("d@1", nil, "uc.s.v")
	clk.Advance(2 * time.Minute)
	_, _ = do("a@1", errDenied, "uc.s.t", "uc.s.u")
	if o, err := do("b@1", errDown, "uc.s.u"); err == nil {
		t.Errorf("same table, still served: %+v", o)
	}
	if o, err := do("c@1", errDown, "uc.s.v"); err != nil || !o.Stale {
		t.Errorf("other table, lost: %+v, %v", o, err)
	}
	c.Forget([]string{"uc.s.v"})
	if o, err := do("d@1", errDown, "uc.s.v"); err == nil {
		t.Errorf("served after Forget: %+v", o)
	}
}
