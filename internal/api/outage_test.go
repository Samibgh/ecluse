package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/engine"
)

const oneRegion = ventes + "?pays=FR" // cached 10 minutes

// outageRig is a server whose engine can be lost, with a settable clock.
type outageRig struct {
	*env
	mu  sync.Mutex
	now time.Time
	h   engine.Health
	// queryErr fails the queries of a ready engine.
	queryErr error
}

type outageEngine struct {
	engine.Engine
	r *outageRig
}

func (o outageEngine) Health() engine.Health { o.r.mu.Lock(); defer o.r.mu.Unlock(); return o.r.h }
func (o outageEngine) Ready() bool           { return o.Health().Ready }
func (o outageEngine) Query(ctx context.Context, q engine.Query) (*engine.Result, error) {
	if h := o.Health(); !h.Ready {
		return nil, &engine.NotReadyError{Cause: h.Cause}
	}
	o.r.mu.Lock()
	err := o.r.queryErr
	o.r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return o.Engine.Query(ctx, q)
}

func newOutageRig(t *testing.T, maxStale time.Duration) *outageRig {
	t.Helper()
	r := &outageRig{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), h: engine.Health{Ready: true, EverReady: true}}
	r.env = newEnv(t, opts{
		maxStale: maxStale,
		now:      func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now },
		wrap:     func(en engine.Engine) engine.Engine { return outageEngine{en, r} },
	})
	wantStatus(t, r.do(t, "GET", oneRegion, r.consumer, "", ""), 200, "") // fills the cache
	return r
}

// lose makes the engine not ready, d after now.
func (r *outageRig) lose(d time.Duration, cause engine.Failure) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
	r.h = engine.Health{EverReady: true, Cause: cause, Since: r.now}
}

func (r *outageRig) advance(d time.Duration) { r.mu.Lock(); r.now = r.now.Add(d); r.mu.Unlock() }

type metaBody struct {
	Meta struct {
		Cached     *bool  `json:"cached"`
		Stale      *bool  `json:"stale"`
		AgeSeconds *int64 `json:"age_seconds"`
	} `json:"meta"`
}

func (r *outageRig) meta(t *testing.T) (cached, stale bool, age int64) {
	t.Helper()
	rec := r.do(t, "GET", oneRegion, r.consumer, "", "")
	wantStatus(t, rec, 200, "")
	var b metaBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.Meta.Cached == nil || b.Meta.Stale == nil || b.Meta.AgeSeconds == nil {
		t.Fatalf("meta incomplete: %s (%v)", rec.Body, err)
	}
	return *b.Meta.Cached, *b.Meta.Stale, *b.Meta.AgeSeconds
}

func TestValidCacheServedWhenNotReady(t *testing.T) {
	for _, cause := range []engine.Failure{engine.FailureUnavailable, engine.FailureOther} {
		r := newOutageRig(t, 0)
		r.lose(5*time.Minute, cause)
		if cached, stale, age := r.meta(t); !cached || stale || age != 300 {
			t.Errorf("%v: cached=%v stale=%v age=%d", cause, cached, stale, age)
		}
	}
}

func TestDeniedBlocksCache(t *testing.T) {
	for _, d := range []time.Duration{time.Minute, 20 * time.Minute} {
		r := newOutageRig(t, time.Hour)
		r.lose(d, engine.FailureDenied)
		wantStatus(t, r.do(t, "GET", oneRegion, r.consumer, "", ""), 503, "not_ready")
	}
}

func TestUnknownCauseBlocksStale(t *testing.T) {
	r := newOutageRig(t, time.Hour)
	r.lose(20*time.Minute, engine.FailureOther)
	wantStatus(t, r.do(t, "GET", oneRegion, r.consumer, "", ""), 503, "not_ready")
}

func TestRoleAndParamsCheckedBeforeCache(t *testing.T) {
	r := newOutageRig(t, time.Hour)
	const analystOnly = "/api/v1/endpoints/analyst_only"
	wantStatus(t, r.do(t, "GET", analystOnly, r.analyst, "", ""), 200, "")
	r.lose(time.Second, engine.FailureUnavailable)
	wantStatus(t, r.do(t, "GET", analystOnly, r.analyst, "", ""), 200, "")
	wantStatus(t, r.do(t, "GET", analystOnly, r.consumer, "", ""), 403, "forbidden")
	wantStatus(t, r.do(t, "GET", analystOnly, "", "", ""), 401, "unauthorized")
	wantStatus(t, r.do(t, "GET", ventes, r.consumer, "", ""), 400, "bad_param")
	wantStatus(t, r.do(t, "GET", "/api/v1/endpoints/inconnu", r.consumer, "", ""), 404, "not_found")
}

