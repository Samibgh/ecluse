package ui

import (
	"net/url"
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/auth"
)

func TestLayoutSidebarByRole(t *testing.T) {
	e := newEnv(t, opts{})
	b := e.do("GET", "/", e.session(t, "c1", auth.RoleConsumer), nil, nil).Body.String()
	for _, want := range []string{`class="sidebar"`, `aria-label="Main"`, `href="/history"`, `aria-current="page"`} {
		if !strings.Contains(b, want) {
			t.Errorf("consumer page lacks %s", want)
		}
	}
	for _, hidden := range []string{`href="/editor"`, `href="/keys"`} {
		if strings.Contains(b, hidden) {
			t.Errorf("consumer page shows %s", hidden)
		}
	}
	b = e.do("GET", "/", e.session(t, "adm", auth.RoleAdmin), nil, nil).Body.String()
	for _, want := range []string{`href="/editor"`, `href="/keys"`} {
		if !strings.Contains(b, want) {
			t.Errorf("admin page lacks %s", want)
		}
	}
}

func TestSignedOutPagesHaveNoSidebar(t *testing.T) {
	e, f := oidcEnv(t)
	_, state, _ := startLogin(t, e, f)
	w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), nil, nil, nil)
	b := w.Body.String()
	if w.Code != 400 || !strings.Contains(b, `class="center"`) || strings.Contains(b, `class="sidebar"`) {
		t.Fatalf("login error page: %d sidebar=%v center=%v", w.Code, strings.Contains(b, `class="sidebar"`), strings.Contains(b, `class="center"`))
	}
}

func TestForbiddenPageKeepsSidebar(t *testing.T) {
	e := newEnv(t, opts{})
	w := e.do("GET", "/keys", e.session(t, "c1", auth.RoleConsumer), nil, nil)
	b := w.Body.String()
	if w.Code != 403 || !strings.Contains(b, `class="sidebar"`) || !strings.Contains(b, `role="alert"`) {
		t.Fatalf("forbidden page: %d", w.Code)
	}
	for _, bad := range []string{"<style", " style=", " onclick="} {
		if strings.Contains(b, bad) {
			t.Fatalf("forbidden page contains %q", bad)
		}
	}
}
