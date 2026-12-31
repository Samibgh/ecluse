package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
)

const selectOne = `{"sql":"SELECT 1"}`

// countingEngine counts the calls that reach a real engine.
type countingEngine struct {
	engine.Engine
	calls atomic.Int32
}

func (c *countingEngine) Query(ctx context.Context, q engine.Query) (*engine.Result, error) {
	c.calls.Add(1)
	return c.Engine.Query(ctx, q)
}

func (c *countingEngine) Prepare(ctx context.Context, sql string) error {
	c.calls.Add(1)
	return c.Engine.Prepare(ctx, sql)
}

func (c *countingEngine) Catalog(ctx context.Context) ([]engine.CatalogEntry, error) {
	c.calls.Add(1)
	return c.Engine.Catalog(ctx)
}

func TestAdHocUsesItsOwnEngine(t *testing.T) {
	var dash, adhoc countingEngine
	e := newEnv(t, opts{
		wrap:  func(en engine.Engine) engine.Engine { dash.Engine = en; return &dash },
		adHoc: func(en engine.Engine) engine.Engine { adhoc.Engine = en; return &adhoc },
	})
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", selectOne), 200, "")
	wantStatus(t, e.do(t, "GET", "/api/v1/catalog", e.analyst, "", ""), 200, "")
	if d, a := dash.calls.Load(), adhoc.calls.Load(); d != 0 || a < 3 { // guard, query, catalog
		t.Errorf("after ad hoc requests: dashboards %d calls, ad hoc %d", d, a)
	}
	before := adhoc.calls.Load()
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
	if d, a := dash.calls.Load(), adhoc.calls.Load(); d != 1 || a != before {
		t.Errorf("after an endpoint: dashboards %d calls, ad hoc %d more", d, a-before)
	}
}

func TestAdHocDisabled(t *testing.T) {
	e := newEnv(t, opts{adHoc: func(engine.Engine) engine.Engine { return nil }})
	for _, r := range []struct{ method, path, body string }{{"POST", "/api/v1/query", selectOne}, {"GET", "/api/v1/catalog", ""}} {
		wantStatus(t, e.do(t, r.method, r.path, e.analyst, "", r.body), 403, "adhoc_disabled")
		wantStatus(t, e.do(t, r.method, r.path, e.consumer, "", r.body), 403, "forbidden")
	}
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
}

// busyEngine has no free connection.
type busyEngine struct{ engine.Engine }

func (busyEngine) Query(context.Context, engine.Query) (*engine.Result, error) {
	return nil, engine.ErrBusy
}
func (busyEngine) Catalog(context.Context) ([]engine.CatalogEntry, error) {
	return nil, engine.ErrBusy
}

func TestAdHocBusy(t *testing.T) {
	e := newEnv(t, opts{adHoc: func(en engine.Engine) engine.Engine { return busyEngine{en} }})
	for _, rec := range []*httptest.ResponseRecorder{
		e.do(t, "POST", "/api/v1/query", e.analyst, "", selectOne),
		e.do(t, "GET", "/api/v1/catalog", e.analyst, "", ""),
	} {
		wantStatus(t, rec, 429, "busy")
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Errorf("Retry-After = %q, want 5", got)
		}
	}
}

func TestAdHocNotReadyKeepsDashboards(t *testing.T) {
	e := newEnv(t, opts{adHoc: func(en engine.Engine) engine.Engine { return &fakeEngine{Engine: en, notReady: true} }})
	wantStatus(t, e.do(t, "POST", "/api/v1/query", e.analyst, "", selectOne), 503, "not_ready")
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
	wantStatus(t, e.do(t, "GET", "/readyz", "", "", ""), 200, "")
}

// Two endless ad hoc queries and one that exceeds its memory must not slow
// an endpoint down.
func TestAdHocSaturationKeepsDashboards(t *testing.T) {
	adhoc, err := engine.OpenEmbedded(context.Background(), config.EngineConfig{
		QueryTimeout: time.Minute, MaxConnections: 3, MemoryLimit: "64MB", Threads: 1,
		TempDir: filepath.Join(t.TempDir(), "spill"), MaxTempSize: "1MB",
	}, nil, func(string) (string, error) { return "", errors.New("no secret") }, slog.New(slog.NewTextHandler(io.Discard, nil)),
		engine.Options{Name: "adhoc", QueueWait: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adhoc.Close() })
	e := newEnv(t, opts{adHoc: func(engine.Engine) engine.Engine { return adhoc }})

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	ended := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			_, err := adhoc.Query(ctx, engine.Query{SQL: "SELECT count(*) FROM range(100000000) a(i), range(1000000) b(j) WHERE i*j % 7 = 3"})
			ended <- err
		})
	}
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "",
		`{"sql":"SELECT count(*) FROM (SELECT i, count(*) FROM range(50000000) t(i) GROUP BY i)"}`)
	if rec.Code == 200 {
		t.Error("the memory-hungry query succeeded: the test exercises nothing")
	}
	start := time.Now()
	wantStatus(t, e.do(t, "GET", ventes+"?pays=FR", e.consumer, "", ""), 200, "")
	if d := time.Since(start); d > time.Second {
		t.Errorf("an endpoint took %v next to a saturated ad hoc engine", d)
	}
	select {
	case err := <-ended:
		t.Errorf("an endless query ended early: %v", err)
	default:
	}
}

// The read-only check gets the connection late, another query takes it next:
// the request gives up one queue wait after its start, not two.
func TestAdHocRequestWaitsOnce(t *testing.T) {
	const queueWait = time.Second
	adhoc, err := engine.OpenEmbedded(context.Background(), config.EngineConfig{
		QueryTimeout: time.Minute, MaxConnections: 1, MemoryLimit: "64MB", Threads: 1,
		TempDir: filepath.Join(t.TempDir(), "spill"), MaxTempSize: "1MB",
	}, nil, func(string) (string, error) { return "", errors.New("no secret") }, slog.New(slog.NewTextHandler(io.Discard, nil)),
		engine.Options{Name: "adhoc", QueueWait: queueWait})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adhoc.Close() })
	e := newEnv(t, opts{adHoc: func(engine.Engine) engine.Engine { return adhoc }})

	var wg sync.WaitGroup
	occupy := func() context.CancelFunc {
		ctx, cancel := context.WithCancel(context.Background())
		wg.Go(func() {
			_, _ = adhoc.Query(ctx, engine.Query{SQL: "SELECT count(*) FROM range(100000000) a(i), range(1000000) b(j) WHERE i*j % 7 = 3"})
		})
		return cancel
	}
	first := occupy()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	second := make(chan context.CancelFunc, 1)
	wg.Go(func() {
		time.Sleep(queueWait * 4 / 10) // in the queue behind the request
		second <- occupy()
		time.Sleep(queueWait * 3 / 10)
		first()
	})
	rec := e.do(t, "POST", "/api/v1/query", e.analyst, "", selectOne)
	took := time.Since(start)
	(<-second)()
	wg.Wait()
	wantStatus(t, rec, 429, "busy")
	if took < queueWait*9/10 || took > queueWait*14/10 {
		t.Errorf("gave up after %v, want about %v", took, queueWait)
	}
}
