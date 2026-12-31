// Package doctor checks an Écluse installation: configuration, Entra,
// Databricks / Unity Catalog grants and a real table read. It is shared by
// the `ecluse doctor` command and the admin Diagnostic page, and it never
// changes anything. A result carries a classification and a fix, never a
// secret value nor a raw upstream error message.
package doctor

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
)

type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// Result is the outcome of one check.
type Result struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
	Doc     string `json:"doc,omitempty"`
}

// Report is the outcome of a run. OK is true when no check failed.
type Report struct {
	Results []Result `json:"results"`
	OK      bool     `json:"ok"`
}

// Check is one verification. When a check listed in Needs did not end ok or
// warn, Run skips this one without calling it.
type Check struct {
	ID, Title string
	Needs     []string
	Run       func(ctx context.Context, s *State) Result
}

// TableReader reads one row of a published table through the engine.
type TableReader interface {
	ReadOne(ctx context.Context, source, schema, table string) error
}

// State is shared by the checks of one run. Values passes data from one
// check to the next (a token, the tables found).
type State struct {
	Cfg    *config.Config
	HTTP   *http.Client
	Now    func() time.Time
	Reader TableReader
	// ProbeHost checks that a storage host answers over HTTPS; nil means
	// defaultProbe with HTTP.
	ProbeHost func(ctx context.Context, host string) error
	Values    map[string]any
	// EndpointTables returns the source.schema.table names read by the loaded
	// endpoints that DuckDB runs; nil when no endpoint is loaded (command line).
	EndpointTables func() []string
	// RefusedEndpoints returns the endpoint files refused by the server; nil on
	// the command line.
	RefusedEndpoints func() []string
	// ContainerMemory is the memory limit of the container in bytes; 0 when
	// there is none.
	ContainerMemory int64
}

