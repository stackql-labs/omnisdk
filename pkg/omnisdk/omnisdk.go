// Package omnisdk is the public facade for consumers such as stackql. The system_g engine stays
// internal; this package exposes only its own DTOs and interfaces.
//
// Queries are planned from provider documents and return a Plan whose Open streams Rows:
//
//   - Resolve turns a query.Unresolved — SQL already parsed — into a Graph, choosing each table's
//     method and placing each condition as a request parameter, an edge or a row filter.
//   - NewGraph declares a graph directly: nodes, wirings, projections, outer and matched joins,
//     cycles (WithTermination) and branches (WithBranch). NewGraphQuery plans it.
//   - UnionAll runs several plans as one stream.
//   - New runs a hand-authored catalog method by path.
//
// IaC: Converge applies a flat set of resources; ConvergeGraph runs a graph whose mutations are
// recorded in a ledger and protected by leases. Failure preserves partial progress;
// Args.IACRollback explicitly opts into automatic saga compensation.
//
// Credentials are per provider (Args.AuthByProvider), falling back to each document's defaults and
// the environment.
package omnisdk

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/cache"
	"github.com/stackql-labs/omnisdk/pkg/rowcache"
	"github.com/stackql-labs/omnisdk/pkg/sqlfn"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/stackql-labs/omnisdk/internal/system_g/abort"
	"github.com/stackql-labs/omnisdk/internal/system_g/admit"
	"github.com/stackql-labs/omnisdk/internal/system_g/auth"
	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/endpoint"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/sdk"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/grpcx"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/retry"
	"github.com/stackql-labs/omnisdk/internal/system_g/schedule"
	"github.com/stackql-labs/omnisdk/internal/system_g/secret"
	"github.com/stackql-labs/omnisdk/internal/system_g/sink"
	"github.com/stackql-labs/omnisdk/internal/system_g/trace"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl/gotemplate"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl/schemaxml"
	starlarkdsl "github.com/stackql-labs/omnisdk/pkg/docparse/dsl/starlark"
	"github.com/stackql-labs/omnisdk/pkg/docparse/stackqldoc"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql/stackql-provider-registry/signing/pqsig"
)

// Auth is the caller-supplied authentication config (a pared, stackql-shaped auth struct). It is the
// ONE place credentials flow in: every field resolves inline value → named env var → file, and each
// env-var/file NAME defaults to the provider's canonical variable when omitted — so a nil Auth audits
// with the standard environment, while a consumer (e.g. stackql) can inject secrets per-request by
// setting the inline values. The parenthesised names are the canonical defaults.
type Auth struct {
	Federation *FederationConfig `json:"federation,omitempty"`
	AssumeRole *AWSAssumeRole    `json:"assume_role,omitempty"`
	// OCI signing credentials.
	TenancyOCID          string `json:"tenancy_ocid,omitempty"`
	TenancyOCIDEnvVar    string `json:"tenancy_ocid_env_var,omitempty"`
	UserOCID             string `json:"user_ocid,omitempty"`
	UserOCIDEnvVar       string `json:"user_ocid_env_var,omitempty"`
	Fingerprint          string `json:"fingerprint,omitempty"`
	FingerprintEnvVar    string `json:"fingerprint_env_var,omitempty"`
	PrivateKey           string `json:"private_key,omitempty"`
	PrivateKeyEnvVar     string `json:"private_key_env_var,omitempty"`
	PrivateKeyPath       string `json:"private_key_path,omitempty"`
	PrivateKeyPathEnvVar string `json:"private_key_path_env_var,omitempty"`
	Passphrase           string `json:"passphrase,omitempty"`
	PassphraseEnvVar     string `json:"passphrase_env_var,omitempty"`
	ConfigFilePath       string `json:"config_file_path,omitempty"`
	// OVH signing credentials; TimeURL is the API server clock, else <request host>/1.0/auth/time.
	ApplicationKey          string `json:"application_key,omitempty"`
	ApplicationKeyEnvVar    string `json:"application_key_env_var,omitempty"`
	ApplicationSecret       string `json:"application_secret,omitempty"`
	ApplicationSecretEnvVar string `json:"application_secret_env_var,omitempty"`
	ConsumerKey             string `json:"consumer_key,omitempty"`
	ConsumerKeyEnvVar       string `json:"consumer_key_env_var,omitempty"`
	TimeURL                 string `json:"time_url,omitempty"`

	// Type selects the method for token/header auth (bearer, client_credentials); ignored for AWS/GCP,
	// whose method is implied by the resource.
	Type string `json:"type,omitempty"`

	AzureDeviceCode   *AzureDeviceCode   `json:"azure_device_code,omitempty" yaml:"azure_device_code,omitempty"`
	AWSIdentityCenter *AWSIdentityCenter `json:"aws_identity_center,omitempty" yaml:"aws_identity_center,omitempty"`
	AWSSSOSession     *AWSSSOSession     `json:"-" yaml:"-"`
	AWSSSOCacheDir    string             `json:"-" yaml:"-"`

	// AWS SigV4 (aws.*).
	AccessKeyID           string `json:"access_key_id,omitempty"`
	SecretAccessKey       string `json:"secret_access_key,omitempty"`
	SessionToken          string `json:"session_token,omitempty"`
	AccessKeyIDEnvVar     string `json:"access_key_id_env_var,omitempty"`     // AWS_ACCESS_KEY_ID
	SecretAccessKeyEnvVar string `json:"secret_access_key_env_var,omitempty"` // AWS_SECRET_ACCESS_KEY
	SessionTokenEnvVar    string `json:"session_token_env_var,omitempty"`     // AWS_SESSION_TOKEN

	// Credential blob (GCP service-account JSON; bearer / api-key token): inline → env → file.
	Credentials         string `json:"credentials,omitempty"`
	CredentialsEnvVar   string `json:"credentialsenvvar,omitempty"`   // GCP: GOOGLE_CREDENTIALS
	CredentialsFilePath string `json:"credentialsfilepath,omitempty"` // GCP: $GOOGLE_APPLICATION_CREDENTIALS

	// Header injection (bearer, api_key).
	ValuePrefix string `json:"valuePrefix,omitempty"`
	Name        string `json:"name,omitempty"`

	// OAuth2 client credentials and authorization code grants.
	Scopes                 []string `json:"scopes,omitempty"`
	TokenURL               string   `json:"token_url,omitempty"`
	AuthorizationURL       string   `json:"authorization_url,omitempty"`
	AuthorizationURLEnvVar string   `json:"authorization_url_env_var,omitempty"`
	TokenURLEnvVar         string   `json:"token_url_env_var,omitempty"`
	RedirectURI            string   `json:"redirect_uri,omitempty"`
	RedirectURIEnvVar      string   `json:"redirect_uri_env_var,omitempty"`
	ScopesEnvVar           string   `json:"scopes_env_var,omitempty"`
	Tenant                 string   `json:"tenant,omitempty"`
	TenantEnvVar           string   `json:"tenant_env_var,omitempty"` // AZURE_TENANT_ID
	ClientID               string   `json:"client_id,omitempty"`
	ClientSecret           string   `json:"client_secret,omitempty"`
	ClientIDEnvVar         string   `json:"client_id_env_var,omitempty"`     // AZURE_CLIENT_ID
	ClientSecretEnvVar     string   `json:"client_secret_env_var,omitempty"` // AZURE_CLIENT_SECRET

	// Key placement (api_key / custom): "header" (default) or "query".
	Location string `json:"location,omitempty"`

	// Basic: username and password, inline or by env var; else Credentials* holding the pair
	// base64-encoded, as stackql's basic credentials are.
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	UsernameEnvVar string `json:"username_var,omitempty"`
	PasswordEnvVar string `json:"password_var,omitempty"`

	// TLS the provider's connection needs: a CA to trust, a client certificate to present.
	TLS *TLS `json:"tls,omitempty"`
	// Context is the kubeconfig context to read (type kubeconfig). Required: which cluster's
	// credentials to send is never the current context by default.
	Context string `json:"context,omitempty"`
	// Successor is a further method applied after this one, e.g. a second API-key header.
	Successor *Auth `json:"successor,omitempty"`

	// Subject is the user a Google service account acts as through domain-wide delegation (the JWT
	// "sub" claim) — required by the Admin SDK.
	Subject string `json:"sub,omitempty"`
	// Profile names the AWS shared-config profile to read when no keys are given; empty is
	// AWS_PROFILE, else "default".
	Profile string `json:"profile,omitempty"`
}

// TLS is a connection's transport security. CA, certificate and key each come from a file or from
// base64 PEM data; data wins.
type TLS struct {
	CACertFile         string `json:"ca_cert_file,omitempty"`
	CACertData         string `json:"ca_cert_data,omitempty"`
	ClientCertFile     string `json:"client_cert_file,omitempty"`
	ClientCertData     string `json:"client_cert_data,omitempty"`
	ClientKeyFile      string `json:"client_key_file,omitempty"`
	ClientKeyData      string `json:"client_key_data,omitempty"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify,omitempty"`
}

func (a Auth) internal() auth.AuthStruct {
	return auth.AuthStruct{
		TenancyOCID:          a.TenancyOCID,
		TenancyOCIDEnvVar:    a.TenancyOCIDEnvVar,
		UserOCID:             a.UserOCID,
		UserOCIDEnvVar:       a.UserOCIDEnvVar,
		Fingerprint:          a.Fingerprint,
		FingerprintEnvVar:    a.FingerprintEnvVar,
		PrivateKey:           a.PrivateKey,
		PrivateKeyEnvVar:     a.PrivateKeyEnvVar,
		PrivateKeyPath:       a.PrivateKeyPath,
		PrivateKeyPathEnvVar: a.PrivateKeyPathEnvVar,
		Passphrase:           a.Passphrase,
		PassphraseEnvVar:     a.PassphraseEnvVar,
		ConfigFilePath:       a.ConfigFilePath,
		Profile:              a.Profile,

		ApplicationKey: a.ApplicationKey, ApplicationKeyEnvVar: a.ApplicationKeyEnvVar,
		ApplicationSecret: a.ApplicationSecret, ApplicationSecretEnvVar: a.ApplicationSecretEnvVar,
		ConsumerKey: a.ConsumerKey, ConsumerKeyEnvVar: a.ConsumerKeyEnvVar, TimeURL: a.TimeURL,

		Type: a.Type, Credentials: a.Credentials, CredentialsEnvVar: a.CredentialsEnvVar,
		CredentialsFilePath: a.CredentialsFilePath, ValuePrefix: a.ValuePrefix, Name: a.Name,
		Scopes: a.Scopes, TokenURL: a.TokenURL, ClientID: a.ClientID, ClientSecret: a.ClientSecret,
		AuthorizationURL: a.AuthorizationURL, AuthorizationURLEnvVar: a.AuthorizationURLEnvVar,
		TokenURLEnvVar: a.TokenURLEnvVar, ScopesEnvVar: a.ScopesEnvVar,
		RedirectURI: a.RedirectURI, RedirectURIEnvVar: a.RedirectURIEnvVar,
		ClientIDEnvVar: a.ClientIDEnvVar, ClientSecretEnvVar: a.ClientSecretEnvVar,
		Location: a.Location, Username: a.Username, Password: a.Password,
		UsernameEnvVar: a.UsernameEnvVar, PasswordEnvVar: a.PasswordEnvVar,
		Context: a.Context, TLS: a.TLS.internal(), Successor: a.Successor.internalPtr(),
	}
}

func (a *Auth) internalPtr() *auth.AuthStruct {
	if a == nil {
		return nil
	}
	s := a.internal()
	return &s
}

func (t *TLS) internal() *auth.TLS {
	if t == nil {
		return nil
	}
	return &auth.TLS{CACertFile: t.CACertFile, CACertData: t.CACertData, ClientCertFile: t.ClientCertFile,
		ClientCertData: t.ClientCertData, ClientKeyFile: t.ClientKeyFile, ClientKeyData: t.ClientKeyData,
		InsecureSkipVerify: t.InsecureSkipVerify}
}

// Param describes one input a resource accepts (scope: project, org, region, …). Required params are
// enforced by New — never inferred.
type Param struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	// Type is what the document says the value is: a name, a format refinement, and the kind that
	// decides how it parses, compares and encodes. Empty on a method param, which has none yet.
	Type        ParamType `json:"type,omitzero"`
	Description string    `json:"description"`
}

// ParamType is a param's declared type, published for discovery. Name and Format are the document's
// own words; Kind is the behaviour they map to, and is what a caller's value is parsed with.
type ParamType struct {
	Name   string `json:"name,omitempty"`
	Format string `json:"format,omitempty"`
	Kind   string `json:"kind,omitempty"`
}

// Resource is a "thing" (e.g. buckets), addressed by a dot-path like "google.storage.buckets". It is
// a collection of methods and takes no input itself; it carries a canonical Schema (a detail
// representation of the thing, JSON Schema draft 2020-12) purely for discovery.
type Resource struct {
	Path    string         `json:"path"`
	Summary string         `json:"summary"`
	Schema  map[string]any `json:"schema"`
}

