package dbxoauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func tokenServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchOK(t *testing.T) {
	for _, suffix := range []string{"", "/"} {
		srv := tokenServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/oidc/v1/token" {
				t.Errorf("got %s %s", r.Method, r.URL.Path)
			}
			if id, sec, ok := r.BasicAuth(); !ok || id != "cid" || sec != "csecret" {
				t.Errorf("basic auth = %q %q %v", id, sec, ok)
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("scope") != "all-apis" {
				t.Errorf("form = %v", r.PostForm)
			}
			_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
		})
		tok, err := Fetch(context.Background(), NewHTTPClient(), srv.URL+suffix, "cid", "csecret", "all-apis", now)
		if err != nil {
			t.Fatal(err)
		}
		if tok.AccessToken != "at" || !tok.ExpiresAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("token = %+v", tok)
		}
	}
}

func TestFetchHTTPError(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"bad csecret"}`))
	})
	_, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now)
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "401") || !strings.Contains(msg, "invalid_client") {
		t.Fatalf("err = %q", msg)
	}
	if strings.Contains(msg, "csecret") || strings.Contains(msg, "bad") {
		t.Fatalf("err leaks description: %q", msg)
	}
}

func TestFetchErrorCodeFiltered(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"csecret leaked here"}`))
	})
	_, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now)
	if err == nil || strings.Contains(err.Error(), "csecret") || !strings.Contains(err.Error(), "400") {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchNoRedirect(t *testing.T) {
	var hit atomic.Bool
	other := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	})
	srv := tokenServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/oidc/v1/token", http.StatusTemporaryRedirect)
	})
	if _, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now); err == nil {
		t.Fatal("redirect must fail")
	}
	if hit.Load() {
		t.Fatal("redirect target was called")
	}
}

func TestFetchInvalidResponses(t *testing.T) {
	cases := map[string]string{
		"empty token":  `{"access_token":"","token_type":"Bearer","expires_in":3600}`,
		"wrong type":   `{"access_token":"at","token_type":"mac","expires_in":3600}`,
		"zero expiry":  `{"access_token":"at","token_type":"Bearer","expires_in":0}`,
		"neg expiry":   `{"access_token":"at","token_type":"Bearer","expires_in":-5}`,
		"no expiry":    `{"access_token":"at","token_type":"Bearer"}`,
		"invalid json": `{"access_token":`,
		"too large":    `{"access_token":"at","token_type":"Bearer","expires_in":3600,"pad":"` + strings.Repeat("x", 1<<20) + `"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
			if _, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestFetchBearerCaseInsensitive(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"bearer","expires_in":3600}`))
	})
	if _, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now); err != nil {
		t.Fatal(err)
	}
}

func TestFetchCapsLifetime(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":10000000}`))
	})
	tok, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now)
	if err != nil {
		t.Fatal(err)
	}
	if !tok.ExpiresAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("expires = %v", tok.ExpiresAt)
	}
}

func TestFetchRefusesShortLifetime(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":119}`))
	})
	_, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "all-apis", now)
	if err == nil || !strings.Contains(err.Error(), "119") || !strings.Contains(err.Error(), "120") {
		t.Fatalf("err = %v", err)
	}
	srv2 := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":120}`))
	})
	if _, err := Fetch(context.Background(), NewHTTPClient(), srv2.URL, "cid", "csecret", "all-apis", now); err != nil {
		t.Fatalf("120 s refused: %v", err)
	}
}

func TestFetchRefusesOddEndpoint(t *testing.T) {
	var hit atomic.Bool
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	})
	u := strings.TrimPrefix(srv.URL, "http://")
	for _, ep := range []string{srv.URL + "/?x=1", srv.URL + "/#f", "http://user:pw@" + u, "ftp://" + u, u} {
		if _, err := Fetch(context.Background(), NewHTTPClient(), ep, "cid", "csecret", "all-apis", now); err == nil {
			t.Errorf("endpoint %q accepted", ep)
		}
	}
	if hit.Load() {
		t.Fatal("request sent for a refused endpoint")
	}
}

func TestFetchSendsScope(t *testing.T) {
	srv := tokenServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if got := r.PostForm.Get("scope"); got != "unity-catalog:read" {
			t.Errorf("scope = %q", got)
		}
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	})
	if _, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "unity-catalog:read", now); err != nil {
		t.Fatal(err)
	}
}

func TestFetchRefusesEmptyScope(t *testing.T) {
	var hit atomic.Bool
	srv := tokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	})
	_, err := Fetch(context.Background(), NewHTTPClient(), srv.URL, "cid", "csecret", "", now)
	if err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("err = %v", err)
	}
	if hit.Load() {
		t.Fatal("request sent without a scope")
	}
}

func TestFetchStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srv.Close()
	_, err := Fetch(context.Background(), srv.Client(), srv.URL, "id", "s3cr3t-value", "all-apis", time.Now())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("err = %v, want a StatusError with code 401", err)
	}
	if strings.Contains(err.Error(), "s3cr3t-value") {
		t.Error("the error text contains the secret")
	}
}
