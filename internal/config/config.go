// Package config loads and validates the Écluse YAML configuration.
// Secrets are never stored in the file: it only names the environment
// variables that hold them, resolved through an injected getenv.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Dev       bool            `yaml:"dev"`
	Server    ServerConfig    `yaml:"server"`
	Auth      AuthConfig      `yaml:"auth"`
	Engine    EngineConfig    `yaml:"engine"`
	Sources   []SourceConfig  `yaml:"sources"`
	Endpoints EndpointsConfig `yaml:"endpoints"`
	Store     StoreConfig     `yaml:"store"`
	Cache     CacheConfig     `yaml:"cache"`
	// Databricks is nil when no endpoint can be run by a SQL warehouse.
	Databricks *DatabricksConfig `yaml:"databricks"`

	getenv func(string) string
}

type ServerConfig struct {
	Addr      string `yaml:"addr"`
	PublicURL string `yaml:"public_url"`
	MaxRows   int    `yaml:"max_rows"`
}

type AuthConfig struct {
	OIDC             OIDCConfig          `yaml:"oidc"`
	Roles            map[string][]string `yaml:"roles"` // role -> Entra groups
	SessionSecretEnv string              `yaml:"session_secret_env"`
}

type OIDCConfig struct {
	Issuer          string `yaml:"issuer"`
	ClientID        string `yaml:"client_id"`
	Audience        string `yaml:"audience"`
	ClientSecretEnv string `yaml:"client_secret_env"`
}

type EngineConfig struct {
	MemoryLimit    string        `yaml:"memory_limit"`
	Threads        int           `yaml:"threads"`
	MaxConnections int           `yaml:"max_connections"`
	QueryTimeout   time.Duration `yaml:"query_timeout"`
	TempDir        string        `yaml:"temp_dir"`
	MaxTempSize    string        `yaml:"max_temp_size"`
	ExtensionDir   string        `yaml:"extension_dir"`
	AdHoc          AdHocConfig   `yaml:"adhoc"`
}

// AdHocConfig sets the limits of the separate engine that serves ad hoc SQL
// and the catalog. Enabled is nil when not written: enabled.
type AdHocConfig struct {
	Enabled        *bool         `yaml:"enabled"`
	MemoryLimit    string        `yaml:"memory_limit"`
	Threads        int           `yaml:"threads"`
	MaxConnections int           `yaml:"max_connections"`
	QueryTimeout   time.Duration `yaml:"query_timeout"`
}

type SourceConfig struct {
	Name            string      `yaml:"name"`
	Type            string      `yaml:"type"`
	Endpoint        string      `yaml:"endpoint"`
	Catalog         string      `yaml:"catalog"`
	DefaultSchema   string      `yaml:"default_schema"`
	TokenEnv        string      `yaml:"token_env"`
	OAuth           OAuthConfig `yaml:"oauth"`
	Azure           AzureConfig `yaml:"azure"`
	AllowedPrefixes []string    `yaml:"allowed_prefixes"`
	// DatabricksOnly lists the tables (schema.table or schema.*) that DuckDB
	// must not read: see Config.DatabricksOnly.
	DatabricksOnly []string `yaml:"databricks_only"`
}

// OAuthConfig names the variables holding a Databricks service principal's
// OAuth client credentials (machine-to-machine).
type OAuthConfig struct {
	ClientIDEnv     string `yaml:"client_id_env"`
	ClientSecretEnv string `yaml:"client_secret_env"`
	// Scope requested at the token endpoint; it must be assigned to the
	// secret (e.g. unity-catalog:read). Default: all-apis.
	Scope string `yaml:"scope"`
}

// UsesOAuth reports whether the source authenticates with OAuth client
// credentials rather than a static token.
func (s SourceConfig) UsesOAuth() bool {
	return s.OAuth.ClientIDEnv != "" || s.OAuth.ClientSecretEnv != "" || s.OAuth.Scope != ""
}

// oauthScopeRE: space-separated scope tokens (RFC 6749 §3.3), restricted to
// the characters Databricks scopes use.
var oauthScopeRE = regexp.MustCompile(`^[A-Za-z0-9._:-]+( [A-Za-z0-9._:-]+)*$`)

