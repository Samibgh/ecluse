package endpoints

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/sqlguard"
)

func openEngine(t *testing.T) *engine.Embedded {
	t.Helper()
	cfg := config.EngineConfig{QueryTimeout: 10 * time.Second, MaxConnections: 2, MemoryLimit: "512MB"}
	noSecret := func(string) (string, error) { return "", errors.New("no secret") }
	e, err := engine.OpenEmbedded(context.Background(), cfg, nil, noSecret, slog.New(slog.NewTextHandler(io.Discard, nil)), engine.Options{})
	if err != nil {
		t.Fatalf("OpenEmbedded: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func writeEP(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".sql"), []byte("-- name: "+name+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const okSQL = "-- params:\n--   n: {type: integer, required: true}\nWITH t AS (SELECT * FROM (VALUES (1),(2)) v(a)) SELECT a FROM t WHERE a = $n"

func TestRegistryLoadKeepsOldOnError(t *testing.T) {
	dir := t.TempDir()
	eng := openEngine(t)
	writeEP(t, dir, "ancien", okSQL)
	r := NewRegistry(dir, time.Minute, []string{"uc"})
	if err := r.Load(context.Background(), eng); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get("ancien"); !ok {
		t.Fatal("ancien missing")
	}
	writeEP(t, dir, "casse", "SELEC nope")
	err := r.Load(context.Background(), eng)
	if err == nil || !strings.Contains(err.Error(), "casse.sql") {
		t.Fatalf("want error naming casse.sql, got %v", err)
	}
	if _, ok := r.Get("ancien"); !ok {
		t.Fatal("old set lost")
	}
	if _, ok := r.Get("casse"); ok {
		t.Fatal("a refused file is served")
	}
}

func TestRegistryRejectsWrite(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "w", "DELETE FROM t")
	err := NewRegistry(dir, 0, nil).Load(context.Background(), openEngine(t))
	if !errors.Is(err, sqlguard.ErrNotReadOnly) {
		t.Fatalf("want ErrNotReadOnly, got %v", err)
	}
}

func TestRegistryRejectsFileRead(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "r", "SELECT * FROM read_csv('/etc/passwd')")
	err := NewRegistry(dir, 0, nil).Load(context.Background(), openEngine(t))
	if !errors.Is(err, sqlguard.ErrNotReadOnly) {
		t.Fatalf("want ErrNotReadOnly, got %v", err)
	}
}

type notReadyEngine struct{}

func (notReadyEngine) Query(context.Context, engine.Query) (*engine.Result, error) {
	return nil, engine.ErrNotReady
}
func (notReadyEngine) Prepare(context.Context, string) error { return engine.ErrNotReady }
func (notReadyEngine) Catalog(context.Context) ([]engine.CatalogEntry, error) {
	return nil, engine.ErrNotReady
}
func (notReadyEngine) Ready() bool           { return false }
func (notReadyEngine) Health() engine.Health { return engine.Health{} }
func (notReadyEngine) Close() error          { return nil }

func TestRegistryEngineErrorWrapped(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "a", okSQL)
	err := NewRegistry(dir, 0, nil).Load(context.Background(), notReadyEngine{})
	if !errors.Is(err, engine.ErrNotReady) {
		t.Fatalf("want ErrNotReady through Load, got %v", err)
	}
}

func TestRegistryMissingDir(t *testing.T) {
	r := NewRegistry(filepath.Join(t.TempDir(), "absent"), 0, nil)
	if err := r.Load(context.Background(), openEngine(t)); err != nil {
		t.Fatal(err)
	}
	if len(r.List()) != 0 {
		t.Fatal("want empty")
	}
}

func TestRegistryListSorted(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "b", okSQL)
	writeEP(t, dir, "a", okSQL)
	eng := openEngine(t)
	r := NewRegistry(dir, 0, nil)
	if err := r.Load(context.Background(), eng); err != nil {
		t.Fatal(err)
	}
	l := r.List()
	if len(l) != 2 || l[0].Name != "a" || l[1].Name != "b" {
		t.Fatalf("list: %+v", l)
	}
}

func TestRegistryConcurrentLoadGet(t *testing.T) {
	dir := t.TempDir()
	writeEP(t, dir, "a", okSQL)
	eng := openEngine(t)
	r := NewRegistry(dir, 0, nil)
	if err := r.Load(context.Background(), eng); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r.Get("a")
				r.List()
			}
		}()
	}
	for j := 0; j < 5; j++ {
		if err := r.Load(context.Background(), eng); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

func TestTablesOfASelect(t *testing.T) {
	got, err := sqlguard.Check(context.Background(), openEngine(t),
		"WITH c AS (SELECT * FROM uc.S.T) SELECT * FROM c JOIN uc.s.u USING (x) WHERE y IN (SELECT y FROM UC.s.t)", []string{"uc"})
	if err != nil || strings.Join(got, " ") != "uc.s.t uc.s.u" {
		t.Fatalf("tables = %v, %v", got, err)
	}
}
