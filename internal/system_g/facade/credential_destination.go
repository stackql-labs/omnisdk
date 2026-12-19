package facade

import "net/url"

// CredentialDestinationPolicy decides where a provider's credentials may be sent. It is asked
// before credentials are attached or a request is signed, and again for every redirect hop.
// destination carries only the scheme and host, with the port when the URL names one.
type CredentialDestinationPolicy interface {
	AllowDestination(provider string, destination *url.URL) error
}

// CredentialDestinationError is a destination the policy refused. It names only the provider
// and destination, and unwraps to the policy's error.
type CredentialDestinationError interface {
	error
	Provider() string
	Destination() string
}
