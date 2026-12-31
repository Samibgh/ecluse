package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/config"
)

func TestCleanTempDirRemovesDuckDBLeftovers(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	write := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "duckdb_temp_1_0_owner"))
	write(filepath.Join(dir, "duckdb_temp_1_7_storage_DEFAULT-0.tmp"))
	write(filepath.Join(dir, "notes.txt"))
	write(outside)
	if err := os.Symlink(outside, filepath.Join(dir, "duckdb_temp_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "duckdb_temp_dir"), 0o700); err != nil {
		t.Fatal(err)
	}

	n, size, err := cleanTempDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || size != 200 {
		t.Fatalf("removed %d files, %d bytes; want 2, 200", n, size)
	}
	for _, gone := range []string{"duckdb_temp_1_0_owner", "duckdb_temp_1_7_storage_DEFAULT-0.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s not removed (%v)", gone, err)
		}
	}
	for _, kept := range []string{"notes.txt", "duckdb_temp_link", "duckdb_temp_dir"} {
		if _, err := os.Lstat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("symlink target removed: %v", err)
	}
}

func TestCleanTempDirEmptyPath(t *testing.T) {
	if n, _, err := cleanTempDir(""); n != 0 || err != nil {
		t.Fatalf("got %d, %v", n, err)
	}
}

// PrepareTempDir removes what a killed run left, and nothing else.
func TestPrepareTempDirLeftovers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	outside := t.TempDir()
	for _, d := range []string{dir, filepath.Join(dir, "ecluse-gen-dashboards-3"), filepath.Join(dir, "autre")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(dir, "duckdb_temp_1"), filepath.Join(dir, "notes.txt"),
		filepath.Join(dir, "ecluse-gen-dashboards-3", "duckdb_temp_2"), filepath.Join(outside, "keep")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "ecluse-gen-x")); err != nil {
		t.Fatal(err)
	}
	if err := PrepareTempDir(dir, testLogger()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, " "); got != "autre ecluse-gen-x notes.txt" {
		t.Errorf("left: %q", got)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a file behind a symlink was removed: %v", err)
	}
}

// Opening an engine never cleans: another generation may be spilling there.
func TestOpenLeavesTempFilesAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spill")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "duckdb_temp_1")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	openTest(t, config.EngineConfig{TempDir: dir})
	if _, err := os.Lstat(f); err != nil {
		t.Fatal(err)
	}
}
