// Package ui is Écluse's server-rendered web interface (html/template and
// htmx). It sits on top of the HTTP API: queries and key management go
// through the API handlers in-process, so roles, query history and the audit
// trail behave exactly as for API clients.
//
// Security posture: every response carries a strict Content-Security-Policy
// (no inline script or style, nothing loaded from another origin); all data
// is escaped by html/template (no template.HTML anywhere); state-changing
// requests are protected against CSRF by Protect.
//
// Vendored asset: static/htmx.min.js is htmx 2.0.11, downloaded from
// https://unpkg.com/htmx.org@2.0.11/dist/htmx.min.js,
// SHA-256 d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717.
package ui

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/api"
	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
)

//go:embed templates static
var assets embed.FS

const (
	csp           = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	maxFormBytes  = 1 << 20
	maxResultRows = 500 // rows rendered in a table; the API still returns them all
	historyLimit  = 50
)

// Protect rejects cross-origin state-changing browser requests (CSRF) using
// the Fetch metadata and Origin headers (net/http.CrossOriginProtection).
// Requests without those headers (API clients, curl) pass. publicURL, when
// set, is trusted as an origin so that a reverse proxy rewriting Host does
// not lock out the real site.
func Protect(h http.Handler, publicURL string) http.Handler {
	cop := http.NewCrossOriginProtection()
	if u, err := url.Parse(publicURL); err == nil && u.Scheme != "" && u.Host != "" {
		_ = cop.AddTrustedOrigin(u.Scheme + "://" + u.Host)
	}
	return cop.Handler(h)
}

type ui struct {
	d    api.Deps
	api  http.Handler // the API, in-process, without metrics
	oidc *OIDCLogin   // nil in dev mode
	tmpl map[string]*template.Template
	log  *slog.Logger
	mux  *http.ServeMux
	diag diagState
}

// New returns the UI handler. oidc is nil in dev mode, where every visitor
// is the dev principal and /login simply goes home.
func New(d api.Deps, oidc *OIDCLogin) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	inner := d
	inner.Metrics = nil // the API collectors are registered once, by the real server
	u := &ui{d: d, api: api.NewServer(inner), oidc: oidc, log: d.Log, mux: http.NewServeMux(), tmpl: map[string]*template.Template{}}
	if u.log == nil {
		u.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	for _, page := range []string{"login", "endpoints", "editor", "history", "keys", "diagnostic", "forbidden"} {
		u.tmpl[page] = template.Must(template.ParseFS(assets, "templates/layout.html", "templates/fragments.html", "templates/"+page+".html"))
	}
	u.tmpl["fragments"] = template.Must(template.ParseFS(assets, "templates/fragments.html"))

	static, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err) // the embedded tree is fixed at build time
	}
	files := http.FileServerFS(static)
	u.mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") { // no directory listing
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})))

	u.mux.HandleFunc("GET /login", u.login)
	u.mux.HandleFunc("GET "+callbackPath, u.callback)
	u.mux.HandleFunc("POST /logout", u.logout)
	u.mux.HandleFunc("GET /signed-out", u.signedOut)

	u.page("GET /{$}", auth.RoleConsumer, u.home)
	u.page("GET /history", auth.RoleConsumer, u.history)
	if d.AdHoc != nil {
		u.page("GET /editor", auth.RoleAnalyst, u.editor)
	}
	u.page("GET /keys", auth.RoleAdmin, u.keys)
	u.page("POST /keys", auth.RoleAdmin, u.createKey)
	u.page("POST /keys/{id}/revoke", auth.RoleAdmin, u.revokeKey)
	u.page("GET /diagnostic", auth.RoleAdmin, u.diagnostic)
	u.page("POST /diagnostic/run", auth.RoleAdmin, u.runDiagnostic)
	u.fragment("GET /ui/run/{name}", auth.RoleConsumer, u.runEndpoint)
	u.fragment("POST /ui/query", auth.RoleAnalyst, u.runQuery)
	return u.headers(u.mux)
}

// headers sets the security headers on every UI response.
func (u *ui) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

type pageHandler func(w http.ResponseWriter, r *http.Request, p auth.Principal)

