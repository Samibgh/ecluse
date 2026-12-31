package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

const (
	docUnity    = "docs/azure-setup.md#5-databricks--unity-catalog-credential"
	docPrefixes = "docs/azure-setup.md#6-matching-sources-configuration"
	maxBody     = 1 << 20
	// maxSchemas bounds how many schemas one run probes per source.
	maxSchemas = 50
	// tablesPerPage and maxTablePages bound the objects listed per schema
	// while looking for a table with storage.
	tablesPerPage = 50
	maxTablePages = 20
)

// unityClient is the minimal Unity Catalog REST client of the doctor.
type unityClient struct {
	base, token string
	hc          *http.Client
}

type tableInfo struct {
	Schema, Name, TableID, StorageLocation string
}

// apiError is a non-2xx Unity answer, reduced to what may be shown: the
// status, a Databricks reason or error code matching reasonRE, and hints
// from fixed phrases of the body. The body's message is never kept.
type apiError struct {
	Status int
	Reason string
	Code   string
	// Entitlement: the body names the workspace-consume entitlement.
	Entitlement bool
	// Scope: the body says the token's scope is too narrow.
	Scope bool
	// IPACL: the body names the workspace IP access list.
	IPACL bool
	// TagPolicy: the body says a policy set by tags (ABAC) protects the table.
	TagPolicy bool
}

func (e *apiError) Error() string {
	s := "HTTP " + strconv.Itoa(e.Status)
	if r := e.label(); r != "" {
		s += " (" + r + ")"
	}
	return s
}

func (e *apiError) label() string {
	if e.Reason != "" {
		return e.Reason
	}
	return e.Code
}

func (e *apiError) is(reason string) bool { return e.Reason == reason || e.Code == reason }

var reasonRE = regexp.MustCompile(`^[A-Z_]{1,64}$`)

func parseAPIError(status int, body []byte) *apiError {
	e := &apiError{Status: status}
	var b struct {
		ErrorCode string `json:"error_code"`
		Details   []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	}
	if json.Unmarshal(body, &b) == nil {
		if reasonRE.MatchString(b.ErrorCode) {
			e.Code = b.ErrorCode
		}
		for _, d := range b.Details {
			if reasonRE.MatchString(d.Reason) {
				e.Reason = d.Reason
				break
			}
		}
	}
	e.Entitlement = bytes.Contains(body, []byte("workspace-consume"))
	e.Scope = bytes.Contains(body, []byte("required scopes"))
	e.IPACL = bytes.Contains(body, []byte("IP ACL")) || bytes.Contains(body, []byte("IP access list"))
	e.TagPolicy = bytes.Contains(body, []byte("ABAC polic"))
	return e
}

// errUnreachable hides transport errors: they can name hosts and paths, and
// the fix is the same.
var errUnreachable = errors.New("cannot reach the workspace")

func (c unityClient) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	u := strings.TrimRight(c.base, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return errUnreachable
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return errUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return errUnreachable
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(resp.StatusCode, b)
	}
	if out != nil && json.Unmarshal(b, out) != nil {
		return &apiError{Status: resp.StatusCode, Code: "INVALID_RESPONSE"}
	}
	return nil
}

