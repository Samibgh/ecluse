package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestContainerMemoryLimit(t *testing.T) {
	for content, want := range map[string]int64{"3221225472\n": 3221225472, "max\n": 0, "beaucoup": 0, "": 0, "0\n": 0, "-5\n": 0} {
		p := filepath.Join(t.TempDir(), "memory.max")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := ContainerMemoryLimit(p); got != want || ok != (want != 0) {
			t.Errorf("%q: %d, %v", content, got, ok)
		}
	}
	if got, ok := ContainerMemoryLimit(filepath.Join(t.TempDir(), "absent")); ok || got != 0 {
		t.Errorf("absent: %d, %v", got, ok)
	}
}