// Method is an operation on a resource (accessor / mutator), addressed by "<resource>.<method>" —
// e.g. "google.storage.buckets.list". Its signature is Params (input) + Schema (output JSON Schema).
// Methods are discovered per-resource.
type Method struct {
	Path     string  `json:"path"`
	Resource string  `json:"resource"`
	Summary  string  `json:"summary"`
	Params   []Param `json:"params"`
	// ExactlyOne names groups of params of which EXACTLY ONE must be supplied — mutually exclusive
	// alternatives that `Required` cannot express (a GCP audit is scoped by project OR by org, never
	// both, never neither). Declared here rather than checked inside a plan builder so the constraint
	// is part of the published signature: discoverable, enforced in one place for every method, and
	// stated in each method's OWN param names — a composite that renames an input reports its name,
	// not its leg's.
	ExactlyOne [][]string     `json:"exactly_one,omitempty"`
	Schema     map[string]any `json:"schema"`
}

// UnsupportedProgramError identifies a declared language without a registered evaluator.
type UnsupportedProgramError interface {
	error
	ProgramType() string
}

// HTTPReadErrorPolicy opts document-backed reads into tolerating selected upstream status codes.
// Ignored responses end that resource read without emitting a row.
// Mutations and authentication remain strict.
type HTTPReadErrorPolicy interface{ IsIgnored(statusCode int) bool }

// AuthenticationError identifies a failed credential exchange.
type AuthenticationError interface {
	error
	AuthenticationFailure() bool
}

// SiteObserver reports stage output counts and HTTP dispatches (including
// retries) with decoded body sizes. Callbacks must be concurrency safe.
// Stage labels identify compiled exchanges. No row or request content is sent.
type SiteObserver interface {
	ObserveSite(site string, requests, responseBytes, rows uint64)
}

// HTTPObserver receives explicitly enabled document request diagnostics.
// Callbacks may run concurrently and must not mutate supplied row documents.
type HTTPObserver interface {
	HTTPRequest(method, url string, body []byte)
	HTTPResponse(status int, body []byte)
	HTTPRows(rows any)
}

// HTTPRequestHeaderObserver optionally receives each observed request's headers, credentials redacted.
// Federated and role credentials are attached later, at dispatch, so it never sees them.
type HTTPRequestHeaderObserver interface {
	HTTPRequestHeader(header http.Header)
}

// ResponseSelectionErrorPolicy controls absent collection keys on document reads.
// Nil preserves strict selection errors when StrictResponseSelection is enabled.
type ResponseSelectionErrorPolicy interface{ IgnoreMissingKey(key string) bool }

// HTTPReadErrorObserver optionally receives ignored responses for host diagnostics.
type HTTPReadErrorObserver interface {
	IgnoredStatus(statusCode int, body string)
}

// Args are the inputs to run a resource: explicit scope Params, optional Auth (config-driven-auth
// resources), an endpoint override, run Tuning, and an optional traffic log.
type Args struct {
	// SiteObserver receives usage deltas for this execution.
	SiteObserver SiteObserver `json:"-"`

	// MaxReplayRows limits recorded rows across local lookup indexes and
	// replay caches within one pipeline run. Zero is unlimited.
	MaxReplayRows uint64 `json:"max_replay_rows,omitempty"`

	// SQLPlanning applies estimated budgets during Prepare of SQL statements.
	SQLPlanning PlanningBudget `json:"sql_planning,omitzero"`

	// IACPrune deletes ledger resources omitted from a complete desired state.
	IACPrune bool `json:"iac_prune,omitempty"`

	// IACRollback opts into automatic saga compensation after a failed managed
	// IaC run. False preserves partial progress and durable recovery evidence.
	// Passed per execution; never read from process environment or global state.
	// Exclusive mutation-target locks are held from before execution through commit or undo.
	IACRollback bool `json:"iac_rollback,omitempty"`
	// TxnRollback enables the same retained-lock compensation policy for ordinary
	// query graphs/SQL prepared with NewLedger and explicit managed targets.
	TxnRollback bool `json:"txn_rollback,omitempty"`

	Inputs      map[string]any `json:"inputs,omitempty"`
	Environment map[string]any `json:"environment,omitempty"`
	// Caller is a verified directory/policy snapshot, independent of provider Auth.
	Caller authorization.Session `json:"-"`
	// RequireCaller refuses execution without a Caller or a session-bearing context.
	RequireCaller bool `json:"-"`

	// DocumentVerifier opts document-backed plans into signature verification.
	// Nil preserves the default unverified behavior.
	DocumentVerifier pqsig.Verifier `json:"-"`
	// ReadCache optionally caches complete transformed document reads before SQL.
	// Nil adds no cache wrapper or collector. The caller owns the cache lifecycle.
	ReadCache rowcache.Cache `json:"-"`
	// ReadCacheLookupOnly reuses complete host snapshots without publishing live
	// reads. Page limits still bound cache misses, while completed snapshots are
	// read as stored. False preserves the normal page-cap cache bypass.
	ReadCacheLookupOnly bool `json:"read_cache_lookup_only,omitempty"`

	// ReadCachePartition is an explicit authorization/cache namespace. Required
	// with ReadCache; it must differ between principals/tenants that cannot share rows.
	ReadCachePartition string `json:"read_cache_partition,omitempty"`
	// MutationCompletion owns completion of accepted graph mutations before projection,
	// replacing config-based lifecycle waits. Explicit document beta edges still apply.
	MutationCompletion MutationCompletion `json:"-"`
	// LegacyXMLValues preserves legacy XML table text.
	LegacyXMLValues bool `json:"legacy_xml_values,omitempty"`
	// LegacyResponseTransforms permits legacy decoding when a document names an
	// unknown response evaluator. False rejects unsupported programs at planning.
	LegacyResponseTransforms bool `json:"legacy_response_transforms,omitempty"`

	// StrictResponseSelection reports an absent declared JSON row key instead of an empty read.
	StrictResponseSelection bool `json:"strict_response_selection,omitempty"`
	// ResponseSelectionErrors optionally tolerates missing collection keys with diagnostics.
	ResponseSelectionErrors ResponseSelectionErrorPolicy `json:"-"`
	// LegacyPagination retains any-sdk behavior for native API pagination hints.
	// Explicit StackQL pagination remains authoritative. False preserves native inference.
	LegacyPagination bool `json:"legacy_pagination,omitempty"`
	// HTTPReadErrors is an explicit opt-in; nil preserves strict upstream errors.
	HTTPReadErrors HTTPReadErrorPolicy `json:"-"`
	// CredentialDestinations refuses destinations for each provider's credentials before they are
	// attached or signed, and on every redirect hop. Nil allows every destination.
	CredentialDestinations CredentialDestinationPolicy `json:"-"`
	// HTTPObserver optionally receives document request diagnostics; nil adds no stages.
	HTTPObserver HTTPObserver `json:"-"`
	// Relations binds opaque read handles resolved by the caller's analyzer.
	// Handles take precedence over document lookup and cannot be mutation targets.
	Relations map[string]Relation `json:"-"`
	// ReadHintsByAlias carries advisory SQL controls for explicitly named graph nodes.
	ReadHintsByAlias map[string]ReadHints `json:"read_hints_by_alias,omitempty"`
	Params           map[string]string
	// Journal opts a query's mutations into write-ahead intent: each effect is recorded, and on disk,
	// before its request is sent. Nil runs them unjournaled. Reads ignore it.
	Journal *Journal `json:"journal,omitempty"`
	// Principal is who the run is on behalf of. Empty is facade.AnonymousPrincipal.
	Principal string `json:"principal,omitempty"`
	// RBAC is the access-control configuration a run is checked against, in its own grammar. It is
	// accepted and not yet enforced: every statement runs under a policy that permits everything.
	RBAC json.RawMessage `json:"rbac,omitempty"`
	// AuthByProvider is each provider's credentials, keyed by provider name — namespaced
	// ("stackql_unstable_github") or as its document declares it ("github"). A credential belongs to
	// one provider: a provider absent here authenticates from its document's defaults and the
	// environment, never with another provider's entry.
	AuthByProvider  map[string]*Auth           `json:"auth_by_provider,omitempty"`
	ProviderAliases map[string]ProviderBinding `json:"provider_aliases,omitempty"`
	sharedPolicies  facade.RequestPolicy
	bindingVersion  string
	// TuningByProvider overrides request settings for providers,
	// keyed like AuthByProvider. Unset fields inherit Tuning and library defaults.
	TuningByProvider map[string]ProviderTuning `json:"tuning_by_provider,omitempty"`
	// cred is the entry for the provider being resolved, set by withCredential; authOf reads it.
	cred               *Auth
	awsRoleSources     facade.AWSCredentialCache
	awsCredentialScope string
	// managed is the converging run a graph is planned for, nil for a query.
	managed *managedRun
	// Redaction decides which columns a result may not carry. Nil is DefaultRedaction: the values
	// auth put on the row are dropped, everything else is kept. A power user who needs them sets
	// RedactNone, or a policy of their own.
	Redaction Redaction `json:"-"`
	// Functions adds a caller's own SQL functions to the built-in catalogue for this query. A name the
	// built-ins already use is an error.
	Functions sqlfn.Catalog `json:"-"`
	// Dialect is the SQL the query was written in, which decides what each function name means:
	// sqlfn.SQLite or sqlfn.Postgres, stackql's two backends. Empty is SQLite, stackql's default.
	Dialect  sqlfn.Dialect `json:"dialect,omitempty"`
	Endpoint string
	// InsecureSkipTLSVerify accepts any certificate. It exists for mocks that serve a self-signed one,
	// but it is not tied to Endpoint: a private CA or an intercepting proxy is a real reason to need it
	// against a real host, and a flag that silently did nothing in that case would be worse than the
	// risk it guards.
	InsecureSkipTLSVerify bool
	Tuning                Tuning
	Log                   io.Writer
}

func (a Args) param(name string) string { return a.Params[name] }

// Redaction decides which columns leave in a result. credential is true for a value an auth
// expansion put on the row — a signed assertion, a bearer token — whatever its name; which names
// those are comes from the auth scheme, never a fixed list.
type Redaction interface {
	Drop(column string, credential bool) bool
}

// DefaultRedaction drops credentials and keeps everything else.
func DefaultRedaction() Redaction {
	return redactFunc(func(_ string, credential bool) bool { return credential })
}

// RedactNone keeps every column, credentials included: for a caller that needs the token, e.g. to
// hand it on, and has taken responsibility for where the result goes.
func RedactNone() Redaction { return redactFunc(func(string, bool) bool { return false }) }

// RedactAlso drops the named columns as well as whatever base drops.
func RedactAlso(base Redaction, columns ...string) Redaction {
	named := make(map[string]bool, len(columns))
	for _, c := range columns {
		named[c] = true
	}
	return redactFunc(func(column string, credential bool) bool {
		return named[column] || base.Drop(column, credential)
	})
}

type redactFunc func(string, bool) bool

func (f redactFunc) Drop(column string, credential bool) bool { return f(column, credential) }

// Journal is where a query's write-ahead intent goes: the journal under State, the same one Converge
// keeps, in RunID's file. Both are required — which run a record belongs to and where it lives are
// scope, never defaulted — so recovery and unwind read a query's effects as they read a converge's.
type Journal struct {
	State string `json:"state"`
	RunID string `json:"run_id"`
}

