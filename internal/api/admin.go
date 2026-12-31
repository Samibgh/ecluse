package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
)

const (
	maxAdminBody     = 64 << 10
	maxKeyNameRunes  = 100
	memoryQueryLimit = 2 * time.Second
)

func (s *Server) adminRoutes() {
	s.route("GET /api/v1/admin/api-keys", nil, auth.RoleAdmin, s.listKeys)
	s.route("POST /api/v1/admin/api-keys", nil, auth.RoleAdmin, s.createKey)
	s.route("DELETE /api/v1/admin/api-keys/{id}", nil, auth.RoleAdmin, s.revokeKey)
	s.route("POST /api/v1/admin/reload", s.d.Engine, auth.RoleAdmin, s.reload)
}

// observabilityRoutes registers the unauthenticated health and metrics routes.
func (s *Server) observabilityRoutes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		h := s.d.Engine.Health()
		if s.degraded(h) {
			writeJSON(w, map[string]string{"status": "degraded"})
			return
		}
		if !h.Ready {
			WriteError(w, http.StatusServiceUnavailable, "not_ready", "data sources are not attached yet")
			return
		}
		if !s.d.Registry.Tried() {
			WriteError(w, http.StatusServiceUnavailable, "not_ready", "endpoints are not loaded yet")
			return
		}
		writeJSON(w, map[string]string{"status": "ready"})
	})
	if m := s.d.Metrics; m != nil {
		m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "ecluse_endpoints_refused", Help: "Endpoint files refused by the last load and not accepted since.",
		}, func() float64 { return float64(len(s.d.Registry.Refused())) }))
		s.watchEngine(EngineDashboards, s.d.Engine)
		if s.d.AdHoc != nil {
			s.watchEngine(EngineAdHoc, s.d.AdHoc)
		}
		s.mux.Handle("GET /metrics", promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}))
	}
}

// degraded reports whether the engine is lost but stale results can still be
// served: taking the server out of the traffic would make them unreachable.
func (s *Server) degraded(h engine.Health) bool {
	return !h.Ready && h.EverReady && h.Cause == engine.FailureUnavailable &&
		engine.BeforeDeadline(s.d.Now(), h.Since.Add(s.d.Cfg.Cache.MaxStale))
}

// duckdbMemory reads the memory used by the DuckDB of e; 0 when the engine is
// not ready or the query fails.
func (s *Server) duckdbMemory(e engine.Engine) float64 {
	if !e.Ready() {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryQueryLimit)
	defer cancel()
	res, err := e.Query(ctx, engine.Query{SQL: "SELECT sum(memory_usage_bytes) FROM duckdb_memory()", Internal: true})
	if err != nil {
		s.d.Log.Debug("duckdb memory gauge", "err", s.redact(err.Error()))
		return 0
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 {
		return 0
	}
	switch v := res.Rows[0][0].(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	case *big.Int: // DuckDB sums integers into HUGEINT
		f, _ := new(big.Float).SetInt(v).Float64()
		return f
	default:
		return 0
	}
}

// keyView is the only shape in which an API key is ever returned: no hash,
// no secret.
type keyView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Roles      []string   `json:"roles"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func newKeyView(k store.APIKey) keyView {
	roles := k.Roles
	if roles == nil {
		roles = []string{}
	}
	return keyView{k.ID, k.Name, k.Prefix, roles, k.CreatedAt, k.ExpiresAt, k.RevokedAt, k.LastUsedAt}
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	keys, err := s.d.Store.ListAPIKeys(r.Context())
	if err != nil {
		s.d.Log.Error("list api keys", "err", s.redact(err.Error()))
		WriteError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	out := make([]keyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, newKeyView(k))
	}
	writeJSON(w, map[string]any{"keys": out})
}

type createKeyRequest struct {
	Name      *string    `json:"name"`
	Roles     []string   `json:"roles"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// validate returns a client-facing reason when the request is invalid.
func (c *createKeyRequest) validate(now time.Time) string {
	if c.Name == nil || *c.Name == "" || utf8.RuneCountInString(*c.Name) > maxKeyNameRunes {
		return "name is required (1 to 100 characters)"
	}
	if len(c.Roles) == 0 {
		return "roles is required"
	}
	for i, role := range c.Roles {
		if role != auth.RoleConsumer && role != auth.RoleAnalyst && role != auth.RoleAdmin {
			return "unknown role"
		}
		if slices.Contains(c.Roles[:i], role) {
			return "duplicate role"
		}
	}
	if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
		return "expires_at must be in the future"
	}
	return ""
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var req createKeyRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if reason := req.validate(time.Now()); reason != "" {
		WriteError(w, http.StatusBadRequest, "bad_request", reason)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	plaintext, key, err := s.d.Store.CreateAPIKey(ctx, *req.Name, req.Roles, req.ExpiresAt)
	if err != nil {
		s.d.Log.Error("create api key", "err", s.redact(err.Error()))
		WriteError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	// Fail closed: a key whose creation cannot be audited is not handed out.
	if err := s.audit(ctx, p, "key.create", key.ID); err != nil {
		s.d.Log.Error("audit key.create failed; revoking the key", "err", s.redact(err.Error()), "key_id", key.ID)
		if rerr := s.d.Store.RevokeAPIKey(ctx, key.ID); rerr != nil {
			s.d.Log.Error("revoke unaudited key", "err", s.redact(rerr.Error()), "key_id", key.ID)
		}
		WriteError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	w.Header().Set("Content-Type", mimeJSON)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		keyView
		Key string `json:"key"`
	}{newKeyView(key), plaintext})
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	id := r.PathValue("id")
	ctx := context.WithoutCancel(r.Context())
	switch err := s.d.Store.RevokeAPIKey(ctx, id); {
	case errors.Is(err, store.ErrKeyNotFound):
		WriteError(w, http.StatusNotFound, "not_found", "unknown api key")
		return
	case err != nil:
		s.d.Log.Error("revoke api key", "err", s.redact(err.Error()), "key_id", id)
		WriteError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	s.auditLogged(ctx, p, "key.revoke", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) reload(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	ctx := context.WithoutCancel(r.Context())
	s.reloadMu.Lock()
	err := s.d.Registry.Load(ctx, s.d.Engine)
	s.reloadMu.Unlock()
	s.auditLogged(ctx, p, "reload", "endpoints")
	if err != nil {
		// Only admins reach this route, and the text is redacted.
		WriteError(w, http.StatusUnprocessableEntity, "reload_failed", s.redact(err.Error()))
		return
	}
	writeJSON(w, map[string]int{"endpoints": len(s.d.Registry.List())})
}

func (s *Server) audit(ctx context.Context, p auth.Principal, action, target string) error {
	return s.d.Store.RecordAudit(ctx, store.AuditEvent{At: time.Now(), Actor: p.Subject, Action: action, Target: target})
}

// auditLogged records an audit event whose failure must not undo the action.
func (s *Server) auditLogged(ctx context.Context, p auth.Principal, action, target string) {
	if err := s.audit(ctx, p, action, target); err != nil {
		s.d.Log.Error("audit write failed", "action", action, "target", target, "err", s.redact(err.Error()))
	}
}
