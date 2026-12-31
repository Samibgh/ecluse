package dbxsql

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
	"github.com/Samibgh/ecluse/internal/engine"
)

// tokenSource keeps one OAuth token and renews it at 75 % of its lifetime.
type tokenSource struct {
	endpoint string
	oauth    config.OAuthConfig
	secret   engine.SecretFunc
	hc       *http.Client
	now      func() time.Time

	lock    chan struct{} // a mutex that gives up with the context
	token   string
	fetched time.Time
	renewAt time.Time
}

func (s *tokenSource) get(ctx context.Context) (string, error) {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	now := s.now()
	if s.token != "" && now.Before(s.renewAt) {
		return s.token, nil
	}
	id, err := s.secret(s.oauth.ClientIDEnv)
	if err != nil {
		return "", &Error{Err: err}
	}
	secret, err := s.secret(s.oauth.ClientSecretEnv)
	if err != nil {
		return "", &Error{Err: err}
	}
	tok, err := dbxoauth.Fetch(ctx, s.hc, s.endpoint, id, secret, s.oauth.Scope, now)
	if err != nil {
		e := &Error{Err: err, Cause: engine.FailureOf(err)}
		var se *dbxoauth.StatusError
		if errors.As(err, &se) {
			e.HTTP = se.Code
		}
		return "", e
	}
	s.token, s.fetched, s.renewAt = tok.AccessToken, now, now.Add(tok.ExpiresAt.Sub(now)*3/4)
	return s.token, nil
}

// drop forgets token, which the workspace refused, unless it was replaced or
// is younger than minAge.
func (s *tokenSource) drop(token string, minAge time.Duration) {
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.token == token && s.now().Sub(s.fetched) >= minAge {
		s.token = ""
	}
}
