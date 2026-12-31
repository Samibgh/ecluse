// Package endpoints loads published endpoints: SQL files with a YAML header.
package endpoints

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ParamType is the declared type of an endpoint parameter.
type ParamType string

const (
	TypeVarchar   ParamType = "varchar"
	TypeInteger   ParamType = "integer"
	TypeBigint    ParamType = "bigint"
	TypeDouble    ParamType = "double"
	TypeBoolean   ParamType = "boolean"
	TypeDate      ParamType = "date"
	TypeTimestamp ParamType = "timestamp"
)

// Param is a declared endpoint parameter.
type Param struct {
	Name        string
	Type        ParamType
	Required    bool
	Default     *string
	Description string
}

// Values of Endpoint.Engine.
const (
	EngineDuckDB     = "duckdb"
	EngineDatabricks = "databricks" // run by a SQL warehouse
)

// Endpoint is a published, parsed endpoint.
type Endpoint struct {
	Name, Description, SQL string
	Params                 []Param // sorted by name
	Roles                  []string
	CacheTTL               time.Duration
	MaxStale               *time.Duration // max_stale header; nil: the global value
	Version                string         // changes with the file's content
	Tables                 []string       // what DuckDB reads; set by the registry
	Engine                 string         // EngineDuckDB or EngineDatabricks
}

// StaleLimit is how long past its TTL a result of the endpoint may be served
// while the source is unavailable: the endpoint can only reduce the global
// value, and without a cache there is nothing to serve. What Databricks
// protects is never served stale.
func (e *Endpoint) StaleLimit(global time.Duration) time.Duration {
	if e.CacheTTL == 0 || e.Engine == EngineDatabricks {
		return 0
	}
	if e.MaxStale != nil {
		return min(global, *e.MaxStale)
	}
	return global
}

// ParamError reports an invalid query parameter.
type ParamError struct{ Param, Reason string }

func (e *ParamError) Error() string {
	return fmt.Sprintf("parameter %q: %s", e.Param, e.Reason)
}

var (
	nameRe  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	paramRe = regexp.MustCompile(`\$[a-z_][a-z0-9_]*`)
	// The r of a raw string, just before its quote.
	rawPrefixRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])[rR]$`)
	// A Databricks marker is :name, unlike the colons of a::type and of
	// column:field, which follow a value. Any case is matched so that a
	// misspelt marker is reported instead of failing at the first call.
	colonRe = regexp.MustCompile("(?:^|[^A-Za-z0-9_:)\\]\"'`]):([A-Za-z_][A-Za-z0-9_]*)")
)

var validRoles = map[string]bool{"consumer": true, "analyst": true, "admin": true}

type header struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Engine      string `yaml:"engine"`
	Params      map[string]struct {
		Type        string  `yaml:"type"`
		Required    bool    `yaml:"required"`
		Default     *string `yaml:"default"`
		Description string  `yaml:"description"`
	} `yaml:"params"`
	Roles    []string `yaml:"roles"`
	CacheTTL string   `yaml:"cache_ttl"`
	MaxStale string   `yaml:"max_stale"`
}