// UnmarshalJSON lets Endpoint be written either way a consumer would naturally write it: a URL
// string, or the per-service object inline. Both land in the same string field the engine resolves,
// so nothing downstream branches — but a caller never has to embed escaped JSON inside JSON.
//
//	"endpoint": "http://127.0.0.1:8085"
//	"endpoint": {"aws.s3": {"host": "127.0.0.1", "port": "8085", "scheme": "http"}}
func (a *Args) UnmarshalJSON(data []byte) error {
	type alias Args // shed this method, so the rest of the DTO decodes normally
	aux := struct {
		Endpoint json.RawMessage `json:"endpoint"`
		*alias
	}{alias: (*alias)(a)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(aux.Endpoint) == 0 {
		return nil
	}
	var asURL string
	if err := json.Unmarshal(aux.Endpoint, &asURL); err == nil {
		a.Endpoint = asURL
		return nil
	}
	a.Endpoint = string(aux.Endpoint) // the object form, verbatim — endpoint.Parse reads it
	return nil
}

// Tuning are the run knobs; a zero value uses sensible defaults.
type Tuning struct {
	// PageLimit caps pages per resource read. Zero or negative is unlimited.
	PageLimit int
	// MaxResponseBytes caps each provider response body, after decompression; an
	// oversized response fails with ResponseBudgetError. Zero or negative is unlimited.
	MaxResponseBytes int64
	// Parallelism bounds concurrent work: a query's fan-out, and the keys an IaC run converges at
	// once. Zero is the default, 16.
	Parallelism int
	MaxPerHost  int
	RetryTries  int
	RetryRate   float64
	Limit       int
	Timeout     time.Duration
	// RequestTimeout bounds each outbound request, including response body
	// reads. Zero uses DefaultRequestTimeout; negative disables it.
	// An explicit service client timeout takes precedence;
	// the parent context and Timeout still bound the whole run.
	RequestTimeout time.Duration
	// RowsAhead is how many rows each stage may produce before its reader takes them, and PagesAhead
	// how many responses a request may fetch ahead. They bound memory by the reader's pace rather than
	// the result's size. Zero inherits the run default (normally 1024 rows, 2 pages); negative is unbounded, which never
	// waits on a slow reader and holds whatever it has not read.
	RowsAhead  int
	PagesAhead int
}

// Row is one result record; Rows is a forward-only cursor over them (the caller owns its lifecycle).
type Row = map[string]any

type Rows interface {
	Next() bool
	Row() Row
	Err() error
	Close() error
}

// Plan is a runnable, planned query. Open executes it under ctx and streams rows.
type Plan interface {
	Open(ctx ClientContext) (Rows, error)
}

// blobSchema is the JSON Schema (draft 2020-12) for the uniform, normalized blob-audit JSONL rows —
// the same across every provider. It is DERIVED from sdk.BlobSchema (the same columns the egress
// select emits), so the published contract can't drift from the actual output. Nullable columns are
// typed as a "<type>|null" union; every column is present in every row, so all are required.
var blobSchema = jsonSchema(sdk.BlobSchema)

// Schemas for the non-blob methods, each DERIVED from the columns that method's egress select emits
// (single source of truth → the contract can't drift). str is the string-column shorthand.
func str(name string) sdk.BlobColumn { return sdk.BlobColumn{Name: name, Type: "string"} }

// principalSchema is the uniform access-review row, DERIVED from sdk.PrincipalSchema so the published
// contract cannot drift from what the egress actually emits.
var principalSchema = jsonSchema(sdk.PrincipalSchema)

var (
	s3ListSchema    = jsonSchema([]sdk.BlobColumn{str("name"), str("created"), str("arn")})
	awsNetSchema    = jsonSchema([]sdk.BlobColumn{str("vpc_id"), str("vpc_description"), str("subnet_id"), str("subnet_description")})
	gcpNetSchema    = jsonSchema([]sdk.BlobColumn{str("vpc_id"), str("network_link"), str("subnet_id"), str("subnet_link")})
	subnetSchema    = jsonSchema([]sdk.BlobColumn{str("subscription_id"), str("vnet_name"), str("vnet_id"), str("subnet_name"), str("subnet_id"), str("address_prefix")})
	genericObjectSc = map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "additionalProperties": true}
)

// jsonSchema renders columns as a JSON Schema object. For lossless transfer a numeric column is
// carried as a string with Type "string": `format` names the logical type (the OpenAPI-style idiom,
// e.g. int64/double), and the extension keyword `x-omnisdk-lossless: true` states unambiguously that
// the string is an encoding to be decoded per `format`, not textual data.
func jsonSchema(cols []sdk.BlobColumn) map[string]any {
	props := map[string]any{}
	required := make([]string, 0, len(cols))
	for _, c := range cols {
		prop := map[string]any{}
		if c.Nullable {
			prop["type"] = []any{c.Type, "null"}
		} else {
			prop["type"] = c.Type
		}
		if c.Format != "" {
			prop["format"] = c.Format
			prop["x-omnisdk-lossless"] = true
		}
		props[c.Name] = prop
		required = append(required, c.Name)
	}
	return map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"type":                 "object",
		"additionalProperties": false,
		"properties":           props,
		"required":             required,
	}
}

// withParams publishes a method's declared INPUTS as columns of its response schema, so the signature
// and the result contract are one thing: a consumer reads the schema and sees the scope that produced
// each row — which region/project/org a bucket came from — without holding onto the request. For the
// cross-cloud composite this is the only way to attribute a row to its scope at all. Derived from
// Params at read time, so it cannot drift from the signature. A required input is always present
// (plain type); an optional one is nullable and null when it was not supplied. x-omnisdk-input marks
// the column as echoed input rather than provider data. A provider column of the same name always
// wins — the response never loses data to an input echo. Rows carry these values (see echoParams).
func withParams(base map[string]any, params []Param) map[string]any {
	if len(params) == 0 {
		return base
	}
	out := make(map[string]any, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	props := map[string]any{}
	if p, ok := base["properties"].(map[string]any); ok {
		for k, v := range p {
			props[k] = v
		}
	}
	var required []string
	if r, ok := base["required"].([]string); ok {
		required = append(required, r...)
	}
	for _, p := range params {
		if _, clash := props[p.Name]; clash {
			continue // a provider column of this name already exists; data wins
		}
		var typ any = "string"
		if !p.Required {
			typ = []any{"string", "null"}
		}
		props[p.Name] = map[string]any{
			"type": typ, "description": p.Description, "x-omnisdk-input": true,
		}
		required = append(required, p.Name)
	}
	out["properties"], out["required"] = props, required
	// The echo adds keys the base schema never declared, so a closed base must reopen to stay truthful.
	if _, ok := base["properties"]; !ok {
		out["additionalProperties"] = true
	}
	return out
}

// echoParams are a method's declared inputs as they were actually supplied, for stamping onto every
// row. nil when the method takes none — then rows are untouched. An absent optional input is null,
// matching the nullable column withParams publishes for it.
func echoParams(params []Param, args Args) map[string]any {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]any, len(params))
	for _, p := range params {
		if v := args.param(p.Name); v != "" {
			out[p.Name] = v
		} else {
			out[p.Name] = nil
		}
	}
	return out
}

// memberArgs is what a composite hands its legs: ONLY its own declared params. The published
// signature is therefore authoritative — an undeclared param cannot slip through to a leg and quietly
// steer the query while the row's echoed scope columns say it was never supplied. Auth, endpoint and
// tuning are untouched; they are not part of the signature.
func memberArgs(args Args, def methodDef) Args {
	params := make(map[string]string, len(def.Params))
	for _, p := range def.Params {
		if v := args.param(p.Name); v != "" {
			params[p.Name] = v
		}
	}
	out := args
	out.Params = params
	return out
}

// unionParams is the deduplicated signature of several methods — what a merged run echoes.
func unionParams(methodPaths []string) []Param {
	var out []Param
	seen := map[string]bool{}
	for _, path := range methodPaths {
		for _, p := range methods[path].Params {
			if !seen[p.Name] {
				seen[p.Name] = true
				out = append(out, p)
			}
		}
	}
	return out
}

type methodDef struct {
	Method
	// build plans this method's single query graph. Set on a leaf method; nil on a composite.
	build func(args Args) (plan.Plan, error)
	// provider is whose credentials a leaf method authenticates with — its key in Args.AuthByProvider.
	provider string
	// members, when non-empty, makes this a COMPOSITE method: its plan is the FOREST of these member
	// methods' plans, merged into ONE cursor. A composite is defined BY REFERENCE to its legs, so it
	// cannot drift from them — adding a provider is one entry here, not a new hand-rolled plan.
	members []string
}

// resources is the hand-authored resource catalog (the "things", with a canonical schema each).
var resources = map[string]Resource{
	"aws.s3.buckets": {
		Path:    "aws.s3.buckets",
		Summary: "AWS S3 buckets",
		Schema:  blobSchema,
	},
	"google.storage.buckets": {
		Path:    "google.storage.buckets",
		Summary: "GCP Cloud Storage buckets",
		Schema:  blobSchema,
	},
	"azure.storage.containers": {
		Path:    "azure.storage.containers",
		Summary: "Azure blob containers (the bucket analogue: subscription → account → container)",
		Schema:  blobSchema,
	},
	"aws.iam.principals": {
		Path:    "aws.iam.principals",
		Summary: "AWS IAM principals (users)",
		Schema:  principalSchema,
	},
	"gcp.iam.principals": {
		Path:    "gcp.iam.principals",
		Summary: "GCP principals granted a role on a project or across an org",
		Schema:  principalSchema,
	},
	"entra.identities": {
		Path:    "entra.identities",
		Summary: "Entra ID directory identities",
		Schema:  principalSchema,
	},
	// The access-review population: every principal, every cloud, one comparable shape. The legs are
	// hand-authored today and doc-compiled later — the address, schema and composite do not change
	// when they are, which is the point of resolving them behind a catalog entry.
	"omni.iam.principals": {
		Path:    "omni.iam.principals",
		Summary: "Principals across every identity source (AWS IAM + Entra ID)",
		Schema:  principalSchema,
	},
	// The cross-cloud composite as a FIRST-CLASS thing: blob stores wherever they live. Every provider
	// leg already normalizes to the one blob schema, so the union is a single coherent resource — not a
	// client-side stitch-up — and it carries that same canonical schema.
	"omni.storage.buckets": {
		Path:    "omni.storage.buckets",
		Summary: "Blob stores across every cloud (AWS S3 + Azure storage accounts + GCP buckets)",
		Schema:  blobSchema,
	},
	"aws.ec2.networks": {
		Path:    "aws.ec2.networks",
		Summary: "AWS EC2 VPC networks",
		Schema:  awsNetSchema,
	},
	"gcp.compute.networks": {
		Path:    "gcp.compute.networks",
		Summary: "GCP Compute VPC networks",
		Schema:  gcpNetSchema,
	},
	"azure.network.subnets": {
		Path:    "azure.network.subnets",
		Summary: "Azure virtual-network subnets",
		Schema:  subnetSchema,
	},
}

