package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/store"
)

const (
	testIssuer   = "https://issuer.test"
	testAudience = "api://ecluse"
)

type env struct {
	a    *Authenticator
	st   store.Store
	key  *rsa.PrivateKey
	skey []byte
}

func newEnv(t *testing.T, dev bool) *env {
	t.Helper()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	v := newKeySetVerifier(&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, testIssuer, testAudience)
	cfg := config.AuthConfig{Roles: map[string][]string{RoleAnalyst: {"grp-data"}, RoleAdmin: {"grp-admin"}}}
	skey := []byte(strings.Repeat("k", 32))
	return &env{a: NewAuthenticator(cfg, st, v, skey, dev), st: st, key: key, skey: skey}
}

type tokOpts struct {
	aud    string
	exp    time.Time
	groups []string
	roles  []string
}

func (e *env) token(t *testing.T, o tokOpts) string {
	t.Helper()
	if o.aud == "" {
		o.aud = testAudience
	}
	if o.exp.IsZero() {
		o.exp = time.Now().Add(time.Hour)
	}
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: e.key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	std := jwt.Claims{Issuer: testIssuer, Subject: "oid-1", Audience: jwt.Audience{o.aud}, Expiry: jwt.NewNumericDate(o.exp)}
	extra := map[string]any{"name": "Ada", "groups": o.groups, "roles": o.roles}
	raw, err := jwt.Signed(sig).Claims(std).Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func bearer(tok string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	return r
}

func TestHasHierarchy(t *testing.T) {
	admin, analyst, consumer := Principal{Roles: []string{RoleAdmin}}, Principal{Roles: []string{RoleAnalyst}}, Principal{Roles: []string{RoleConsumer}}
	if !admin.Has(RoleConsumer) || !admin.Has(RoleAnalyst) || !analyst.Has(RoleConsumer) || consumer.Has(RoleAnalyst) || consumer.Has(RoleAdmin) {
		t.Fatal("role hierarchy broken")
	}
}

func TestAPIKeyAuth(t *testing.T) {
	e := newEnv(t, false)
	plain, k, err := e.st.CreateAPIKey(context.Background(), "ci", []string{RoleAnalyst}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.a.Authenticate(bearer(plain))
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != "apikey" || p.Subject != "apikey:"+k.ID || p.Name != "ci" || !p.Has(RoleAnalyst) {
		t.Fatalf("unexpected principal %+v", p)
	}
}

func TestRevokedAPIKeyRejected(t *testing.T) {
	e := newEnv(t, false)
	plain, k, _ := e.st.CreateAPIKey(context.Background(), "ci", []string{RoleAnalyst}, nil)
	if err := e.st.RevokeAPIKey(context.Background(), k.ID); err != nil {
		t.Fatal(err)
	}
	_, err := e.a.Authenticate(bearer(plain))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), plain) {
		t.Fatal("error leaks key")
	}
}

func TestJWTGroupsToRoles(t *testing.T) {
	e := newEnv(t, false)
	p, err := e.a.Authenticate(bearer(e.token(t, tokOpts{groups: []string{"grp-data"}})))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Has(RoleAnalyst) || p.Kind != "user" || p.Subject != "oid-1" || p.Name != "Ada" {
		t.Fatalf("unexpected principal %+v", p)
	}
}

func TestJWTAppRole(t *testing.T) {
	e := newEnv(t, false)
	p, err := e.a.Authenticate(bearer(e.token(t, tokOpts{roles: []string{"consumer", "bogus", "consumer"}})))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Has(RoleConsumer) || p.Kind != "service" || len(p.Roles) != 1 {
		t.Fatalf("unexpected principal %+v", p)
	}
}

func TestJWTWrongAudience(t *testing.T) {
	e := newEnv(t, false)
	_, err := e.a.Authenticate(bearer(e.token(t, tokOpts{aud: "other", groups: []string{"grp-data"}})))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
}