func (c unityClient) schemas(ctx context.Context, catalog string) ([]string, error) {
	var r struct {
		Schemas []struct {
			Name string `json:"name"`
		} `json:"schemas"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/2.1/unity-catalog/schemas", url.Values{"catalog_name": {catalog}}, nil, &r); err != nil {
		return nil, err
	}
	var out []string
	for _, s := range r.Schemas {
		if s.Name != "" && s.Name != "information_schema" {
			out = append(out, s.Name)
		}
	}
	return out, nil
}

// tables returns the tables of a schema that have a storage location (views
// have none). It reads pages of 50 objects until want such tables are found, at
// most maxTablePages pages; more reports that it stopped with objects left
// unread. Tables for which skip is true are left out.
func (c unityClient) tables(ctx context.Context, catalog, schema string, want int, skip func(table string) bool) (out []tableInfo, more bool, err error) {
	token := ""
	for page := 0; page < maxTablePages; page++ {
		var r struct {
			Tables []struct {
				Name            string `json:"name"`
				TableID         string `json:"table_id"`
				StorageLocation string `json:"storage_location"`
			} `json:"tables"`
			NextPageToken string `json:"next_page_token"`
		}
		q := url.Values{"catalog_name": {catalog}, "schema_name": {schema}, "max_results": {strconv.Itoa(tablesPerPage)}}
		if token != "" {
			q.Set("page_token", token)
		}
		if err := c.do(ctx, http.MethodGet, "/api/2.1/unity-catalog/tables", q, nil, &r); err != nil {
			return nil, false, err
		}
		for _, t := range r.Tables {
			if t.StorageLocation != "" && t.TableID != "" && !skip(t.Name) {
				out = append(out, tableInfo{Schema: schema, Name: t.Name, TableID: t.TableID, StorageLocation: t.StorageLocation})
			}
		}
		if len(out) >= want || r.NextPageToken == "" {
			return out, r.NextPageToken != "", nil
		}
		token = r.NextPageToken
	}
	return out, true, nil
}

func (c unityClient) tempCreds(ctx context.Context, tableID string) error {
	return c.do(ctx, http.MethodPost, "/api/2.1/unity-catalog/temporary-table-credentials", nil,
		map[string]string{"table_id": tableID, "operation": "READ"}, nil)
}

// Keys of State.Values.
func tokenKey(src string) string     { return "token:" + src }
func tablesKey(src string) string    { return "tables:" + src }
func schemaErrKey(src string) string { return "schemaerr:" + src }
func schemasKey(src string) string   { return "schemas:" + src }
func credsKey(src, id string) string { return "creds:" + src + ":" + id }

func httpClient(s *State) *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return dbxoauth.NewHTTPClient()
}

func client(s *State, src config.SourceConfig) (unityClient, bool) {
	tok, ok := s.Values[tokenKey(src.Name)].(string)
	return unityClient{base: src.Endpoint, token: tok, hc: httpClient(s)}, ok
}

// isLab reports a plain-http endpoint: the Unity Catalog OSS lab, where the
// Databricks-only checks do not apply.
func isLab(src config.SourceConfig) bool {
	u, err := url.Parse(src.Endpoint)
	return err == nil && u.Scheme == "http"
}

// outcome is one source's part of a check result.
type outcome struct {
	status   Status
	msg, fix string
	doc      string
}

// merge combines per-source outcomes: the worst status wins; messages are
// prefixed with the source name; the fix and doc are those of the first
// outcome with the worst status.
func merge(outs []outcome, names []string, okMsg string) Result {
	rank := map[Status]int{StatusSkip: 0, StatusOK: 1, StatusWarn: 2, StatusFail: 3}
	if len(outs) == 0 {
		return Result{Status: StatusSkip, Message: "no sources configured"}
	}
	worst := outs[0].status
	for _, o := range outs[1:] {
		if rank[o.status] > rank[worst] {
			worst = o.status
		}
	}
	res := Result{Status: worst}
	var msgs []string
	for i, o := range outs {
		if o.msg != "" {
			msgs = append(msgs, "source "+names[i]+": "+o.msg)
		}
		if o.status == worst && res.Fix == "" && o.fix != "" {
			res.Fix, res.Doc = o.fix, o.doc
		}
	}
	res.Message = strings.Join(msgs, "; ")
	if worst == StatusOK && res.Message == "" {
		res.Message = okMsg
	}
	return res
}

// perSource runs fn for every source and merges the outcomes.
func perSource(s *State, okMsg string, fn func(src config.SourceConfig) outcome) Result {
	var outs []outcome
	var names []string
	for _, src := range s.Cfg.Sources {
		outs = append(outs, fn(src))
		names = append(names, src.Name)
	}
	if len(outs) == 1 && outs[0].status == StatusSkip {
		return Result{Status: StatusSkip, Message: outs[0].msg}
	}
	return merge(outs, names, okMsg)
}

var tokenErrRE = regexp.MustCompile(`HTTP (\d{3})(?: \(([a-z_]+)\))?`)

// tokenCheck (#3): an OAuth token is issued for the configured scope. A
// static token (token_env) is only stored for the next checks.
func tokenCheck() Check {
	return Check{ID: "token", Title: "Databricks token", Needs: []string{"config"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "token issued for the configured scope", func(src config.SourceConfig) outcome {
			if !src.UsesOAuth() {
				v, _ := s.Cfg.Secret(src.TokenEnv)
				s.Values[tokenKey(src.Name)] = v
				return outcome{status: StatusSkip, msg: "static token: scope not checked"}
			}
			id, _ := s.Cfg.Secret(src.OAuth.ClientIDEnv)
			secret, _ := s.Cfg.Secret(src.OAuth.ClientSecretEnv)
			tok, err := dbxoauth.Fetch(ctx, httpClient(s), src.Endpoint, id, secret, src.OAuth.Scope, s.Now())
			if err == nil {
				s.Values[tokenKey(src.Name)] = tok.AccessToken
				return outcome{status: StatusOK}
			}
			m := tokenErrRE.FindStringSubmatch(err.Error())
			if m == nil {
				return outcome{status: StatusFail, msg: "token request failed: cannot reach the workspace or invalid answer",
					fix: "check the endpoint URL and that Écluse can reach the workspace (egress, DNS, proxy)", doc: docUnity}
			}
			label := "HTTP " + m[1]
			if m[2] != "" {
				label += " (" + m[2] + ")"
			}
			o := outcome{status: StatusFail, msg: "token request refused: " + label, doc: docUnity}
			switch {
			case m[2] == "invalid_client" || m[1] == "401":
				o.fix = "the client ID or secret is wrong or expired: generate a new Databricks OAuth secret for the service principal and update " + src.OAuth.ClientSecretEnv
			case m[2] == "access_denied" || m[1] == "403":
				o.fix = fmt.Sprintf("the secret is not allowed for scope %q: use a secret with Unity Catalog full access and set oauth.scope to unity-catalog", src.OAuth.Scope)
			default:
				o.fix = "check the source's endpoint and oauth settings"
			}
			return o
		})
	}}
}

const fixIPACL = "add Écluse's egress IP to the workspace IP access list (Settings → Security → IP access list)"

// unityAccessCheck (#4): the Unity API answers with the token. A refusal
// about the catalog itself is left to the catalog check.
func unityAccessCheck() Check {
	return Check{ID: "unity-access", Title: "Unity Catalog API access", Needs: []string{"config"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "Unity Catalog API reachable", func(src config.SourceConfig) outcome {
			c, ok := client(s, src)
			if !ok {
				return outcome{status: StatusSkip, msg: "skipped: no token"}
			}
			names, err := c.schemas(ctx, src.Catalog)
			if err == nil {
				s.Values[schemasKey(src.Name)] = names
				return outcome{status: StatusOK}
			}
			var ae *apiError
			if !errors.As(err, &ae) {
				return outcome{status: StatusFail, msg: "cannot reach the Unity Catalog API",
					fix: "check the endpoint URL and that Écluse can reach the workspace (egress, DNS, proxy)", doc: docUnity}
			}
			switch {
			case ae.Status == http.StatusForbidden && ae.Entitlement:
				return outcome{status: StatusFail, msg: "Unity API refused: " + ae.Error(),
					fix: "give the service principal the workspace-consume entitlement (Configurations tab: Consumer access)", doc: docUnity}
			case ae.Status == http.StatusUnauthorized:
				return outcome{status: StatusFail, msg: "Unity API refused the token: " + ae.Error(),
					fix: "the token is invalid or expired: check the source's token or OAuth secret", doc: docUnity}
			case ae.Status >= 500:
				return outcome{status: StatusFail, msg: "Unity API error: " + ae.Error(), fix: "retry later; check the workspace status"}
			case ae.Status == http.StatusNotFound || ae.Code != "" || ae.Reason != "":
				// Unity Catalog answered: catalog missing or not granted, the catalog check reports it.
				s.Values[schemaErrKey(src.Name)] = ae
				return outcome{status: StatusOK}
			case ae.Status == http.StatusForbidden && ae.IPACL:
				return outcome{status: StatusFail, msg: "the workspace IP access list refused Écluse: " + ae.Error(),
					fix: fixIPACL, doc: docNetwork}
			case ae.Status == http.StatusForbidden:
				return outcome{status: StatusFail, msg: "the workspace refused the request before Unity Catalog: " + ae.Error(),
					fix: "check the workspace IP access list (allow Écluse's egress IP), Private Link settings and any proxy between Écluse and the workspace", doc: docNetwork}
			}
			return outcome{status: StatusFail, msg: "unexpected answer from the workspace: " + ae.Error(),
				fix: "check the endpoint URL and any proxy between Écluse and the workspace", doc: docNetwork}
		})
	}}
}

// catalogCheck (#5): the catalog shows schemas, and each schema a table.
func catalogCheck() Check {
	return Check{ID: "catalog", Title: "Catalog, schemas and tables", Needs: []string{"unity-access"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "catalog visible with readable tables", func(src config.SourceConfig) outcome {
			grant := fmt.Sprintf("grant USE CATALOG on %s and USE SCHEMA, SELECT on each schema to publish, to the service principal", src.Catalog)
			if ae, bad := s.Values[schemaErrKey(src.Name)].(*apiError); bad {
				return outcome{status: StatusFail, msg: fmt.Sprintf("catalog %s not found or not granted: %s", src.Catalog, ae.Error()), fix: grant, doc: docUnity}
			}
			names, ok := s.Values[schemasKey(src.Name)].([]string)
			if !ok {
				return outcome{status: StatusSkip, msg: "skipped: no token"}
			}
			if len(names) == 0 {
				return outcome{status: StatusFail, msg: fmt.Sprintf("no schema visible in catalog %s", src.Catalog), fix: grant, doc: docUnity}
			}
			note := ""
			if len(names) > maxSchemas {
				note = fmt.Sprintf(" (first %d of %d schemas probed)", maxSchemas, len(names))
				names = names[:maxSchemas]
			}
			c, _ := client(s, src)
			var found []tableInfo
			var empty, refused []string
			ipACL := false // a refusal came from the workspace IP access list
			for _, schema := range names {
				// DuckDB must not read these, not even one row for a check.
				hidden := false
				ts, more, err := c.tables(ctx, src.Catalog, schema, 1, func(table string) bool {
					only := s.Cfg.DatabricksOnly(src.Name + "." + schema + "." + table)
					hidden = hidden || only
					return only
				})
				switch {
				case err != nil:
					refused = append(refused, schema+" ("+errLabel(err)+")")
					var ae *apiError
					ipACL = ipACL || (errors.As(err, &ae) && ae.Status == http.StatusForbidden && ae.IPACL)
				case more && len(ts) == 0:
					empty = append(empty, fmt.Sprintf("%s (none among its first %d objects)", schema, tablesPerPage*maxTablePages))
				case len(ts) == 0 && hidden: // every table is left to Databricks
				case len(ts) == 0:
					empty = append(empty, schema)
				default:
					found = append(found, ts[0])
				}
			}
			s.Values[tablesKey(src.Name)] = found
			switch {
			case len(refused) > 0 && ipACL:
				return outcome{status: StatusFail, msg: "the workspace IP access list refused Écluse: cannot list tables in " + strings.Join(refused, ", ") + note, fix: fixIPACL, doc: docNetwork}
			case len(refused) > 0:
				return outcome{status: StatusFail, msg: "cannot list tables in " + strings.Join(refused, ", ") + note, fix: grant, doc: docUnity}
			case len(empty) > 0:
				return outcome{status: StatusWarn, msg: "no table with storage to publish in " + strings.Join(empty, ", ") + note}
			case note != "":
				return outcome{status: StatusOK, msg: "catalog visible with readable tables" + note}
			}
			return outcome{status: StatusOK}
		})
	}}
}

func errLabel(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Error()
	}
	return "unreachable"
}

// creds requests temporary credentials for t once per run.
func creds(ctx context.Context, s *State, src config.SourceConfig, t tableInfo) error {
	k := credsKey(src.Name, t.TableID)
	if v, ok := s.Values[k]; ok {
		err, _ := v.(error)
		return err
	}
	c, _ := client(s, src)
	err := c.tempCreds(ctx, t.TableID)
	s.Values[k] = err
	return err
}

func sourceTables(s *State, src config.SourceConfig) []tableInfo {
	ts, _ := s.Values[tablesKey(src.Name)].([]tableInfo)
	return ts
}

// externalAccessCheck (#6): "External data access" is enabled on the
// metastore. It is confirmed by the first table whose temporary credentials
// are issued, and refuted by a credentials refusal naming it. When every
// table is refused for another reason, it cannot be told: warn, and let the
// credentials check report the refusals.
func externalAccessCheck() Check {
	return Check{ID: "external-access", Title: "External data access on the metastore", Needs: []string{"catalog"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "external data access enabled", func(src config.SourceConfig) outcome {
			if isLab(src) {
				return outcome{status: StatusSkip, msg: "not Databricks"}
			}
			ts := sourceTables(s, src)
			if len(ts) == 0 {
				return outcome{status: StatusSkip, msg: "no table to test"}
			}
			for _, t := range ts {
				err := creds(ctx, s, src, t)
				if err == nil {
					return outcome{status: StatusOK}
				}
				var ae *apiError
				if errors.As(err, &ae) && ae.is("EXTERNAL_ACCESS_DISABLED_ON_METASTORE") {
					return outcome{status: StatusFail, msg: "external data access is disabled on the metastore",
						fix: "a metastore admin enables External data access on the metastore (Catalog → metastore settings)", doc: docUnity}
				}
			}
			return outcome{status: StatusWarn, msg: "not confirmed: no table got temporary credentials (see the credentials check)"}
		})
	}}
}

// credentialsCheck (#7): temporary credentials for one table per schema.
func credentialsCheck() Check {
	return Check{ID: "credentials", Title: "Temporary table credentials", Needs: []string{"external-access"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "temporary credentials issued for every schema", func(src config.SourceConfig) outcome {
			if isLab(src) {
				return outcome{status: StatusSkip, msg: "not Databricks"}
			}
			ts := sourceTables(s, src)
			if len(ts) == 0 {
				return outcome{status: StatusSkip, msg: "no table to test"}
			}
			for _, t := range ts {
				err := creds(ctx, s, src, t)
				if err == nil {
					continue
				}
				o := outcome{status: StatusFail, msg: fmt.Sprintf("credentials refused for %s.%s: %s", t.Schema, t.Name, errLabel(err)), doc: docUnity}
				var ae *apiError
				errors.As(err, &ae)
				switch {
				case ae == nil:
					o.fix = "check that Écluse can reach the workspace"
				case ae.is("EXTERNAL_ACCESS_NOT_ALLOWED_FOR_TABLE"):
					o.fix = fmt.Sprintf("table %s.%s is on the workspace default storage, which external engines cannot read: move it to your own ADLS storage", t.Schema, t.Name)
				case ae.Scope:
					o.fix = "the token's scope is too narrow: use a secret with Unity Catalog full access and set oauth.scope to unity-catalog"
				case ae.TagPolicy:
					o.msg = fmt.Sprintf("a policy set by tags (ABAC) protects %s.%s: Databricks refuses its files to external engines", t.Schema, t.Name)
					o.fix = fmt.Sprintf("add %s.%s to databricks_only and publish it with engine: databricks, or revoke SELECT on it from the service principal of the source", t.Schema, t.Name)
					o.doc = docDatabricks
				case ae.is("PERMISSION_DENIED") || ae.Status == http.StatusForbidden:
					o.fix = fmt.Sprintf("grant EXTERNAL USE SCHEMA on %s.%s to the service principal (catalog owner)", src.Catalog, t.Schema)
				default:
					o.fix = "check the table in Unity Catalog"
				}
				return o
			}
			return outcome{status: StatusOK}
		})
	}}
}

// prefixesCheck (#8): every table location found is covered by
// allowed_prefixes, as the engine's sandbox requires.
func prefixesCheck() Check {
	return Check{ID: "prefixes", Title: "Allowed storage prefixes", Needs: []string{"catalog"}, Run: func(_ context.Context, s *State) Result {
		return perSource(s, "every table location is allowed", func(src config.SourceConfig) outcome {
			var missing []string
			for _, t := range sourceTables(s, src) {
				if !allowed(src, t.StorageLocation) {
					if p := proposedPrefix(t.StorageLocation); !contains(missing, p) {
						missing = append(missing, p)
					}
				}
			}
			if len(missing) == 0 {
				return outcome{status: StatusOK}
			}
			return outcome{status: StatusFail, msg: "table locations outside allowed_prefixes",
				fix: "add to allowed_prefixes: " + strings.Join(missing, ", "), doc: docPrefixes}
		})
	}}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func withSlash(p string) string {
	if strings.HasSuffix(p, "/") {
		return p
	}
	return p + "/"
}

// allowed mirrors the engine's sandbox: a location is readable under one of
// the allowed prefixes, compared with a trailing slash. Local paths may be
// reported as file:// URLs.
func allowed(src config.SourceConfig, loc string) bool {
	locs := []string{withSlash(loc)}
	if rest, ok := strings.CutPrefix(loc, "file://"); ok {
		locs = append(locs, withSlash(rest))
	}
	for _, p := range src.AllowedPrefixes {
		for _, l := range locs {
			if strings.HasPrefix(l, withSlash(p)) {
				return true
			}
		}
	}
	return false
}

var abfssRE = regexp.MustCompile(`^abfss://([a-z0-9-]+)@([a-z0-9]+)\.dfs\.core\.windows\.net(/|$)`)

// proposedPrefix is the container root of an ADLS location, or the
// location's parent directory otherwise.
func proposedPrefix(loc string) string {
	if m := abfssRE.FindStringSubmatch(loc); m != nil {
		return "abfss://" + m[1] + "@" + m[2] + ".dfs.core.windows.net/"
	}
	loc = strings.TrimSuffix(strings.TrimPrefix(loc, "file://"), "/")
	if i := strings.LastIndex(loc, "/"); i > 0 {
		return loc[:i+1]
	}
	return loc
}