// methods is the hand-authored method catalog, keyed by dot-path "<resource>.<method>". Later, both
// maps are generated from provider documents behind the same shape.
var methods = map[string]methodDef{
	"aws.s3.buckets.list": {
		Method: Method{
			Path:     "aws.s3.buckets.list",
			Resource: "aws.s3.buckets",
			Summary:  "List S3 buckets (encryption/public/versioning) in the credentials' account",
			Params:   []Param{{Name: "region", Required: true, Description: "AWS region"}},
			Schema:   blobSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.AWSBlobPlan(args.param("region"), creds, args.Endpoint), nil
		},
	},
	"azure.storage.containers.list": {
		Method: Method{
			Path:     "azure.storage.containers.list",
			Resource: "azure.storage.containers",
			Summary:  "List blob containers (encryption/public/https/logging) across every subscription the principal can read",
			Params:   nil, // scope is the SP's reach; auth carries the identity
			Schema:   blobSchema,
		},
		provider: "azure",
		build: func(args Args) (plan.Plan, error) {
			a, err := azureAuth(args, endpoint.AzureMgmt)
			if err != nil {
				return nil, err
			}
			return sdk.AzureBlobAuthPlan(args.Endpoint, a)
		},
	},
	"google.storage.buckets.list": {
		Method: Method{
			Path:     "google.storage.buckets.list",
			Resource: "google.storage.buckets",
			Summary:  "List buckets (encryption/public/versioning) for a project OR a whole org",
			Params: []Param{
				{Name: "project", Required: false, Description: "single GCP project (mutually exclusive with org)"},
				{Name: "org", Required: false, Description: "audit the whole org, recursive folder→project descent (mutually exclusive with project)"},
				{Name: "grpc_target", Required: false, Description: "run the bucket audit over the gRPC Storage API at this host:port instead of REST (transport only; identical rows)"},
				{Name: "grpc_plaintext", Required: false, Description: "\"true\" to dial grpc_target without TLS (for a local mock); default TLS"},
			},
			ExactlyOne: [][]string{{"google_project", "google_org"}}, // one project or a whole org, never both
			Schema:     blobSchema,
		},
		provider: "google",
		build: func(args Args) (plan.Plan, error) {
			project, org := args.param("google_project"), args.param("google_org")
			creds, err := gcpCreds(args)
			if err != nil {
				return nil, err
			}
			// Transport is a hidden detail chosen by config: a grpc_target routes the SAME audit over the
			// dynamic gRPC Storage API (proto-only serde); otherwise REST. The rows are identical either way.
			if target := args.param("grpc_target"); target != "" {
				d, err := grpcx.Load()
				if err != nil {
					return nil, err
				}
				opts := grpcDialOpts(args.param("grpc_plaintext") == "true")
				if org != "" {
					return sdk.GCPBlobOrgGRPCPlan(d, args.Endpoint, target, creds, org, opts...), nil
				}
				return sdk.GCPBlobGRPCPlan(d, args.Endpoint, target, creds, project, opts...), nil
			}
			if org != "" {
				return sdk.GCPBlobOrgPlan(args.Endpoint, creds, org), nil
			}
			return sdk.GCPBlobPlan(args.Endpoint, creds, project), nil
		},
	},
	// The cross-cloud bucket composite, named and discoverable as ONE method: its plan is the forest of
	// the three per-cloud legs fanned into a single cursor — the same shape NewMerged produces, but the
	// consumer selects one path instead of assembling (and having to know) the member list. Its Params
	// are the union of the legs' scope inputs; Azure contributes none (its scope is the principal's
	// reach). Each leg still validates its own params when built, so this signature cannot drift.
	"omni.storage.buckets.list": {
		Method: Method{
			Path:     "omni.storage.buckets.list",
			Resource: "omni.storage.buckets",
			Summary:  "List blob stores (encryption/public/versioning) across AWS+Azure+GCP as one uniform result set",
			Params: []Param{
				{Name: "region", Required: true, Description: "AWS region (AWS leg)"},
				{Name: "google_project", Required: false, Description: "single GCP project (mutually exclusive with google_org)"},
				{Name: "google_org", Required: false, Description: "audit the whole GCP org, recursive folder→project descent (mutually exclusive with google_project)"},
			},
			ExactlyOne: [][]string{{"google_project", "google_org"}},
			Schema:     blobSchema,
		},
		members: []string{
			"aws.s3.buckets.list",
			"azure.storage.containers.list",
			"google.storage.buckets.list",
		},
	},
	"aws.iam.principals.list": {
		Method: Method{
			Path:     "aws.iam.principals.list",
			Resource: "aws.iam.principals",
			Summary:  "List IAM users in the credentials' account",
			Params:   []Param{{Name: "region", Required: true, Description: "AWS region to sign with (IAM is global; SigV4 still scopes to a region)"}},
			Schema:   principalSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.AWSIAMPrincipalsPlan(args.param("region"), creds, args.Endpoint), nil
		},
	},
	"entra.identities.list": {
		Method: Method{
			Path:     "entra.identities.list",
			Resource: "entra.identities",
			Summary:  "List Entra ID users (Microsoft Graph); scope is the tenant the credentials belong to",
			Params:   nil, // the tenant is the credentials' own; nothing to choose
			Schema:   principalSchema,
		},
		provider: "azure",
		build: func(args Args) (plan.Plan, error) {
			// Same client-credentials exchange as the ARM audit — only the SCOPE differs, and that is
			// derived from the service rather than configured.
			a, err := azureAuth(args, endpoint.AzureGraph)
			if err != nil {
				return nil, err
			}
			return sdk.EntraPrincipalsPlan(args.Endpoint, a)
		},
	},
	"gcp.iam.principals.list": {
		Method: Method{
			Path:     "gcp.iam.principals.list",
			Resource: "gcp.iam.principals",
			Summary:  "List principals holding a role on a project OR across a whole org",
			Params: []Param{
				{Name: "google_project", Required: false, Description: "single GCP project (mutually exclusive with google_org)"},
				{Name: "google_org", Required: false, Description: "every project under the org, recursive folder descent (mutually exclusive with google_project)"},
			},
			ExactlyOne: [][]string{{"google_project", "google_org"}},
			Schema:     principalSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := gcpCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.GCPIAMPrincipalsPlan(args.Endpoint, creds, args.param("google_project"), args.param("google_org")), nil
		},
	},
	"aws.iam.principals.access": {
		Method: Method{
			Path:     "aws.iam.principals.access",
			Resource: "aws.iam.principals",
			Summary:  "DEEP:each IAM user with its attached policies and MFA enrolment",
			Params:   []Param{{Name: "region", Required: true, Description: "AWS region to sign with"}},
			Schema:   principalSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.AWSIAMAccessPlan(args.param("region"), creds, args.Endpoint), nil
		},
	},
	"entra.identities.access": {
		Method: Method{
			Path:     "entra.identities.access",
			Resource: "entra.identities",
			Summary:  "DEEP: each Entra user with the directory roles it holds",
			Params:   nil,
			Schema:   principalSchema,
		},
		provider: "azure",
		build: func(args Args) (plan.Plan, error) {
			a, err := azureAuth(args, endpoint.AzureGraph)
			if err != nil {
				return nil, err
			}
			tenant, _ := secret.Optional(secret.Literal(authOf(args).Tenant),
				secret.Env(orStr(authOf(args).TenantEnvVar, "AZURE_TENANT_ID"))), error(nil)
			return sdk.EntraAccessPlan(args.Endpoint, a, tenant)
		},
	},
	"omni.iam.principals.access": {
		Method: Method{
			Path:     "omni.iam.principals.access",
			Resource: "omni.iam.principals",
			Summary:  "DEEP access review: every principal with its grants, MFA and owning scope",
			Params: []Param{
				{Name: "region", Required: true, Description: "AWS region to sign with (AWS leg)"},
				{Name: "google_project", Required: false, Description: "single GCP project (mutually exclusive with google_org)"},
				{Name: "google_org", Required: false, Description: "every project under the GCP org (mutually exclusive with google_project)"},
			},
			ExactlyOne: [][]string{{"google_project", "google_org"}},
			Schema:     principalSchema,
		},
		members: []string{"aws.iam.principals.access", "entra.identities.access", "gcp.iam.principals.list"},
	},
	"omni.iam.principals.list": {
		Method: Method{
			Path:     "omni.iam.principals.list",
			Resource: "omni.iam.principals",
			Summary:  "Every principal across every identity source, as one comparable population",
			Params: []Param{
				{Name: "region", Required: true, Description: "AWS region to sign with (AWS leg)"},
				{Name: "google_project", Required: false, Description: "single GCP project (mutually exclusive with google_org)"},
				{Name: "google_org", Required: false, Description: "every project under the GCP org (mutually exclusive with google_project)"},
			},
			ExactlyOne: [][]string{{"google_project", "google_org"}},
			Schema:     principalSchema,
		},
		members: []string{"aws.iam.principals.list", "entra.identities.list", "gcp.iam.principals.list"},
	},
	"aws.s3.buckets.enumerate": {
		Method: Method{
			Path:     "aws.s3.buckets.enumerate",
			Resource: "aws.s3.buckets",
			Summary:  "Enumerate S3 buckets (name/created/arn) in the credentials' account",
			Params:   []Param{{Name: "region", Required: true, Description: "AWS region"}},
			Schema:   s3ListSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.S3ListPlan(1, args.param("region"), creds, args.Endpoint), nil
		},
	},
	"aws.s3.buckets.encryption": {
		Method: Method{
			Path:     "aws.s3.buckets.encryption",
			Resource: "aws.s3.buckets",
			Summary:  "List buckets ⋈ per-bucket GetBucketEncryption (the β bowtie)",
			Params:   []Param{{Name: "region", Required: true, Description: "AWS region"}},
			Schema:   genericObjectSc,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.S3EncryptionPlan(1, args.param("region"), creds, args.Endpoint), nil
		},
	},
	"aws.ec2.networks.provision": {
		Method: Method{
			Path:     "aws.ec2.networks.provision",
			Resource: "aws.ec2.networks",
			Summary:  "Create a VPC then a subnet in it (β flow); CREATES REAL AWS RESOURCES",
			Params: []Param{
				{Name: "region", Required: true, Description: "AWS region"},
				{Name: "vpc_cidr", Required: true, Description: "VPC CIDR block, e.g. 10.0.0.0/16"},
				{Name: "subnet_cidr", Required: true, Description: "subnet CIDR block, e.g. 10.0.1.0/24"},
			},
			Schema: awsNetSchema,
		},
		provider: "aws",
		build: func(args Args) (plan.Plan, error) {
			creds, err := awsCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.AWSProvisionPlan(1, args.param("region"), creds, args.Endpoint, args.param("vpc_cidr"), args.param("subnet_cidr")), nil
		},
	},
	"gcp.compute.networks.provision": {
		Method: Method{
			Path:     "gcp.compute.networks.provision",
			Resource: "gcp.compute.networks",
			Summary:  "OAuth → CreateNetwork → poll → CreateSubnet → poll (β token + async); CREATES REAL GCP RESOURCES",
			Params: []Param{
				{Name: "project", Required: true, Description: "GCP project to provision into"},
				{Name: "region", Required: false, Description: "GCP region for the subnetwork (default us-central1)"},
			},
			Schema: gcpNetSchema,
		},
		provider: "azure",
		build: func(args Args) (plan.Plan, error) {
			creds, err := gcpCreds(args)
			if err != nil {
				return nil, err
			}
			region := args.param("region")
			if region == "" {
				region = "us-central1"
			}
			return sdk.GCPProvisionPlan(1, region, creds, args.Endpoint, args.param("project")), nil
		},
	},
	"azure.network.subnets.list": {
		Method: Method{
			Path:     "azure.network.subnets.list",
			Resource: "azure.network.subnets",
			Summary:  "Every subnet under every VNet under every subscription the SP can read",
			Params:   nil, // scope is the SP's reach; identity from AZURE_* env
			Schema:   subnetSchema,
		},
		provider: "azure",
		build: func(args Args) (plan.Plan, error) {
			tenant, clientID, clientSecret, err := azureNativeCreds(args)
			if err != nil {
				return nil, err
			}
			return sdk.AzureVNetSubnetsPlan(args.Endpoint, tenant, clientID, clientSecret), nil
		},
	},
}

// Catalog is the discovery + planning seam: list resources (regex-filtered), list a resource's
// methods, get a resource or method's metadata, and plan a method for execution. The built-in
// catalog is hand-authored today; a document-inferred catalog implements this same interface later,
// so consumers (and the CLI) never change.
type Catalog interface {
	Resources(call ClientContext, filter string) ([]Resource, error)
	Methods(call ClientContext, resource string) ([]Method, error)
	GetResource(call ClientContext, path string) (Resource, bool)
	GetMethod(call ClientContext, path string) (Method, bool)
	New(call ClientContext, method string, args Args) (Plan, error)
	// NewMerged plans several methods and fans their rows into ONE cursor — System-G owns even
	// disjoint query graphs under a single output node, which the consumer opens as one Plan and
	// cannot tell apart from a single graph (see plan.MergeRows). This is the multi-cloud audit.
	NewMerged(call ClientContext, methods []string, args Args) (Plan, error)
}

// Default returns the built-in, hand-authored catalog.
func Default() Catalog { return builtin{} }

type builtin struct{}