const maxOAuthScopeLen = 256

type AzureConfig struct {
	AccountName         string `yaml:"account_name"`
	ConnectionStringEnv string `yaml:"connection_string_env"`
	TenantIDEnv         string `yaml:"tenant_id_env"`
	ClientIDEnv         string `yaml:"client_id_env"`
	ClientSecretEnv     string `yaml:"client_secret_env"`
}

type EndpointsConfig struct {
	Dir             string        `yaml:"dir"`
	DefaultCacheTTL time.Duration `yaml:"default_cache_ttl"`
}

type StoreConfig struct {
	Path             string        `yaml:"path"`
	HistoryRetention time.Duration `yaml:"history_retention"`
}

type CacheConfig struct {
	MaxBytes int64 `yaml:"max_bytes"`
	// MaxStale is how long after its TTL a result may still be served when
	// the source is unavailable; 0 disables it.
	MaxStale time.Duration `yaml:"max_stale"`
}

var sizeRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)? ?([KMGT]i?B|B)$`)

var sourceNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Load reads the YAML file at path, applies defaults and environment
// overrides, and validates the result. getenv is used for every environment
// lookup (overrides and secrets).
func Load(path string, getenv func(string) string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	defer func() { _ = f.Close() }()

	c := &Config{getenv: getenv}
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}

	c.applyDefaults()
	if err := c.applyEnv(); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) applyDefaults() {
	setStr := func(p *string, def string) {
		if *p == "" {
			*p = def
		}
	}
	setStr(&c.Server.Addr, ":8080")
	if c.Server.MaxRows == 0 {
		c.Server.MaxRows = 100000
	}
	setStr(&c.Engine.MemoryLimit, "2GB")
	if c.Engine.MaxConnections == 0 {
		c.Engine.MaxConnections = 8
	}
	if c.Engine.QueryTimeout == 0 {
		c.Engine.QueryTimeout = 30 * time.Second
	}
	setStr(&c.Engine.AdHoc.MemoryLimit, "512MB")
	if c.Engine.AdHoc.MaxConnections == 0 {
		c.Engine.AdHoc.MaxConnections = 2
	}
	if c.Engine.AdHoc.QueryTimeout == 0 {
		c.Engine.AdHoc.QueryTimeout = 30 * time.Second
	}
	setStr(&c.Engine.TempDir, "/tmp/ecluse")
	setStr(&c.Engine.MaxTempSize, "10GB")
	setStr(&c.Engine.ExtensionDir, "/opt/ecluse/extensions")
	setStr(&c.Endpoints.Dir, "endpoints")
	if c.Endpoints.DefaultCacheTTL == 0 {
		c.Endpoints.DefaultCacheTTL = 5 * time.Minute
	}
	setStr(&c.Store.Path, "ecluse.db")
	if c.Store.HistoryRetention == 0 {
		c.Store.HistoryRetention = 720 * time.Hour
	}
	if c.Cache.MaxBytes == 0 {
		c.Cache.MaxBytes = 268435456
	}
	if c.Databricks != nil {
		c.Databricks.applyDefaults()
	}
	for i := range c.Sources {
		if s := &c.Sources[i]; s.OAuth.ClientIDEnv != "" || s.OAuth.ClientSecretEnv != "" {
			setStr(&s.OAuth.Scope, "all-apis")
		}
	}
}

func (c *Config) applyEnv() error {
	override := func(name string, dst *string) {
		if v := c.getenv(name); v != "" {
			*dst = v
		}
	}
	override("ECLUSE_ADDR", &c.Server.Addr)
	override("ECLUSE_PUBLIC_URL", &c.Server.PublicURL)
	override("ECLUSE_ENDPOINTS_DIR", &c.Endpoints.Dir)
	override("ECLUSE_STORE_PATH", &c.Store.Path)
	override("ECLUSE_MEMORY_LIMIT", &c.Engine.MemoryLimit)
	if v := c.getenv("ECLUSE_DEV"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("config: ECLUSE_DEV must be a boolean: %w", err)
		}
		c.Dev = b
	}
	return nil
}

func (c *Config) validate() error {
	if !c.Dev && c.Auth.OIDC.Issuer == "" {
		return errors.New("config: auth.oidc.issuer is required unless dev mode is enabled")
	}
	if !c.Dev {
		u, err := url.Parse(c.Server.PublicURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("config: server.public_url (or ECLUSE_PUBLIC_URL) must be an absolute http(s) URL unless dev mode is enabled")
		}
	}
	for role := range c.Auth.Roles {
		switch role {
		case "consumer", "analyst", "admin":
		default:
			return fmt.Errorf("config: auth.roles key %q is not a valid role (want consumer, analyst or admin)", role)
		}
	}
	if err := c.validateLimits(); err != nil {
		return err
	}
	if c.Engine.QueryTimeout > maxQueryTimeout {
		return fmt.Errorf("config: engine.query_timeout %s exceeds the maximum of 10m", c.Engine.QueryTimeout)
	}
	if c.Engine.AdHoc.QueryTimeout > maxQueryTimeout {
		return fmt.Errorf("config: engine.adhoc.query_timeout %s exceeds the maximum of 10m", c.Engine.AdHoc.QueryTimeout)
	}
	if _, err := ParseSize(c.Engine.MaxTempSize); err != nil {
		return fmt.Errorf("config: engine.max_temp_size %w", err)
	}
	if _, err := ParseSize(c.Engine.AdHoc.MemoryLimit); err != nil {
		return fmt.Errorf("config: engine.adhoc.memory_limit %w", err)
	}
	if c.Cache.MaxStale > maxStale {
		return fmt.Errorf("config: cache.max_stale %s exceeds the maximum of 24h", c.Cache.MaxStale)
	}
	if contains(c.Engine.TempDir, c.Store.Path) {
		return fmt.Errorf("config: engine.temp_dir %q must not contain the store database %q", c.Engine.TempDir, c.Store.Path)
	}
	if c.Databricks != nil {
		if err := c.Databricks.validate(c.Dev); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i, s := range c.Sources {
		if !sourceNameRE.MatchString(s.Name) {
			return fmt.Errorf("config: sources[%d].name %q must match %s", i, s.Name, sourceNameRE)
		}
		if reservedSourceNames[s.Name] {
			return fmt.Errorf("config: sources[%d].name %q is reserved by DuckDB", i, s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("config: duplicate source name %q", s.Name)
		}
		seen[s.Name] = true
		if s.Type != "unity_catalog" {
			return fmt.Errorf("config: sources[%d].type %q unsupported (want \"unity_catalog\")", i, s.Type)
		}
		if s.Endpoint == "" {
			return fmt.Errorf("config: sources[%d].endpoint (source %q) is required", i, s.Name)
		}
		if _, ok := parseEndpoint(s.Endpoint); !ok {
			return fmt.Errorf("config: sources[%d].endpoint (source %q) must be an http(s) URL with a host and no credentials, query or fragment", i, s.Name)
		}
		if err := c.validateSourceAuth(i, s); err != nil {
			return err
		}
		if err := validateDatabricksOnly(i, s); err != nil {
			return err
		}
	}
	return nil
}

// validateSourceAuth requires exactly one authentication mode per source:
// a static token, or OAuth client credentials (both variables), the latter
// only over https outside dev so the client secret never travels in clear.
func (c *Config) validateSourceAuth(i int, s SourceConfig) error {
	switch {
	case s.TokenEnv == "" && !s.UsesOAuth():
		return fmt.Errorf("config: sources[%d] (source %q): set token_env or oauth", i, s.Name)
	case s.TokenEnv != "" && s.UsesOAuth():
		return fmt.Errorf("config: sources[%d] (source %q): set token_env or oauth, not both", i, s.Name)
	case s.UsesOAuth() && (s.OAuth.ClientIDEnv == "" || s.OAuth.ClientSecretEnv == ""):
		return fmt.Errorf("config: sources[%d] (source %q): oauth needs both oauth.client_id_env and oauth.client_secret_env", i, s.Name)
	case s.UsesOAuth() && (len(s.OAuth.Scope) > maxOAuthScopeLen || !oauthScopeRE.MatchString(s.OAuth.Scope)):
		return fmt.Errorf("config: sources[%d] (source %q): oauth.scope must be space-separated scopes such as all-apis or unity-catalog:read (at most %d characters)", i, s.Name, maxOAuthScopeLen)
	case s.UsesOAuth() && !c.Dev:
		if u, err := url.Parse(s.Endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("config: sources[%d] (source %q): oauth requires an https endpoint unless dev mode is enabled", i, s.Name)
		}
	}
	return nil
}

// maxQueryTimeout bounds how long a query keeps using a token after its
// renewal: renewal happens at 75 % of a token's lifetime (45 min for one
// hour), so a query admitted just before ends well before the expiry.
const maxQueryTimeout = 10 * time.Minute

// maxStale bounds cache.max_stale.
const maxStale = 24 * time.Hour

// reservedSourceNames are DuckDB's built-in database names: a source using
// one could never attach.
var reservedSourceNames = map[string]bool{"memory": true, "system": true, "temp": true, "main": true}

// validateLimits refuses negative values: a negative limit would otherwise
// silently disable the safeguard it configures (zero selects the default).
func (c *Config) validateLimits() error {
	checks := []struct {
		key string
		neg bool
	}{
		{"server.max_rows", c.Server.MaxRows < 0},
		{"engine.max_connections", c.Engine.MaxConnections < 0},
		{"engine.threads", c.Engine.Threads < 0},
		{"engine.query_timeout", c.Engine.QueryTimeout < 0},
		{"engine.adhoc.max_connections", c.Engine.AdHoc.MaxConnections < 0},
		{"engine.adhoc.threads", c.Engine.AdHoc.Threads < 0},
		{"engine.adhoc.query_timeout", c.Engine.AdHoc.QueryTimeout < 0},
		{"cache.max_stale", c.Cache.MaxStale < 0},
		{"endpoints.default_cache_ttl", c.Endpoints.DefaultCacheTTL < 0},
		{"store.history_retention", c.Store.HistoryRetention < 0},
		{"cache.max_bytes", c.Cache.MaxBytes < 0},
	}
	for _, ch := range checks {
		if ch.neg {
			return fmt.Errorf("config: %s must not be negative", ch.key)
		}
	}
	return nil
}

// contains reports whether file is dir itself or lies under dir. Symlinks of
// the existing part of both paths are resolved first.
func contains(dir, file string) bool {
	d, f := resolve(dir), resolve(file)
	if d == "" || f == "" {
		return true // unresolvable: refuse rather than guess
	}
	rel, err := filepath.Rel(d, f)
	if err != nil {
		return true
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// resolve returns an absolute path with the symlinks of its longest existing
// prefix resolved; "" when it cannot be computed.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	rest := ""
	for cur := abs; ; cur = filepath.Dir(cur) {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest)
		}
		if cur == filepath.Dir(cur) {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// Secret returns the value of the named environment variable. The error
// names the variable, never a value.
func (c *Config) Secret(envName string) (string, error) {
	if envName == "" {
		return "", errors.New("config: secret environment variable name is empty")
	}
	v := c.getenv(envName)
	if v == "" {
		return "", fmt.Errorf("config: environment variable %s is not set or empty", envName)
	}
	return v, nil
}

// SecretValues returns every resolved secret value referenced by the
// configuration, for log redaction.
func (c *Config) SecretValues() []string {
	names := []string{c.Auth.SessionSecretEnv, c.Auth.OIDC.ClientSecretEnv}
	for _, s := range c.Sources {
		names = append(names, s.TokenEnv, s.OAuth.ClientIDEnv, s.OAuth.ClientSecretEnv, s.Azure.ConnectionStringEnv,
			s.Azure.TenantIDEnv, s.Azure.ClientIDEnv, s.Azure.ClientSecretEnv)
	}
	if d := c.Databricks; d != nil {
		names = append(names, d.OAuth.ClientIDEnv, d.OAuth.ClientSecretEnv)
	}
	var out []string
	for _, n := range names {
		if n == "" {
			continue
		}
		if v := c.getenv(n); v != "" {
			out = append(out, v)
		}
	}
	return out
}
