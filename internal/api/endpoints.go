package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/sqlguard"
	"github.com/Samibgh/ecluse/internal/store"
)

// statusClientClosed is the conventional (nginx) status for a client that
// disconnected before the response; it only feeds metrics.
const statusClientClosed = 499

func itoa(n int) string { return strconv.Itoa(n) }

// attempt tracks one endpoint or ad hoc execution so that it is recorded in
// the query history whatever the outcome.
type attempt struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	p      auth.Principal
	kind   string
	target string
	start  time.Time
	status string
	rows   int
	cached bool
	stale  bool
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request, p auth.Principal, kind, target string) *attempt {
	return &attempt{s: s, w: w, r: r, p: p, kind: kind, target: target, start: time.Now(), status: "error"}
}

func (a *attempt) elapsedMs() int64 { return time.Since(a.start).Milliseconds() }

// finish records the attempt; a failure to record is logged only.
func (a *attempt) finish() {
	err := a.s.d.Store.RecordQuery(context.WithoutCancel(a.r.Context()), store.QueryLog{
		At: a.start, Subject: a.p.Subject, Kind: a.kind, Target: a.target,
		Status: a.status, DurationMs: a.elapsedMs(), Rows: a.rows, Cached: a.cached, Stale: a.stale,
	})
	if err != nil {
		a.s.d.Log.Error("record query", "err", a.s.redact(err.Error()))
	}
}

// reply writes an error and sets the history status from the HTTP status.
func (a *attempt) reply(w http.ResponseWriter, status int, code, msg string) {
	switch status {
	case http.StatusForbidden:
		a.status = "denied"
	case http.StatusGatewayTimeout:
		a.status = "timeout"
	default:
		a.status = "error"
	}
	WriteError(w, status, code, msg)
}

// write sends the result; an encoding failure is logged and recorded as an error.
func (a *attempt) write(w http.ResponseWriter, r *http.Request, res *engine.Result, m Meta) {
	if err := writeResult(w, r, res, m); err != nil {
		a.s.d.Log.Error("encode result", "err", a.s.redact(err.Error()), "kind", a.kind, "target", a.target)
		a.status = "error"
		return
	}
	a.status = "ok"
}

