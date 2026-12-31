package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

type selfClassified struct{}

func (selfClassified) Error() string    { return "HTTP 503" }
func (selfClassified) Failure() Failure { return FailureDenied }

func TestFailureOf(t *testing.T) {
	duck := func(typ duckdb.ErrorType, msg string) error { return &duckdb.Error{Type: typ, Msg: msg} }
	const u = "'https://adb-1.azuredatabricks.net/api/2.1/unity-catalog/schemas?catalog_name=c'"
	cases := []struct {
		name string
		err  error
		want Failure
	}{
		{"nil", nil, FailureOther},
		{"plain", errors.New("x"), FailureOther},
		{"classifies itself", fmt.Errorf("w: %w", selfClassified{}), FailureDenied},
		{"rows", ErrTooManyRows, FailureOther},
		{"busy", ErrBusy, FailureOther},
		{"sql", &SQLError{Msg: "HTTP 503"}, FailureOther},
		{"canceled", context.Canceled, FailureOther},
		{"timeout", ErrTimeout, FailureUnavailable},
		{"deadline", context.DeadlineExceeded, FailureUnavailable},
		{"net", &net.OpError{Op: "dial", Err: errors.New("refused")}, FailureUnavailable},
		{"not ready, denied", &NotReadyError{Cause: FailureDenied}, FailureDenied},
		{"not ready, unavailable", &NotReadyError{Cause: FailureUnavailable}, FailureUnavailable},
		{"not ready, unknown", &NotReadyError{}, FailureOther},
		{"token 400", &dbxoauth.StatusError{Code: 400, Msg: "m"}, FailureDenied},
		{"token 401", &dbxoauth.StatusError{Code: 401, Msg: "m"}, FailureDenied},
		{"token 403", &dbxoauth.StatusError{Code: 403, Msg: "m"}, FailureDenied},
		{"token 408", &dbxoauth.StatusError{Code: 408, Msg: "m"}, FailureUnavailable},
		{"token 429", &dbxoauth.StatusError{Code: 429, Msg: "m"}, FailureUnavailable},
		{"token 500", &dbxoauth.StatusError{Code: 500, Msg: "m"}, FailureUnavailable},
		{"token 503", &dbxoauth.StatusError{Code: 503, Msg: "m"}, FailureUnavailable},
		{"token 302", &dbxoauth.StatusError{Code: 302, Msg: "m"}, FailureOther},
		// Texts recorded from the unity_catalog, delta and azure extensions (DuckDB 2.0.1).
		{"unity 401", duck(duckdb.ErrorTypeIO, "IO Error: Request to "+u+" failed (HTTP 401): Unauthorized\nResponse body: {}"), FailureDenied},
		{"unity 403", duck(duckdb.ErrorTypeIO, "IO Error: Request to "+u+" failed (HTTP 403): Forbidden\nResponse body: {}"), FailureDenied},
		{"unity 500", duck(duckdb.ErrorTypeHTTP, "HTTP Error: Request returned HTTP 500 for HTTP GET to "+u), FailureUnavailable},
		{"unity hangs up", duck(duckdb.ErrorTypeIO, "IO Error: Server returned nothing (no headers, no data) error for HTTP GET to "+u), FailureUnavailable},
		{"storage unresolved", duck(duckdb.ErrorTypeInvalid, "Invalid Error: Fail to get a new connection for: https://x.dfs.core.windows.net. Could not resolve hostname"), FailureUnavailable},
		// Other wordings.
		{"permission type", duck(duckdb.ErrorTypePermission, "Permission Error: no"), FailureDenied},
		{"azure auth failed", duck(duckdb.ErrorTypeInvalid, "Invalid Error: AuthenticationFailed"), FailureDenied},
		{"azure not authorized", duck(duckdb.ErrorTypeIO, "IO Error: AuthorizationPermissionMismatch"), FailureDenied},
		{"databricks denied", duck(duckdb.ErrorTypeHTTP, "HTTP Error: PERMISSION_DENIED"), FailureDenied},
		{"refused connection", duck(duckdb.ErrorTypeConnection, "Connection Error: Connection refused"), FailureUnavailable},
		{"timed out", duck(duckdb.ErrorTypeNetwork, "Network Error: operation timed out"), FailureUnavailable},
		{"missing file", duck(duckdb.ErrorTypeIO, "IO Error: No files found that match the pattern"), FailureOther},
		{"denied wins", duck(duckdb.ErrorTypeIO, "IO Error: HTTP 403 then timed out"), FailureDenied},
		{"denied wins over an overall timeout", fmt.Errorf("%w: %v", ErrTimeout, "HTTP 403"), FailureDenied},
		{"number inside a URL", duck(duckdb.ErrorTypeIO, "IO Error: cannot read https://h/a/403/503/f"), FailureOther},
		{"user SQL class", duck(duckdb.ErrorTypeCatalog, "Catalog Error: table HTTP 503 does not exist"), FailureOther},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FailureOf(c.err); got != c.want {
				t.Errorf("FailureOf = %v, want %v", got, c.want)
			}
			if c.err == nil {
				return
			}
			if got := FailureOf(fmt.Errorf("a: %w", c.err)); got != c.want {
				t.Errorf("wrapped: %v, want %v", got, c.want)
			}
		})
	}
}

func TestFailureSurvivesTokenScrubbing(t *testing.T) {
	e := &Embedded{tokens: map[string]time.Time{"tok-123": time.Now().Add(time.Hour)}}
	orig := &duckdb.Error{Type: duckdb.ErrorTypeIO, Msg: "IO Error: HTTP 403 tok-123"}
	if got := FailureOf(fmt.Errorf("x: %w", e.scrubTokens(orig))); got != FailureDenied {
		t.Errorf("scrubbed: %v, want denied", got)
	}
}

func TestNotReadyErrorIsErrNotReady(t *testing.T) {
	if !errors.Is(&NotReadyError{Cause: FailureDenied}, ErrNotReady) {
		t.Error("NotReadyError must match ErrNotReady")
	}
}