func (builtin) Resources(call ClientContext, filter string) ([]Resource, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(filter)
	if err != nil {
		return nil, fmt.Errorf("omnisdk: bad filter %q: %w", filter, err)
	}
	var out []Resource
	for _, r := range resources {
		if re.MatchString(r.Path) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (builtin) Methods(call ClientContext, resource string) ([]Method, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	if _, ok := resources[resource]; !ok {
		return nil, fmt.Errorf("omnisdk: unknown resource %q", resource)
	}
	var out []Method
	for _, m := range methods {
		if m.Resource == resource {
			out = append(out, m.published())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// published is the method as a consumer sees it: the response schema carries the method's declared
// inputs as columns (withParams), so signature and result contract are read as one.
func (d methodDef) published() Method {
	m := d.Method
	m.Schema = withParams(m.Schema, m.Params)
	return m
}

func (builtin) GetResource(call ClientContext, path string) (Resource, bool) {
	if err := validateCall(call); err != nil {
		return Resource{}, false
	}
	r, ok := resources[path]
	return r, ok
}

func (builtin) GetMethod(call ClientContext, path string) (Method, bool) {
	if err := validateCall(call); err != nil {
		return Method{}, false
	}
	m, ok := methods[path]
	if !ok {
		return Method{}, false
	}
	return m.published(), true
}

func (builtin) New(call ClientContext, method string, args Args) (Plan, error) {
	args, err := configureCall(call, args)
	if err != nil {
		return nil, err
	}
	p, err := compileBuiltinNew(method, args)
	return bindPlan(call, p, err)
}
func compileBuiltinNew(method string, args Args) (Plan, error) {
	args = withAWSRoleCache(args)
	if args.TxnRollback {
		return nil, fmt.Errorf("omnisdk: TxnRollback requires a scoped prepared query with managed mutation targets; legacy catalog methods cannot supply that contract")
	}

	if err := checkEndpoint(args); err != nil {
		return nil, err
	}
	plans, err := buildPlans(method, args, map[string]bool{})
	if err != nil {
		return nil, err
	}
	echo := echoParams(methods[method].Params, args)
	// A leaf is one graph, a composite a forest — both open as one Plan, so a consumer selecting
	// omni.storage.buckets.list cannot tell it apart from a single-provider method.
	if len(plans) == 1 {
		return &cannedPlan{plan: plans[0], args: args, echo: echo}, nil
	}
	return &mergedPlan{plans: plans, args: args, echo: echo}, nil
}

func (builtin) NewMerged(call ClientContext, methodPaths []string, args Args) (Plan, error) {
	args, err := configureCall(call, args)
	if err != nil {
		return nil, err
	}
	p, err := compileBuiltinNewMerged(methodPaths, args)
	return bindPlan(call, p, err)
}
func compileBuiltinNewMerged(methodPaths []string, args Args) (Plan, error) {
	if args.TxnRollback {
		return nil, fmt.Errorf("omnisdk: TxnRollback requires a scoped prepared query with managed mutation targets; legacy catalog methods cannot supply that contract")
	}

	if len(methodPaths) == 0 {
		return nil, fmt.Errorf("omnisdk: NewMerged needs at least one method")
	}
	if err := checkEndpoint(args); err != nil {
		return nil, err
	}
	plans := make([]plan.Plan, 0, len(methodPaths))
	for _, m := range methodPaths {
		pls, err := buildPlans(m, args, map[string]bool{})
		if err != nil {
			return nil, err
		}
		plans = append(plans, pls...)
	}
	return &mergedPlan{plans: plans, args: args, echo: echoParams(unionParams(methodPaths), args)}, nil
}

// buildPlans looks up a method, enforces its required params (never inferred), and builds its plan(s).
// A leaf method yields exactly one plan; a COMPOSITE yields its members' plans — the forest the caller
// presents as one cursor. Recursion lets a composite name composites; seen breaks a catalog cycle
// rather than overflowing the stack (the catalog is hand-authored today, generated later).
func buildPlans(method string, args Args, seen map[string]bool) ([]plan.Plan, error) {
	def, ok := methods[method]
	if !ok {
		return nil, fmt.Errorf("omnisdk: unknown method %q", method)
	}
	if seen[method] {
		return nil, fmt.Errorf("omnisdk: composite method cycle at %q", method)
	}
	for _, p := range def.Params {
		if p.Required && args.param(p.Name) == "" {
			return nil, fmt.Errorf("omnisdk: method %q requires param %q", method, p.Name)
		}
	}
	for _, group := range def.ExactlyOne {
		var supplied []string
		for _, name := range group {
			if args.param(name) != "" {
				supplied = append(supplied, name)
			}
		}
		if len(supplied) != 1 {
			return nil, fmt.Errorf("omnisdk: method %q requires exactly one of params %s (got %d)",
				method, quoteAll(group), len(supplied))
		}
	}
	if len(def.members) == 0 {
		pl, err := def.build(args.withCredential(def.provider))
		if err != nil {
			return nil, err
		}
		return []plan.Plan{providerPlan{Plan: pl, provider: def.provider}}, nil
	}
	seen[method] = true
	defer delete(seen, method)
	inner := memberArgs(args, def)
	out := make([]plan.Plan, 0, len(def.members))
	for _, m := range def.members {
		pls, err := buildPlans(m, inner, seen)
		if err != nil {
			return nil, fmt.Errorf("omnisdk: method %q: %w", method, err)
		}
		out = append(out, pls...)
	}
	return out, nil
}

// Package-level convenience over the Default catalog (consumers may inject their own instead).
func Resources(call ClientContext, filter string) ([]Resource, error) {
	return Default().Resources(call, filter)
}
func Methods(call ClientContext, resource string) ([]Method, error) {
	return Default().Methods(call, resource)
}
func GetResource(call ClientContext, path string) (Resource, bool) {
	return Default().GetResource(call, path)
}
func GetMethod(call ClientContext, path string) (Method, bool) {
	return Default().GetMethod(call, path)
}
func New(call ClientContext, method string, args Args) (Plan, error) {
	return Default().New(call, method, args)
}
func NewMerged(call ClientContext, methods []string, args Args) (Plan, error) {
	return Default().NewMerged(call, methods, args)
}

// checkEndpoint rejects a malformed Endpoint spec HERE, where the error can name the caller. Request
// construction resolves the same spec far too deep to fail usefully, so it degrades to the real clouds
// — which is exactly the silent-wrong-target this catches. Endpoint is either empty (the real clouds),
// a base URL (every service at that one host), or a JSON object of service → base URL for pointing one
// provider at a mock while another stays real.
func checkEndpoint(args Args) error {
	if args.ReadCache != nil && args.ReadCachePartition == "" {
		return fmt.Errorf("omnisdk: ReadCache requires an explicit ReadCachePartition")
	}
	if _, err := endpoint.Parse(args.Endpoint); err != nil {
		return fmt.Errorf("omnisdk: %w", err)
	}
	return nil
}

// NewFromDoc plans a resource's SELECT straight from a provider DOCUMENT, with no catalog entry: the
// document supplies the call, and the declared auth scheme is applied implicitly. This is the same
// Plan a catalog method returns, so a consumer runs it identically — the difference is only where the
// metadata came from, which is the whole point of the document path.
//
// provider names whose credentials the call uses — its key in Args.AuthByProvider. A document alone does not
// say which provider it belongs to.
func NewFromDoc(call ClientContext, doc []byte, provider, resource string, args Args) (Plan, error) {
	args, err := configureCall(call, args)
	if err != nil {
		return nil, err
	}
	p, err := compileNewFromDoc(doc, provider, resource, args)
	return bindPlan(call, p, err)
}
func compileNewFromDoc(doc []byte, provider, resource string, args Args) (Plan, error) {
	args = withAWSRoleCache(args)
	if args.DocumentVerifier != nil {
		var err error
		doc, err = args.DocumentVerifier.Verify(doc)
		if err != nil {
			return nil, fmt.Errorf("omnisdk: verify document: %w", err)
		}
	}
	if err := checkEndpoint(args); err != nil {
		return nil, err
	}
	reg, err := dsl.NewRegistry(append(gotemplate.Evaluators(), schemaxml.New(), starlarkdsl.New())...)
	if err != nil {
		return nil, err
	}
	args = args.withCredential(provider)
	opts, err := docOptions(args, nil, false)
	if err != nil {
		return nil, err
	}
	opts = append(opts, docx.WithProvider(provider))
	opts = appendReadCache(opts, args, provider+"."+resource, provider)
	pl, err := docx.SelectPlan(doc, resource, docInputs(args), reg, opts...)
	if err != nil {
		return nil, err
	}
	return &cannedPlan{plan: pl, args: args}, nil
}

// openDocs resolves dir as either a single provider BUNDLE (provider.yaml present) or a REGISTRY ROOT
// holding many providers. Which one it is, is a fact about the directory; asking a caller to declare
// it would be asking them to restate what is already on disk. address names the provider inside a
// registry and is ignored for a bundle.
func openDocs(dir, address string, opts ...stackqldoc.Option) (aot.Catalog, error) {
	fsys := os.DirFS(dir)
	options := append([]stackqldoc.Option{docCacheOption(dir)}, opts...)
	if _, err := fs.Stat(fsys, "provider.yaml"); err == nil {
		return stackqldoc.Open(fsys, options...)
	}
	reg, err := stackqldoc.OpenRegistry(fsys, options...)
	if err != nil {
		return nil, err
	}
	provider := address
	if provider == "" {
		return nil, fmt.Errorf("omnisdk: %q holds %d providers — name one, e.g. %q",
			dir, len(reg.Providers()), firstOr(reg.Providers()))
	}
	return reg.Catalog(provider)
}

func (a Args) documentOptions() []stackqldoc.Option {
	if a.DocumentVerifier == nil {
		return nil
	}
	return []stackqldoc.Option{stackqldoc.WithVerifier(a.DocumentVerifier)}
}

// documents is the process's parsed-document cache. Entries are keyed by the directory a document is
// read from, so each client's patched view (EffectiveRegistry) is cached apart from every other and
// from the base, and a rewritten file is parsed afresh.
var (
	documentsMu sync.RWMutex
	documents   = cache.New[string, stackqldoc.Doc](cache.Config{})
)

// ConfigureDocumentCache replaces the parsed-document cache with one bounded by cfg; the zero Config
// takes a quarter of the process's memory limit. MaxCost is in estimated bytes of parsed document.
// Entries in the previous cache are dropped.
func ConfigureDocumentCache(cfg cache.Config) {
	documentsMu.Lock()
	defer documentsMu.Unlock()
	documents = cache.New[string, stackqldoc.Doc](cfg)
}

func docCacheOption(dir string) stackqldoc.Option {
	documentsMu.RLock()
	c := documents
	documentsMu.RUnlock()
	root, err := filepath.Abs(dir)
	if err != nil {
		root = dir
	}
	return stackqldoc.WithDocCache(c, root)
}

func firstOr(ss []string) string {
	if len(ss) > 0 {
		return ss[0]
	}
	return aot.DefaultProviderPrefix + "aws"
}

// DocProviders lists a registry root's providers with the version resolved for each — the newest
// present, discovered rather than configured.
func DocProviders(call ClientContext, dir string, opts ...stackqldoc.Option) (map[string]string, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDocProviders(dir, opts...)
}
func lookupDocProviders(dir string, opts ...stackqldoc.Option) (map[string]string, error) {
	reg, err := stackqldoc.OpenRegistry(os.DirFS(dir), opts...)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range reg.Providers() {
		v, _ := reg.Version(p)
		out[p] = v
	}
	return out, nil
}

// DocCatalog lists a provider BUNDLE (a directory holding provider.yaml and its services/): the
// services whose documents are present, and every addressable exchange. An address is
// "<provider>.<service>.<resource>". The provider lists more services than any bundle ships, and only
// the present ones are addressable.
func DocCatalog(call ClientContext, dir string, provider ...string) (services []string, addresses []string, err error) {
	if err := validateCall(call); err != nil {
		return nil, nil, err
	}
	return lookupDocCatalog(dir, provider...)
}
func lookupDocCatalog(dir string, provider ...string) (services []string, addresses []string, err error) {
	var addr string
	if len(provider) > 0 {
		addr = provider[0]
	}
	c, err := openDocs(dir, addr)
	if err != nil {
		return nil, nil, err
	}
	return c.Services(), c.Paths(), nil
}

// DocService is discovery metadata declared by a provider, including services
// whose operation documents are not installed locally.
type DocService struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Preferred   bool   `json:"preferred"`
}

// DocServices lists provider declarations rather than only runnable services.
func DocServices(call ClientContext, dir, provider string, opts ...stackqldoc.Option) ([]DocService, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDocServices(dir, provider, opts...)
}
func lookupDocServices(dir, provider string, opts ...stackqldoc.Option) ([]DocService, error) {
	c, err := openDocs(dir, provider, opts...)
	if err != nil {
		return nil, err
	}
	out := []DocService{}
	for _, s := range c.Provider().Services() {
		entry := DocService{Name: s.Name(), Title: s.Title(), Version: s.Version()}
		if metadata, ok := s.(interface {
			ID() string
			Description() string
			Preferred() bool
		}); ok {
			entry.ID, entry.Description, entry.Preferred = metadata.ID(), metadata.Description(), metadata.Preferred()
		}
		out = append(out, entry)
	}
	return out, nil
}

// DocAuth is the auth method a provider document selects with no caller credential: its declared
// type, or the first alternative whose credentials are complete. A kind, never a value.
func DocAuth(call ClientContext, dir, provider string, opts ...stackqldoc.Option) (string, error) {
	if err := validateCall(call); err != nil {
		return "", err
	}
	return lookupDocAuth(dir, provider, opts...)
}
func lookupDocAuth(dir, provider string, opts ...stackqldoc.Option) (string, error) {
	c, err := openDocs(dir, provider, opts...)
	if err != nil {
		return "", err
	}
	p, err := selectAuth(Args{}, c.Provider())
	if err != nil {
		return "", err
	}
	return p.Security().Name(), nil
}

// DocResources lists every declared resource, including those without a runnable SELECT.
func DocResources(call ClientContext, dir, provider, service string, opts ...stackqldoc.Option) ([]string, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDocResources(dir, provider, service, opts...)
}
func lookupDocResources(dir, provider, service string, opts ...stackqldoc.Option) ([]string, error) {
	c, err := openDocs(dir, provider, opts...)
	if err != nil {
		return nil, err
	}
	return c.Resources(service)
}

// DocMethod is a method as a document declares it: its name, the SQL verb it is bound to (empty when
// none), and the operation behind it.
type DocMethod struct {
	ServerVariables   map[string]ServerVariableSpec `json:"server_variables,omitempty"`
	TransportDefaults map[string]string             `json:"transport_defaults,omitempty"`
	ServerEnvironment map[string]string             `json:"server_environment,omitempty"`
	RequiredParams    []string                      `json:"required_params,omitempty"`
	Name              string                        `json:"name"`
	SQLVerb           string                        `json:"sql_verb,omitempty"`
	OperationID       string                        `json:"operation_id,omitempty"`
	Description       string                        `json:"description,omitempty"`
}

// DocMethods lists a resource's methods.
func DocMethods(call ClientContext, dir, provider, service, resource string, opts ...stackqldoc.Option) ([]DocMethod, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDocMethods(dir, provider, service, resource, opts...)
}
func lookupDocMethods(dir, provider, service, resource string, opts ...stackqldoc.Option) ([]DocMethod, error) {
	c, err := openDocs(dir, provider, opts...)
	if err != nil {
		return nil, err
	}
	ms, err := c.Methods(service, resource)
	if err != nil {
		return nil, err
	}
	out := make([]DocMethod, len(ms))
	for i, m := range ms {
		out[i] = DocMethod{Name: m.Name(), SQLVerb: m.SQLVerb(), OperationID: m.OperationID()}
		if declared, ok := m.(aot.ServerTransportDefaults); ok {
			out[i].TransportDefaults = declared.ServerTransportDefaults()
		}
		if declared, ok := m.(aot.ServerVariableSpecs); ok {
			out[i].ServerVariables = declared.ServerVariableSpecs()
		}
		if declared, ok := m.(aot.ServerEnvironmentBindings); ok {
			out[i].ServerEnvironment = declared.ServerEnvironmentBindings()
		}
		if inputs, ok := m.(aot.MethodInputs); ok {
			out[i].RequiredParams = inputs.RequiredParams()
		}
		if declared, ok := m.(aot.OperationDescription); ok {
			out[i].Description = declared.OperationDescription()
		}
	}
	return out, nil
}

// NewSelectFromCatalog plans one addressed exchange out of a provider bundle. Same Plan a catalog method
// returns, so a consumer runs it identically.
func NewSelectFromCatalog(call ClientContext, dir, address string, args Args) (Plan, error) {
	args, err := configureCall(call, args)
	if err != nil {
		return nil, err
	}
	p, err := compileNewSelectFromCatalog(dir, address, args)
	return bindPlan(call, p, err)
}
func compileNewSelectFromCatalog(dir, address string, args Args) (Plan, error) {
	if err := validateProviderBindings(args); err != nil {
		return nil, err
	}
	address, args, binding, bindingErr := args.binding(address)
	if bindingErr != nil {
		return nil, bindingErr
	}
	if err := checkEndpoint(args); err != nil {
		return nil, err
	}
	c, err := openDocs(dir, address, args.documentOptions()...)
	if err != nil {
		return nil, err
	}
	ex, err := chooseExchange(c, principalOf(args), address, "select", docInputs(args), nil, "")
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s: %w", address, err)
	}
	reg, err := dsl.NewRegistry(append(gotemplate.Evaluators(), schemaxml.New(), starlarkdsl.New())...)
	if err != nil {
		return nil, err
	}
	opts, err := providerOptions(args, c.Provider())
	if err != nil {
		return nil, err
	}
	opts = appendReadCache(opts, args, address, c.Provider().Name())
	pl, err := docx.PlanFor(ex, docInputs(args), reg, opts...)
	if err != nil {
		return nil, err
	}
	return scopePlan(&cannedPlan{plan: pl, args: args}, args, binding), nil
}

// docInputs are the caller's params as κ inputs.
func docInputs(args Args) map[string]any {
	out := map[string]any{}
	for k, v := range args.Params {
		out[k] = v
	}
	return out
}

// docOptions carry the endpoint override and AWS credentials, resolved exactly as for a catalog
// method — a document that declares signing but finds no credentials fails at plan time.
// docOptions assembles what a document's compile step needs from the caller.
//
// sec is the scheme the document declares, and it decides which credential is REQUIRED. Requiring
// every credential the environment happens to hold would fail an AWS-only query because a Google key
// elsewhere is stale; ignoring failures entirely reports a key that is present but unusable as "no
// credentials were supplied", which sends the reader hunting for an unset variable that is set. The
// document's own declaration is what distinguishes the two.
// oauth reports that the provider's OAuth grant is already settled (a token URL of its own), so
// Azure's is not wanted.
func docOptions(args Args, sec aot.Security, oauth bool) ([]docx.Option, error) {
	opts := []docx.Option{docx.WithQueryLimit(args.Tuning.Limit), docx.WithSelectionErrors(args.ResponseSelectionErrors), docx.WithHTTPObserver(args.HTTPObserver)}
	if args.MutationCompletion != nil {
		opts = append(opts, docx.WithoutLifecycleWait())
	}
	if args.LegacyResponseTransforms {
		opts = append(opts, docx.WithLegacyResponseTransforms())
	}
	if args.LegacyXMLValues {
		opts = append(opts, docx.WithLegacyXMLValues())
	}
	if args.LegacyPagination {
		opts = append(opts, docx.WithLegacyPagination())
	}
	if args.StrictResponseSelection {
		opts = append(opts, docx.WithStrictSelection())
	}
	if args.Endpoint != "" {
		opts = append(opts, docx.WithBaseURL(args.Endpoint))
	}
	if authOf(args).Federation != nil {
		return opts, nil
	}
	// Only the credential the document declares is read: a Google document never runs an AWS
	// credential_process, and an Azure one never parses a Google key. Without a known scheme — a bare
	// document, whose scheme is not known until it compiles — each is offered where it resolves, and
	// the document takes the one it declares.
	if sec == nil {
		if awsRoleConfigured(args) {
			creds, err := awsRoleCreds(args)
			if err != nil {
				return nil, err
			}
			opts = append(opts, docx.WithAWSCredentials(creds))
		} else if creds, err := awsKeys(args); err == nil {
			opts = append(opts, docx.WithAWSCredentials(creds))
		}
		if tenant, clientID, clientSecret, err := azureNativeCreds(args); err == nil {
			opts = append(opts, docx.WithAzureCredentials(tenant, clientID, clientSecret))
		}
		if opt, err := googleOption(args); err == nil {
			opts = append(opts, opt)
		}
		return opts, nil
	}
	switch sec.Scheme() {
	case aot.SchemeAWSSigV4:
		if oauth {
			break
		}
		creds, err := awsCreds(args)
		if err != nil {
			return nil, err
		}
		opts = append(opts, docx.WithAWSCredentials(creds))
	case aot.SchemeOAuthClientCredentials:
		if oauth {
			break // the token exchange the document names carries its own client credentials
		}
		tenant, clientID, clientSecret, err := azureNativeCreds(args)
		if err == nil {
			opts = append(opts, docx.WithAzureCredentials(tenant, clientID, clientSecret))
			break
		}
		// No service principal: the credential an interactive user has is the Azure CLI's login,
		// as Azure's own default credential chain would use.
		tok, cliErr := auth.AzureCLIToken(azureManagementResource)
		if cliErr != nil {
			return nil, fmt.Errorf("omnisdk: Azure credentials cannot be used: %w; nor the Azure CLI: %w", err, cliErr)
		}
		opts = append(opts, docx.WithRequestTransform(auth.BearerMethod(tok).RequestTransform()))
	case aot.SchemeServiceAccount:
		if oauth {
			break
		}
		opt, err := googleOption(args)
		if err != nil {
			// The document says this call is authenticated with a service account, so a credential
			// that cannot be used is fatal — and says why, rather than surfacing later as "none
			// supplied".
			return nil, fmt.Errorf("omnisdk: Google credentials cannot be used: %w", err)
		}
		opts = append(opts, opt)
	}
	return opts, nil
}

// azureManagementResource is the audience of an Azure Resource Manager token.
const azureManagementResource = "https://management.azure.com/"

// googleOption is the credential a Google document authenticates with: a service-account key, or a
// user's application-default login — whichever the first credential found holds. They are looked
// for inline, then in GOOGLE_CREDENTIALS, then the GOOGLE_APPLICATION_CREDENTIALS file, then gcloud's
// application-default file.
func googleOption(args Args) (docx.Option, error) {
	a := authOf(args)
	raw, err := secret.Require("GCP credentials",
		secret.Literal(a.Credentials),
		secret.Env(orStr(a.CredentialsEnvVar, "GOOGLE_CREDENTIALS")),
		secret.File(orStr(a.CredentialsFilePath, os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))),
		secret.File(auth.GoogleADCFile())).Resolve()
	if err != nil {
		return nil, err
	}
	if u, ok := auth.ParseGoogleUser([]byte(raw)); ok {
		if a.Subject != "" {
			return nil, fmt.Errorf("a user credential cannot act as %s; delegation needs a service account", a.Subject)
		}
		return docx.WithGoogleUserCredentials(u.ClientID, u.ClientSecret, u.RefreshToken), nil
	}
	creds, err := sdk.ParseGCPCredentials([]byte(raw))
	if err != nil {
		return nil, err
	}
	creds.Subject = a.Subject
	return docx.WithGoogleCredentials(creds), nil
}

// providerOptions are docOptions for a provider: its own credentials, its document's auth defaults
// under them, and whatever its scheme applies — a header, a client certificate, a token exchange at
// the endpoint the document names.
func providerOptions(args Args, p aot.Provider) ([]docx.Option, error) {
	if p == nil {
		return docOptions(args, nil, false)
	}
	args = args.forProvider(p)
	p, err := selectAuth(args, p)
	if err != nil {
		return nil, err
	}
	sec := p.Security()
	cfg := effectiveAuth(args, p)
	var opts []docx.Option
	var m auth.Method
	if authOf(args).Federation != nil {
		option, err := federationOption(args, sec.Scheme())
		if err != nil {
			return nil, err
		}
		opts = append(opts, option)
	} else {
		var err error
		m, err = requestAuth(p, sec, cfg)
		if err != nil {
			return nil, err
		}
	}
	// An explicit request credential replaces token acquisition. Do not probe a
	// service principal or launch the Azure CLI before applying that override.
	oauth := authOf(args).Federation != nil || (m != nil && m.RequestTransform() != nil)
	if sec.Scheme() == aot.SchemeOAuthClientCredentials && cfg.TokenURL != "" && !oauth {
		var variables map[string]aot.ServerVariableSpec
		if authOf(args).TokenURL == "" {
			if configured, ok := p.(aot.AuthConfigured); ok {
				variables = configured.AuthDefaults().TokenURLVariables
			}
		}
		o, err := clientCredentials(p.Name(), cfg, variables)
		if err != nil {
			return nil, err
		}
		opts, oauth = append(opts, o), true
	}
	base, err := docOptions(args, sec, oauth)
	if err != nil {
		return nil, err
	}
	opts = append(append(base, opts...), docx.WithProviderSecurity(sec), docx.WithProvider(p.Name()))
	providerName := strings.TrimPrefix(p.Name(), aot.DefaultProviderPrefix)
	providerTuning, found := args.TuningByProvider[aot.DefaultProviderPrefix+providerName]
	if !found {
		providerTuning = args.TuningByProvider[providerName]
	}
	if providerTuning.RetryTries != 0 {
		opts = append(opts, docx.WithRuntimeRetryOverride())
	}
	if sec.Scheme() == aot.SchemeServiceAccount && len(cfg.Scopes) > 0 {
		opts = append(opts, docx.WithGoogleScopes(cfg.Scopes))
	}
	if m == nil {
		return opts, nil
	}
	if t := m.RequestTransform(); t != nil {
		opts = append(opts, docx.WithRequestTransform(t))
	}
	if tc, ok := m.(auth.TLSConfigurer); ok {
		opts = append(opts, docx.WithHTTPClient(&http.Client{
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: tc.TLSConfig()},
		}))
	}
	return opts, nil
}

// selectAuth is p with the first of its declared auth methods whose credentials are complete as its
// auth. A caller's credential replaces the declaration, and a document without alternatives has one
// method, so neither is classified. A partial method is an error, never skipped.
func selectAuth(args Args, p aot.Provider) (aot.Provider, error) {
	c, configured := p.(aot.AuthConfigured)
	alt, alternatives := p.(aot.AuthAlternative)
	if args.cred != nil || !configured || !alternatives {
		return p, nil
	}
	d := c.AuthDefaults()
	if len(d.Alternatives) == 0 {
		return p, nil
	}
	var complete, looked []string
	first := -1
	for i, m := range append([]aot.AuthDefaults{d}, d.Alternatives...) {
		var cfg auth.AuthStruct
		overlay(&cfg, &m)
		cfg.Type = m.Type
		found, missing := auth.Inputs(cfg)
		switch {
		case len(missing) == 0:
			complete = append(complete, m.Type)
			if first < 0 {
				first = i
			}
		case len(found) > 0:
			return nil, fmt.Errorf("omnisdk: %s %s credentials are incomplete: %s not set", p.Name(), m.Type, strings.Join(missing, ", "))
		default:
			looked = append(looked, m.Type+" ("+strings.Join(missing, ", ")+")")
		}
	}
	switch {
	case len(complete) == 0:
		return nil, fmt.Errorf("omnisdk: %s has no complete credentials; looked for %s", p.Name(), strings.Join(looked, "; "))
	case len(complete) > 1 && strings.EqualFold(d.Selection, "exclusive"):
		return nil, fmt.Errorf("omnisdk: %s takes one auth method, but credentials for %s are all set", p.Name(), strings.Join(complete, ", "))
	case first == 0:
		return p, nil
	}
	return alt.WithAuthAlternative(first - 1), nil
}

// forProvider is args resolved for a document's provider.
func (a Args) forProvider(p aot.Provider) Args {
	return a.withCredential(aot.DefaultProviderPrefix+p.Name(), p.Name())
}

// withCredential is args resolved for one provider, known by any of names: its entry in
// AuthByProvider, or
// none. Every credential is read through this, so nothing reaches a provider it was not given for.
func (a Args) withCredential(names ...string) Args {
	a.cred = nil
	for _, n := range names {
		if au, ok := a.AuthByProvider[n]; ok && au != nil {
			a.cred = au
			if a.awsCredentialScope == "" {
				a.awsCredentialScope = n
			}
			break
		}
	}
	return a
}

// effectiveAuth is the caller's auth for a provider over the document's defaults, field by field,
// successors included.
func effectiveAuth(args Args, p aot.Provider) auth.AuthStruct {
	cfg := authOf(args).internal()
	if c, ok := p.(aot.AuthConfigured); ok {
		d := c.AuthDefaults()
		overlay(&cfg, &d)
	}
	return cfg
}

func overlay(cfg *auth.AuthStruct, d *aot.AuthDefaults) {
	if d == nil {
		return
	}
	if cfg.Type != string(auth.KindOCI) {
		cfg.TenancyOCIDEnvVar = orStr(cfg.TenancyOCIDEnvVar, d.TenancyOCIDEnvVar)
		cfg.UserOCIDEnvVar = orStr(cfg.UserOCIDEnvVar, d.UserOCIDEnvVar)
		cfg.FingerprintEnvVar = orStr(cfg.FingerprintEnvVar, d.FingerprintEnvVar)
		cfg.PrivateKeyPathEnvVar = orStr(cfg.PrivateKeyPathEnvVar, d.PrivateKeyPathEnvVar)
	}
	if cfg.Type != string(auth.KindOVH) {
		cfg.ApplicationKeyEnvVar = orStr(cfg.ApplicationKeyEnvVar, d.ApplicationKeyEnvVar)
		cfg.ApplicationSecretEnvVar = orStr(cfg.ApplicationSecretEnvVar, d.ApplicationSecretEnvVar)
		cfg.ConsumerKeyEnvVar = orStr(cfg.ConsumerKeyEnvVar, d.ConsumerKeyEnvVar)
	}
	cfg.TimeURL = orStr(cfg.TimeURL, d.TimeURL)
	cfg.Name = orStr(cfg.Name, d.Name)
	cfg.Location = orStr(cfg.Location, d.Location)
	cfg.ValuePrefix = orStr(cfg.ValuePrefix, d.ValuePrefix)
	if cfg.Credentials == "" && cfg.CredentialsFilePath == "" {
		cfg.CredentialsEnvVar = orStr(cfg.CredentialsEnvVar, d.CredentialsEnvVar)
	}
	cfg.UsernameEnvVar = orStr(cfg.UsernameEnvVar, d.UsernameEnvVar)
	cfg.PasswordEnvVar = orStr(cfg.PasswordEnvVar, d.PasswordEnvVar)
	cfg.ClientIDEnvVar = orStr(cfg.ClientIDEnvVar, d.ClientIDEnvVar)
	cfg.ClientSecretEnvVar = orStr(cfg.ClientSecretEnvVar, d.ClientSecretEnvVar)
	cfg.TokenURL = orStr(cfg.TokenURL, d.TokenURL)
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = d.Scopes
	}
	if d.Successor != nil {
		if cfg.Successor == nil {
			cfg.Successor = &auth.AuthStruct{Type: d.Successor.Type}
		}
		cfg.Successor.Type = orStr(cfg.Successor.Type, d.Successor.Type)
		overlay(cfg.Successor, d.Successor)
	}
}

