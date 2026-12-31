package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	keyPrefixLen    = 8
	keySecretLen    = 32
	maxTargetRunes  = 2000
	defaultListSize = 100
)

// Prefix and secret share the unpadded base32 alphabet (A-Z, 2-7).
var keyEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// migrations are applied in order; index+1 is the version number.
// Never edit an applied migration: append a new one.
var migrations = []string{
	`CREATE TABLE api_keys (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL,
		prefix       TEXT NOT NULL UNIQUE,
		key_hash     BLOB NOT NULL,
		roles        TEXT NOT NULL,
		created_at   INTEGER NOT NULL,
		expires_at   INTEGER,
		revoked_at   INTEGER,
		last_used_at INTEGER
	);
	CREATE TABLE query_log (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		at          INTEGER NOT NULL,
		subject     TEXT NOT NULL,
		kind        TEXT NOT NULL,
		target      TEXT NOT NULL,
		status      TEXT NOT NULL,
		duration_ms INTEGER NOT NULL,
		row_count   INTEGER NOT NULL,
		cached      INTEGER NOT NULL
	);
	CREATE INDEX query_log_subject_at ON query_log (subject, at);
	CREATE INDEX query_log_at ON query_log (at);
	CREATE TABLE audit (
		id     INTEGER PRIMARY KEY AUTOINCREMENT,
		at     INTEGER NOT NULL,
		actor  TEXT NOT NULL,
		action TEXT NOT NULL,
		target TEXT NOT NULL
	);`,
	`ALTER TABLE query_log ADD COLUMN stale INTEGER NOT NULL DEFAULT 0`,
}

// SQLite is a Store backed by a local SQLite file. It is safe for
// concurrent use.
type SQLite struct {
	db *sql.DB
}

var _ Store = (*SQLite)(nil)

// OpenSQLite opens (creating if needed) the database at path and applies
// pending migrations.
func OpenSQLite(path string) (*SQLite, error) {
	// Create the file owner-only first; SQLite gives -wal/-shm the same mode.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: create %s: %w", path, err)
	}
	_ = f.Close()
	if err := os.Chmod(path, 0o600); err != nil { // tighten a file from an earlier run
		return nil, fmt.Errorf("store: chmod %s: %w", path, err)
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	s := &SQLite{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = db.Close()
			return nil, fmt.Errorf("store: chmod %s: %w", path+suffix, err)
		}
	}
	return s, nil
}

