package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/sqlguard"
)

const maxQueryBody = 1 << 20

const adHocDisabled = "ad hoc SQL is turned off on this server"

var paramNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type queryRequest struct {
	SQL    string         `json:"sql"`
	Params map[string]any `json:"params"`
}

// parseQuery decodes the POST /query body. The error is the message for the
// client and the code is bad_request or bad_param.
func parseQuery(w http.ResponseWriter, r *http.Request) (sqlText string, args []any, code string, err error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxQueryBody))
	if err != nil {
		return "", nil, "bad_request", errors.New("request body unreadable or larger than 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var req queryRequest
	if err := dec.Decode(&req); err != nil {
		return "", nil, "bad_request", errors.New(`body must be a JSON object {"sql": string, "params": object}`)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", nil, "bad_request", errors.New("unexpected data after the JSON object")
	}
	if req.SQL == "" {
		return "", nil, "bad_request", errors.New(`"sql" is required`)
	}
	names := make([]string, 0, len(req.Params))
	for n := range req.Params {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !paramNameRe.MatchString(n) {
			return req.SQL, nil, "bad_param", errors.New("invalid parameter name " + n)
		}
		v, ok := scalar(req.Params[n])
		if !ok {
			return req.SQL, nil, "bad_param", errors.New("parameter " + n + " must be a string, number, boolean or null")
		}
		args = append(args, sql.Named(n, v))
	}
	return req.SQL, args, "", nil
}

// scalar converts a decoded JSON scalar to a driver value.
func scalar(v any) (any, bool) {
	switch x := v.(type) {
	case nil, string, bool:
		return x, true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		f, err := x.Float64()
		return f, err == nil
	}
	return nil, false
}

func (s *Server) adHocQuery(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	a := s.begin(w, r, p, "sql", "")
	defer a.finish()

	if !p.Has(auth.RoleAnalyst) {
		a.reply(w, http.StatusForbidden, "forbidden", "insufficient role")
		return
	}
	if s.d.AdHoc == nil {
		a.reply(w, http.StatusForbidden, "adhoc_disabled", adHocDisabled)
		return
	}
	text, args, code, err := parseQuery(w, r)
	a.target = text
	if err != nil {
		a.reply(w, http.StatusBadRequest, code, err.Error())
		return
	}
	sources := make([]string, len(s.d.Cfg.Sources))
	for i, src := range s.d.Cfg.Sources {
		sources[i] = src.Name
	}
	ctx := engine.ShareQueueWait(r.Context()) // one wait for the guard and the query
	tables, err := sqlguard.Check(ctx, s.d.AdHoc, text, sources)
	if err != nil {
		a.fail(w, err)
		return
	}
	if slices.ContainsFunc(tables, s.d.Cfg.DatabricksOnly) {
		a.reply(w, http.StatusForbidden, "databricks_only", "this table can only be read by an endpoint run by Databricks")
		return
	}
	res, err := s.d.AdHoc.Query(ctx, engine.Query{SQL: text, Args: args, MaxRows: s.d.Cfg.Server.MaxRows})
	if err != nil {
		if engine.FailureOf(err) == engine.FailureDenied {
			s.d.Cache.Forget(tables)
		}
		a.fail(w, err)
		return
	}
	a.rows = len(res.Rows)
	a.write(w, r, res, Meta{DurationMs: a.elapsedMs(), RowCount: len(res.Rows)})
}

func (s *Server) catalog(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	if s.d.AdHoc == nil {
		WriteError(w, http.StatusForbidden, "adhoc_disabled", adHocDisabled)
		return
	}
	entries, err := s.d.AdHoc.Catalog(r.Context())
	if err != nil {
		s.failPlain(w, r, p, err)
		return
	}
	type table struct {
		Catalog string       `json:"catalog"`
		Schema  string       `json:"schema"`
		Table   string       `json:"table"`
		Columns []jsonColumn `json:"columns"`
	}
	out := make([]table, len(entries))
	for i, e := range entries {
		out[i] = table{e.Catalog, e.Schema, e.Table, jsonColumns(e.Columns)}
	}
	writeJSON(w, map[string]any{"catalog": out})
}
