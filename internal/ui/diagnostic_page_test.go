package ui

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Samibgh/ecluse/internal/api"
	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/doctor"
)

// fakeDoctor counts runs and returns rep.
func fakeDoctor(calls *atomic.Int32, rep doctor.Report) func(context.Context) doctor.Report {
	return func(context.Context) doctor.Report {
		calls.Add(1)
		return rep
	}
}

var sampleReport = doctor.Report{Results: []doctor.Result{
	{ID: "config", Title: "Configuration and secrets", Status: doctor.StatusOK, Message: "all present"},
	{ID: "credentials", Title: "Temporary table credentials", Status: doctor.StatusFail, Message: "credentials refused",
		Fix: "grant EXTERNAL USE SCHEMA on main.ventes <b>now</b>", Doc: "docs/azure-setup.md#5-databricks--unity-catalog-credential"},
	{ID: "warnings", Title: "Configuration warnings", Status: doctor.StatusWarn, Message: "dev mode"},
	{ID: "read", Title: "Real table read", Status: doctor.StatusSkip, Message: "skipped: prefixes failed"},
}}

func TestDiagnosticRequiresAdmin(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{doctor: fakeDoctor(&calls, sampleReport)})
	an := e.session(t, "an", auth.RoleAnalyst)
	if w := e.do("GET", "/diagnostic", an, nil, nil); w.Code != 403 {
		t.Fatalf("analyst GET: %d", w.Code)
	}
	if w := e.do("POST", "/diagnostic/run", an, url.Values{}, nil); w.Code != 403 {
		t.Fatalf("analyst POST: %d", w.Code)
	}
	if calls.Load() != 0 {
		t.Fatal("diagnostic ran for a non-admin")
	}
}

func TestDiagnosticRunRateLimited(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{doctor: fakeDoctor(&calls, sampleReport)})
	adm := e.session(t, "adm", auth.RoleAdmin)
	if w := e.do("POST", "/diagnostic/run", adm, url.Values{}, nil); w.Code != 200 {
		t.Fatalf("first run: %d", w.Code)
	}
	w := e.do("POST", "/diagnostic/run", adm, url.Values{}, nil)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "a diagnostic ran less than a minute ago") ||
		!strings.Contains(w.Body.String(), "Temporary table credentials") {
		t.Fatalf("second run: %d %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("doctor ran %d times, want 1", calls.Load())
	}
}

func TestDiagnosticShowsFixNotSecret(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{doctor: fakeDoctor(&calls, sampleReport)})
	adm := e.session(t, "adm", auth.RoleAdmin)
	b := e.do("GET", "/diagnostic", adm, nil, nil).Body.String()
	if calls.Load() != 0 || !strings.Contains(b, "not run yet") {
		t.Fatalf("GET ran the diagnostic or lacks the empty state (calls %d)", calls.Load())
	}
	b = e.do("POST", "/diagnostic/run", adm, url.Values{}, nil).Body.String()
	for _, want := range []string{"grant EXTERNAL USE SCHEMA on main.ventes &lt;b&gt;now&lt;/b&gt;",
		"docs/azure-setup.md#5-databricks--unity-catalog-credential",
		`class="badge badge-ok"`, `class="badge badge-fail"`, `class="badge badge-warn"`, `class="badge badge-skip"`} {
		if !strings.Contains(b, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(b, "<b>now</b>") {
		t.Fatal("fix rendered unescaped")
	}
	// The last report stays visible on a later GET.
	if b := e.do("GET", "/diagnostic", adm, nil, nil).Body.String(); !strings.Contains(b, "credentials refused") {
		t.Fatal("last report not shown")
	}
}

func TestDiagnosticRejectsCrossSite(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{doctor: fakeDoctor(&calls, sampleReport)})
	adm := e.session(t, "adm", auth.RoleAdmin)
	if w := e.do("POST", "/diagnostic/run", adm, url.Values{}, map[string]string{"Sec-Fetch-Site": "cross-site"}); w.Code != 403 || calls.Load() != 0 {
		t.Fatalf("cross-site POST: %d, calls %d", w.Code, calls.Load())
	}
}

func TestDiagnosticUnavailable(t *testing.T) {
	e := newEnv(t, opts{})
	adm := e.session(t, "adm", auth.RoleAdmin)
	if b := e.do("GET", "/diagnostic", adm, nil, nil).Body.String(); !strings.Contains(b, "diagnostic unavailable") {
		t.Fatal("no unavailable message")
	}
	if w := e.do("POST", "/diagnostic/run", adm, url.Values{}, nil); w.Code != 503 {
		t.Fatalf("POST without doctor: %d", w.Code)
	}
}

func TestDiagnosticNavOnlyForAdmin(t *testing.T) {
	e := newEnv(t, opts{})
	if b := e.do("GET", "/history", e.session(t, "adm", auth.RoleAdmin), nil, nil).Body.String(); !strings.Contains(b, `href="/diagnostic"`) {
		t.Fatal("admin nav lacks Diagnostic")
	}
	if b := e.do("GET", "/history", e.session(t, "an", auth.RoleAnalyst), nil, nil).Body.String(); strings.Contains(b, `href="/diagnostic"`) {
		t.Fatal("analyst nav shows Diagnostic")
	}
}

// A run that panics (the server turns it into a 500) must not leave the page
// locked as "running" until the process restarts.
func TestDiagnosticPanicDoesNotLock(t *testing.T) {
	u := &ui{d: api.Deps{Doctor: func(context.Context) doctor.Report { panic("boom") }}, log: slog.New(slog.DiscardHandler)}
	func() {
		defer func() { _ = recover() }()
		u.runDiagnostic(httptest.NewRecorder(), httptest.NewRequest("POST", "/diagnostic/run", nil), auth.Principal{Subject: "adm"})
	}()
	u.diag.mu.Lock()
	defer u.diag.mu.Unlock()
	if u.diag.running {
		t.Fatal("diagnostic still marked running after a panic")
	}
}
