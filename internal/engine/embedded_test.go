package engine

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func noSecret(string) (string, error) { return "", errors.New("no secret") }

func openTest(t *testing.T, cfg config.EngineConfig) *Embedded {
	t.Helper()
	if cfg.QueryTimeout == 0 {
		cfg.QueryTimeout = 10 * time.Second
	}
	if cfg.MaxConnections == 0 {
		cfg.MaxConnections = 4
	}
	if cfg.MemoryLimit == "" {
		cfg.MemoryLimit = "512MB"
	}
	e, err := OpenEmbedded(context.Background(), cfg, nil, noSecret, testLogger(), Options{})
	if err != nil {
		t.Fatalf("OpenEmbedded: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestQueryBasic(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	res, err := e.Query(context.Background(), Query{SQL: "SELECT 42 AS x, 'a' AS y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Columns) != 2 || res.Columns[0] != (Column{"x", "INTEGER"}) || res.Columns[1] != (Column{"y", "VARCHAR"}) {
		t.Fatalf("columns = %+v", res.Columns)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != int32(42) || res.Rows[0][1] != "a" {
		t.Fatalf("rows = %#v", res.Rows)
	}
}

func TestQueryNamedArgs(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	res, err := e.Query(context.Background(), Query{SQL: "SELECT $p::INTEGER + 1 AS v", Args: []any{sql.Named("p", 41)}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows[0][0] != int32(42) {
		t.Fatalf("rows = %#v", res.Rows)
	}
}

func TestQueryRowCap(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	_, err := e.Query(context.Background(), Query{SQL: "FROM range(1000)", MaxRows: 10})
	if !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("err = %v, want ErrTooManyRows", err)
	}
	res, err := e.Query(context.Background(), Query{SQL: "FROM range(10)", MaxRows: 10})
	if err != nil || len(res.Rows) != 10 {
		t.Fatalf("exact cap: res=%v err=%v", res, err)
	}
}

func TestQueryTimeoutThenRecover(t *testing.T) {
	// One connection: a timed-out query that leaked its connection would make
	// the follow-up query hang, so this proves the connection is released.
	e := openTest(t, config.EngineConfig{QueryTimeout: 200 * time.Millisecond, MaxConnections: 1})
	start := time.Now()
	_, err := e.Query(context.Background(), Query{SQL: "SELECT sum(i*j) FROM range(200000) a(i), range(200000) b(j)"})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	if _, err := e.Query(context.Background(), Query{SQL: "SELECT 1"}); err != nil {
		t.Fatalf("recover: %v", err)
	}
}

func TestSandboxBlocksLocalFiles(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	if _, err := e.Query(context.Background(), Query{SQL: "SELECT * FROM read_csv('/etc/passwd')"}); err == nil {
		t.Fatal("expected error reading /etc/passwd")
	}
}

func TestSandboxLocked(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	for _, s := range []string{"SET enable_external_access=true", "SET memory_limit='1GB'"} {
		if _, err := e.Query(context.Background(), Query{SQL: s}); err == nil {
			t.Fatalf("%q should fail on a locked configuration", s)
		}
	}
}

func TestPrepareRejectsInvalid(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	if err := e.Prepare(context.Background(), "SELEC 1"); err == nil {
		t.Fatal("expected error")
	}
	if err := e.Prepare(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
}

func TestAttachRetry(t *testing.T) {
	var succeed atomic.Bool
	var calls atomic.Int32
	opts := embeddedOpts{
		retryInterval:  50 * time.Millisecond,
		loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		attach: func(context.Context, *sql.Conn, config.SourceConfig, string) error {
			calls.Add(1)
			if succeed.Load() {
				return nil
			}
			return errors.New("unreachable")
		},
	}
	cfg := config.EngineConfig{QueryTimeout: 5 * time.Second, MaxConnections: 4, MemoryLimit: "512MB"}
	src := []config.SourceConfig{{Name: "demo", Type: "unity_catalog", Endpoint: "http://127.0.0.1:1", Catalog: "demo"}}
	start := time.Now()
	e, err := openEmbedded(context.Background(), cfg, src, anySecret, testLogger(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("open took %v", d)
	}

	if e.Ready() {
		t.Fatal("should not be ready")
	}
	if _, err := e.Query(context.Background(), Query{SQL: "SELECT 1"}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Query err = %v, want ErrNotReady", err)
	}
	if err := e.Prepare(context.Background(), "SELECT 1"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Prepare err = %v, want ErrNotReady", err)
	}
	time.Sleep(150 * time.Millisecond)
	if calls.Load() < 2 {
		t.Fatalf("expected retries, calls=%d", calls.Load())
	}
	succeed.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for !e.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !e.Ready() {
		t.Fatal("never became ready")
	}
	if _, err := e.Query(context.Background(), Query{SQL: "SELECT 1"}); err != nil {
		t.Fatal(err)
	}
	// lockdown applied once all sources are attached
	if _, err := e.Query(context.Background(), Query{SQL: "SET memory_limit='1GB'"}); err == nil {
		t.Fatal("configuration should be locked")
	}
}

func TestLockdownRejectsEmptyEndpoint(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	err := withConn(context.Background(), e.cur.Load().db, func(conn *sql.Conn) error {
		return lockdown(context.Background(), conn, e.cfg, []config.SourceConfig{{Name: "a"}})
	})
	if err == nil {
		t.Fatal("expected error for empty endpoint")
	}
	err = withConn(context.Background(), e.cur.Load().db, func(conn *sql.Conn) error {
		return lockdown(context.Background(), conn, e.cfg, []config.SourceConfig{{Name: "a", Endpoint: "http://x", AllowedPrefixes: []string{""}}})
	})
	if err == nil {
		t.Fatal("expected error for empty prefix")
	}
}

func TestAttachTimeoutBoundsStartupAndClose(t *testing.T) {
	opts := embeddedOpts{
		retryInterval:  50 * time.Millisecond,
		attachTimeout:  100 * time.Millisecond,
		loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		attach: func(ctx context.Context, _ *sql.Conn, _ config.SourceConfig, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	cfg := config.EngineConfig{QueryTimeout: 5 * time.Second, MaxConnections: 4, MemoryLimit: "512MB"}
	src := []config.SourceConfig{{Name: "demo", Type: "unity_catalog", Endpoint: "http://10.255.255.1", Catalog: "demo"}}
	start := time.Now()
	e, err := openEmbedded(context.Background(), cfg, src, anySecret, testLogger(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("open took %v", d)
	}
	if e.Ready() {
		t.Fatal("should not be ready")
	}
	time.Sleep(200 * time.Millisecond) // let a retry block in attach
	start = time.Now()
	_ = e.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("close took %v", d)
	}
}

func TestOpenDoesNotBlockOnAttach(t *testing.T) {
	opts := embeddedOpts{
		retryInterval:  time.Hour,
		attachTimeout:  time.Hour,
		loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		attach: func(ctx context.Context, _ *sql.Conn, _ config.SourceConfig, _ string) error {
			<-ctx.Done() // blocks until ctx is done
			return ctx.Err()
		},
	}
	cfg := config.EngineConfig{QueryTimeout: 5 * time.Second, MaxConnections: 4, MemoryLimit: "512MB"}
	src := []config.SourceConfig{{Name: "demo", Type: "unity_catalog", Endpoint: "http://10.255.255.1", Catalog: "demo"}}
	start := time.Now()
	e, err := openEmbedded(context.Background(), cfg, src, anySecret, testLogger(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second || e.Ready() {
		t.Fatalf("open took %v ready=%v", d, e.Ready())
	}
	start = time.Now()
	_ = e.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("close took %v", d)
	}
}

// temp_directory must be applied before enable_external_access=false, which
// forbids changing it afterwards.
func TestLockdownWithTempDir(t *testing.T) {
	e := openTest(t, config.EngineConfig{TempDir: filepath.Join(t.TempDir(), "spill"), Threads: 2})
	if !e.Ready() {
		t.Fatal("engine not ready")
	}
	res, err := e.Query(context.Background(), Query{SQL: "SELECT current_setting('enable_external_access')"})
	if err != nil || res.Rows[0][0] != false {
		t.Fatalf("external access not disabled: %v %v", res, err)
	}
}

// Catalog lists only the configured sources, never other attached databases
// (the Unity extension registers __unity_catalog_internal_* ones).
func TestCatalogRestrictedToSources(t *testing.T) {
	attach := func(ctx context.Context, conn *sql.Conn, s config.SourceConfig, _ string) error {
		for _, stmt := range []string{
			"ATTACH ':memory:' AS " + quoteIdent(s.Name),
			"CREATE TABLE " + quoteIdent(s.Name) + ".main.t(a INTEGER, b VARCHAR)",
			"ATTACH ':memory:' AS __unity_catalog_internal_src_main_t",
			"CREATE TABLE __unity_catalog_internal_src_main_t.main.t(x INTEGER)",
		} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}
	src := []config.SourceConfig{{Name: "src", Type: "unity_catalog", Endpoint: "http://uc"}}
	e, err := openEmbedded(context.Background(), config.EngineConfig{MaxConnections: 2, QueryTimeout: 10 * time.Second},
		src, anySecret, testLogger(), embeddedOpts{
			attach:         attach,
			loadExtensions: func(context.Context, *sql.Conn, string) error { return nil },
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	deadline := time.Now().Add(5 * time.Second)
	for !e.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	entries, err := e.Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Catalog != "src" || entries[0].Schema != "main" || entries[0].Table != "t" ||
		len(entries[0].Columns) != 2 || entries[0].Columns[0] != (Column{"a", "INTEGER"}) {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestBuildCatalogSkipsMalformedRows(t *testing.T) {
	rows := [][]any{
		{"s", "m", "t", "a", "INTEGER"},
		{"s", "m", "t", nil, "INTEGER"}, // NULL: skipped, no panic
		{"s", "m", 7, "c", "INTEGER"},   // wrong type: skipped
		{"s", "m"},                      // short: skipped
		{"s", "m", "t", "b", "VARCHAR"},
	}
	got := buildCatalog(rows)
	if len(got) != 1 || len(got[0].Columns) != 2 || got[0].Columns[1].Name != "b" {
		t.Fatalf("got %+v", got)
	}
}

// The spill directory is created private and its size is bounded.
func TestTempDirPreparedAndBounded(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	e := openTest(t, config.EngineConfig{TempDir: dir, MaxTempSize: "100MB"})
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("temp dir: %v %v", fi, err)
	}
	res, err := e.Query(context.Background(), Query{SQL: "SELECT current_setting('temp_directory'), current_setting('max_temp_directory_size')"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "ecluse-gen-dashboards-1"); res.Rows[0][0] != want {
		t.Errorf("temp_directory = %v, want %v", res.Rows[0][0], want)
	}
	if got, _ := res.Rows[0][1].(string); !strings.HasPrefix(got, "95") && !strings.HasPrefix(got, "100") {
		t.Errorf("max_temp_directory_size = %v, want about 100MB", res.Rows[0][1])
	}
	if _, err := e.Query(context.Background(), Query{SQL: "SET max_temp_directory_size='1TB'"}); err == nil {
		t.Error("setting changeable after lockdown")
	}
}

func TestTempDirSymlinkRefused(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "real"), link); err != nil {
		t.Fatal(err)
	}
	if err := prepareTempDir(link); err == nil {
		t.Fatal("symlinked temp_dir accepted")
	}
}

// Statement mistakes are surfaced as *SQLError; IO and permission errors
// (which can carry storage detail) are not.
func TestSQLErrorClassification(t *testing.T) {
	e := openTest(t, config.EngineConfig{})
	ctx := context.Background()
	user := map[string]string{
		"parser":     "SELEC 1",
		"binder":     "SELECT nope FROM range(3)",
		"catalog":    "SELECT * FROM no_such_table",
		"conversion": "SELECT 'abc'::INTEGER",
	}
	for name, q := range user {
		t.Run(name, func(t *testing.T) {
			_, err := e.Query(ctx, Query{SQL: q})
			var se *SQLError
			if !errors.As(err, &se) || se.Msg == "" {
				t.Fatalf("err = %v (%T), want *SQLError", err, err)
			}
		})
	}
	t.Run("prepare", func(t *testing.T) {
		var se *SQLError
		if err := e.Prepare(ctx, "SELECT nope FROM range(3)"); !errors.As(err, &se) {
			t.Fatalf("err = %v, want *SQLError", err)
		}
	})
	t.Run("io is opaque", func(t *testing.T) {
		_, err := e.Query(ctx, Query{SQL: "SELECT * FROM read_csv('/nonexistent/x.csv')"})
		var se *SQLError
		if err == nil || errors.As(err, &se) {
			t.Fatalf("err = %v, want a non-SQLError", err)
		}
	})
}

func TestAllowedDirsNormalised(t *testing.T) {
	got, err := allowedDirs([]config.SourceConfig{{
		Name: "s", Endpoint: "http://uc:8080",
		AllowedPrefixes: []string{"abfss://c@a.dfs.core.windows.net/data", "/lab/data/"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"http://uc:8080/", "abfss://c@a.dfs.core.windows.net/data/", "/lab/data/"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := allowedDirs([]config.SourceConfig{{Name: "s", Endpoint: "http://x", AllowedPrefixes: []string{""}}}); err == nil {
		t.Fatal("empty prefix accepted")
	}
}

func TestTempDirOwnershipAndPermissions(t *testing.T) {
	base := t.TempDir()
	euid := os.Geteuid()

	// Freshly created: private.
	fresh := filepath.Join(base, "a", "fresh")
	if err := prepareTempDir(fresh); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(fresh); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("fresh dir: %v %v", fi, err)
	}
	// Existing, ours, 0700: accepted again.
	if err := prepareTempDir(fresh); err != nil {
		t.Fatalf("own 0700 dir refused: %v", err)
	}
	// Existing, ours, loose permissions: refused and left untouched.
	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareTempDir(loose); err == nil {
		t.Fatal("group/other-accessible dir accepted")
	}
	if fi, _ := os.Stat(loose); fi.Mode().Perm() != 0o755 {
		t.Fatalf("loose dir was chmodded to %v", fi.Mode().Perm())
	}
	// Foreign owner (injected uid, works as root too).
	fi, err := os.Lstat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkExistingTempDir(fresh, fi, euid+1); err == nil {
		t.Fatal("dir owned by another uid accepted")
	}
	if err := checkExistingTempDir(fresh, fi, euid); err != nil {
		t.Fatalf("own dir refused: %v", err)
	}
	// A regular file is refused.
	file := filepath.Join(base, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareTempDir(file); err == nil {
		t.Fatal("regular file accepted")
	}
}

// The configuration expresses shares of max_temp_size in bytes.
func TestTempSizeInBytesAccepted(t *testing.T) {
	openTest(t, config.EngineConfig{TempDir: filepath.Join(t.TempDir(), "spill"), MaxTempSize: "4000000000B"})
}
