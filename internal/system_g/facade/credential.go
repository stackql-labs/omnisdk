package facade

import "context"

// Credential validates a configured credential source without executing a provider request.
type Credential interface {
	Check() error
	Revoke(context.Context) error
	Principal() (string, error)
}

// CredentialPlacer is a request Transform that places a credential, naming the headers and query
// parameters it sets so diagnostics can redact them.
type CredentialPlacer interface {
	CredentialNames() (headers, query []string)
}
