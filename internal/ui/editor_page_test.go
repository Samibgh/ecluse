package ui

import (
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/auth"
)

func TestEditorPageStructure(t *testing.T) {
	e := newEnv(t, opts{})
	b := e.do("GET", "/editor", e.session(t, "a1", auth.RoleAnalyst), nil, nil).Body.String()
	for _, want := range []string{
		`class="page-header"`, `class="sql"`, `id="sql"`, `<label for="sql"`,
		`hx-indicator="#ind-query"`, `id="ind-query"`, `aria-label="Catalog"`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("editor page lacks %s", want)
		}
	}
}

func TestNoEditorWhenAdHocDisabled(t *testing.T) {
	e := newEnv(t, opts{noAdHoc: true})
	c := e.session(t, "adm", auth.RoleAdmin)
	if b := e.do("GET", "/", c, nil, nil).Body.String(); strings.Contains(b, `href="/editor"`) {
		t.Error("the sidebar links to the editor")
	}
	if w := e.do("GET", "/editor", c, nil, nil); w.Code != 404 {
		t.Errorf("GET /editor = %d, want 404", w.Code)
	}
}