// requestAuth is the Method for a provider authenticated by something sent with each request — basic,
// a bearer token, an API key, a kubeconfig context, a client certificate — or nil for schemes that
// sign or exchange a token, which docOptions handles. A document declaring one of these with no
// credential available is an error naming what was looked for.
func requestAuth(p aot.Provider, sec aot.Security, cfg auth.AuthStruct) (auth.Method, error) {
	if cfg.Type == "" {
		switch sec.Scheme() {
		case aot.SchemeOCI:
			cfg.Type = string(auth.KindOCI)
		case aot.SchemeOVH:
			cfg.Type = string(auth.KindOVH)
		case aot.SchemeBasic:
			cfg.Type = string(auth.KindBasic)
		case aot.SchemeBearer:
			cfg.Type = string(auth.KindBearer)
		case aot.SchemeAPIKey:
			cfg.Type = string(auth.KindCustom)
		default:
			if cfg.TLS == nil {
				return nil, nil
			}
			cfg.Type = string(auth.KindNull) // TLS alone: a client certificate, a private CA
		}
	}
	switch auth.Kind(cfg.Type) {
	case auth.KindOCI, auth.KindOVH, auth.KindBasic, auth.KindBearer, auth.KindAPIKey, auth.KindCustom, auth.KindKubeconfig, auth.KindNull:
	default:
		return nil, nil
	}
	if configured, ok := p.(aot.AuthConfigured); ok && cfg.TimeURL != "" {
		timeURL, err := expandTokenVariables(cfg.TimeURL, configured.AuthDefaults().TokenURLVariables, os.LookupEnv)
		if err != nil {
			return nil, fmt.Errorf("omnisdk: %s time_url: %w", p.Name(), err)
		}
		cfg.TimeURL = timeURL
	}
	m, err := auth.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s %s credentials cannot be used: %w", p.Name(), cfg.Type, err)
	}
	return m, nil
}

