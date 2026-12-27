package facade

import (
	"context"
	"crypto/tls"
	"fmt"
)

// Identity is verified authentication evidence, namespaced by its issuer.
type Identity interface {
	Issuer() string
	Subject() string
}

// Principal is a resolved caller. Implementations must return immutable snapshots.
type Principal interface {
	ID() string
	Groups() []string
	Attributes() map[string]string
}

// PrincipalDirectory resolves only verified identities supplied by an authenticator.
type PrincipalDirectory interface {
	Resolve(context.Context, Identity) (Principal, error)
}

// AccessAuthorizer decides independently of provider credential authentication.
type AccessAuthorizer interface {
	Authorize(context.Context, Principal, string, string) error
}

// AccessController is the execution boundary carried through concurrent work.
type AccessController interface {
	Authorize(context.Context, string, string) error
}
type accessKey struct{}

func WithAccessController(ctx context.Context, controller AccessController) context.Context {
	if controller == nil {
		controller = missingAccessController{}
	}
	// A different caller must never inherit a previous caller's successful grants.
	ctx = context.WithValue(ctx, grantedKey{}, (*grantedPermission)(nil))
	ctx = context.WithValue(ctx, authorizedKey{}, false)
	return context.WithValue(ctx, accessKey{}, controller)
}
func CheckAccess(ctx context.Context, resource, action string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if controller, ok := ctx.Value(accessKey{}).(AccessController); ok {
		if controller == nil || resource == "" || action == "" {
			return fmt.Errorf("%w: incomplete permission metadata", ErrAccessDenied)
		}
		return controller.Authorize(ctx, resource, action)
	}
	return nil
}

type authorizedKey struct{}

// WithAuthorizedExchange marks the dynamic extent of an operation checked by a trusted compiler.
func WithAuthorizedExchange(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorizedKey{}, true)
}

// CheckTransport refuses unclassified low-level effects in protected sessions. Native exchanges
// require their own explicit transport permission rather than inheriting configured credentials.
func CheckTransport(ctx context.Context, resource, action string) error {
	if count, ok := ctx.Value(requestCountKey{}).(func() error); ok {
		if err := count(); err != nil {
			return err
		}
	}
	if allowed, _ := ctx.Value(authorizedKey{}).(bool); allowed {
		return ctx.Err()
	}
	return CheckAccess(ctx, resource, action)
}

type requestCountKey struct{}

// WithRequestCount has CheckTransport call count once per request attempt under ctx; its error refuses the request.
func WithRequestCount(ctx context.Context, count func() error) context.Context {
	return context.WithValue(ctx, requestCountKey{}, count)
}

// AuthenticationEvidence is transport-supplied evidence, not a claimed username.
type AuthenticationEvidence struct {
	Token string
	TLS   *tls.ConnectionState
}
type Authenticator interface {
	Authenticate(context.Context, AuthenticationEvidence) (Identity, error)
}
type AccessSession interface {
	Principal() Principal
	Context(context.Context) context.Context
}

func AccessEnabled(ctx context.Context) bool {
	_, ok := ctx.Value(accessKey{}).(AccessController)
	return ok
}

type missingAccessController struct{}

func (missingAccessController) Authorize(context.Context, string, string) error {
	return ErrAccessDenied
}

// AccessPrincipal exposes only an authenticated controller's resolved principal.
// It does not turn an arbitrary transport controller into authentication evidence.
func AccessPrincipal(ctx context.Context) Principal {
	if session, ok := ctx.Value(accessKey{}).(AccessSession); ok {
		return session.Principal()
	}
	return nil
}

// CallerManager authenticates supplied evidence and resolves a fresh session per request.
type CallerManager interface {
	Mode() string
	Issuer() string
	TLSConfig() *tls.Config
	Establish(context.Context, AuthenticationEvidence, bool) (AccessSession, context.Context, context.CancelFunc, error)
}
