package endpoints

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/sqlguard"
)

func names(r *Registry) []string {
	var out []string
	for _, ep := range r.List() {
		out = append(out, ep.Name)
	}
	return out
}

// A refused file must not keep the others from being served.
func TestFirstLoadKeepsTheValidFiles(t *testing.T) {
	dir, eng, ctx := t.TempDir(), openEngine(t), context.Background()
	writeEP(t, dir, "a_bad", "SELEC nope")
	writeEP(t, dir, "b_good", okSQL)
	writeEP(t, dir, "c_write", "DELETE FROM t")
	r := NewRegistry(dir, time.Minute, []string{"uc"})
	err := r.Load(ctx, eng)
	var re *RefusedError
	if !errors.As(err, &re) || len(re.Files) != 2 || !errors.Is(err, sqlguard.ErrNotReadOnly) {
		t.Fatalf("err = %v, want both files refused", err)
	}
	if got := names(r); !slices.Equal(got, []string{"b_good"}) {
		t.Fatalf("served = %v", got)
	}
	if got := r.Refused(); !slices.Equal(got, []string{"a_bad", "c_write"}) || !r.Loaded() {
		t.Fatalf("refused = %v, loaded = %v", got, r.Loaded())
	}
}

func TestReloadKeepsThePreviousVersionOfARefusedFile(t *testing.T) {
	dir, eng, ctx := t.TempDir(), openEngine(t), context.Background()
	writeEP(t, dir, "a", okSQL)
	r := NewRegistry(dir, time.Minute, []string{"uc"})
	if err := r.Load(ctx, eng); err != nil {
		t.Fatal(err)
	}
	old, _ := r.Get("a")
	writeEP(t, dir, "a", "SELEC nope")
	writeEP(t, dir, "b", okSQL)
	if err := r.Load(ctx, eng); err == nil {
		t.Fatal("want an error")
	}
	if ep, _ := r.Get("a"); ep != old {
		t.Fatal("the previous version of a is lost")
	}
	if _, ok := r.Get("b"); !ok {
		t.Fatal("b is not served")
	}
	// A file taken away is no longer served nor refused.
	if err := os.Remove(filepath.Join(dir, "a.sql")); err != nil {
		t.Fatal(err)
	}
	if err := r.Load(ctx, eng); err != nil || !slices.Equal(names(r), []string{"b"}) || len(r.Refused()) != 0 {
		t.Fatalf("err %v, served %v, refused %v", err, names(r), r.Refused())
	}
}

// Retry looks at the refused files only: an edit of another file waits for a reload.
func TestRetryReadsOnlyTheRefusedFiles(t *testing.T) {
	dir, eng, ctx := t.TempDir(), openEngine(t), context.Background()
	writeEP(t, dir, "bad", "SELEC nope")
	writeEP(t, dir, "gone", "SELEC nope")
	writeEP(t, dir, "good", okSQL)
	r := NewRegistry(dir, time.Minute, []string{"uc"})
	_ = r.Load(ctx, eng)
	good, _ := r.Get("good")
	writeEP(t, dir, "good", "SELECT 2 AS a")
	writeEP(t, dir, "new", okSQL)
	writeEP(t, dir, "bad", okSQL)
	if err := os.Remove(filepath.Join(dir, "gone.sql")); err != nil {
		t.Fatal(err)
	}
	if err := r.Retry(ctx, eng); err != nil {
		t.Fatal(err)
	}
	if ep, _ := r.Get("good"); ep != good {
		t.Error("an accepted file was read again")
	}
	if got := names(r); !slices.Equal(got, []string{"bad", "good"}) || len(r.Refused()) != 0 {
		t.Errorf("served %v, refused %v", got, r.Refused())
	}
}

// The engine being away says nothing about the files: nothing changes.
func TestLoadChangesNothingWhenTheEngineIsAway(t *testing.T) {
	dir, eng, ctx := t.TempDir(), openEngine(t), context.Background()
	writeEP(t, dir, "a", okSQL)
	r := NewRegistry(dir, time.Minute, []string{"uc"})
	if err := r.Load(ctx, notReadyEngine{}); err == nil || r.Loaded() || len(r.Refused()) != 0 {
		t.Fatalf("err %v, loaded %v, refused %v", err, r.Loaded(), r.Refused())
	}
	if err := r.Load(ctx, eng); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.Load(stopped, eng); err == nil || len(names(r)) != 1 || len(r.Refused()) != 0 {
		t.Fatalf("err %v, served %v, refused %v", err, names(r), r.Refused())
	}
}
