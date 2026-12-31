// Package store is Écluse's internal persistence: API keys, query history
// and the admin audit trail.
package store

import (
	"context"
	"errors"
	"time"
)

// Errors returned by key lookup and revocation.
var (
	ErrKeyNotFound = errors.New("api key not found")
	ErrKeyRevoked  = errors.New("api key revoked")
	ErrKeyExpired  = errors.New("api key expired")
)

// APIKey is the stored metadata of an API key. The plaintext is never kept.
type APIKey struct {
	ID, Name, Prefix string
	Roles            []string
	CreatedAt        time.Time
	ExpiresAt        *time.Time
	RevokedAt        *time.Time
	LastUsedAt       *time.Time
}

// QueryLog is one entry of the query history.
// Kind is "endpoint" or "sql"; Status is "ok", "error", "timeout" or "denied".
// Target is truncated to 2000 characters on write.
type QueryLog struct {
	At                    time.Time
	Subject, Kind, Target string
	Status                string
	DurationMs            int64
	Rows                  int
	Cached                bool
	Stale                 bool // answered with a result past its TTL, the source being unavailable
}

// AuditEvent is one entry of the admin audit trail.
type AuditEvent struct {
	At                    time.Time
	Actor, Action, Target string
}

// Store persists API keys, query history and the audit trail.
type Store interface {
	CreateAPIKey(ctx context.Context, name string, roles []string, expiresAt *time.Time) (plaintext string, key APIKey, err error)
	// LookupAPIKey validates a plaintext key and updates LastUsedAt on success.
	// The LastUsedAt update is best-effort: its failure does not fail the lookup.
	LookupAPIKey(ctx context.Context, plaintext string) (APIKey, error)
	ListAPIKeys(ctx context.Context) ([]APIKey, error)
	RevokeAPIKey(ctx context.Context, id string) error
	RecordQuery(ctx context.Context, q QueryLog) error
	// ListQueries returns the most recent entries first. An empty subject
	// returns all subjects; limit <= 0 uses a default of 100.
	ListQueries(ctx context.Context, subject string, limit int) ([]QueryLog, error)
	RecordAudit(ctx context.Context, e AuditEvent) error
	// Purge deletes query history older than before and returns the number
	// of rows deleted. The audit trail is never purged.
	Purge(ctx context.Context, before time.Time) (int64, error)
	Close() error
}
