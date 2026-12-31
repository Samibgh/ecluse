package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// genDirPrefix names the spill directory of one generation, under temp_dir.
const genDirPrefix = "ecluse-gen-"

// PrepareTempDir validates or creates the spill directory and removes what a
// killed run left in it. Call it once per process, before opening any
// engine: engines never clean the directory themselves, since another one
// may be spilling there.
func PrepareTempDir(dir string, log *slog.Logger) error {
	if err := prepareTempDir(dir); err != nil {
		return err
	}
	n, size, err := cleanTempDir(dir)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Info("removed spill files left by a previous run", "files", n, "bytes", size)
	}
	return nil
}

// makeGenDir creates the private spill directory of generation n of the
// named engine; "" when no temp_dir is configured.
func makeGenDir(parent, name string, n int) (string, error) {
	if parent == "" {
		return "", nil
	}
	dir := filepath.Join(parent, fmt.Sprintf("%s%s-%d", genDirPrefix, name, n))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("engine: temp_dir: %w", err)
	}
	return dir, nil
}

// prepareTempDir makes sure the spill directory exists and is private. A
// directory it creates itself is set to 0700. An existing one is never
// altered: it must be a real directory (no symlink) owned by this process
// and closed to group and other, otherwise it is refused, so a misconfigured
// temp_dir such as /tmp or $HOME is neither used nor chmodded.
func prepareTempDir(dir string) error {
	if dir == "" {
		return nil
	}
	fi, err := os.Lstat(dir)
	switch {
	case err == nil:
		return checkExistingTempDir(dir, fi, os.Geteuid())
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("engine: temp_dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return fmt.Errorf("engine: temp_dir: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) { // lost a race: validate what is there
			if fi, lerr := os.Lstat(dir); lerr == nil {
				return checkExistingTempDir(dir, fi, os.Geteuid())
			}
		}
		return fmt.Errorf("engine: temp_dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { // we created it: undo any umask effect
		return fmt.Errorf("engine: temp_dir: %w", err)
	}
	return nil
}

// cleanTempDir removes what a previous run left behind when it was killed
// mid-query: the directories of its generations, and regular files named
// duckdb_temp_* directly in dir (older versions spilled there). It returns
// the number of files and their size.
// DuckDB deletes its own files on close and those of dead processes only
// when it next spills, and not those carrying its own pid (always the same
// in a container). Symlinks, directories and other names are left alone.
// dir is the dedicated, validated temp_dir; it must not be shared between
// two running Écluse processes.
func cleanTempDir(dir string) (removed int, size int64, err error) {
	if dir == "" {
		return 0, 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("engine: temp_dir cleanup: %w", err)
	}
	for _, de := range entries {
		if de.IsDir() && strings.HasPrefix(de.Name(), genDirPrefix) { // false for a symlink
			sub := filepath.Join(dir, de.Name())
			files, err := os.ReadDir(sub)
			if err != nil {
				return removed, size, fmt.Errorf("engine: temp_dir cleanup: %w", err)
			}
			for _, f := range files {
				if fi, err := f.Info(); err == nil && fi.Mode().IsRegular() {
					removed++
					size += fi.Size()
				}
			}
			if err := os.RemoveAll(sub); err != nil {
				return removed, size, fmt.Errorf("engine: temp_dir cleanup: %w", err)
			}
			continue
		}
		if !de.Type().IsRegular() || !strings.HasPrefix(de.Name(), "duckdb_temp_") {
			continue
		}
		fi, err := de.Info()
		if err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(dir, de.Name())); err != nil {
			return removed, size, fmt.Errorf("engine: temp_dir cleanup: %w", err)
		}
		removed++
		size += fi.Size()
	}
	return removed, size, nil
}

// checkExistingTempDir validates a pre-existing directory against the
// effective uid euid (injected for tests).
func checkExistingTempDir(dir string, fi os.FileInfo, euid int) error {
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("engine: temp_dir %q is not a directory (symlinks are refused)", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != euid {
		return fmt.Errorf("engine: temp_dir %q is not owned by the user running Ecluse; use a dedicated directory", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("engine: temp_dir %q is accessible to group/other (mode %04o); use a dedicated directory with mode 0700", dir, fi.Mode().Perm())
	}
	return nil
}
