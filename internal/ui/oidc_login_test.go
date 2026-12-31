package ui

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Samibgh/ecluse/internal/config"
)

const (
	testClientID     = "client-1"
	testClientSecret = "s3cret-value"
	testCode         = "good-code-123"
	testPublicURL    = "https://ecluse.test"
)

// fakeIdP is a minimal OIDC provider: discovery, JWKS and a token endpoint
// that checks the PKCE verifier and the client secret.
type fakeIdP struct {
	srv *httptest.Server
	key *rsa.PrivateKey

	mu        sync.Mutex
	challenge string // code_challenge seen by /authorize (set by the test)
	nonce     string // nonce put in the ID token
	groups    []string
	redirect  string
	tokenErr  string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: key, groups: []string{"grp-admin"}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/authorize",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = r.ParseForm()
		secret := r.PostForm.Get("client_secret")
		if _, pw, ok := r.BasicAuth(); ok {
			secret = pw
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		switch {
		case f.tokenErr != "" || r.PostForm.Get("code") != testCode || secret != testClientSecret ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.PostForm.Get("redirect_uri") != f.redirect:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		sig, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
		std := jwt.Claims{Issuer: f.srv.URL, Subject: "oid-9", Audience: jwt.Audience{testClientID},
			Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour)), IssuedAt: jwt.NewNumericDate(time.Now())}
		raw, _ := jwt.Signed(sig).Claims(std).Claims(map[string]any{"nonce": f.nonce, "name": "Ada", "groups": f.groups}).Serialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) login(t *testing.T) *OIDCLogin {
	t.Helper()
	l, err := NewOIDCLogin(t.Context(), config.OIDCConfig{Issuer: f.srv.URL, ClientID: testClientID}, testClientSecret, testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func oidcEnv(t *testing.T) (*env, *fakeIdP) {
	t.Helper()
	f := newFakeIdP(t)
	e := newEnv(t, opts{oidc: f.login(t), cfg: config.AuthConfig{Roles: map[string][]string{"admin": {"grp-admin"}}}})
	return e, f
}

// startLogin runs GET /login and returns the state cookie, the state and the
// nonce, and tells the fake IdP about the PKCE challenge.
func startLogin(t *testing.T, e *env, f *fakeIdP) (*http.Cookie, string, string) {
	t.Helper()
	w := e.do("GET", "/login", nil, nil, nil)
	if w.Code != 302 {
		t.Fatalf("login: %d", w.Code)
	}
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), f.srv.URL+"/authorize") {
		t.Fatalf("location %q", w.Header().Get("Location"))
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("nonce") == "" ||
		q.Get("response_type") != "code" || q.Get("client_id") != testClientID || q.Get("redirect_uri") != testPublicURL+"/auth/callback" ||
		!strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("authorize params: %v", q)
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookies: %v", cs)
	}
	c := cs[0]
	if c.Path != "/auth/callback" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Fatalf("state cookie attributes: %+v", c)
	}
	if strings.Contains(c.Value, "s3cret") {
		t.Fatal("secret in cookie")
	}
	f.mu.Lock()
	f.challenge, f.nonce, f.redirect = q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")
	f.mu.Unlock()
	return c, q.Get("state"), q.Get("nonce")
}

func TestOIDCCallbackHappyPath(t *testing.T) {
	e, f := oidcEnv(t)
	c, state, _ := startLogin(t, e, f)
	w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), c, nil, nil)
	if w.Code != 302 || w.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %q logs=%s", w.Code, w.Header().Get("Location"), e.logs.String())
	}
	var session, cleared *http.Cookie
	for _, ck := range w.Result().Cookies() {
		switch ck.Name {
		case "ecluse_session":
			session = ck
		case c.Name:
			cleared = ck
		}
	}
	if session == nil || !session.HttpOnly || !session.Secure {
		t.Fatalf("no session cookie: %v", w.Result().Cookies())
	}
	if cleared == nil || cleared.MaxAge >= 0 || cleared.Path != "/auth/callback" {
		t.Fatalf("state cookie not cleared: %+v", cleared)
	}
	if w := e.do("GET", "/keys", session, nil, nil); w.Code != 200 { // admin through group mapping
		t.Fatalf("session does not work: %d", w.Code)
	}
	if strings.Contains(e.logs.String(), testCode) || strings.Contains(e.logs.String(), testClientSecret) {
		t.Fatalf("secret in logs: %s", e.logs.String())
	}
}

