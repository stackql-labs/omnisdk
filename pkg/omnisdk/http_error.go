package omnisdk

import (
	"context"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

// HTTPStatusError exposes provider response metadata through errors.As.
// Transport errors have no HTTP status and do not implement this interface.
type HTTPStatusError = facade.HTTPStatusError

// ResponseBudgetError is a provider response over Tuning.MaxResponseBytes, found
// through errors.As. No partial result is returned with it.
type ResponseBudgetError = facade.ResponseBudgetError

// CredentialDestinationPolicy decides where each provider's credentials may be sent. The
// destination it is given carries only the scheme and host, with the port when the URL names one.
type CredentialDestinationPolicy = facade.CredentialDestinationPolicy

// CredentialDestinationError is a refused destination, found through errors.As. It names only the
// provider and destination, and is never retried.
type CredentialDestinationError = facade.CredentialDestinationError

// WithCredentialDestinations applies policy to provider's credentials in calls the host makes
// outside a query: OAuth logins, Azure and AWS device logins, and OAuthSession.Auth.
func WithCredentialDestinations(ctx context.Context, provider string, policy CredentialDestinationPolicy) context.Context {
	return requestpolicy.WithCredentialDestinations(ctx, provider, policy)
}