// clientCredentials is the client-credentials grant a document states by token URL, with the id and
// secret resolved inline, else from the variables named, and the token URL's {{ .__env__NAME }}
// references filled from the environment.
func clientCredentials(provider string, cfg auth.AuthStruct, variables map[string]aot.ServerVariableSpec) (docx.Option, error) {
	id, err := secret.Require(provider+" client id",
		secret.Literal(cfg.ClientID), secret.Env(cfg.ClientIDEnvVar)).Resolve()
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s oauth2 credentials cannot be used: %w", provider, err)
	}
	sec, err := secret.Require(provider+" client secret",
		secret.Literal(cfg.ClientSecret), secret.Env(cfg.ClientSecretEnvVar)).Resolve()
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s oauth2 credentials cannot be used: %w", provider, err)
	}
	tokenURL, err := expandTokenVariables(cfg.TokenURL, variables, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s token URL: %w", provider, err)
	}
	tokenURL, err = expandEnv(tokenURL)
	if err != nil {
		return nil, fmt.Errorf("omnisdk: %s token URL: %w", provider, err)
	}
	return docx.WithClientCredentials(tokenURL, cfg.Scopes, id, sec), nil
}

var envRef = regexp.MustCompile(`\{\{\s*\.__env__([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

// expandEnv fills {{ .__env__NAME }} from the environment. An unset variable is an error: a token
// URL with a hole in it names a different endpoint, not a default one.
func expandEnv(s string) (string, error) {
	out, err := expandEnvReferences(s)
	return strings.Join(strings.Fields(out), ""), err
}

func expandEnvReferences(s string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(m string) string {
		name := envRef.FindStringSubmatch(m)[1]
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("unset environment variable(s) %v", missing)
	}
	return out, nil
}

// authOf returns the credential resolved for the provider at hand, or a zero Auth when it was given
// none — so resolution always reads from a struct and every field falls back to its canonical env var
// / file.
func authOf(args Args) Auth {
	if args.cred != nil {
		return *args.cred
	}
	return Auth{}
}

// orStr returns v, or fallback when v is empty — defaults an env-var/file NAME to the canonical one.
func orStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// awsCreds resolves AWS SigV4 credentials from the Auth DTO: inline value, else the named env var
// (defaulted to the canonical AWS_* var). SessionToken is optional (STS/assumed-role).
func awsKeys(args Args) (sdk.Credentials, error) {
	a := authOf(args)
	id, err := secret.Require("AWS access key id",
		secret.Literal(a.AccessKeyID), secret.Env(orStr(a.AccessKeyIDEnvVar, "AWS_ACCESS_KEY_ID"))).Resolve()
	if err != nil {
		return sdk.Credentials{}, err
	}
	key, err := secret.Require("AWS secret access key",
		secret.Literal(a.SecretAccessKey), secret.Env(orStr(a.SecretAccessKeyEnvVar, "AWS_SECRET_ACCESS_KEY"))).Resolve()
	if err != nil {
		return sdk.Credentials{}, err
	}
	tok := secret.Optional(secret.Literal(a.SessionToken), secret.Env(orStr(a.SessionTokenEnvVar, "AWS_SESSION_TOKEN")))
	return sdk.Credentials{AccessKeyID: id, SecretAccessKey: key, SessionToken: tok}, nil
}

// awsCreds is the caller's keys, else the environment's, else the shared-config profile — the
// order AWS's own tools use.
func awsCreds(args Args) (sdk.Credentials, error) {
	if awsRoleConfigured(args) {
		return awsRoleCreds(args)
	}
	creds, err := awsKeys(args)
	if err == nil {
		return creds, nil
	}
	a := authOf(args)
	k, profile, perr := auth.ResolveAWSProfile(context.Background(), orStr(a.Profile, os.Getenv("AWS_PROFILE")))
	if profile != nil {
		return a.ssoCredentials(*profile, args)
	}
	if perr != nil {
		return sdk.Credentials{}, fmt.Errorf("%w; nor a shared-config profile: %w", err, perr)
	}
	return sdk.Credentials{AccessKeyID: k.AccessKeyID, SecretAccessKey: k.SecretAccessKey, SessionToken: k.SessionToken}, nil
}

// azureAuth builds the Azure storage-account config-driven auth from the Auth DTO. An explicit bearer
// passes through; otherwise it is a client_credentials exchange — id/secret inline or from AZURE_*
// env, the token URL taken as-is or built from the tenant (endpoint-aware, so a mock's
// /<tenant>/oauth2/v2.0/token is reachable). Everything defaults to canonical AZURE_* vars, so a nil
// Auth still audits with the standard environment.
func azureAuth(args Args, service string) (auth.AuthStruct, error) {
	a := authOf(args)
	if a.Type == "bearer" {
		return a.internal(), nil
	}
	cfg := a.internal()
	cfg.Type = "client_credentials"
	cfg.ClientIDEnvVar = orStr(cfg.ClientIDEnvVar, "AZURE_CLIENT_ID")
	cfg.ClientSecretEnvVar = orStr(cfg.ClientSecretEnvVar, "AZURE_CLIENT_SECRET")
	// Resolve id/secret HERE, requiring them. The exchange treats them as OPTIONAL, so an unresolved
	// credential would otherwise POST an empty client_id, get no access_token back, and bind an empty
	// {token} into every ARM request — surfacing as an opaque provider 401 ("the 'Authorization' header
	// is missing the access token") instead of naming the credential that is actually absent.
	id, err := secret.Require("Azure client id",
		secret.Literal(cfg.ClientID), secret.Env(cfg.ClientIDEnvVar)).Resolve()
	if err != nil {
		return auth.AuthStruct{}, err
	}
	sec, err := secret.Require("Azure client secret",
		secret.Literal(cfg.ClientSecret), secret.Env(cfg.ClientSecretEnvVar)).Resolve()
	if err != nil {
		return auth.AuthStruct{}, err
	}
	cfg.ClientID, cfg.ClientSecret = id, sec
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{azureScope(service)}
	}
	if cfg.TokenURL == "" {
		tenant, err := secret.Require("Azure tenant id",
			secret.Literal(a.Tenant), secret.Env(orStr(a.TenantEnvVar, "AZURE_TENANT_ID"))).Resolve()
		if err != nil {
			return auth.AuthStruct{}, err
		}
		cfg.TokenURL = azureTokenURL(args.Endpoint, tenant)
	}
	return cfg, nil
}

// azureScope is the OAuth resource scope for an Azure service. It is DERIVED, not configured: an
// Azure scope IS the service's own base URL plus "/.default", so the registry already knows it. That
// matters because one run legitimately needs several — ARM for role assignments, Graph for the
// directory behind them — and a single constant cannot express two.
//
// Deliberately the REGISTERED default, not the resolved endpoint: a mock changes where the request
// goes, never which resource the token is for. Signing a token for http://127.0.0.1 would be asking
// Entra for an audience that does not exist.
func azureScope(service string) string {
	base := endpoint.Default(service)
	if base == "" {
		base = endpoint.Default(endpoint.AzureMgmt)
	}
	return strings.TrimRight(base, "/") + "/.default"
}

// azureTokenURL is the OAuth2 token endpoint for a tenant, targeting an endpoint override when set.
func azureTokenURL(spec, tenant string) string {
	// Resolve through the SAME service resolver the engine uses, not by treating the spec as a URL.
	// This is the one host assembled up here (client_credentials needs the tenant spliced in), so it is
	// also the one that can silently disagree with the engine about where Azure lives.
	base := endpoint.Default(endpoint.AzureLogin)
	if ep, err := endpoint.Parse(spec); err == nil {
		base = ep.Resolve(endpoint.AzureLogin, nil)
	}
	return base + "/" + tenant + "/oauth2/v2.0/token"
}

// azureNativeCreds resolves the SP tenant/client/secret from the Auth DTO (inline → canonical AZURE_*
// env) for methods that run their OWN token exchange (native κ inputs, e.g. the VNet/subnet audit).
func azureNativeCreds(args Args) (tenant, clientID, clientSecret string, err error) {
	a := authOf(args)
	if tenant, err = secret.Require("Azure tenant id",
		secret.Literal(a.Tenant), secret.Env(orStr(a.TenantEnvVar, "AZURE_TENANT_ID"))).Resolve(); err != nil {
		return
	}
	if clientID, err = secret.Require("Azure client id",
		secret.Literal(a.ClientID), secret.Env(orStr(a.ClientIDEnvVar, "AZURE_CLIENT_ID"))).Resolve(); err != nil {
		return
	}
	clientSecret, err = secret.Require("Azure client secret",
		secret.Literal(a.ClientSecret), secret.Env(orStr(a.ClientSecretEnvVar, "AZURE_CLIENT_SECRET"))).Resolve()
	return
}

// grpcDialOpts selects the transport security for a gRPC audit: plaintext (a local mock) or TLS.
func grpcDialOpts(plaintext bool) []grpc.DialOption {
	if plaintext {
		return []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}
	return []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{}))}
}

// gcpCreds resolves the GCP service-account key from the Auth DTO: inline JSON, else the named env var
// (default GOOGLE_CREDENTIALS), else the file (default $GOOGLE_APPLICATION_CREDENTIALS).
func gcpCreds(args Args) (sdk.GCPCredentials, error) {
	a := authOf(args)
	raw, err := secret.Require("GCP credentials",
		secret.Literal(a.Credentials),
		secret.Env(orStr(a.CredentialsEnvVar, "GOOGLE_CREDENTIALS")),
		secret.File(orStr(a.CredentialsFilePath, os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")))).Resolve()
	if err != nil {
		return sdk.GCPCredentials{}, err
	}
	creds, err := sdk.ParseGCPCredentials([]byte(raw))
	if err != nil {
		return sdk.GCPCredentials{}, err
	}
	creds.Subject = a.Subject
	creds.Scopes = a.Scopes
	return creds, nil
}

type cannedPlan struct {
	remoteOffset int
	plan         plan.Plan
	args         Args
	echo         map[string]any // the method's declared inputs, stamped onto every row (see withParams)
}

func (c *cannedPlan) Open(call ClientContext) (Rows, error) {
	parent, callErr := executionCall(call)
	if callErr != nil {
		return nil, callErr
	}

	var accessErr error
	parent, accessErr = executionContext(parent, c.args)
	if accessErr != nil {
		return nil, accessErr
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	runCtx, cancel := c.decorate(parent)
	op := plan.ComposeRows(1, c.plan)
	// The engine runs on runCtx (cancelled by abort/limit/timeout to stop PRODUCERS). The cursor is
	// read on the caller's ctx, so already-buffered rows are drained even after an internal abort —
	// abort means "stop producing", not "discard produced rows".
	return newRows(op.Open(runCtx), parent, cancel, c.echo, c.remoteOffset), nil
}

// decorate carries the run policies (retry, admission, fan-out, abort, result budget, trace) and an
// optional timeout onto ctx; the returned cancel releases them on Close.
func (c *cannedPlan) decorate(parent context.Context) (context.Context, context.CancelFunc) {
	ctx := parent
	timeoutCancel := func() {}
	if c.args.Tuning.Timeout > 0 {
		ctx, timeoutCancel = context.WithTimeout(parent, c.args.Tuning.Timeout)
	}
	ctx = httpx.WithRequestTimeout(ctx, c.args.Tuning.RequestTimeout)
	ctx = httpx.WithPageLimit(ctx, c.args.Tuning.PageLimit)
	ctx = httpx.WithMaxResponseBytes(ctx, c.args.Tuning.MaxResponseBytes)
	ctx = httpx.WithReadErrors(ctx, c.args.HTTPReadErrors)
	ctx = requestpolicy.WithPolicy(ctx, newProviderPolicies(c.args))
	// The HTTP client is a run policy like the rest: set once here, obeyed by every exchange, so a
	// document-compiled plan and a hand-authored one behave identically.
	if c.args.InsecureSkipTLSVerify {
		ctx = httpx.WithClient(ctx, httpx.InsecureClient())
	}
	ctx = buffer.WithAhead(ctx, c.args.Tuning.RowsAhead, c.args.Tuning.PagesAhead)
	ctx, abortCancel := abort.WithSignal(ctx)
	ctx = abort.WithLimit(ctx, c.args.Tuning.Limit)
	ctx = withReplayLimit(ctx, c.args.MaxReplayRows)
	logw, closeLog := logSink(c.args.Log)
	ctx = trace.WithWriter(ctx, logw)
	ctx = trace.WithObserver(ctx, c.args.SiteObserver)
	ctx = retry.WithPolicy(ctx, retry.New(retry.Config{
		Tries:    orInt(c.args.Tuning.RetryTries, 4),
		Backoff:  retry.NewDecorrelatedJitter(250*time.Millisecond, 30*time.Second),
		Governor: retry.NewRateGovernor(orFloat(c.args.Tuning.RetryRate, 20), 5),
	}))
	ctx = admit.WithAdmissions(ctx, admit.PerScope(orInt(c.args.Tuning.MaxPerHost, 8)))
	ctx = schedule.WithLimiter(ctx, limitWorkers(ctx, admit.NewSemaphore(orInt(c.args.Tuning.Parallelism, 16)), orInt(c.args.Tuning.Parallelism, 16)))
	// Independent sections of the plan run at once under the same bound, from a pool of their own.
	ctx = schedule.WithSectionLimiter(ctx, admit.NewSemaphore(orInt(c.args.Tuning.Parallelism, 16)))
	return ctx, func() { abortCancel(); timeoutCancel(); closeLog() }
}

// logSink wraps the caller's trace writer in a concurrency-safe async sink — every exchange's log tap
// writes to it concurrently, so the facade owns this (consumers pass a plain io.Writer). nil or
// io.Discard means logging is off. The returned close flushes the queue on Close.
func logSink(w io.Writer) (io.Writer, func()) {
	if w == nil || w == io.Discard {
		return io.Discard, func() {}
	}
	aw := sink.NewAsync(w, 256)
	return aw, func() { _ = aw.Close() }
}

// mergedPlan is N method plans presented as one row cursor (see Catalog.NewMerged). All legs share
// ONE decorated ctx — so the run policies, and crucially the --limit result budget, apply globally
// across the union, not per-leg.
type mergedPlan struct {
	plans []plan.Plan
	args  Args
	echo  map[string]any // the union signature's inputs, stamped onto every row (see withParams)
}

func (m *mergedPlan) Open(call ClientContext) (Rows, error) {
	parent, callErr := executionCall(call)
	if callErr != nil {
		return nil, callErr
	}

	var accessErr error
	parent, accessErr = executionContext(parent, m.args)
	if accessErr != nil {
		return nil, accessErr
	}
	c := &cannedPlan{args: m.args}
	runCtx, cancel := c.decorate(parent)
	// Engine on runCtx (abort/limit stop PRODUCERS); cursor read on parent so a limit-abort drains the
	// already-produced rows rather than discarding them (mirrors cannedPlan.Open).
	op := plan.MergeComposeRows(1, m.plans...)
	return newRows(op.Open(runCtx), parent, cancel, m.echo), nil
}

type rows struct {
	remoteOffset int
	recs         facade.Records
	read         context.Context
	cancel       context.CancelFunc
	echo         map[string]any
	cut          error // why the caller's context ended the read, unless it simply cancelled
}

// newRows is the cursor over a run. A cursor dropped without Close would leave the run parked on a
// reader that never comes back — its producers bounded, its requests open — so once the cursor is
// unreachable the run is cancelled, exactly as Close would. The cleanup holds only cancel, never the
// cursor, so it cannot keep the cursor alive.
func newRows(recs facade.Records, read context.Context, cancel context.CancelFunc, echo map[string]any, offsets ...int) *rows {
	offset := 0
	if len(offsets) > 0 {
		offset = offsets[0]
	}
	r := &rows{recs: recs, read: read, cancel: cancel, echo: echo, remoteOffset: offset}
	runtime.AddCleanup(r, func(cancel context.CancelFunc) { cancel() }, cancel)
	return r
}

func (r *rows) Next() bool {
	if r.recs.Next(r.read) {
		return true
	}
	r.cut = abort.Cause(r.read)
	return false
}

func (r *rows) Row() Row {
	m, _ := bind.DocMap(r.recs.Record())
	// Public rows carry ordinary values, including literal projections. Keep
	// dialect wrappers internal so host staging preserves numeric values.
	settled := make(Row, len(m))
	for key, value := range m {
		settled[key] = sqlfn.Settle(value)
	}
	m = settled
	if len(r.echo) == 0 {
		return m
	}
	// Copy rather than mutate what the engine handed back, and let provider data win any name clash —
	// mirrors the schema withParams publishes.
	out := make(Row, len(m)+len(r.echo))
	for k, v := range r.echo {
		out[k] = v
	}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Err reports a genuine failure, a read cut short by a deadline included; an intentional stop (abort /
// limit / Close / the caller's cancel) surfaces as context.Canceled, which is not an error.
func (r *rows) Err() error {
	if err := r.recs.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return r.cut
}

func (r *rows) Close() error {
	r.cancel()
	return r.recs.Close()
}

func orInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func orFloat(v, def float64) float64 {
	if v <= 0 {
		return def
	}
	return v
}

// quoteAll renders param names for an error: 'a', 'b', 'c'.
func quoteAll(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "'" + n + "'"
	}
	return strings.Join(out, ", ")
}

// UnionAll is several planned queries as one: UNION ALL. Every leg's rows arrive in one stream, legs
// running concurrently, in no defined order; the first leg to fail fails the whole. Legs line up by
// column name — name each leg's columns alike, with a projection. One budget covers the union:
// Tuning.Limit and the run's other policies come from the first leg's Args. Credentials do not:
// each leg authenticates as it was planned.
func UnionAll(plans ...Plan) (Plan, error) {
	if len(plans) == 0 {
		return nil, fmt.Errorf("omnisdk: a union needs at least one query")
	}
	legs := make([]plan.Plan, 0, len(plans))
	var args Args
	var key string
	for i, p := range plans {
		if b, ok := p.(scopedPlan); ok {
			if i == 0 {
				key = b.key
			}
			if b.key != key {
				return nil, authorization.ErrDenied
			}
			p = b.Plan
		} else if key != "" {
			return nil, authorization.ErrDenied
		}
		c, ok := p.(*cannedPlan)
		if !ok {
			return nil, fmt.Errorf("omnisdk: union leg %d is not a query plan", i+1)
		}
		if i == 0 {
			args = c.args
		}
		legs = append(legs, c.plan)
	}
	m := &mergedPlan{plans: legs, args: args}
	if key != "" {
		return scopedPlan{m, key}, nil
	}
	return m, nil
}

// DocResourceNames distinguishes declared resource names from address keys.
func DocResourceNames(call ClientContext, dir, provider, service string, opts ...stackqldoc.Option) (map[string]string, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDocResourceNames(dir, provider, service, opts...)
}
func lookupDocResourceNames(dir, provider, service string, opts ...stackqldoc.Option) (map[string]string, error) {
	c, err := openDocs(dir, provider, opts...)
	if err != nil {
		return nil, err
	}
	if named, ok := c.(aot.ResourceNames); ok {
		return named.ResourceNames(service)
	}
	keys, err := c.Resources(service)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(keys))
	for _, key := range keys {
		names[key] = key
	}
	return names, nil
}

func expandTokenVariables(tokenURL string, variables map[string]aot.ServerVariableSpec, lookup func(string) (string, bool)) (string, error) {
	replacements := []string{}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		if !strings.Contains(tokenURL, "{"+name+"}") {
			continue
		}
		spec := variables[name]
		resolver := aot.NewServerVariableResolver(spec)
		if !resolver.Declared() {
			continue
		}
		value, resolved, err := resolver.Resolve(name, lookup)
		if err != nil {
			return "", err
		}
		if !resolved {
			sources := []string{}
			if spec.Environment != "" {
				sources = append(sources, spec.Environment)
			}
			if spec.Selector != nil && spec.Selector.EnvVar != "" {
				sources = append(sources, spec.Selector.EnvVar)
			}
			if len(sources) == 0 {
				return "", fmt.Errorf("variable %q is unresolved; declare an environment source or selector default", name)
			}
			return "", fmt.Errorf("variable %q is unresolved; set one of %v", name, sources)
		}
		replacements = append(replacements, "{"+name+"}", value)
	}
	return strings.NewReplacer(replacements...).Replace(tokenURL), nil
}
