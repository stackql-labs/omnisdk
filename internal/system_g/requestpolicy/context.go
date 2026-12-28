package requestpolicy

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type key struct{}
type timeoutKey struct{}

// DefaultTimeout is the fallback request deadline, including response consumption.
const DefaultTimeout = 30 * time.Second

// WithTimeout sets the request duration; zero uses the default, negative disables it.
func WithTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return context.WithValue(ctx, timeoutKey{}, timeout)
}

// Context starts a fresh request deadline, bounded by the parent deadline.
func Context(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout, _ := ctx.Value(timeoutKey{}).(time.Duration)
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

// WithPolicy carries the run's provider policy resolver.
func WithPolicy(ctx context.Context, p facade.RequestPolicy) context.Context {
	return context.WithValue(ctx, key{}, p)
}

// ForProvider applies the named provider's policy, retaining the parent deadline.
type tenancyKey struct{}
type tenancy struct{ provider, name string }

func WithTenancy(ctx context.Context, provider, name string) context.Context {
	return context.WithValue(ctx, tenancyKey{}, tenancy{provider, name})
}

type domainKey struct{}

func Domain(ctx context.Context, host string) string {
	if d, ok := ctx.Value(domainKey{}).(string); ok && d != "" {
		return d
	}
	if t, ok := ctx.Value(tenancyKey{}).(tenancy); ok {
		return t.provider + "\x00" + t.name
	}
	return host
}
func ForProvider(ctx context.Context, provider string) context.Context {
	if scope, ok := ctx.Value(tenancyKey{}).(tenancy); ok && (provider == scope.provider || provider == "stackql_unstable_"+scope.provider) {
		provider = scope.provider + "\x00" + scope.name
	}
	ctx = context.WithValue(ctx, domainKey{}, provider)
	if p, ok := ctx.Value(key{}).(facade.RequestPolicy); ok && provider != "" {
		return p.ForProvider(ctx, provider)
	}
	return ctx
}

type destinationKey struct{}
type requiredDestinationKey struct{}

// RequireDestinations adds a call-wide constraint even for standalone token exchanges.
func RequireDestinations(ctx context.Context, policy facade.CredentialDestinationPolicy) context.Context {
	if policy == nil {
		return ctx
	}
	return context.WithValue(ctx, requiredDestinationKey{}, policy)
}

type destinations struct {
	provider string
	policy   facade.CredentialDestinationPolicy
}

// WithCredentialDestinations binds the policy for provider's credentials; nil allows every destination.
func WithCredentialDestinations(ctx context.Context, provider string, policy facade.CredentialDestinationPolicy) context.Context {
	return context.WithValue(ctx, destinationKey{}, destinations{provider: provider, policy: policy})
}

// HasCredentialDestinations reports whether requests on ctx are checked.
func HasCredentialDestinations(ctx context.Context) bool {
	d, _ := ctx.Value(destinationKey{}).(destinations)
	return d.policy != nil || ctx.Value(requiredDestinationKey{}) != nil
}

// CheckDestination refuses rawURL when the bound policy does not allow the provider's credentials there.
func CheckDestination(ctx context.Context, rawURL string) error {
	d, _ := ctx.Value(destinationKey{}).(destinations)
	required, _ := ctx.Value(requiredDestinationKey{}).(facade.CredentialDestinationPolicy)
	if d.policy == nil && required == nil {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		// The parse error quotes the URL, which may carry secrets.
		return &destinationError{provider: d.provider, cause: errors.New("invalid destination URL")}
	}
	origin := &url.URL{Scheme: strings.ToLower(u.Scheme), Host: strings.ToLower(u.Host)}
	for _, policy := range []facade.CredentialDestinationPolicy{required, d.policy} {
		if policy == nil {
			continue
		}
		target := *origin
		if err := policy.AllowDestination(d.provider, &target); err != nil {
			return &destinationError{provider: d.provider, destination: origin.String(), cause: err}
		}
	}
	return nil
}

type destinationError struct {
	provider, destination string
	cause                 error
}

var _ facade.CredentialDestinationError = (*destinationError)(nil)

func (e *destinationError) Error() string {
	return fmt.Sprintf("omnisdk: credentials for provider %q may not be sent to %q: %v", e.provider, e.destination, e.cause)
}
func (e *destinationError) Unwrap() error       { return e.cause }
func (e *destinationError) Provider() string    { return e.provider }
func (e *destinationError) Destination() string { return e.destination }
