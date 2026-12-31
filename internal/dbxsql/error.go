package dbxsql

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Samibgh/ecluse/internal/engine"
)

// Error is a failure reported by the workspace. It never carries the message
// of a statement: Databricks quotes the values of the table and of the
// parameters in it.
type Error struct {
	HTTP        int    // 0: no answer
	Code        string // error_code of the API
	SQLState    string
	StatementID string // to find the statement in the Databricks query history
	Column      int    // position, from 1, of a value that could not be read
	Cause       engine.Failure
	Err         error // a network or token error, free of statement data
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("databricks: ")
	switch {
	case e.Err != nil:
		b.WriteString(e.Err.Error())
	case e.Column != 0: // not its name, which a PIVOT takes from the data
		fmt.Fprintf(&b, "unreadable value in column %d", e.Column)
	default:
		b.WriteString("statement failed")
	}
	for _, f := range []struct{ name, v string }{{"code", e.Code}, {"sqlstate", e.SQLState}, {"statement_id", e.StatementID}} {
		if f.v != "" {
			fmt.Fprintf(&b, " %s=%s", f.name, f.v)
		}
	}
	if e.HTTP != 0 {
		fmt.Fprintf(&b, " http=%d", e.HTTP)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// Failure tells the cache and the API why the query failed.
func (e *Error) Failure() engine.Failure { return e.Cause }

var identifierRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// identifier returns s when it looks like a code, "" otherwise.
func identifier(s string) string {
	if identifierRE.MatchString(s) {
		return s
	}
	return ""
}

// insufficientPrivilege is the SQLSTATE of a statement refused by Unity Catalog.
const insufficientPrivilege = "42501"

func causeOf(status int, code, sqlState string) engine.Failure {
	switch {
	case status == 401, status == 403, sqlState == insufficientPrivilege:
		return engine.FailureDenied
	case status == 408, status == 429, status >= 500:
		return engine.FailureUnavailable
	}
	switch code {
	case "UNAUTHENTICATED", "PERMISSION_DENIED":
		return engine.FailureDenied
	case "TEMPORARILY_UNAVAILABLE", "WORKSPACE_TEMPORARILY_UNAVAILABLE", "RESOURCE_EXHAUSTED", "SERVICE_UNDER_MAINTENANCE":
		return engine.FailureUnavailable
	}
	return engine.FailureOther
}