// page registers an authenticated HTML page: no session redirects to /login,
// a missing role renders the 403 page.
func (u *ui) page(pattern, role string, h pageHandler) {
	u.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		p, err := u.d.Auth.Authenticate(r)
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if !p.Has(role) {
			u.render(w, http.StatusForbidden, "forbidden", p, nil)
			return
		}
		h(w, r, p)
	})
}

// fragment registers an htmx endpoint: errors are plain status codes (the
// pages never redirect a fragment request).
func (u *ui) fragment(pattern, role string, h pageHandler) {
	u.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		p, err := u.d.Auth.Authenticate(r)
		if err != nil {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if !p.Has(role) {
			http.Error(w, "insufficient role", http.StatusForbidden)
			return
		}
		h(w, r, p)
	})
}

// pageData is what every page template receives.
type pageData struct {
	Title     string
	Principal auth.Principal
	Name      string
	Editor    bool // the editor is available to this principal
	Admin     bool
	Active    string
	Data      any
}

func (u *ui) render(w http.ResponseWriter, status int, page string, p auth.Principal, data any) {
	pd := pageData{Principal: p, Name: p.Name, Editor: u.d.AdHoc != nil && p.Has(auth.RoleAnalyst), Admin: p.Has(auth.RoleAdmin), Active: page, Data: data}
	if pd.Name == "" {
		pd.Name = p.Subject
	}
	u.exec(w, status, page, "layout", pd)
}

