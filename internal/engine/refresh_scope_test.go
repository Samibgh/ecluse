package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

func TestFetchOAuthTokenSendsSourceScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if got := r.PostForm.Get("scope"); got != "unity-catalog:read" {
			t.Errorf("scope = %q", got)
		}
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()
	s := config.SourceConfig{Name: "a", Endpoint: srv.URL,
		OAuth: config.OAuthConfig{ClientIDEnv: "CI", ClientSecretEnv: "CS", Scope: "unity-catalog:read"}}
	fetch := fetchOAuthToken(anySecret, dbxoauth.NewHTTPClient(), func() time.Time { return t0 })
	if _, err := fetch(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}
