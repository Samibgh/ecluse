package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// DatabricksConfig is the SQL warehouse that runs the endpoints whose header
// says "engine: databricks".
type DatabricksConfig struct {
	Endpoint    string      `yaml:"endpoint"`
	WarehouseID string      `yaml:"warehouse_id"`
	OAuth       OAuthConfig `yaml:"oauth"`
	// Timeout bounds a statement, the start of the warehouse included.
	Timeout       time.Duration `yaml:"timeout"`
	MaxConcurrent int           `yaml:"max_concurrent"`
}

const (
	// The Statement Execution API waits between 5 and 50 s for a result.
	minDatabricksTimeout = 5 * time.Second
	maxDatabricksTimeout = 50 * time.Second

	defaultDatabricksConcurrent = 4
	maxDatabricksConcurrent     = 100

	// databricksScope only allows read-only statements, whatever the
	// privileges of the service principal.
	databricksScope = "sql:restricted-query"
)

// namePart is a schema or table name, written without quotes.
const namePart = "[^.*\\s\"'`](?:[^.*\"'`]*[^.*\\s\"'`])?"

var (
	warehouseIDRE = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	// No quotes nor outer spaces: such a name would never match a table.
	databricksOnlyRE = regexp.MustCompile("^" + namePart + `\.(` + namePart + `|\*)$`)
)

func (d *DatabricksConfig) applyDefaults() {
	if d.OAuth.Scope == "" {
		d.OAuth.Scope = databricksScope
	}
	if d.Timeout == 0 {
		d.Timeout = maxDatabricksTimeout
	}
	if d.MaxConcurrent == 0 {
		d.MaxConcurrent = defaultDatabricksConcurrent
	}
}

func (d *DatabricksConfig) validate(dev bool) error {
	u, ok := parseEndpoint(d.Endpoint)
	switch {
	case !ok:
		return errors.New("config: databricks.endpoint must be an http(s) URL with a host and no credentials, query or fragment")
	case u.Scheme != "https" && !dev:
		return errors.New("config: databricks.endpoint must use https unless dev mode is enabled")
	case !warehouseIDRE.MatchString(d.WarehouseID):
		return errors.New("config: databricks.warehouse_id must be the ID of a SQL warehouse (letters and digits)")
	case d.OAuth.ClientIDEnv == "" || d.OAuth.ClientSecretEnv == "":
		return errors.New("config: databricks.oauth needs both client_id_env and client_secret_env")
	case len(d.OAuth.Scope) > maxOAuthScopeLen || !oauthScopeRE.MatchString(d.OAuth.Scope):
		return fmt.Errorf("config: databricks.oauth.scope must be space-separated scopes such as %s (at most %d characters)", databricksScope, maxOAuthScopeLen)
	case d.Timeout < minDatabricksTimeout || d.Timeout > maxDatabricksTimeout || d.Timeout%time.Second != 0:
		return fmt.Errorf("config: databricks.timeout %s must be a whole number of seconds between 5s and 50s", d.Timeout)
	case d.MaxConcurrent < 1 || d.MaxConcurrent > maxDatabricksConcurrent:
		return fmt.Errorf("config: databricks.max_concurrent must be between 1 and %d", maxDatabricksConcurrent)
	}
	return nil
}

// parseEndpoint parses the base URL of a workspace.
func parseEndpoint(s string) (*url.URL, bool) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, false
	}
	return u, true
}

func validateDatabricksOnly(i int, s SourceConfig) error {
	for _, p := range s.DatabricksOnly {
		if !databricksOnlyRE.MatchString(p) {
			return fmt.Errorf("config: sources[%d].databricks_only (source %q): %q must be schema.table or schema.*, without quotes", i, s.Name, p)
		}
	}
	return nil
}

// DatabricksOnly reports whether table, a source.schema.table name, may only
// be read by Databricks. A pattern written on one source covers every source
// attached to the same catalog.
func (c *Config) DatabricksOnly(table string) bool {
	source, rest, _ := strings.Cut(strings.ToLower(table), ".")
	schema, _, _ := strings.Cut(rest, ".")
	for _, p := range c.DatabricksOnlyPatterns(source) {
		if p == rest || p == schema+".*" {
			return true
		}
	}
	return false
}

// DatabricksOnlyPatterns returns the schema.table and schema.* patterns that
// apply to a source, in lower case and without duplicates.
func (c *Config) DatabricksOnlyPatterns(source string) []string {
	var out []string
	for _, s := range c.Sources {
		if s.Name != source {
			continue
		}
		for _, other := range c.Sources {
			if other.Name != source && !sameCatalog(s, other) {
				continue
			}
			for _, p := range other.DatabricksOnly {
				if p = strings.ToLower(p); !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func sameCatalog(a, b SourceConfig) bool {
	return strings.EqualFold(a.Catalog, b.Catalog) && workspaceKey(a.Endpoint) == workspaceKey(b.Endpoint)
}

// workspaceKey identifies the workspace of an endpoint, however it is written.
func workspaceKey(endpoint string) string {
	u, ok := parseEndpoint(endpoint)
	if !ok {
		return endpoint
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return strings.ToLower(u.Hostname()) + ":" + port + strings.TrimRight(u.EscapedPath(), "/")
}
