package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

// Failure is why an operation failed, as far as serving an older result is
// concerned.
type Failure int

const (
	// FailureOther is everything else, unknown causes included: no older
	// result may be served.
	FailureOther Failure = iota
	// FailureUnavailable means Databricks or the storage could not answer.
	FailureUnavailable
	// FailureDenied means access was refused.
	FailureDenied
)

func (f Failure) String() string {
	switch f {
	case FailureUnavailable:
		return "unavailable"
	case FailureDenied:
		return "denied"
	}
	return "other"
}

// ErrBusy is returned when no connection became free within the queue wait.
var ErrBusy = errors.New("engine: no connection available")

// NotReadyError is ErrNotReady with the reason the engine is not ready.
type NotReadyError struct{ Cause Failure }

func (e *NotReadyError) Error() string        { return ErrNotReady.Error() }
func (e *NotReadyError) Is(target error) bool { return target == ErrNotReady }

// The extensions report remote failures as text only. Codes are matched as
// whole numbers once URLs are removed, so an identifier in a path is not
// mistaken for a status.
var (
	failureURL  = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)
	deniedText  = regexp.MustCompile(`(?i)\b(401|403|unauthorized|forbidden|permission.?denied|access.?denied|unauthenticated)\b|AuthenticationFailed|Authorization\w*(Failure|Mismatch)|InsufficientAccountPermissions`)
	unavailText = regexp.MustCompile(`(?i)\bHTTP (408|429|5\d\d)\b|\b50[0-4]\b|ServerBusy|could(n't| not) (resolve|connect)|connection (refused|reset|timed out)|tim(ed|e) ?out|server returned nothing|fail(ed)? to get a new connection`)
)

// remoteErrorTypes are the DuckDB error classes a failed remote access can
// take. ErrorTypeInvalid is what the azure extension's exceptions become.
var remoteErrorTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeIO:         true,
	duckdb.ErrorTypeHTTP:       true,
	duckdb.ErrorTypeConnection: true,
	duckdb.ErrorTypeNetwork:    true,
	duckdb.ErrorTypeInvalid:    true,
}

// FailureOf classifies err. A refusal wins over unavailability, and whatever
// is not recognised is FailureOther (fail closed).
func FailureOf(err error) Failure {
	var (
		sqlErr   *SQLError
		notReady *NotReadyError
		scrubbed *scrubbedError
		known    interface{ Failure() Failure }
		status   *dbxoauth.StatusError
		duck     *duckdb.Error
	)
	switch {
	case err == nil, errors.As(err, &sqlErr):
		return FailureOther
	case errors.As(err, &known): // an error of another source, which knows its cause
		return known.Failure()
	case errors.As(err, &notReady):
		return notReady.Cause
	case errors.As(err, &scrubbed):
		return FailureOf(scrubbed.orig)
	case errors.As(err, &status):
		return statusFailure(status.Code)
	case errors.Is(err, ErrTimeout):
		if deniedText.MatchString(failureURL.ReplaceAllString(err.Error(), "")) {
			return FailureDenied
		}
		return FailureUnavailable
	case errors.As(err, &duck):
		return duckFailure(duck)
	case errors.Is(err, context.DeadlineExceeded), isNetworkError(err):
		return FailureUnavailable
	}
	return FailureOther
}

// statusFailure classifies an answer of the token endpoint: it refuses
// credentials with several 4xx codes (400 invalid_client included).
func statusFailure(code int) Failure {
	switch {
	case code == http.StatusRequestTimeout, code == http.StatusTooManyRequests, code >= 500:
		return FailureUnavailable
	case code >= 400:
		return FailureDenied
	}
	return FailureOther
}

func duckFailure(e *duckdb.Error) Failure {
	if e.Type == duckdb.ErrorTypePermission {
		return FailureDenied
	}
	if !remoteErrorTypes[e.Type] {
		return FailureOther
	}
	msg := failureURL.ReplaceAllString(e.Msg, "")
	switch {
	case deniedText.MatchString(msg):
		return FailureDenied
	case unavailText.MatchString(msg):
		return FailureUnavailable
	}
	return FailureOther
}

// isNetworkError leaves TLS verification failures out: they are not an
// outage.
func isNetworkError(err error) bool {
	var (
		op  *net.OpError
		dns *net.DNSError
		ne  net.Error
	)
	return errors.As(err, &op) || errors.As(err, &dns) || (errors.As(err, &ne) && ne.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