// Run executes checks in order and scrubs every result of the configured
// secret values and of credential-shaped substrings.
func Run(ctx context.Context, s *State, checks []Check) Report {
	if s.Values == nil {
		s.Values = map[string]any{}
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	var secrets []string
	if s.Cfg != nil {
		secrets = s.Cfg.SecretValues()
	}
	status := map[string]Status{}
	rep := Report{OK: true}
	for _, c := range checks {
		res := runOne(ctx, s, c, status)
		res.ID, res.Title = c.ID, c.Title
		res.Message = scrub(res.Message, secrets)
		res.Fix = scrub(res.Fix, secrets)
		status[c.ID] = res.Status
		if res.Status == StatusFail {
			rep.OK = false
		}
		rep.Results = append(rep.Results, res)
	}
	return rep
}

// LoadFailure is the report of a configuration that did not load. The
// error can quote a value of the file, so it is scrubbed like every result;
// no secret value is known at this point.
func LoadFailure(err error) Report {
	return Report{Results: []Result{{ID: "config", Title: "Configuration and secrets", Status: StatusFail,
		Message: scrub(err.Error(), nil), Fix: "fix the configuration file, then run ecluse doctor again"}}}
}

func runOne(ctx context.Context, s *State, c Check, status map[string]Status) Result {
	for _, n := range c.Needs {
		switch status[n] {
		case StatusOK, StatusWarn:
		case StatusSkip:
			return Result{Status: StatusSkip, Message: "skipped: " + n + " was skipped"}
		case StatusFail:
			return Result{Status: StatusSkip, Message: "skipped: " + n + " failed"}
		default:
			return Result{Status: StatusSkip, Message: "skipped: " + n + " did not run"}
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{Status: StatusFail, Message: "diagnostic cancelled or timed out"}
	}
	return c.Run(ctx, s)
}

const redacted = "[redacted]"

var (
	sasSigRE = regexp.MustCompile(`(?i)\bsig=[^&\s"]+`)
	bearerRE = regexp.MustCompile(`(?i)\bBearer [^\s"]+`)
)

// scrub replaces every secret value, SAS signature and bearer token in msg.
func scrub(msg string, secrets []string) string {
	if msg == "" {
		return msg
	}
	sorted := append([]string(nil), secrets...)
	// Longest first, so a secret containing another is replaced whole.
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, v := range sorted {
		if v != "" {
			msg = strings.ReplaceAll(msg, v, redacted)
		}
	}
	msg = sasSigRE.ReplaceAllString(msg, "sig="+redacted)
	return bearerRE.ReplaceAllString(msg, "Bearer "+redacted)
}

// Default returns the ordered list of checks.
func Default() []Check {
	return []Check{configCheck(), oidcCheck(), tokenCheck(), unityAccessCheck(), catalogCheck(),
		externalAccessCheck(), credentialsCheck(), prefixesCheck(), readCheck(),
		databricksCheck(), sensitiveTablesCheck(), warningsCheck()}
}

const minSessionSecretBytes = 32

// configCheck (#1): every environment variable the configuration names is
// set, and the session secret is long enough outside dev mode. Only names
// are reported, never values.
func configCheck() Check {
	return Check{ID: "config", Title: "Configuration and secrets", Run: func(_ context.Context, s *State) Result {
		cfg := s.Cfg
		var missing, problems []string
		need := func(name string) {
			if name == "" {
				return
			}
			if _, err := cfg.Secret(name); err != nil {
				missing = append(missing, name)
			}
		}
		if !cfg.Dev {
			name := cfg.Auth.SessionSecretEnv
			if name == "" {
				problems = append(problems, "auth.session_secret_env is not set")
			} else if v, err := cfg.Secret(name); err != nil {
				missing = append(missing, name)
			} else if len(v) < minSessionSecretBytes {
				problems = append(problems, fmt.Sprintf("%s is too short (at least %d bytes)", name, minSessionSecretBytes))
			}
		}
		need(cfg.Auth.OIDC.ClientSecretEnv)
		for _, src := range cfg.Sources {
			for _, n := range []string{src.TokenEnv, src.OAuth.ClientIDEnv, src.OAuth.ClientSecretEnv,
				src.Azure.ConnectionStringEnv, src.Azure.TenantIDEnv, src.Azure.ClientIDEnv, src.Azure.ClientSecretEnv} {
				need(n)
			}
		}
		if d := cfg.Databricks; d != nil {
			need(d.OAuth.ClientIDEnv)
			need(d.OAuth.ClientSecretEnv)
		}
		if len(missing) == 0 && len(problems) == 0 {
			return Result{Status: StatusOK, Message: "configuration loaded; every named secret is present"}
		}
		msgs := problems
		if len(missing) > 0 {
			msgs = append([]string{"missing or empty: " + strings.Join(missing, ", ")}, problems...)
		}
		fix := "set " + strings.Join(append(missing, sessionName(cfg, problems)...), ", ") +
			" in the secrets file (secrets.env or the Kubernetes secret), then restart"
		return Result{Status: StatusFail, Message: strings.Join(msgs, "; "), Fix: fix, Doc: "docs/installation.md#5-secrets"}
	}}
}

// sessionName returns the session secret variable (or the config key) when a
// problem concerns it, so the fix names what to set.
func sessionName(cfg *config.Config, problems []string) []string {
	if len(problems) == 0 {
		return nil
	}
	if cfg.Auth.SessionSecretEnv == "" {
		return []string{"auth.session_secret_env (and that variable, at least 32 random bytes)"}
	}
	return []string{cfg.Auth.SessionSecretEnv + " (at least 32 random bytes)"}
}

// warningsCheck (#12): settings that load but do nothing or weaken security.
func warningsCheck() Check {
	return Check{ID: "warnings", Title: "Configuration warnings", Run: func(_ context.Context, s *State) Result {
		cfg := s.Cfg
		var warns []string
		if cfg.Dev {
			warns = append(warns, "dev mode is enabled: authentication is bypassed; never use it in production")
		}
		for _, src := range cfg.Sources {
			if src.Azure != (config.AzureConfig{}) && isDatabricks(src.Endpoint) {
				warns = append(warns, fmt.Sprintf("source %s: the azure block has no effect on Databricks reads (Unity Catalog vends the storage credentials)", src.Name))
			}
		}
		if w := cfg.MemoryWarning(s.ContainerMemory); w != "" {
			warns = append(warns, w)
		}
		if s.RefusedEndpoints != nil {
			if names := s.RefusedEndpoints(); len(names) > 0 {
				warns = append(warns, "endpoint files refused, the server log says why: "+strings.Join(names, ", "))
			}
		}
		if len(warns) == 0 {
			return Result{Status: StatusOK, Message: "no warnings"}
		}
		return Result{Status: StatusWarn, Message: strings.Join(warns, "; ")}
	}}
}

func isDatabricks(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Hostname()), ".azuredatabricks.net")
}
