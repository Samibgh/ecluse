package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func openTest(t *testing.T) (*SQLite, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ecluse.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestCreateAndLookupKey(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	plain, key, err := s.CreateAPIKey(ctx, "ci", []string{"reader", "admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, "ecl_") {
		t.Fatalf("plaintext = %q", plain)
	}
	got, err := s.LookupAPIKey(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != key.ID || !reflect.DeepEqual(got.Roles, []string{"reader", "admin"}) {
		t.Fatalf("lookup = %+v, created = %+v", got, key)
	}
	if got.LastUsedAt == nil {
		t.Fatal("LastUsedAt not set")
	}
	list, err := s.ListAPIKeys(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if strings.Contains(strings.Join([]string{list[0].ID, list[0].Name, list[0].Prefix}, "|"), plain) {
		t.Fatal("list leaks plaintext")
	}
	if list[0].CreatedAt.Location() != time.UTC {
		t.Fatal("CreatedAt not UTC")
	}
}

func TestLookupWrongSecret(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	plain, _, _ := s.CreateAPIKey(ctx, "k", nil, nil)
	bad := plain[:len(plain)-1] + "A"
	if plain == bad {
		bad = plain[:len(plain)-1] + "B"
	}
	if _, err := s.LookupAPIKey(ctx, bad); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestLookupMalformedKey(t *testing.T) {
	s, _ := openTest(t)
	for _, in := range []string{"", "ecl_", "ecl__", "ecl_abc_def", "foo_abcdefgh_xyz", "ecl_abcdefgh", "ecl_abcdefgh_" + strings.Repeat("A", 31), "ecl_abcdefgh_" + strings.Repeat("a", 32)} {
		if _, err := s.LookupAPIKey(context.Background(), in); !errors.Is(err, ErrKeyNotFound) {
			t.Errorf("%q: err = %v", in, err)
		}
	}
}

func TestRevokedKey(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	plain, key, _ := s.CreateAPIKey(ctx, "k", nil, nil)
	if err := s.RevokeAPIKey(ctx, key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupAPIKey(ctx, plain); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("err = %v", err)
	}
	list, _ := s.ListAPIKeys(ctx)
	if list[0].RevokedAt == nil {
		t.Fatal("RevokedAt not listed")
	}
}

func TestRevokeUnknown(t *testing.T) {
	s, _ := openTest(t)
	if err := s.RevokeAPIKey(context.Background(), "nope"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestExpiredKey(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Hour)
	plain, _, _ := s.CreateAPIKey(ctx, "k", nil, &past)
	if _, err := s.LookupAPIKey(ctx, plain); !errors.Is(err, ErrKeyExpired) {
		t.Fatalf("err = %v", err)
	}
	future := time.Now().Add(time.Hour)
	plain, _, _ = s.CreateAPIKey(ctx, "k2", nil, &future)
	if _, err := s.LookupAPIKey(ctx, plain); err != nil {
		t.Fatalf("future key: %v", err)
	}
}

func TestQueryLogOrderAndLimit(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for i, tgt := range []string{"old", "mid", "new"} {
		q := QueryLog{At: now.Add(time.Duration(i) * time.Minute), Subject: "alice", Kind: "sql", Target: tgt, Status: "ok", DurationMs: 5, Rows: 2, Cached: true}
		if err := s.RecordQuery(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordQuery(ctx, QueryLog{At: now, Subject: "bob", Kind: "endpoint", Target: "e", Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListQueries(ctx, "alice", 2)
	if err != nil || len(got) != 2 || got[0].Target != "new" || got[1].Target != "mid" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !got[0].Cached || got[0].DurationMs != 5 || got[0].Rows != 2 || got[0].At.Location() != time.UTC {
		t.Fatalf("fields lost: %+v", got[0])
	}
	all, _ := s.ListQueries(ctx, "", 0)
	if len(all) != 4 {
		t.Fatalf("all = %d", len(all))
	}
}

func TestQueryTargetTruncated(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	long := strings.Repeat("é", 2500)
	_ = s.RecordQuery(ctx, QueryLog{At: time.Now(), Subject: "a", Kind: "sql", Target: long, Status: "ok"})
	got, _ := s.ListQueries(ctx, "a", 1)
	if n := len([]rune(got[0].Target)); n != 2000 {
		t.Fatalf("runes = %d", n)
	}
}

func TestPurge(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC()
	_ = s.RecordQuery(ctx, QueryLog{At: now.Add(-48 * time.Hour), Subject: "a", Kind: "sql", Target: "old", Status: "ok"})
	_ = s.RecordQuery(ctx, QueryLog{At: now, Subject: "a", Kind: "sql", Target: "new", Status: "ok"})
	_ = s.RecordAudit(ctx, AuditEvent{At: now.Add(-48 * time.Hour), Actor: "admin", Action: "key.create", Target: "x"})
	n, err := s.Purge(ctx, now.Add(-24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	left, _ := s.ListQueries(ctx, "", 10)
	if len(left) != 1 || left[0].Target != "new" {
		t.Fatalf("left = %+v", left)
	}
	var audits int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit rows = %d, %v", audits, err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	plain, key, _ := s.CreateAPIKey(ctx, "k", []string{"r"}, nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	got, err := s2.LookupAPIKey(ctx, plain)
	if err != nil || got.ID != key.ID {
		t.Fatalf("got %+v, %v", got, err)
	}
	var versions int
	if err := s2.db.QueryRow(`SELECT COUNT(*) FROM schema_version`).Scan(&versions); err != nil || versions != len(migrations) {
		t.Fatalf("schema_version rows = %d, %v", versions, err)
	}
}

func TestConcurrentUse(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	plain, _, _ := s.CreateAPIKey(ctx, "k", nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := s.LookupAPIKey(ctx, plain); err != nil {
					t.Error(err)
					return
				}
				if err := s.RecordQuery(ctx, QueryLog{At: time.Now(), Subject: "a", Kind: "sql", Target: "t", Status: "ok"}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestStoreFileIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s mode %v", p, fi.Mode().Perm())
		}
	}
}

func TestStoreTightensExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

// A database written before the stale column opens and keeps its history.
func TestStoreMigratesStaleColumn(t *testing.T) {
	all := migrations
	migrations = all[:1]
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := OpenSQLite(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO query_log (at, subject, kind, target, status, duration_ms, row_count, cached) VALUES (1, 'alice', 'sql', 'old', 'ok', 5, 2, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err = OpenSQLite(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err := s.RecordQuery(ctx, QueryLog{At: time.Now(), Subject: "alice", Kind: "endpoint", Target: "new", Status: "ok", Cached: true, Stale: true}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListQueries(ctx, "alice", 0)
	if err != nil || len(got) != 2 || got[0].Target != "new" || !got[0].Stale || got[1].Target != "old" || got[1].Stale || !got[1].Cached {
		t.Fatalf("history = %+v, %v", got, err)
	}
}
