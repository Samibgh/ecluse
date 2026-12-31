// Package api exposes the HTTP API of Écluse: endpoint execution, ad hoc SQL
// and catalog browsing, with JSON, CSV and Arrow output.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/doctor"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
)

// Deps are the collaborators of the API server.
type Deps struct {
	Cfg    *config.Config
	Engine engine.Engine // serves the published endpoints
	AdHoc  engine.Engine // serves ad hoc SQL and the catalog; nil when turned off
	// Databricks runs the endpoints whose header says so; nil: none.
	Databricks DatabricksRunner
	Registry   *endpoints.Registry
	Cache      *cache.Cache
	Store      store.Store
	Auth       *auth.Authenticator
	Log        *slog.Logger
	Metrics    *Metrics         // optional
	Now        func() time.Time // optional: time.Now
	// Doctor runs the installation checks for the admin Diagnostic page
	// (optional: nil shows the page as unavailable).
	Doctor func(ctx context.Context) doctor.Report
}

// DatabricksRunner runs a statement on a SQL warehouse (dbxsql.Client).
type DatabricksRunner interface {
	Query(ctx context.Context, st dbxsql.Statement) (*engine.Result, error)
}

// Server is the HTTP handler of the API.
type Server struct {
	d   Deps
	mux *http.ServeMux

	reloadMu sync.Mutex // serialises admin reloads
}

// NewServer registers the API routes.
func NewServer(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Server{d: d, mux: http.NewServeMux()}
	s.route("GET /api/v1/endpoints", nil, auth.RoleConsumer, s.listEndpoints)
	s.route("GET /api/v1/openapi.json", nil, auth.RoleConsumer, s.openAPI)
	// The role of these two is checked by the handler, which records denials.
	// An endpoint may answer from the cache while the engine is not ready.
	s.route("GET /api/v1/endpoints/{name}", nil, "", s.executeEndpoint)
	s.route("POST /api/v1/query", d.AdHoc, "", s.adHocQuery)
	s.route("GET /api/v1/catalog", d.AdHoc, auth.RoleAnalyst, s.catalog)
	s.adminRoutes()
	s.observabilityRoutes()
	return s
}

// Mount registers h for pattern on the server's mux (used for the UI and
// admin routes). Mounted handlers do their own authentication.
func (s *Server) Mount(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// ServeHTTP implements http.Handler and records request metrics.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		// API responses carry data and credentials: never sniffed, never cached.
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
	}
	s.serveRecovered(rec, r)
	if m := s.d.Metrics; m != nil {
		route := r.Pattern // set by the mux on the request it serves
		if route == "" {
			route = "unmatched"
		}
		m.requests.WithLabelValues(route, itoa(rec.status)).Inc()
		m.duration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	}
}

// serveRecovered runs the mux and turns a handler panic into a logged 500.
// The panic value and stack go through the server logger (which redacts
// secrets), never through net/http's own logging.
func (s *Server) serveRecovered(rec *statusRecorder, r *http.Request) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		if v == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
			panic(v)
		}
		if s.d.Log != nil {
			s.d.Log.Error("handler panic", "panic", fmt.Sprint(v), "method", r.Method, "path", r.URL.Path,
				"stack", string(debug.Stack()))
		}
		if rec.wrote {
			// Part of the response is already out: abort the connection so a
			// truncated body cannot pass for a complete one.
			panic(http.ErrAbortHandler)
		}
		WriteError(rec, http.StatusInternalServerError, "internal", "internal error")
	}()
	s.mux.ServeHTTP(rec, r)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController and MaxBytesReader reach the real writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

type handlerFunc func(w http.ResponseWriter, r *http.Request, p auth.Principal)

// route registers an authenticated handler. Order: authenticate (401), then
// readiness of the engine the route depends on (503; nil: none), then the
// minimum role when role is not empty (403), then the handler.
func (s *Server) route(pattern string, needs engine.Engine, role string, h handlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		p, err := s.d.Auth.Authenticate(r)
		if err != nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if needs != nil && !needs.Ready() {
			WriteError(w, http.StatusServiceUnavailable, "not_ready", "data sources are not attached yet")
			return
		}
		if role != "" && !p.Has(role) {
			WriteError(w, http.StatusForbidden, "forbidden", "insufficient role")
			return
		}
		h(w, r, p)
	})
}

