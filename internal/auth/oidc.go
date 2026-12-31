package auth

import (
	"context"
	"fmt"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Claims are the token claims Écluse uses.
//
// Entra "groups overage" (the _claim_names indirection used when a user has
// too many groups) is out of scope for v0: such users get no group roles.
type Claims struct {
	Subject, Name string
	Groups, Roles []string
}

// TokenVerifier validates a raw bearer JWT and extracts its claims.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (Claims, error)
}

type oidcVerifier struct{ v *oidc.IDTokenVerifier }

// NewOIDCVerifier discovers the issuer's JWKS and verifies signature,
// issuer, audience and expiry.
func NewOIDCVerifier(ctx context.Context, issuer, audience string) (TokenVerifier, error) {
	p, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("auth: oidc discovery: %w", err)
	}
	return &oidcVerifier{v: p.Verifier(&oidc.Config{ClientID: audience})}, nil
}

// newKeySetVerifier is the discovery-free constructor used by tests.
func newKeySetVerifier(ks oidc.KeySet, issuer, audience string) TokenVerifier {
	return &oidcVerifier{v: oidc.NewVerifier(issuer, ks, &oidc.Config{ClientID: audience})}
}

func (o *oidcVerifier) Verify(ctx context.Context, raw string) (Claims, error) {
	tok, err := o.v.Verify(ctx, raw)
	if err != nil {
		return Claims{}, fmt.Errorf("auth: verify token: %w", err)
	}
	return ClaimsFromIDToken(tok)
}

// ClaimsFromIDToken extracts the claims Écluse uses from an already verified
// token (also used by the UI login for the ID token it obtains).
func ClaimsFromIDToken(tok *oidc.IDToken) (Claims, error) {
	var c struct {
		Name              string   `json:"name"`
		PreferredUsername string   `json:"preferred_username"`
		Groups            []string `json:"groups"`
		Roles             []string `json:"roles"`
	}
	if err := tok.Claims(&c); err != nil {
		return Claims{}, fmt.Errorf("auth: decode claims: %w", err)
	}
	name := c.Name
	if name == "" {
		name = c.PreferredUsername
	}
	return Claims{Subject: tok.Subject, Name: name, Groups: c.Groups, Roles: c.Roles}, nil
}