// usedParams returns the distinct $names found in sql. It is a plain regexp
// scan: a $name inside a string literal or a comment is counted too. This v0
// limitation only produces a stricter validation error, never an injection,
// since values are always bound as prepared parameters.
func usedParams(sql string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range paramRe.FindAllString(sql, -1) {
		n := m[1:]
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// blankLiterals replaces the strings and quoted names of Databricks SQL with
// an empty string, and its comments with a space. It is only used to look at
// the SQL: what is sent is never changed.
func blankLiterals(sql string) string {
	var b strings.Builder
	for i := 0; i < len(sql); {
		switch c := sql[i]; {
		case strings.HasPrefix(sql[i:], "--"):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case strings.HasPrefix(sql[i:], "/*"): // these comments nest
			depth := 0
			for i < len(sql) {
				if strings.HasPrefix(sql[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(sql[i:], "*/") {
					depth--
					i += 2
				} else {
					i++
				}
				if depth == 0 {
					break
				}
			}
			b.WriteByte(' ')
		case c == '\'' || c == '"' || c == '`':
			// A backslash escapes, except in a raw string (r'...') and a name.
			escapes := c != '`' && !rawPrefixRe.MatchString(sql[:i])
			for i++; i < len(sql) && sql[i] != c; i++ {
				if escapes && sql[i] == '\\' {
					i++
				}
			}
			i++
			b.WriteString("''")
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// colonParams is usedParams for the :name markers of Databricks SQL.
func colonParams(sql string) []string {
	var out []string
	for _, m := range colonRe.FindAllStringSubmatch(blankLiterals(sql), -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// Parse reads an endpoint file. name is the file name without ".sql".
func Parse(name string, src []byte, defaultTTL time.Duration) (*Endpoint, error) {
	var hdr, body []string
	lines := strings.Split(string(bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))), "\n")
	i := 0
	for ; i < len(lines) && strings.HasPrefix(lines[i], "--"); i++ {
		l := strings.TrimPrefix(lines[i], "--")
		hdr = append(hdr, strings.TrimPrefix(l, " "))
	}
	body = lines[i:]

	var h header
	dec := yaml.NewDecoder(strings.NewReader(strings.Join(hdr, "\n")))
	dec.KnownFields(true)
	if err := dec.Decode(&h); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("header: %w", err)
	}
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid endpoint name %q", name)
	}
	if h.Name != name {
		return nil, fmt.Errorf("header name %q does not match file name %q", h.Name, name)
	}
	ep := &Endpoint{Name: name, Description: h.Description, SQL: strings.TrimSpace(strings.Join(body, "\n")), Roles: h.Roles, CacheTTL: defaultTTL}
	marker, scan := "$", usedParams
	switch h.Engine {
	case "", EngineDuckDB:
		ep.Engine = EngineDuckDB
	case EngineDatabricks:
		ep.Engine = EngineDatabricks
		ep.CacheTTL = 0 // only an explicit cache_ttl keeps these results
		marker, scan = ":", colonParams
		if h.MaxStale != "" {
			return nil, errors.New("max_stale cannot be used with engine: databricks: its results are never served stale")
		}
	default:
		return nil, fmt.Errorf("invalid engine %q (want duckdb or databricks)", h.Engine)
	}
	sum := sha256.Sum256(src)
	ep.Version = hex.EncodeToString(sum[:8])
	if len(ep.Roles) == 0 {
		ep.Roles = []string{"consumer"}
	}
	seenRole := map[string]bool{}
	for _, role := range ep.Roles {
		if !validRoles[role] {
			return nil, fmt.Errorf("invalid role %q (want consumer, analyst or admin)", role)
		}
		if seenRole[role] {
			return nil, fmt.Errorf("duplicate role %q", role)
		}
		seenRole[role] = true
	}
	if h.CacheTTL != "" {
		d, err := time.ParseDuration(h.CacheTTL)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("invalid cache_ttl %q", h.CacheTTL)
		}
		ep.CacheTTL = d
	}
	if h.MaxStale != "" {
		d, err := time.ParseDuration(h.MaxStale)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("invalid max_stale %q", h.MaxStale)
		}
		ep.MaxStale = &d
	}
	for pn, p := range h.Params {
		if !nameRe.MatchString(pn) {
			return nil, fmt.Errorf("invalid parameter name %q", pn)
		}
		if p.Type == "" {
			return nil, fmt.Errorf("parameter %q: type is required", pn)
		}
		prm := Param{Name: pn, Type: ParamType(p.Type), Required: p.Required, Default: p.Default, Description: p.Description}
		if _, err := convert(prm.Type, "0"); err != nil && isUnknownType(err) {
			return nil, fmt.Errorf("parameter %q: unknown type %q", pn, p.Type)
		}
		if prm.Default != nil {
			if _, err := convert(prm.Type, *prm.Default); err != nil {
				return nil, fmt.Errorf("parameter %q: invalid default: %w", pn, err)
			}
		}
		ep.Params = append(ep.Params, prm)
	}
	sort.Slice(ep.Params, func(a, b int) bool { return ep.Params[a].Name < ep.Params[b].Name })

	declared := map[string]bool{}
	for _, p := range ep.Params {
		declared[p.Name] = true
	}
	used := scan(ep.SQL)
	usedSet := map[string]bool{}
	for _, u := range used {
		usedSet[u] = true
		if !declared[u] {
			return nil, fmt.Errorf("parameter %s%s is used but not declared", marker, u)
		}
	}
	for _, p := range ep.Params {
		if !usedSet[p.Name] {
			return nil, fmt.Errorf("parameter %q is declared but not used (as %s%s)", p.Name, marker, p.Name)
		}
	}
	return ep, nil
}

type unknownTypeError string

func (e unknownTypeError) Error() string { return "unknown type " + string(e) }

func isUnknownType(err error) bool { _, ok := err.(unknownTypeError); return ok }

func convert(t ParamType, v string) (any, error) {
	switch t {
	case TypeVarchar:
		return v, nil
	case TypeInteger:
		n, err := strconv.ParseInt(v, 10, 32)
		return int32(n), err
	case TypeBigint:
		return strconv.ParseInt(v, 10, 64)
	case TypeDouble:
		return strconv.ParseFloat(v, 64)
	case TypeBoolean:
		return strconv.ParseBool(v)
	case TypeDate:
		return time.Parse("2006-01-02", v)
	case TypeTimestamp:
		return time.Parse(time.RFC3339, v)
	}
	return nil, unknownTypeError(t)
}

// Bind validates query values and returns sql.Named arguments typed per
// ParamType. Values are only ever bound, never interpolated into SQL.
func (e *Endpoint) Bind(q url.Values) ([]any, error) {
	known := map[string]bool{}
	for _, p := range e.Params {
		known[p.Name] = true
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !known[k] {
			return nil, &ParamError{Param: k, Reason: "unknown parameter"}
		}
	}
	args := make([]any, 0, len(e.Params))
	for _, p := range e.Params {
		vals := q[p.Name]
		var raw string
		switch {
		case len(vals) > 1:
			return nil, &ParamError{Param: p.Name, Reason: "repeated"}
		case len(vals) == 1:
			raw = vals[0]
		case p.Default != nil:
			raw = *p.Default
		case p.Required:
			return nil, &ParamError{Param: p.Name, Reason: "required"}
		default:
			args = append(args, sql.Named(p.Name, nil))
			continue
		}
		v, err := convert(p.Type, raw)
		if err != nil {
			return nil, &ParamError{Param: p.Name, Reason: "invalid " + string(p.Type)}
		}
		args = append(args, sql.Named(p.Name, v))
	}
	return args, nil
}
