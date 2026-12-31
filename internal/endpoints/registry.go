package endpoints

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/sqlguard"
)

// Registry holds the loaded endpoints; Load swaps the whole set atomically.
type Registry struct {
	dir        string
	defaultTTL time.Duration
	catalogs   []string
	rules      Rules
	set        atomic.Pointer[map[string]*Endpoint]
	refused    atomic.Pointer[[]string]
	mu         sync.Mutex  // one Load or Retry at a time
	tried      atomic.Bool // a Load has ended
	loaded     atomic.Bool // the files have been read once
}

// NewRegistry creates an empty registry. catalogs are the attached source names.
func NewRegistry(dir string, defaultTTL time.Duration, catalogs []string) *Registry {
	r := &Registry{dir: dir, defaultTTL: defaultTTL, catalogs: catalogs}
	empty := map[string]*Endpoint{}
	r.set.Store(&empty)
	r.refused.Store(&[]string{})
	return r
}

// Rules are the limits set by the configuration.
type Rules struct {
	// Databricks allows endpoints run by a SQL warehouse.
	Databricks bool
	// DatabricksOnly reports whether DuckDB must not read a table, named
	// source.schema.table in lower case; nil: no such table.
	DatabricksOnly func(table string) bool
}

// SetRules sets the rules. It must be called before the first Load.
func (r *Registry) SetRules(rules Rules) { r.rules = rules }

// RefusedError is the error of a Load or a Retry that refused some files. The
// others are served.
type RefusedError struct{ Files []error }

func (e *RefusedError) Error() string {
	msgs := make([]string, len(e.Files))
	for i, err := range e.Files {
		msgs[i] = err.Error()
	}
	return fmt.Sprintf("%d endpoint file(s) refused: %s", len(msgs), strings.Join(msgs, "; "))
}

func (e *RefusedError) Unwrap() []error { return e.Files }

// Load parses and validates every *.sql file in the directory. A refused file
// does not hold back the others: its previous version, if any, stays active,
// and Load returns a *RefusedError. With any other error (directory not
// readable, engine not ready) nothing changes. A missing directory yields an
// empty set.
func (r *Registry) Load(ctx context.Context, eng engine.Engine) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.tried.Store(true)
	entries, err := os.ReadDir(r.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read endpoints dir: %w", err)
	}
	var files []string
	for _, de := range entries {
		if name, ok := strings.CutSuffix(de.Name(), ".sql"); ok && !de.IsDir() {
			files = append(files, name)
		}
	}
	return r.read(ctx, eng, files, map[string]*Endpoint{})
}

// Retry reads again the files refused by the last Load, and only them.
func (r *Registry) Retry(ctx context.Context, eng engine.Engine) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := maps.Clone(*r.set.Load())
	var files []string
	for _, name := range r.Refused() {
		if _, err := os.Stat(filepath.Join(r.dir, name+".sql")); errors.Is(err, fs.ErrNotExist) {
			delete(next, name)
			continue
		}
		files = append(files, name)
	}
	return r.read(ctx, eng, files, next)
}

// read adds the endpoints of files to next, which becomes the active set.
func (r *Registry) read(ctx context.Context, eng engine.Engine, files []string, next map[string]*Endpoint) error {
	prev := *r.set.Load()
	refused := []string{}
	var errs []error
	for _, name := range files {
		ep, err := r.readFile(ctx, eng, name)
		if err != nil {
			err = fmt.Errorf("%s.sql: %w", name, err)
			if ctx.Err() != nil || errors.Is(err, engine.ErrNotReady) || errors.Is(err, engine.ErrBusy) {
				return err // says nothing about the file
			}
			refused, errs = append(refused, name), append(errs, err)
			if ep = prev[name]; ep == nil {
				continue
			}
		}
		next[name] = ep
	}
	r.set.Store(&next)
	r.refused.Store(&refused)
	r.loaded.Store(true)
	if len(errs) > 0 {
		return &RefusedError{Files: errs}
	}
	return nil
}

func (r *Registry) readFile(ctx context.Context, eng engine.Engine, name string) (*Endpoint, error) {
	src, err := os.ReadFile(filepath.Join(r.dir, name+".sql"))
	if err != nil {
		return nil, err
	}
	ep, err := Parse(name, src, r.defaultTTL)
	if err != nil {
		return nil, err
	}
	if err := r.check(ctx, eng, ep); err != nil {
		return nil, err
	}
	return ep, nil
}

// Refused returns the names, sorted, of the files refused by the last Load and
// not accepted since. A previous version of them may still be active.
func (r *Registry) Refused() []string { return *r.refused.Load() }

// Tried reports whether a Load has ended, whatever its result.
func (r *Registry) Tried() bool { return r.tried.Load() }

// Loaded reports whether the files have been read once: before, a name that
// Get does not know may still be an endpoint.
func (r *Registry) Loaded() bool { return r.loaded.Load() }

// check validates the SQL of ep and sets its tables.
func (r *Registry) check(ctx context.Context, eng engine.Engine, ep *Endpoint) error {
	if ep.Engine == EngineDatabricks {
		// DuckDB cannot parse this SQL: Databricks itself keeps it read-only.
		if !r.rules.Databricks {
			return errors.New("engine: databricks is not configured (databricks block of the configuration)")
		}
		if strings.Trim(blankLiterals(ep.SQL), "; \t\r\n") == "" {
			return errors.New("no SQL statement")
		}
		return nil
	}
	var err error
	if ep.Tables, err = sqlguard.Check(ctx, eng, ep.SQL, r.catalogs); err != nil {
		return err
	}
	if only := r.rules.DatabricksOnly; only != nil {
		for _, t := range ep.Tables {
			if only(t) {
				return fmt.Errorf("table %s is listed in databricks_only: use engine: databricks", t)
			}
		}
	}
	return eng.Prepare(ctx, ep.SQL)
}

// DuckDBTables returns the tables read by the endpoints that DuckDB runs, as
// source.schema.table names without duplicates.
func (r *Registry) DuckDBTables() []string {
	var out []string
	for _, ep := range r.List() {
		for _, t := range ep.Tables { // none for an endpoint run by Databricks
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	return out
}

// Get returns the endpoint with the given name.
func (r *Registry) Get(name string) (*Endpoint, bool) {
	ep, ok := (*r.set.Load())[name]
	return ep, ok
}

// List returns all endpoints sorted by name.
func (r *Registry) List() []*Endpoint {
	m := *r.set.Load()
	out := make([]*Endpoint, 0, len(m))
	for _, ep := range m {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
