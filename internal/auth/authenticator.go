package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/store"
)

// ErrUnauthenticated is returned (wrapped or bare) for every authentication
// failure. Its message never contains credential material.
var ErrUnauthenticated = errors.New("unauthenticated")

const (
	sessionCookie = "ecluse_session"
	sessionTTL    = 8 * time.Hour
	apiKeyPrefix  = "ecl_"
)

// Authenticator resolves the Principal of a request.
type Authenticator struct {
	cfg        config.AuthConfig
	store      store.Store
	verifier   TokenVerifier
	sessionKey []byte
	dev        bool
	now        func() time.Time
}

// NewAuthenticator builds an Authenticator. Callers must pass a sessionKey of
// at least 32 random bytes; with an empty key, sessions are disabled
// (IssueSession is a no-op and cookies are never accepted). v may be nil when
// OIDC is not configured: JWTs are then rejected.
func NewAuthenticator(cfg config.AuthConfig, st store.Store, v TokenVerifier, sessionKey []byte, dev bool) *Authenticator {
	return &Authenticator{cfg: cfg, store: st, verifier: v, sessionKey: sessionKey, dev: dev, now: time.Now}
}

// Authenticate tries, in order: dev mode, "Bearer ecl_…" API key,
// "Bearer <JWT>", session cookie. A present Authorization header always
// decides the outcome; it never falls through to the cookie.
func (a *Authenticator) Authenticate(r *http.Request) (Principal, error) {
	if a.dev {
		return Principal{Subject: "dev", Name: "dev", Kind: "dev", Roles: []string{RoleAdmin}}, nil
	}
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, tok, ok := strings.Cut(h, " ")
		tok = strings.TrimSpace(tok)
		if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
			return Principal{}, ErrUnauthenticated
		}
		if strings.HasPrefix(tok, apiKeyPrefix) {
			return a.apiKey(r.Context(), tok)
		}
		return a.jwt(r.Context(), tok)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		return a.verifySession(c.Value)
	}
	return Principal{}, ErrUnauthenticated
}

func (a *Authenticator) apiKey(ctx context.Context, tok string) (Principal, error) {
	k, err := a.store.LookupAPIKey(ctx, tok)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Subject: "apikey:" + k.ID, Name: k.Name, Kind: "apikey", Roles: k.Roles}, nil
}

func (a *Authenticator) jwt(ctx context.Context, tok string) (Principal, error) {
	if a.verifier == nil {
		return Principal{}, ErrUnauthenticated
	}
	c, err := a.verifier.Verify(ctx, tok)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	p, err := a.PrincipalFromClaims(c)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	return p, nil
}

// ErrNoRole is returned by PrincipalFromClaims when the claims grant no role.
var ErrNoRole = errors.New("no role granted")

// PrincipalFromClaims maps verified token claims to a Principal: roles come
// from the configured group mapping (Kind "user") and from the token's own
// app roles (Kind "service" when no group matched). It is the single place
// where token claims become roles, shared by the API and the UI login.
func (a *Authenticator) PrincipalFromClaims(c Claims) (Principal, error) {
	var roles []string
	for role, groups := range a.cfg.Roles {
		if hasAny(c.Groups, groups) {
			roles = append(roles, role)
		}
	}
	kind := "user"
	if len(roles) == 0 {
		kind = "service"
	}
	for _, r := range c.Roles {
		if _, ok := roleRank[r]; ok {
			roles = append(roles, r)
		}
	}
	if len(roles) == 0 {
		return Principal{}, ErrNoRole
	}
	slices.Sort(roles)
	roles = slices.Compact(roles)
	return Principal{Subject: c.Subject, Name: c.Name, Kind: kind, Roles: roles}, nil
}

func hasAny(have, want []string) bool {
	for _, w := range want {
		if slices.Contains(have, w) {
			return true
		}
	}
	return false
}

type sessionPayload struct {
	Sub   string   `json:"sub"`
	Name  string   `json:"name"`
	Kind  string   `json:"kind"`
	Roles []string `json:"roles"`
	Exp   int64    `json:"exp"`
}

func (a *Authenticator) sign(payload string) string {
	m := hmac.New(sha256.New, a.sessionKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// sessionKind reports whether kind may live in a session: only principals
// that authenticated through OIDC ("user", "service"). Dev and API-key
// principals never get a cookie, and a cookie claiming them is rejected.
func sessionKind(kind string) bool { return kind == "user" || kind == "service" }

// IssueSession sets the signed session cookie for p. It does nothing when
// sessions are disabled (empty session key) or when p is not an OIDC
// principal (see sessionKind).
func (a *Authenticator) IssueSession(w http.ResponseWriter, p Principal) {
	if len(a.sessionKey) == 0 || !sessionKind(p.Kind) {
		return
	}
	raw, err := json.Marshal(sessionPayload{p.Subject, p.Name, p.Kind, p.Roles, a.now().Add(sessionTTL).Unix()})
	if err != nil {
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	http.SetCookie(w, a.cookie(payload+"."+a.sign(payload), int(sessionTTL.Seconds())))
}

// ClearSession expires the session cookie.
func (a *Authenticator) ClearSession(w http.ResponseWriter) {
	http.SetCookie(w, a.cookie("", -1))
}

func (a *Authenticator) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}

func (a *Authenticator) verifySession(value string) (Principal, error) {
	if len(a.sessionKey) == 0 {
		return Principal{}, ErrUnauthenticated
	}
	payload, sig, ok := strings.Cut(value, ".")
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	want, _ := base64.RawURLEncoding.DecodeString(a.sign(payload))
	if err != nil || !hmac.Equal(got, want) {
		return Principal{}, ErrUnauthenticated
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	var s sessionPayload
	if err := json.Unmarshal(raw, &s); err != nil || !a.now().Before(time.Unix(s.Exp, 0)) || !sessionKind(s.Kind) {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Subject: s.Sub, Name: s.Name, Kind: s.Kind, Roles: s.Roles}, nil
}
