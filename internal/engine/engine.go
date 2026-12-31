// Package engine runs SQL against an embedded DuckDB that is sandboxed
// after start-up: Écluse only ever reads from attached catalogs.
package engine

import (
	"context"
	"errors"
	"time"
)

// Query is one statement to run. Args are sql.Named values; MaxRows 0 means
// no cap. Internal marks a read of the engine's own state (metrics): it does
// not wait for a connection slot.
type Query struct {
	SQL      string
	Args     []any
	MaxRows  int
	Internal bool
}

// Column describes a result column; Type is the DuckDB type name.
type Column struct{ Name, Type string }

// Result is a fully materialised query result.
type Result struct {
	Columns []Column
	Rows    [][]any
}

// CatalogEntry is one table (or view) of an attached catalog.
type CatalogEntry struct {
	Catalog, Schema, Table string
	Columns                []Column
}

// Engine is the query surface used by the rest of Écluse.
type Engine interface {
	Query(ctx context.Context, q Query) (*Result, error)
	// Prepare checks that sql prepares, without executing it.
	Prepare(ctx context.Context, sql string) error
	Catalog(ctx context.Context) ([]CatalogEntry, error)
	// Ready reports whether every configured source is attached.
	Ready() bool
	// Health is Ready with the reason when it is not.
	Health() Health
	Close() error
}

// Health describes whether an engine can answer.
type Health struct {
	Ready     bool
	EverReady bool
	Cause     Failure   // of the last failure since the last success, even when ready
	Since     time.Time // when not ready but ready before: when it was lost
}

var (
	ErrTooManyRows = errors.New("engine: result exceeds the row cap")
	ErrTimeout     = errors.New("engine: query timed out")
	ErrNotReady    = errors.New("engine: sources not attached yet")
)

// SQLError is a statement mistake (syntax, unknown table or column, bad
// cast...) whose DuckDB message is meant for the person who wrote the SQL.
// Only an allow-list of DuckDB error classes becomes a SQLError: IO, HTTP,
// permission and storage errors can embed URLs or tokens and stay opaque.
type SQLError struct {
	Msg string
	Err error
}

func (e *SQLError) Error() string { return e.Msg }
func (e *SQLError) Unwrap() error { return e.Err }

// SecretFunc resolves the value of an environment variable holding a secret.
type SecretFunc func(envName string) (string, error)