// fail maps err to its HTTP error. Unexpected errors become a generic 500
// whose detail is logged after redaction.
func (a *attempt) fail(w http.ResponseWriter, err error) {
	var pe *endpoints.ParamError
	var se *engine.SQLError
	var de *dbxsql.Error
	switch {
	case errors.As(err, &pe):
		a.reply(w, http.StatusBadRequest, "bad_param", pe.Error())
	case errors.Is(err, sqlguard.ErrNotReadOnly):
		a.reply(w, http.StatusBadRequest, "not_read_only", err.Error())
	case errors.Is(err, context.Canceled):
		// The client is gone: no body, no error log.
		a.status = "error"
		a.s.d.Log.Debug("request cancelled by client", "kind", a.kind, "target", a.target)
		a.w.WriteHeader(statusClientClosed)
	case errors.Is(err, dbxsql.ErrTooLarge):
		a.reply(w, http.StatusUnprocessableEntity, "too_many_rows", "result is too large: Databricks returns about 6 MB at most")
	case errors.Is(err, engine.ErrTooManyRows):
		a.reply(w, http.StatusUnprocessableEntity, "too_many_rows", "result exceeds the row limit")
	case errors.Is(err, engine.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		a.reply(w, http.StatusGatewayTimeout, "timeout", "query timed out")
	case errors.Is(err, engine.ErrBusy):
		w.Header().Set("Retry-After", "5")
		a.reply(w, http.StatusTooManyRequests, "busy", "too many queries are running; try again in a few seconds")
	case errors.As(err, &de):
		// The target is not logged: it holds the parameters.
		a.s.d.Log.Error("databricks query failed", "endpoint", a.r.PathValue("name"), "cause", de.Cause.String(), "err", a.s.redact(de.Error()))
		if de.Cause == engine.FailureOther {
			a.reply(w, http.StatusInternalServerError, "internal", "internal error")
			return
		}
		a.reply(w, http.StatusServiceUnavailable, "not_ready", "Databricks is not available")
	case errors.Is(err, engine.ErrNotReady):
		a.reply(w, http.StatusServiceUnavailable, "not_ready", "data sources are not attached yet")
	case a.kind == "sql" && errors.As(err, &se):
		// Ad hoc SQL only: the analyst needs the DuckDB message to fix the
		// statement. Redacted, URLs masked and capped; published endpoints
		// keep the generic 500.
		a.s.d.Log.Debug("bad sql", "err", a.s.redact(err.Error()))
		a.reply(w, http.StatusBadRequest, "bad_sql", a.s.sqlMessage(se.Msg))
	case a.kind == "sql" && engine.FailureOf(err) == engine.FailureDenied:
		// Ad hoc SQL only, without the detail: a missing grant or a tag policy keeps
		// DuckDB from a table of the query.
		a.s.d.Log.Error("refused by the source", "err", a.s.redact(err.Error()), "kind", a.kind, "target", a.target)
		a.reply(w, http.StatusForbidden, "source_denied", "Databricks or the storage refused access to a table of this query: missing right, or table protected by a tag policy")
	default:
		a.s.d.Log.Error("internal error", "err", a.s.redact(err.Error()), "kind", a.kind, "target", a.target)
		a.reply(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

const maxSQLMessage = 500

var urlRE = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)

// sqlMessage prepares a DuckDB statement error for the client: configured
// secrets removed, any URL masked (storage URLs can carry tokens), length capped.
func (s *Server) sqlMessage(msg string) string {
	msg = urlRE.ReplaceAllString(s.redact(msg), "[url]")
	if r := []rune(msg); len(r) > maxSQLMessage {
		msg = string(r[:maxSQLMessage]) + "..."
	}
	return msg
}

// failPlain maps err for routes that are not recorded (catalog).
func (s *Server) failPlain(w http.ResponseWriter, r *http.Request, p auth.Principal, err error) {
	a := s.begin(w, r, p, "", "")
	a.fail(w, err)
}

func (s *Server) listEndpoints(w http.ResponseWriter, _ *http.Request, p auth.Principal) {
	type param struct {
		Name        string  `json:"name"`
		Type        string  `json:"type"`
		Required    bool    `json:"required"`
		Default     *string `json:"default,omitempty"`
		Description string  `json:"description,omitempty"`
	}
	type item struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Params      []param  `json:"params"`
		Roles       []string `json:"roles"`
		CacheTTL    string   `json:"cache_ttl"`
	}
	out := []item{}
	for _, ep := range s.d.Registry.List() {
		if !MayExecute(p, ep) {
			continue
		}
		it := item{Name: ep.Name, Description: ep.Description, Roles: ep.Roles, CacheTTL: ep.CacheTTL.String(), Params: []param{}}
		for _, pr := range ep.Params {
			it.Params = append(it.Params, param{pr.Name, string(pr.Type), pr.Required, pr.Default, pr.Description})
		}
		out = append(out, it)
	}
	writeJSON(w, map[string]any{"endpoints": out})
}

// MayExecute reports whether p holds at least one of the endpoint's roles.
func MayExecute(p auth.Principal, ep *endpoints.Endpoint) bool {
	return slices.ContainsFunc(ep.Roles, p.Has)
}

// queryDatabricks runs ep on the SQL warehouse. It never falls back on
// DuckDB, which would ignore the row filters and the column masks.
func (s *Server) queryDatabricks(ctx context.Context, ep *endpoints.Endpoint, args []any) (*engine.Result, error) {
	if s.d.Databricks == nil {
		return nil, errors.New("databricks is not configured")
	}
	st := dbxsql.Statement{SQL: ep.SQL, MaxRows: s.d.Cfg.Server.MaxRows, Endpoint: ep.Name}
	for i, p := range ep.Params { // Bind returns one argument per parameter, in order
		v := args[i].(sql.NamedArg).Value
		st.Params = append(st.Params, dbxsql.Param{Name: p.Name, Type: string(p.Type), Value: v})
	}
	return s.d.Databricks.Query(ctx, st)
}

func (s *Server) executeEndpoint(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	name := r.PathValue("name")
	target := name
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	a := s.begin(w, r, p, "endpoint", target)
	defer a.finish()

	health := s.d.Engine.Health()
	ep, ok := s.d.Registry.Get(name)
	if !ok && !s.d.Registry.Loaded() {
		switch {
		case !health.Ready:
			a.fail(w, engine.ErrNotReady)
		case s.d.Registry.Tried():
			a.reply(w, http.StatusServiceUnavailable, "not_ready", "endpoints are not loaded: the last load failed, see the server log")
		default:
			a.reply(w, http.StatusServiceUnavailable, "not_ready", "endpoints are not loaded yet")
		}
		return
	}
	if !ok && slices.Contains(s.d.Registry.Refused(), name) {
		a.reply(w, http.StatusServiceUnavailable, "not_ready", "this endpoint was refused when it was loaded, see the server log")
		return
	}
	if !ok {
		a.reply(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	if !MayExecute(p, ep) {
		a.reply(w, http.StatusForbidden, "forbidden", "insufficient role")
		return
	}
	q := r.URL.Query()
	args, err := ep.Bind(q)
	if err != nil {
		a.fail(w, err)
		return
	}
	onDuckDB := ep.Engine != endpoints.EngineDatabricks
	// The source refuses access: not even a fresh result is served.
	if onDuckDB && !health.Ready && health.Cause == engine.FailureDenied {
		a.fail(w, engine.ErrNotReady)
		return
	}
	policy := cache.Policy{TTL: ep.CacheTTL, MaxStale: ep.StaleLimit(s.d.Cfg.Cache.MaxStale), Tables: ep.Tables}
	if onDuckDB && health.Cause == engine.FailureDenied { // the token renewal is being refused
		policy.MaxStale = 0
	}
	o, err := s.d.Cache.Do(r.Context(), cache.Key(name, ep.Version, q), policy,
		func(ctx context.Context) (*engine.Result, error) {
			if !onDuckDB {
				return s.queryDatabricks(ctx, ep, args)
			}
			return s.d.Engine.Query(ctx, engine.Query{SQL: ep.SQL, Args: args, MaxRows: s.d.Cfg.Server.MaxRows})
		})
	if err != nil {
		a.fail(w, err)
		return
	}
	if m := s.d.Metrics; m != nil {
		if o.Cached && !o.Stale {
			m.CacheHits.Inc()
		} else {
			m.CacheMisses.Inc()
		}
		if o.Stale {
			m.CacheStale.Inc()
		}
	}
	a.rows, a.cached, a.stale = len(o.Res.Rows), o.Cached, o.Stale
	a.write(w, r, o.Res, Meta{Cached: o.Cached, DurationMs: a.elapsedMs(), RowCount: len(o.Res.Rows),
		Stale: o.Stale, AgeSeconds: int64(o.Age / time.Second)})
}