func TestOIDCCallbackBadState(t *testing.T) {
	e, f := oidcEnv(t)
	c, state, _ := startLogin(t, e, f)
	for name, target := range map[string]string{
		"wrong state":   "/auth/callback?code=" + testCode + "&state=" + url.QueryEscape(state+"x"),
		"missing state": "/auth/callback?code=" + testCode,
		"idp error":     "/auth/callback?error=access_denied&state=" + url.QueryEscape(state),
	} {
		w := e.do("GET", target, c, nil, nil)
		if w.Code != 400 {
			t.Fatalf("%s: %d", name, w.Code)
		}
		for _, ck := range w.Result().Cookies() {
			if ck.Name == "ecluse_session" {
				t.Fatalf("%s: session issued", name)
			}
		}
	}
	// No state cookie at all.
	if w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), nil, nil, nil); w.Code != 400 {
		t.Fatalf("no cookie: %d", w.Code)
	}
}

func TestOIDCCallbackBadNonce(t *testing.T) {
	e, f := oidcEnv(t)
	c, state, _ := startLogin(t, e, f)
	f.mu.Lock()
	f.nonce = "attacker-nonce"
	f.mu.Unlock()
	w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), c, nil, nil)
	if w.Code != 400 && w.Code != 401 {
		t.Fatalf("bad nonce: %d", w.Code)
	}
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "ecluse_session" {
			t.Fatal("session issued on bad nonce")
		}
	}
	if strings.Contains(e.logs.String(), testCode) {
		t.Fatal("code in logs")
	}
}

func TestOIDCCallbackBadPKCEorCode(t *testing.T) {
	e, f := oidcEnv(t)
	c, state, _ := startLogin(t, e, f)
	f.mu.Lock()
	f.challenge = "other"
	f.mu.Unlock()
	if w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), c, nil, nil); w.Code < 400 {
		t.Fatalf("pkce mismatch accepted: %d", w.Code)
	}
}

func TestOIDCCallbackNoRole(t *testing.T) {
	e, f := oidcEnv(t)
	f.mu.Lock()
	f.groups = []string{"unmapped"}
	f.mu.Unlock()
	c, state, _ := startLogin(t, e, f)
	w := e.do("GET", "/auth/callback?code="+testCode+"&state="+url.QueryEscape(state), c, nil, nil)
	if w.Code != 403 {
		t.Fatalf("no role: %d", w.Code)
	}
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "ecluse_session" {
			t.Fatal("session issued without role")
		}
	}
}

func TestStateCookieIsSingleUse(t *testing.T) {
	e, f := oidcEnv(t)
	c, state, _ := startLogin(t, e, f)
	target := "/auth/callback?code=" + testCode + "&state=" + url.QueryEscape(state)
	if w := e.do("GET", target, c, nil, nil); w.Code != 302 {
		t.Fatalf("first: %d", w.Code)
	}
	// Replaying the same state without a fresh cookie fails.
	if w := e.do("GET", target, nil, nil, nil); w.Code != 400 {
		t.Fatalf("replay: %d", w.Code)
	}
}

// After sign-out, the page must not start a new Entra sign-in by itself: the
// IdP session would sign the user straight back in.
func TestSignedOutPageDoesNotRestartLogin(t *testing.T) {
	e, _ := oidcEnv(t)
	w := e.do("GET", "/signed-out", nil, nil, nil)
	if w.Code != 200 || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("code=%d location=%q cookies=%v", w.Code, w.Header().Get("Location"), w.Result().Cookies())
	}
	b := w.Body.String()
	if !strings.Contains(b, "You are signed out") || !strings.Contains(b, `href="/login"`) || strings.Contains(b, "Sign-in failed") {
		t.Fatalf("body: %s", b)
	}
}
