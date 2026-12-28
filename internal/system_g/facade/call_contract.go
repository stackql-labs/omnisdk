package facade

import (
	"context"
	"time"
)

// CallIdentity describes a caller already authenticated by the host.
type CallIdentity interface {
	Principal() string
	Tenant() string
	Issuer() string
	AuthenticationMethod() string
	Claims() map[string]any
	ExpiresAt() time.Time
}
type CallScope interface {
	Identity() CallIdentity
	EffectivePrincipal() string
	RunID() string
	BindingRevision() string
	PolicyRevision() string
}
type AttemptGate interface {
	Attempt(context.Context, string) (Token, error)
}
type gateKey struct{}

func WithAttemptGate(ctx context.Context, g AttemptGate) context.Context {
	return context.WithValue(ctx, gateKey{}, g)
}
func AdmitAttempt(ctx context.Context, domain string) (Token, error) {
	if g, ok := ctx.Value(gateKey{}).(AttemptGate); ok {
		return g.Attempt(ctx, domain)
	}
	return unusedToken{}, ctx.Err()
}

type unusedToken struct{}

func (unusedToken) Release() {}