// WriteError writes the standard JSON error body.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", mimeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", mimeJSON)
	_ = json.NewEncoder(w).Encode(v)
}

// redact removes every configured secret value from s.
func (s *Server) redact(msg string) string {
	for _, sec := range s.d.Cfg.SecretValues() {
		msg = strings.ReplaceAll(msg, sec, "[redacted]")
	}
	return msg
}

// Metrics holds the Prometheus collectors of the API.
type Metrics struct {
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	CacheHits   prometheus.Counter
	CacheMisses prometheus.Counter
	CacheStale  prometheus.Counter
	renewals    *prometheus.CounterVec
	dbxQueries  *prometheus.CounterVec
	dbxDuration prometheus.Histogram
	reg         *prometheus.Registry
}

// NewMetrics registers the API collectors on reg.
func NewMetrics(reg *prometheus.Registry) *Metrics {
	m := &Metrics{
		reg: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ecluse_requests_total", Help: "HTTP requests by route pattern and status.",
		}, []string{"route", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "ecluse_request_duration_seconds", Help: "HTTP request duration by route pattern.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route"}),
		CacheHits:   prometheus.NewCounter(prometheus.CounterOpts{Name: "ecluse_cache_hits_total", Help: "Endpoint executions served from cache."}),
		CacheMisses: prometheus.NewCounter(prometheus.CounterOpts{Name: "ecluse_cache_misses_total", Help: "Endpoint executions not served from a valid cached result."}),
		CacheStale:  prometheus.NewCounter(prometheus.CounterOpts{Name: "ecluse_cache_stale_total", Help: "Endpoint executions answered with a result past its TTL, the source being unavailable."}),
		renewals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ecluse_engine_renewals_total", Help: "Token renewals by engine and result.",
		}, []string{"engine", "result"}),
		dbxQueries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ecluse_databricks_queries_total", Help: "Queries sent to the SQL warehouse by result.",
		}, []string{"result"}),
		dbxDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "ecluse_databricks_query_duration_seconds", Help: "Duration of the queries sent to the SQL warehouse, its start included.",
			Buckets: []float64{.25, .5, 1, 2.5, 5, 10, 20, 30, 50, 70},
		}),
	}
	reg.MustRegister(m.requests, m.duration, m.CacheHits, m.CacheMisses, m.CacheStale, m.renewals, m.dbxQueries, m.dbxDuration)
	return m
}

// Names of the two engines in metrics and logs.
const (
	EngineDashboards = "dashboards"
	EngineAdHoc      = "adhoc"
)

// Renewal counts one attempt to renew the tokens of an engine.
func (m *Metrics) Renewal(engineName string, ok bool) {
	result := "error"
	if ok {
		result = "ok"
	}
	m.renewals.WithLabelValues(engineName, result).Inc()
}

// Databricks records one query of the SQL warehouse (dbxsql.Options.Observe).
func (m *Metrics) Databricks(result string, d time.Duration) {
	m.dbxQueries.WithLabelValues(result).Inc()
	m.dbxDuration.Observe(d.Seconds())
}

// watchEngine exposes the state of an engine, read at scrape time.
func (s *Server) watchEngine(name string, e engine.Engine) {
	m, labels := s.d.Metrics, prometheus.Labels{"engine": name}
	for _, result := range []string{"ok", "error"} {
		m.renewals.WithLabelValues(name, result) // expose the series from the start
	}
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ecluse_engine_ready", Help: "1 when the engine can query its sources.", ConstLabels: labels,
	}, func() float64 {
		if e.Ready() {
			return 1
		}
		return 0
	}), prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ecluse_duckdb_memory_bytes", Help: "Memory used by DuckDB, read at scrape time.", ConstLabels: labels,
	}, func() float64 { return s.duckdbMemory(e) }))
}