func (s *SQLite) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: schema_version: %w", err)
	}
	var current int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&current); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	for i := current; i < len(migrations); i++ {
		if err := s.applyMigration(i+1, migrations[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLite) applyMigration(version int, stmt string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: migration %d: %w", version, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(stmt); err != nil {
		return fmt.Errorf("store: migration %d: %w", version, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (?, ?)`, version, nowMs()); err != nil {
		return fmt.Errorf("store: migration %d: %w", version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migration %d: %w", version, err)
	}
	return nil
}

// Close closes the database.
func (s *SQLite) Close() error { return s.db.Close() }

func nowMs() int64 { return time.Now().UnixMilli() }

func toMs(t time.Time) int64 { return t.UnixMilli() }

func fromMs(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func nullMs(t *time.Time) any {
	if t == nil {
		return nil
	}
	return toMs(*t)
}

func ptrTime(ms sql.NullInt64) *time.Time {
	if !ms.Valid {
		return nil
	}
	t := fromMs(ms.Int64)
	return &t
}

func randomBase32(n int) (string, error) {
	b := make([]byte, n) // n bytes encode to >= n characters
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return keyEncoding.EncodeToString(b)[:n], nil
}

func hashKey(plaintext string) []byte {
	h := sha256.Sum256([]byte(plaintext))
	return h[:]
}

// parseKey splits "ecl_<prefix>_<secret>" strictly.
func parseKey(plaintext string) (prefix string, ok bool) {
	parts := strings.Split(plaintext, "_")
	if len(parts) != 3 || parts[0] != "ecl" || len(parts[1]) != keyPrefixLen || len(parts[2]) != keySecretLen {
		return "", false
	}
	for _, p := range parts[1:] {
		for _, c := range p {
			if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
				return "", false
			}
		}
	}
	return parts[1], true
}

func isUniqueViolation(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}

// CreateAPIKey generates a key and stores its prefix and SHA-256 hash. The
// plaintext is returned once and never stored.
func (s *SQLite) CreateAPIKey(ctx context.Context, name string, roles []string, expiresAt *time.Time) (string, APIKey, error) {
	if roles == nil {
		roles = []string{}
	}
	rolesJSON, err := json.Marshal(roles)
	if err != nil {
		return "", APIKey{}, err
	}
	now := time.Now().UTC()
	id := uuid.NewString()
	// A prefix collision is astronomically unlikely: retry once, then fail.
	for attempt := 0; attempt < 2; attempt++ {
		prefix, err := randomBase32(keyPrefixLen)
		if err != nil {
			return "", APIKey{}, fmt.Errorf("store: generate key: %w", err)
		}
		secret, err := randomBase32(keySecretLen)
		if err != nil {
			return "", APIKey{}, fmt.Errorf("store: generate key: %w", err)
		}
		plaintext := "ecl_" + prefix + "_" + secret
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO api_keys (id, name, prefix, key_hash, roles, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, name, prefix, hashKey(plaintext), string(rolesJSON), toMs(now), nullMs(expiresAt))
		if err != nil {
			if isUniqueViolation(err) {
				continue
			}
			return "", APIKey{}, fmt.Errorf("store: create api key: %w", err)
		}
		key := APIKey{ID: id, Name: name, Prefix: prefix, Roles: roles, CreatedAt: fromMs(toMs(now))}
		if expiresAt != nil {
			e := fromMs(toMs(*expiresAt))
			key.ExpiresAt = &e
		}
		return plaintext, key, nil
	}
	return "", APIKey{}, errors.New("store: create api key: prefix collision")
}

const keyColumns = `id, name, prefix, roles, created_at, expires_at, revoked_at, last_used_at`

type scanner interface{ Scan(dest ...any) error }

// scanKey scans keyColumns, preceded by any extra destinations.
func scanKey(r scanner, extra ...any) (APIKey, error) {
	var (
		k                      APIKey
		roles                  string
		created                int64
		expires, revoked, used sql.NullInt64
	)
	if err := r.Scan(append(extra, &k.ID, &k.Name, &k.Prefix, &roles, &created, &expires, &revoked, &used)...); err != nil {
		return APIKey{}, err
	}
	if err := json.Unmarshal([]byte(roles), &k.Roles); err != nil {
		return APIKey{}, fmt.Errorf("store: decode roles: %w", err)
	}
	k.CreatedAt = fromMs(created)
	k.ExpiresAt, k.RevokedAt, k.LastUsedAt = ptrTime(expires), ptrTime(revoked), ptrTime(used)
	return k, nil
}

// LookupAPIKey validates a plaintext key. Malformed input, unknown prefix and
// wrong secret all yield ErrKeyNotFound. LastUsedAt is updated best-effort on success only.
func (s *SQLite) LookupAPIKey(ctx context.Context, plaintext string) (APIKey, error) {
	prefix, ok := parseKey(plaintext)
	if !ok {
		return APIKey{}, ErrKeyNotFound
	}
	var stored []byte
	row := s.db.QueryRowContext(ctx, `SELECT key_hash, `+keyColumns+` FROM api_keys WHERE prefix = ?`, prefix)
	k, err := scanKey(row, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrKeyNotFound
	}
	if err != nil {
		return APIKey{}, fmt.Errorf("store: lookup api key: %w", err)
	}
	if subtle.ConstantTimeCompare(stored, hashKey(plaintext)) != 1 {
		return APIKey{}, ErrKeyNotFound
	}
	if k.RevokedAt != nil {
		return APIKey{}, ErrKeyRevoked
	}
	now := time.Now().UTC()
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return APIKey{}, ErrKeyExpired
	}
	// Best effort: the key is valid even if bookkeeping fails.
	if _, err := s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ?`, toMs(now), k.ID); err == nil {
		k.LastUsedAt = &now
	}
	return k, nil
}

// ListAPIKeys returns key metadata, newest first. Secrets and hashes are never included.
func (s *SQLite) ListAPIKeys(ctx context.Context) ([]APIKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keyColumns+` FROM api_keys ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list api keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []APIKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list api keys: %w", err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey marks a key revoked. Unknown ids yield ErrKeyNotFound;
// revoking an already revoked key keeps the original revocation time.
func (s *SQLite) RevokeAPIKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE api_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, nowMs(), id)
	if err != nil {
		return fmt.Errorf("store: revoke api key: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: revoke api key: %w", err)
	} else if n == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// RecordQuery appends to the query history; Target is truncated to 2000 characters.
func (s *SQLite) RecordQuery(ctx context.Context, q QueryLog) error {
	if r := []rune(q.Target); len(r) > maxTargetRunes {
		q.Target = string(r[:maxTargetRunes])
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO query_log (at, subject, kind, target, status, duration_ms, row_count, cached, stale) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		toMs(q.At), q.Subject, q.Kind, q.Target, q.Status, q.DurationMs, q.Rows, q.Cached, q.Stale)
	if err != nil {
		return fmt.Errorf("store: record query: %w", err)
	}
	return nil
}

// ListQueries returns history entries, most recent first. An empty subject
// returns all subjects; limit <= 0 defaults to 100.
func (s *SQLite) ListQueries(ctx context.Context, subject string, limit int) ([]QueryLog, error) {
	if limit <= 0 {
		limit = defaultListSize
	}
	query := `SELECT at, subject, kind, target, status, duration_ms, row_count, cached, stale FROM query_log`
	var args []any
	if subject != "" {
		query += ` WHERE subject = ?`
		args = append(args, subject)
	}
	query += ` ORDER BY at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list queries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []QueryLog
	for rows.Next() {
		var (
			q  QueryLog
			at int64
		)
		if err := rows.Scan(&at, &q.Subject, &q.Kind, &q.Target, &q.Status, &q.DurationMs, &q.Rows, &q.Cached, &q.Stale); err != nil {
			return nil, fmt.Errorf("store: list queries: %w", err)
		}
		q.At = fromMs(at)
		out = append(out, q)
	}
	return out, rows.Err()
}

// RecordAudit appends to the admin audit trail.
func (s *SQLite) RecordAudit(ctx context.Context, e AuditEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit (at, actor, action, target) VALUES (?, ?, ?, ?)`,
		toMs(e.At), e.Actor, e.Action, e.Target)
	if err != nil {
		return fmt.Errorf("store: record audit: %w", err)
	}
	return nil
}

// Purge deletes query-history rows older than before and returns how many
// were deleted. The audit trail is a security record and is never purged.
func (s *SQLite) Purge(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM query_log WHERE at < ?`, toMs(before))
	if err != nil {
		return 0, fmt.Errorf("store: purge: %w", err)
	}
	return res.RowsAffected()
}
