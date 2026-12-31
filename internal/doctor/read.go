package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
)

const (
	docEntra   = "docs/azure-setup.md#2-entra-app-registration-for-the-api-audience"
	docStorage = "docs/azure-setup.md#4-storage-access-adls-gen2"
	docNetwork = "docs/azure-setup.md#outbound-egress"
)

// oidcCheck (#2): the issuer is a v2.0 Entra issuer and its discovery
// document answers.
func oidcCheck() Check {
	return Check{ID: "oidc", Title: "Entra sign-in (OIDC)", Needs: []string{"config"}, Run: func(ctx context.Context, s *State) Result {
		cfg := s.Cfg
		if cfg.Dev {
			return Result{Status: StatusSkip, Message: "dev mode: sign-in not used"}
		}
		issuer := cfg.Auth.OIDC.Issuer
		if !strings.HasSuffix(strings.TrimRight(issuer, "/"), "/v2.0") {
			return Result{Status: StatusFail, Message: "auth.oidc.issuer is not a v2.0 issuer",
				Fix: "set requestedAccessTokenVersion to 2 on the API app and use the v2 issuer https://login.microsoftonline.com/<tenant-id>/v2.0",
				Doc: docEntra}
		}
		if s.HTTP != nil {
			ctx = oidc.ClientContext(ctx, s.HTTP)
		}
		if _, err := auth.NewOIDCVerifier(ctx, issuer, cfg.Auth.OIDC.Audience); err != nil {
			return Result{Status: StatusFail, Message: "OIDC discovery failed for auth.oidc.issuer",
				Fix: "check the tenant ID in auth.oidc.issuer and that Écluse can reach login.microsoftonline.com",
				Doc: docNetwork}
		}
		return Result{Status: StatusOK, Message: "issuer discovered"}
	}}
}

// readCheck (#9): probe the dfs and blob hosts of the first table of each
// source, then read one row of it through the engine. The engine's error is classified, never shown.
func readCheck() Check {
	return Check{ID: "read", Title: "Real table read", Needs: []string{"prefixes"}, Run: func(ctx context.Context, s *State) Result {
		return perSource(s, "one row read from each source", func(src config.SourceConfig) outcome {
			if s.Reader == nil {
				return outcome{status: StatusSkip, msg: "no engine available"}
			}
			ts := sourceTables(s, src)
			if len(ts) == 0 {
				return outcome{status: StatusSkip, msg: "no table to read"}
			}
			t := ts[0]
			if !isLab(src) {
				v, tested := s.Values[credsKey(src.Name, t.TableID)]
				if err, _ := v.(error); !tested || err != nil {
					return outcome{status: StatusSkip, msg: fmt.Sprintf("%s.%s: credentials not obtained", t.Schema, t.Name)}
				}
			}
			if o := probeStorage(ctx, s, t); o != nil {
				return *o
			}
			err := s.Reader.ReadOne(ctx, src.Name, t.Schema, t.Name)
			if err == nil {
				return outcome{status: StatusOK}
			}
			code, fix, doc := classifyRead(err)
			msg := fmt.Sprintf("read of %s.%s failed (%s)", t.Schema, t.Name, code)
			if code == "not-attached" {
				msg = "sources not attached: " + msg
			}
			return outcome{status: StatusFail, msg: msg, fix: fix, doc: doc}
		})
	}}
}

// classifyRead maps an engine error to a classification code and a fix by
// fixed substrings of known Azure and DuckDB errors.
func classifyRead(err error) (code, fix, doc string) {
	if errors.Is(err, engine.ErrNotReady) {
		return "not-attached", "the sources did not attach: see the token, unity-access and catalog checks, then the server logs", ""
	}
	m := err.Error()
	switch {
	case strings.Contains(m, "user delegation key"):
		return "delegation", "give the access connector Storage Blob Delegator on the storage account", docStorage
	case strings.Contains(m, "403") && (strings.Contains(m, "list request") || strings.Contains(m, "AuthorizationFailure") || strings.Contains(m, "Firewalls")):
		return "firewall", "storage firewall: allow Écluse's egress IP, or use private endpoints for dfs and blob", docNetwork
	case strings.Contains(m, "file system operations are disabled"):
		return "sandbox", "the table location is outside allowed_prefixes: see the prefixes check", docPrefixes
	}
	return "unknown", "read failed for an unknown reason: run ecluse doctor --verbose or check the server logs", ""
}

// EngineReader reads through the running engine.
type EngineReader struct{ E engine.Engine }

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func (r EngineReader) ReadOne(ctx context.Context, source, schema, table string) error {
	_, err := r.E.Query(ctx, engine.Query{
		SQL:     "SELECT 1 FROM " + quoteIdent(source) + "." + quoteIdent(schema) + "." + quoteIdent(table) + " LIMIT 1",
		MaxRows: 1,
	})
	return err
}

// probeTimeout bounds one storage host probe.
const probeTimeout = 10 * time.Second

// defaultProbe sends an anonymous GET to https://host/: any HTTP answer,
// even a refusal, shows that the host resolves and is reachable. No
// credential is sent and the answer is not read.
func defaultProbe(ctx context.Context, hc *http.Client, host string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// storageHosts returns the dfs and blob hosts of an ADLS location, or none.
func storageHosts(loc string) []string {
	m := abfssRE.FindStringSubmatch(loc)
	if m == nil {
		return nil
	}
	return []string{m[2] + ".dfs.core.windows.net", m[2] + ".blob.core.windows.net"}
}

// probeStorage checks every storage host of t; the outcome is nil when all
// answer. The transport error is never shown: it can name addresses.
func probeStorage(ctx context.Context, s *State, t tableInfo) *outcome {
	probe := s.ProbeHost
	if probe == nil {
		hc := httpClient(s)
		probe = func(ctx context.Context, host string) error { return defaultProbe(ctx, hc, host) }
	}
	for _, h := range storageHosts(t.StorageLocation) {
		if probe(ctx, h) == nil {
			continue
		}
		kind := strings.Split(h, ".")[1] // dfs or blob
		return &outcome{status: StatusFail,
			msg: fmt.Sprintf("storage host %s of %s.%s is unreachable from Écluse", h, t.Schema, t.Name),
			fix: fmt.Sprintf("allow Écluse's egress to %s, or with private endpoints add one for %s with the private DNS zone privatelink.%s.core.windows.net", h, kind, kind),
			doc: docNetwork}
	}
	return nil
}