func (u *ui) exec(w http.ResponseWriter, status int, set, name string, data any) {
	var buf bytes.Buffer
	if err := u.tmpl[set].ExecuteTemplate(&buf, name, data); err != nil {
		u.log.Error("render template", "template", name, "err", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// ---- authentication pages ----

func (u *ui) login(w http.ResponseWriter, r *http.Request) {
	if u.oidc == nil { // dev mode
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	u.oidc.Start(w, r)
}

// loginView is the sign-in page: a failed sign-in (Alert) or the page shown
// after sign-out.
type loginView struct {
	Heading, Message string
	Alert            bool
}

func (u *ui) loginFailed(w http.ResponseWriter, status int, msg string) {
	u.exec(w, status, "login", "layout", pageData{Title: "Sign-in", Active: "login",
		Data: loginView{Heading: "Sign-in failed", Message: msg, Alert: true}})
}

// signedOut does not start a new sign-in: the identity provider's own session
// would sign the user straight back in.
func (u *ui) signedOut(w http.ResponseWriter, _ *http.Request) {
	u.exec(w, http.StatusOK, "login", "layout", pageData{Title: "Signed out", Active: "login",
		Data: loginView{Heading: "You are signed out", Message: "Your Écluse session has ended."}})
}

func (u *ui) callback(w http.ResponseWriter, r *http.Request) {
	if u.oidc == nil {
		http.NotFound(w, r)
		return
	}
	claims, err := u.oidc.Finish(w, r)
	if err != nil {
		u.log.Warn("ui login refused", "reason", err.Error(), "remote", r.RemoteAddr)
		u.loginFailed(w, http.StatusBadRequest, "Sign-in failed. Please try again.")
		return
	}
	p, err := u.d.Auth.PrincipalFromClaims(claims)
	if err != nil {
		u.log.Warn("ui login refused: no role", "sub", claims.Subject)
		u.loginFailed(w, http.StatusForbidden, "Your account has no role on this service.")
		return
	}
	u.d.Auth.IssueSession(w, p)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (u *ui) logout(w http.ResponseWriter, r *http.Request) {
	u.d.Auth.ClearSession(w)
	http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
}

// ---- endpoints page ----

type paramView struct {
	Name, Type, Default, Description string
	Required                         bool
}

type endpointView struct {
	Name, Description, Cache string
	Databricks               bool // run by a SQL warehouse
	Params                   []paramView
	Curl, Streamlit          string
}

func (u *ui) baseURL(r *http.Request) string {
	if v := strings.TrimRight(u.d.Cfg.Server.PublicURL, "/"); v != "" {
		return v
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (u *ui) home(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	base := u.baseURL(r)
	var views []endpointView
	for _, ep := range u.d.Registry.List() {
		if api.MayExecute(p, ep) {
			views = append(views, newEndpointView(base, ep))
		}
	}
	u.render(w, http.StatusOK, "endpoints", p, views)
}

func newEndpointView(base string, ep *endpoints.Endpoint) endpointView {
	v := endpointView{Name: ep.Name, Description: ep.Description, Cache: "cache " + ep.CacheTTL.String(), Databricks: ep.Engine == endpoints.EngineDatabricks}
	decorator, timeout := fmt.Sprintf("@st.cache_data(ttl=%d)\n", int(ep.CacheTTL.Seconds())), 30
	if v.Databricks {
		timeout = 120 // the warehouse may have to start
		if ep.CacheTTL == 0 {
			v.Cache = "not cached"
			decorator = "" // the page must not keep what Écluse does not
		}
	}
	var qs []string
	var pyParams []string
	for _, pr := range ep.Params {
		pv := paramView{Name: pr.Name, Type: string(pr.Type), Description: pr.Description, Required: pr.Required}
		if pr.Default != nil {
			pv.Default = *pr.Default
		}
		v.Params = append(v.Params, pv)
		if pr.Required {
			qs = append(qs, pr.Name+"=VALUE")
			pyParams = append(pyParams, fmt.Sprintf("%q: \"VALUE\"", pr.Name))
		}
	}
	target := base + "/api/v1/endpoints/" + ep.Name
	if len(qs) > 0 {
		target += "?" + strings.Join(qs, "&")
	}
	v.Curl = `curl -H "Authorization: Bearer $ECLUSE_KEY" -H "Accept: text/csv" "` + target + `"`
	v.Streamlit = fmt.Sprintf(`import io, os

import pandas as pd
import requests
import streamlit as st


%sdef load(params: dict) -> pd.DataFrame:
    resp = requests.get(
        "%s/api/v1/endpoints/%s",
        params=params,
        headers={"Authorization": f"Bearer {os.environ['ECLUSE_KEY']}", "Accept": "text/csv"},
        timeout=%d,
    )
    resp.raise_for_status()
    return pd.read_csv(io.StringIO(resp.text))


df = load({%s})
st.dataframe(df)
`, decorator, base, ep.Name, timeout, strings.Join(pyParams, ", "))
	return v
}

// ---- in-process API calls ----

type captured struct {
	hdr    http.Header
	status int
	body   bytes.Buffer
}

func (c *captured) Header() http.Header         { return c.hdr }
func (c *captured) WriteHeader(code int)        { c.status = code }
func (c *captured) Write(b []byte) (int, error) { return c.body.Write(b) }

// callAPI runs one request through the API handlers with the caller's
// credentials, so the API applies authentication, roles, history and audit.
func (u *ui) callAPI(r *http.Request, method, target string, body []byte) *captured {
	req, err := http.NewRequestWithContext(r.Context(), method, target, bytes.NewReader(body))
	if err != nil {
		return &captured{status: http.StatusInternalServerError}
	}
	if c := r.Header.Get("Cookie"); c != "" {
		req.Header.Set("Cookie", c)
	}
	if a := r.Header.Get("Authorization"); a != "" {
		req.Header.Set("Authorization", a)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Host = r.Host
	req.RemoteAddr = r.RemoteAddr
	c := &captured{hdr: http.Header{}, status: http.StatusOK}
	u.api.ServeHTTP(c, req)
	return c
}

// apiMessage extracts the error message of an API error body.
func apiMessage(c *captured) string {
	var e struct {
		Error struct{ Message string }
	}
	if json.Unmarshal(c.body.Bytes(), &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return "request failed (HTTP " + strconv.Itoa(c.status) + ")"
}

type resultView struct {
	Columns   []string
	Rows      [][]string
	Total     int
	Truncated bool
	Cached    bool
	Millis    int64
	StaleFrom string // date of the data when the source is unavailable
}

func parseResult(c *captured, now time.Time) (resultView, error) {
	var res struct {
		Columns []struct{ Name string }
		Rows    [][]any
		Meta    struct {
			Cached     bool  `json:"cached"`
			DurationMs int64 `json:"duration_ms"`
			Stale      bool  `json:"stale"`
			AgeSeconds int64 `json:"age_seconds"`
		}
	}
	dec := json.NewDecoder(&c.body)
	dec.UseNumber()
	if err := dec.Decode(&res); err != nil {
		return resultView{}, errors.New("unreadable result")
	}
	v := resultView{Total: len(res.Rows), Cached: res.Meta.Cached, Millis: res.Meta.DurationMs}
	if res.Meta.Stale {
		v.StaleFrom = now.Add(-time.Duration(res.Meta.AgeSeconds) * time.Second).UTC().Format("2006-01-02 15:04 UTC")
	}
	for _, col := range res.Columns {
		v.Columns = append(v.Columns, col.Name)
	}
	for i, row := range res.Rows {
		if i == maxResultRows {
			v.Truncated = true
			break
		}
		cells := make([]string, len(row))
		for j, x := range row {
			cells[j] = cell(x)
		}
		v.Rows = append(v.Rows, cells)
	}
	return v, nil
}

// cell renders one JSON value as text (escaping is left to html/template).
func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// fragmentFor writes the table or error fragment for an API response. Errors
// are sent with status 200 because htmx does not swap error statuses.
func (u *ui) fragmentFor(w http.ResponseWriter, c *captured) {
	if c.status != http.StatusOK {
		u.exec(w, http.StatusOK, "fragments", "error", apiMessage(c))
		return
	}
	v, err := parseResult(c, u.d.Now())
	if err != nil {
		u.exec(w, http.StatusOK, "fragments", "error", err.Error())
		return
	}
	u.exec(w, http.StatusOK, "fragments", "result", v)
}

func (u *ui) runEndpoint(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	q := url.Values{}
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			if v != "" { // an empty form field means "use the default"
				q.Add(k, v)
			}
		}
	}
	target := "/api/v1/endpoints/" + url.PathEscape(r.PathValue("name"))
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	u.fragmentFor(w, u.callAPI(r, http.MethodGet, target, nil))
}

func (u *ui) runQuery(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		u.exec(w, http.StatusOK, "fragments", "error", "request too large or unreadable")
		return
	}
	body, _ := json.Marshal(map[string]string{"sql": r.PostForm.Get("sql")})
	u.fragmentFor(w, u.callAPI(r, http.MethodPost, "/api/v1/query", body))
}

// ---- editor ----

type catalogTable struct {
	Name    string
	Columns []engine.Column
}
type catalogSchema struct {
	Name   string
	Tables []catalogTable
}
type catalogDB struct {
	Name    string
	Schemas []catalogSchema
}
type editorData struct {
	Example string // full name of a table of the catalog
	Catalog []catalogDB
	Notice  string
}

func (u *ui) editor(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var data editorData
	if !u.d.AdHoc.Ready() {
		data.Notice = "Data sources are not attached yet."
	} else if entries, err := u.d.AdHoc.Catalog(r.Context()); err != nil {
		u.log.Error("ui catalog", "err", err.Error())
		data.Notice = "The catalog could not be loaded."
	} else {
		data.Catalog = groupCatalog(entries)
		data.Example = exampleTable(entries)
	}
	u.render(w, http.StatusOK, "editor", p, data)
}

// exampleTable is the full name of the first table that is not a system one.
func exampleTable(entries []engine.CatalogEntry) string {
	for _, e := range entries {
		if !strings.EqualFold(e.Schema, "information_schema") {
			return e.Catalog + "." + e.Schema + "." + e.Table
		}
	}
	return ""
}

func groupCatalog(entries []engine.CatalogEntry) []catalogDB {
	var out []catalogDB
	for _, e := range entries {
		if n := len(out); n == 0 || out[n-1].Name != e.Catalog {
			out = append(out, catalogDB{Name: e.Catalog})
		}
		db := &out[len(out)-1]
		if n := len(db.Schemas); n == 0 || db.Schemas[n-1].Name != e.Schema {
			db.Schemas = append(db.Schemas, catalogSchema{Name: e.Schema})
		}
		s := &db.Schemas[len(db.Schemas)-1]
		s.Tables = append(s.Tables, catalogTable{Name: e.Table, Columns: e.Columns})
	}
	return out
}

// ---- history ----

type historyRow struct {
	At                   string
	Kind, Target, Status string
	Millis               int64
	Rows                 int
	Cached, Stale        bool
}

func (u *ui) history(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	qs, err := u.d.Store.ListQueries(r.Context(), p.Subject, historyLimit)
	if err != nil {
		u.log.Error("ui history", "err", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rows := make([]historyRow, len(qs))
	for i, q := range qs {
		rows[i] = historyRow{q.At.UTC().Format(time.DateTime), q.Kind, q.Target, q.Status, q.DurationMs, q.Rows, q.Cached, q.Stale}
	}
	u.render(w, http.StatusOK, "history", p, rows)
}

// ---- keys ----

type keyRow struct {
	ID, Name, Prefix, Roles           string
	Created, Expires, LastUsed, State string
	Revoked                           bool
}
type keysData struct {
	Keys     []keyRow
	NewKey   string // plaintext, shown once
	NewName  string
	Error    string
	FormName string
}

func (u *ui) renderKeys(w http.ResponseWriter, r *http.Request, p auth.Principal, status int, d keysData) {
	c := u.callAPI(r, http.MethodGet, "/api/v1/admin/api-keys", nil)
	if c.status != http.StatusOK {
		u.log.Error("ui list keys", "status", c.status)
		d.Error = "The key list could not be loaded."
	} else {
		var list struct {
			Keys []struct {
				ID, Name, Prefix string
				Roles            []string
				CreatedAt        time.Time  `json:"created_at"`
				ExpiresAt        *time.Time `json:"expires_at"`
				RevokedAt        *time.Time `json:"revoked_at"`
				LastUsedAt       *time.Time `json:"last_used_at"`
			}
		}
		if err := json.Unmarshal(c.body.Bytes(), &list); err != nil {
			d.Error = "The key list could not be read."
		}
		fmtT := func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.UTC().Format(time.DateTime)
		}
		for _, k := range list.Keys {
			row := keyRow{ID: k.ID, Name: k.Name, Prefix: k.Prefix, Roles: strings.Join(k.Roles, ", "),
				Created: fmtT(&k.CreatedAt), Expires: fmtT(k.ExpiresAt), LastUsed: fmtT(k.LastUsedAt), State: "active"}
			if k.RevokedAt != nil {
				row.Revoked, row.State = true, "revoked"
			} else if k.ExpiresAt != nil && !k.ExpiresAt.After(time.Now()) {
				row.State = "expired"
			}
			d.Keys = append(d.Keys, row)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	u.render(w, status, "keys", p, d)
}

func (u *ui) keys(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	u.renderKeys(w, r, p, http.StatusOK, keysData{})
}

func (u *ui) createKey(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		u.renderKeys(w, r, p, http.StatusBadRequest, keysData{Error: "request too large or unreadable"})
		return
	}
	name, role := r.PostForm.Get("name"), r.PostForm.Get("role")
	req := map[string]any{"name": name, "roles": []string{role}}
	if days := strings.TrimSpace(r.PostForm.Get("expires_in_days")); days != "" {
		n, err := strconv.Atoi(days)
		if err != nil || n < 1 || n > 3650 {
			u.renderKeys(w, r, p, http.StatusBadRequest, keysData{Error: "expiry must be a number of days between 1 and 3650", FormName: name})
			return
		}
		req["expires_at"] = time.Now().Add(time.Duration(n) * 24 * time.Hour).UTC().Format(time.RFC3339)
	}
	body, _ := json.Marshal(req)
	c := u.callAPI(r, http.MethodPost, "/api/v1/admin/api-keys", body)
	if c.status != http.StatusCreated {
		status := c.status
		if status < 400 {
			status = http.StatusInternalServerError
		}
		u.renderKeys(w, r, p, status, keysData{Error: apiMessage(c), FormName: name})
		return
	}
	var created struct {
		Name, Key string
	}
	if err := json.Unmarshal(c.body.Bytes(), &created); err != nil || created.Key == "" {
		u.renderKeys(w, r, p, http.StatusInternalServerError, keysData{Error: "the key was created but could not be read back"})
		return
	}
	u.renderKeys(w, r, p, http.StatusOK, keysData{NewKey: created.Key, NewName: created.Name})
}

func (u *ui) revokeKey(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	c := u.callAPI(r, http.MethodDelete, "/api/v1/admin/api-keys/"+url.PathEscape(r.PathValue("id")), nil)
	switch c.status {
	case http.StatusNoContent:
		http.Redirect(w, r, "/keys", http.StatusSeeOther)
	default:
		status := c.status
		if status < 400 {
			status = http.StatusInternalServerError
		}
		u.renderKeys(w, r, p, status, keysData{Error: apiMessage(c)})
	}
}
