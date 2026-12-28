package facade

// CredentialPlacer is a request Transform that places a credential, naming the headers and query
// parameters it sets so diagnostics can redact them.
type CredentialPlacer interface {
	CredentialNames() (headers, query []string)
}