func TestJWTExpired(t *testing.T) {
	e := newEnv(t, false)
	tok := e.token(t, tokOpts{exp: time.Now().Add(-time.Hour), groups: []string{"grp-data"}})
	_, err := e.a.Authenticate(bearer(tok))
	if !errors.Is(err, ErrUnauthenticated) || strings.Contains(err.Error(), tok) {
		t.Fatalf("err = %v", err)
	}
}

func TestJWTNoRole(t *testing.T) {
	e := newEnv(t, false)
	_, err := e.a.Authenticate(bearer(e.token(t, tokOpts{groups: []string{"unmapped"}})))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
}

func issue(t *testing.T, a *Authenticator, p Principal) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	a.IssueSession(w, p)
	cs := w.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookies = %d", len(cs))
	}
	return cs[0]
}

func TestSessionRoundTrip(t *testing.T) {
	e := newEnv(t, false)
	c := issue(t, e.a, Principal{Subject: "oid-1", Name: "Ada", Kind: "user", Roles: []string{RoleAnalyst}})
	if c.Name != "ecluse_session" || c.Path != "/" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 8*3600 {
		t.Fatalf("bad cookie attributes %+v", c)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	p, err := e.a.Authenticate(r)
	if err != nil || p.Subject != "oid-1" || !p.Has(RoleAnalyst) || p.Kind != "user" {
		t.Fatalf("p=%+v err=%v", p, err)
	}
	w := httptest.NewRecorder()
	e.a.ClearSession(w)
	if got := w.Result().Cookies(); len(got) != 1 || got[0].MaxAge >= 0 {
		t.Fatalf("clear cookie = %+v", got)
	}
}

func TestTamperedSession(t *testing.T) {
	e := newEnv(t, false)
	c := issue(t, e.a, Principal{Subject: "oid-1", Kind: "user", Roles: []string{RoleConsumer}})
	payload, sig, _ := strings.Cut(c.Value, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"x","kind":"user","roles":["admin"],"exp":9999999999}`))
	for _, v := range []string{forged + "." + sig, payload + "." + sig + "A", payload, "garbage"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: c.Name, Value: v})
		if _, err := e.a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("value %q: err = %v", v, err)
		}
	}
}

func TestExpiredSession(t *testing.T) {
	e := newEnv(t, false)
	c := issue(t, e.a, Principal{Subject: "oid-1", Kind: "user", Roles: []string{RoleConsumer}})
	e.a.now = func() time.Time { return time.Now().Add(9 * time.Hour) }
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if _, err := e.a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
}

func TestAuthorizationHeaderDoesNotFallThroughToCookie(t *testing.T) {
	e := newEnv(t, false)
	c := issue(t, e.a, Principal{Subject: "oid-1", Kind: "user", Roles: []string{RoleAdmin}})
	for _, h := range []string{"Bearer ecl_bogus", "Bearer not.a.jwt", "Basic Zm9vOmJhcg=="} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", h)
		r.AddCookie(c)
		if _, err := e.a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%q: err = %v", h, err)
		}
	}
}

func TestSessionsDisabledWithoutKey(t *testing.T) {
	a := NewAuthenticator(config.AuthConfig{}, nil, nil, nil, false)
	w := httptest.NewRecorder()
	a.IssueSession(w, Principal{Subject: "x", Kind: "user", Roles: []string{RoleAdmin}})
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("cookie issued without key")
	}
}

func TestDevMode(t *testing.T) {
	e := newEnv(t, true)
	p, err := e.a.Authenticate(httptest.NewRequest("GET", "/", nil))
	if err != nil || p.Kind != "dev" || !p.Has(RoleAdmin) {
		t.Fatalf("p=%+v err=%v", p, err)
	}
}

func TestIssueSessionRefusesNonOIDCKinds(t *testing.T) {
	e := newEnv(t, false)
	for _, kind := range []string{"dev", "apikey", ""} {
		w := httptest.NewRecorder()
		e.a.IssueSession(w, Principal{Subject: "x", Kind: kind, Roles: []string{RoleAdmin}})
		if len(w.Result().Cookies()) != 0 {
			t.Fatalf("kind %q: cookie issued", kind)
		}
	}
	for _, kind := range []string{"user", "service"} {
		issue(t, e.a, Principal{Subject: "x", Kind: kind, Roles: []string{RoleConsumer}})
	}
}

func TestVerifySessionRejectsNonOIDCKinds(t *testing.T) {
	e := newEnv(t, false)
	for _, kind := range []string{"dev", "apikey", ""} {
		raw, _ := json.Marshal(sessionPayload{"x", "x", kind, []string{RoleAdmin}, time.Now().Add(time.Hour).Unix()})
		payload := base64.RawURLEncoding.EncodeToString(raw)
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: payload + "." + e.a.sign(payload)})
		if _, err := e.a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("kind %q: err = %v", kind, err)
		}
	}
}

func TestPrincipalFromClaims(t *testing.T) {
	e := newEnv(t, false)
	p, err := e.a.PrincipalFromClaims(Claims{Subject: "s", Name: "n", Groups: []string{"grp-admin"}})
	if err != nil || !p.Has(RoleAdmin) || p.Kind != "user" {
		t.Fatalf("p=%+v err=%v", p, err)
	}
	if _, err := e.a.PrincipalFromClaims(Claims{Subject: "s", Groups: []string{"none"}}); !errors.Is(err, ErrNoRole) {
		t.Fatalf("err = %v", err)
	}
}

// jwtCase builds a token with the standard valid claims, signed by sign.
func (e *env) forged(t *testing.T, iss string, signKey jose.SigningKey, kid string) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithType("JWT")
	if kid != "" {
		opts = opts.WithHeader(jose.HeaderKey("kid"), kid)
	}
	sig, err := jose.NewSigner(signKey, opts)
	if err != nil {
		t.Fatal(err)
	}
	std := jwt.Claims{Issuer: iss, Subject: "oid-1", Audience: jwt.Audience{testAudience}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	raw, err := jwt.Signed(sig).Claims(std).Claims(map[string]any{"groups": []string{"grp-admin"}}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestJWTForgeriesRejected(t *testing.T) {
	e := newEnv(t, false)
	// Positive control: the same claims signed by the trusted key pass.
	if _, err := e.a.Authenticate(bearer(e.forged(t, testIssuer, jose.SigningKey{Algorithm: jose.RS256, Key: e.key}, ""))); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}

	pubDER, err := x509.MarshalPKIXPublicKey(&e.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	claims := b64([]byte(`{"iss":"` + testIssuer + `","sub":"x","aud":"` + testAudience + `","exp":` +
		strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + `,"groups":["grp-admin"]}`))

	cases := map[string]string{
		"wrong issuer":      e.forged(t, "https://evil.test", jose.SigningKey{Algorithm: jose.RS256, Key: e.key}, ""),
		"alg none":          b64([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + claims + ".",
		"alg none + sig":    b64([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + claims + ".AAAA",
		"hs256 with pubkey": e.forged(t, testIssuer, jose.SigningKey{Algorithm: jose.HS256, Key: pubPEM}, ""),
		"hs256 with der":    e.forged(t, testIssuer, jose.SigningKey{Algorithm: jose.HS256, Key: pubDER}, ""),
		"unknown key":       e.forged(t, testIssuer, jose.SigningKey{Algorithm: jose.RS256, Key: other}, ""),
		"unknown kid":       e.forged(t, testIssuer, jose.SigningKey{Algorithm: jose.RS256, Key: other}, "attacker-kid"),
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := e.a.Authenticate(bearer(tok))
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("forged token accepted or wrong error: %v", err)
			}
		})
	}
}
