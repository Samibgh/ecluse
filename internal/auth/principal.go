// Package auth authenticates requests (API keys, Entra ID JWTs, UI session
// cookies, dev mode) and models the role hierarchy.
package auth

import "context"

// Roles, from least to most privileged: admin ⊃ analyst ⊃ consumer.
const (
	RoleConsumer = "consumer"
	RoleAnalyst  = "analyst"
	RoleAdmin    = "admin"
)

var roleRank = map[string]int{RoleConsumer: 1, RoleAnalyst: 2, RoleAdmin: 3}

// Principal is an authenticated caller. Kind is "user", "service", "apikey" or "dev".
type Principal struct {
	Subject, Name, Kind string
	Roles               []string
}

// Has reports whether the principal holds role or a role that includes it.
func (p Principal) Has(role string) bool {
	want, ok := roleRank[role]
	if !ok {
		return false
	}
	for _, r := range p.Roles {
		if roleRank[r] >= want {
			return true
		}
	}
	return false
}

type ctxKey struct{}

// WithPrincipal returns a context carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext returns the principal stored by WithPrincipal.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}
