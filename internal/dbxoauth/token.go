// Package dbxoauth obtains Databricks OAuth machine-to-machine tokens
// (client credentials grant) for a workspace. Errors never carry the client
// secret, the token or the server's free-text error description.
package dbxoauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	maxBody     = 1 << 20
	maxLifetime = 24 * time.Hour
	// MinLifetime is the shortest token accepted: the engine renews at 75 %
	// of the lifetime and stops trusting a token one minute before expiry.
	MinLifetime = 2 * time.Minute
)

// Token is an access token and the time it stops being valid.
type Token struct {
	AccessToken string
	ExpiresAt   time.Time
}

// NewHTTPClient returns the client to use with Fetch: 30 s timeout and no
// redirect following, so the client secret is only ever sent to the
// workspace's own token endpoint.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var oauthErrCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

// TokenURL returns <endpoint>/oidc/v1/token. The endpoint must be an
// absolute http(s) URL with a host and no credentials, query or fragment,
// so the path cannot end up anywhere but the workspace's token endpoint.
func TokenURL(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("dbxoauth: endpoint must be an http(s) URL with a host and no credentials, query or fragment")
	}
	return strings.TrimRight(endpoint, "/") + "/oidc/v1/token", nil
}

// StatusError is an answer of the token endpoint other than 200.
type StatusError struct {
	Code int
	Msg  string
}

func (e *StatusError) Error() string { return e.Msg }

// Fetch requests a token from <endpoint>/oidc/v1/token for scope (such as
// all-apis or unity-catalog:read, which must be assigned to the client's
// secret). now is the reference time for ExpiresAt; lifetimes above 24 h are
// capped.
func Fetch(ctx context.Context, hc *http.Client, endpoint, clientID, clientSecret, scope string, now time.Time) (Token, error) {
	if scope == "" {
		return Token{}, errors.New("dbxoauth: empty scope")
	}
	u, err := TokenURL(endpoint)
	if err != nil {
		return Token{}, err
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, errors.New("dbxoauth: invalid token endpoint")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	resp, err := hc.Do(req)
	if err != nil {
		// url.Error carries the URL only, never the request body or headers.
		return Token{}, fmt.Errorf("dbxoauth: token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Token{}, fmt.Errorf("dbxoauth: reading token response: %w", err)
	}
	if len(body) > maxBody {
		return Token{}, errors.New("dbxoauth: token response too large")
	}
	var r struct {
		AccessToken string  `json:"access_token"`
		TokenType   string  `json:"token_type"`
		ExpiresIn   float64 `json:"expires_in"`
		Error       string  `json:"error"`
	}
	jsonErr := json.Unmarshal(body, &r)
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("dbxoauth: token endpoint returned HTTP %d", resp.StatusCode)
		if jsonErr == nil && oauthErrCode.MatchString(r.Error) {
			msg += " (" + r.Error + ")"
		}
		return Token{}, &StatusError{Code: resp.StatusCode, Msg: msg}
	}
	if jsonErr != nil {
		return Token{}, errors.New("dbxoauth: token response is not valid JSON")
	}
	if r.AccessToken == "" {
		return Token{}, errors.New("dbxoauth: token response has no access_token")
	}
	if !strings.EqualFold(r.TokenType, "bearer") {
		return Token{}, errors.New("dbxoauth: token response is not a bearer token")
	}
	if r.ExpiresIn <= 0 {
		return Token{}, errors.New("dbxoauth: token response has no positive expires_in")
	}
	if r.ExpiresIn < MinLifetime.Seconds() {
		return Token{}, fmt.Errorf("dbxoauth: token lifetime %.0fs is too short (minimum %.0fs)", r.ExpiresIn, MinLifetime.Seconds())
	}
	life := maxLifetime
	if r.ExpiresIn < maxLifetime.Seconds() {
		life = time.Duration(r.ExpiresIn * float64(time.Second))
	}
	return Token{AccessToken: r.AccessToken, ExpiresAt: now.Add(life)}, nil
}
