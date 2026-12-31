package ui

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/store"
)

func TestHistoryBadgesAndEmptyState(t *testing.T) {
	e := newEnv(t, opts{})
	c := e.session(t, "c1", auth.RoleConsumer)
	b := e.do("GET", "/history", c, nil, nil).Body.String()
	if !strings.Contains(b, `class="empty"`) || !strings.Contains(b, "No query yet") {
		t.Fatal("no empty state")
	}
	ctx := context.Background()
	long := strings.Repeat("x", 1990) + "<b>" // the store keeps 2000 characters
	for _, q := range []store.QueryLog{
		{At: time.Now(), Subject: "c1", Kind: "endpoint", Target: "a", Status: "ok"},
		{At: time.Now(), Subject: "c1", Kind: "sql", Target: long, Status: "error"},
		{At: time.Now(), Subject: "c1", Kind: "endpoint", Target: "c", Status: "ok", Cached: true},
	} {
		if err := e.st.RecordQuery(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	b = e.do("GET", "/history", c, nil, nil).Body.String()
	for _, want := range []string{`class="badge badge-ok"`, `class="badge badge-error"`, `badge-cached`, `class="target"`, `title="` + strings.Repeat("x", 1990) + `&lt;b&gt;"`} {
		if !strings.Contains(b, want) {
			t.Errorf("history lacks %.60s", want)
		}
	}
}

func TestKeysBadgesAndEmptyState(t *testing.T) {
	e := newEnv(t, opts{})
	adm := e.session(t, "adm", auth.RoleAdmin)
	b := e.do("GET", "/keys", adm, nil, nil).Body.String()
	if !strings.Contains(b, `class="empty"`) {
		t.Fatal("no empty state")
	}
	for _, n := range []string{"one", "two"} {
		if w := e.do("POST", "/keys", adm, url.Values{"name": {n}, "role": {"consumer"}}, nil); w.Code != 200 || !strings.Contains(w.Body.String(), `role="status"`) {
			t.Fatalf("create %s: %d", n, w.Code)
		}
	}
	keys, err := e.st.ListAPIKeys(context.Background())
	if err != nil || len(keys) != 2 {
		t.Fatal(keys, err)
	}
	e.do("POST", "/keys/"+keys[0].ID+"/revoke", adm, url.Values{}, nil)
	b = e.do("GET", "/keys", adm, nil, nil).Body.String()
	for _, want := range []string{`class="badge badge-active"`, `class="badge badge-revoked"`, `btn-danger`} {
		if !strings.Contains(b, want) {
			t.Errorf("keys page lacks %s", want)
		}
	}
}