func TestStaleIsMarked(t *testing.T) {
	r := newOutageRig(t, time.Hour)
	r.lose(20*time.Minute, engine.FailureUnavailable)
	if cached, stale, age := r.meta(t); !cached || !stale || age != 1200 {
		t.Errorf("cached=%v stale=%v age=%d", cached, stale, age)
	}
	for _, accept := range []string{mimeCSV, mimeArrow} {
		rec := r.do(t, "GET", oneRegion, r.consumer, accept, "")
		wantStatus(t, rec, 200, "")
		if h := rec.Header(); h.Get("X-Ecluse-Stale") != "true" || h.Get("X-Ecluse-Age-Seconds") != "1200" {
			t.Errorf("%s: headers %v", accept, h)
		}
	}
	qs, err := r.st.ListQueries(context.Background(), "", 1)
	if err != nil || len(qs) != 1 || !qs[0].Stale || qs[0].Status != "ok" {
		t.Errorf("history: %+v, %v", qs, err)
	}
	if body := r.do(t, "GET", "/metrics", "", "", "").Body.String(); !strings.Contains(body, "ecluse_cache_hits_total 0\n") {
		t.Error("a stale answer counts as a cache hit")
	} else if !strings.Contains(body, "ecluse_cache_stale_total 3\n") {
		t.Error("ecluse_cache_stale_total does not count the three stale answers")
	}
}

func TestStaleDisabledByDefault(t *testing.T) {
	r := newOutageRig(t, 0)
	r.lose(20*time.Minute, engine.FailureUnavailable)
	wantStatus(t, r.do(t, "GET", oneRegion, r.consumer, "", ""), 503, "not_ready")
}

func TestReadyz(t *testing.T) {
	check := func(name string, r *outageRig, status int, want string) {
		t.Helper()
		rec := r.do(t, "GET", "/readyz", "", "", "")
		if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, status, want)
		}
	}
	r := newOutageRig(t, time.Hour)
	check("ready", r, 200, `"ready"`)
	r.lose(time.Minute, engine.FailureUnavailable)
	check("just lost", r, 200, `"degraded"`)
	r.advance(time.Hour - time.Second)
	check("before the limit", r, 200, `"degraded"`)
	r.advance(time.Second)
	check("at the limit", r, 503, "not_ready")

	for _, cause := range []engine.Failure{engine.FailureDenied, engine.FailureOther} {
		r = newOutageRig(t, time.Hour)
		r.lose(time.Minute, cause)
		check(cause.String(), r, 503, "not_ready")
	}
	r = newOutageRig(t, 0)
	r.lose(time.Minute, engine.FailureUnavailable)
	check("max_stale 0", r, 503, "not_ready")
	r = newOutageRig(t, time.Hour)
	r.lose(0, engine.FailureUnavailable)
	r.h.EverReady, r.h.Since = false, time.Time{}
	check("never ready", r, 503, "not_ready")
}

// Ready with the old token, but its renewal is refused, and queries fail.
func TestNoStaleWhileRenewalIsRefused(t *testing.T) {
	r := newOutageRig(t, time.Hour)
	r.lose(20*time.Minute, engine.FailureUnavailable)
	r.meta(t) // stale is served
	r.mu.Lock()
	r.h = engine.Health{Ready: true, EverReady: true, Cause: engine.FailureDenied}
	r.queryErr = engine.ErrTimeout
	r.mu.Unlock()
	wantStatus(t, r.do(t, "GET", oneRegion, r.consumer, "", ""), 504, "timeout")
}

// Ad hoc SQL met a refusal on a table: the endpoints' results that come from
// it are forgotten.
func TestAdHocRefusalForgetsResults(t *testing.T) {
	e := newEnv(t, opts{sources: []string{"uc"}, adHoc: func(en engine.Engine) engine.Engine {
		return &fakeEngine{Engine: en, userErr: &engine.NotReadyError{Cause: engine.FailureDenied}}
	}})
	calls := 0
	get := func() {
		p := cache.Policy{TTL: time.Hour, Tables: []string{"uc.s.t"}}
		if _, err := e.cache.Do(context.Background(), "x@1", p, func(context.Context) (*engine.Result, error) {
			calls++
			return &engine.Result{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	get()
	e.do(t, "POST", "/api/v1/query", e.analyst, "", `{"sql":"SELECT * FROM uc.s.t"}`)
	get()
	if calls != 2 {
		t.Errorf("the result survived the refusal (%d computations)", calls)
	}
}
