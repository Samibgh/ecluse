package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/config"
)

const (
	loginCookie    = "ecluse_login"
	loginCookieTTL = 10 * time.Minute
	callbackPath   = "/auth/callback"
	exchangeLimit  = 20 * time.Second
)

var (
	// errLoginState: the state cookie is missing, malformed or does not match.
	errLoginState = errors.New("ui: invalid login state")
	// errLoginFailed: the identity provider refused or the ID token is invalid.
	errLoginFailed = errors.New("ui: login failed")
)

// OIDCLogin implements the browser sign-in: authorization code flow with
// PKCE (S256), state and nonce. The three per-login secrets live in one
// short-lived cookie scoped to the callback path and are compared against the
// callback in constant time.
type OIDCLogin struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

// NewOIDCLogin discovers the provider. The redirect URI is
// publicURL + "/auth/callback"; the ID token audience is cfg.ClientID.
func NewOIDCLogin(ctx context.Context, cfg config.OIDCConfig, clientSecret, publicURL string) (*OIDCLogin, error) {
	if cfg.ClientID == "" || clientSecret == "" || publicURL == "" {
		return nil, errors.New("ui: oidc login needs client_id, a client secret and public_url")
	}
	p, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("ui: oidc discovery: %w", err)
	}
	return &OIDCLogin{
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: clientSecret, Endpoint: p.Endpoint(),
			RedirectURL: strings.TrimRight(publicURL, "/") + callbackPath,
			Scopes:      []string{oidc.ScopeOpenID, "profile"},
		},
		verifier: p.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
	}, nil
}

func loginCookieWith(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: loginCookie, Value: value, Path: callbackPath, MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}

// Start stores a fresh state, PKCE verifier and nonce in the login cookie and
// redirects the browser to the identity provider.
func (l *OIDCLogin) Start(w http.ResponseWriter, r *http.Request) {
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	http.SetCookie(w, loginCookieWith(state+"."+verifier+"."+nonce, int(loginCookieTTL.Seconds())))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, l.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), http.StatusFound)
}

// Finish completes the callback and returns the verified claims. The login
// cookie is cleared whatever the outcome, so a state is single use. The
// errors never carry the code, the tokens or the provider's response.
func (l *OIDCLogin) Finish(w http.ResponseWriter, r *http.Request) (auth.Claims, error) {
	http.SetCookie(w, loginCookieWith("", -1))
	c, err := r.Cookie(loginCookie)
	if err != nil {
		return auth.Claims{}, errLoginState
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return auth.Claims{}, errLoginState
	}
	state, verifier, nonce := parts[0], parts[1], parts[2]
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
		return auth.Claims{}, errLoginState
	}
	code := q.Get("code")
	if q.Get("error") != "" || code == "" {
		return auth.Claims{}, errLoginFailed
	}
	ctx, cancel := context.WithTimeout(r.Context(), exchangeLimit)
	defer cancel()
	tok, err := l.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return auth.Claims{}, errLoginFailed
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return auth.Claims{}, errLoginFailed
	}
	idt, err := l.verifier.Verify(ctx, raw)
	if err != nil || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		return auth.Claims{}, errLoginFailed
	}
	claims, err := auth.ClaimsFromIDToken(idt)
	if err != nil {
		return auth.Claims{}, errLoginFailed
	}
	return claims, nil
}
