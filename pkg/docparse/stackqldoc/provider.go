package stackqldoc

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
)

// ParseProvider reads a provider document — the level ABOVE a service document. It lists the services
// on offer and declares, once, the signing algorithm every call to them inherits.
func ParseProvider(b []byte) (aot.Provider, error) {
	var raw providerDoc
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("stackqldoc: parse provider: %w", err)
	}
	if raw.Name == "" && len(raw.Services) == 0 {
		return nil, fmt.Errorf("stackqldoc: not a provider document (no name, no providerServices)")
	}
	updates, err := parseUpdateDeclarations(b)
	if err != nil {
		return nil, err
	}
	resolved, err := resolveConfig([]string{raw.Name}, raw.Config)
	if err != nil {
		return nil, err
	}
	raw.Config = resolved
	raw.Config.providerDefaultsResolved = true
	if raw.Config.Auth == nil {
		raw.Config.Auth = &authConfig{}
	}
	return &provider{doc: raw, updates: updates}, nil
}

// providerDoc is the wire shape; provider is what satisfies the contract. They are separate types
// because the document's field names are the same words as the accessor names.
type providerDoc struct {
	ID       string                     `yaml:"id"`
	Name     string                     `yaml:"name"`
	Version  string                     `yaml:"version"`
	Services map[string]providerService `yaml:"providerServices"`
	Config   config                     `yaml:"config"`
}

type providerService struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Description string `yaml:"description"`
	Version     string `yaml:"version"`
	// Preferred marks the entry to use where a provider lists one service at several versions.
	Preferred bool `yaml:"preferred"`
	Resources struct {
		Ref string `yaml:"$ref"`
	} `yaml:"resources"`
	Service struct {
		Ref string `yaml:"$ref"`
	} `yaml:"service"`
}

type provider struct {
	doc     providerDoc
	updates []updateDeclaration
}

func (p *provider) ID() string      { return p.doc.ID }
func (p *provider) Name() string    { return p.doc.Name }
func (p *provider) Version() string { return p.doc.Version }

func (p *provider) Services() []aot.Service {
	out := make([]aot.Service, 0, len(p.doc.Services))
	for key, s := range p.doc.Services {
		_, collides := p.doc.Services[s.Name]
		if s.Name == "" || (s.Name != key && collides) {
			s.Name = key // the map key is the service's name when the entry omits it
		}
		out = append(out, service{s})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

func (p *provider) Service(name string) (aot.Service, bool) {
	s, ok := p.doc.Services[name]
	if !ok {
		return nil, false
	}
	_, collides := p.doc.Services[s.Name]
	if s.Name == "" || (s.Name != name && collides) {
		s.Name = name
	}
	return service{s}, true
}

// Security normalizes the provider's declared auth type. The document says aws_signing_v4; what that
// means to a signer is this package's business, not a caller's.
func (p *provider) Security() aot.Security {
	t := p.doc.Config.Auth.Type
	switch strings.ToLower(t) {
	case "oci_signing_v1":
		return security{scheme: aot.SchemeOCI, name: t}
	case "ovh_signing_v1":
		return security{scheme: aot.SchemeOVH, name: t}
	case "aws_signing_v4":
		return security{scheme: aot.SchemeAWSSigV4, name: t}
	case "service_account":
		return security{scheme: aot.SchemeServiceAccount, name: t}
	case "azure_default", "oauth2", "client_credentials":
		return security{scheme: aot.SchemeOAuthClientCredentials, name: t}
	case "basic":
		return security{scheme: aot.SchemeBasic, name: t}
	case "bearer":
		return security{scheme: aot.SchemeBearer, name: t}
	case "custom", "api_key":
		return security{scheme: aot.SchemeAPIKey, name: t}
	default:
		return security{name: t}
	}
}

// authConfig is a provider's config.auth, as stackql documents write it.
type authConfig struct {
	TenancyOCIDEnvVar    string                            `yaml:"tenancy_ocid_envvar"`
	UserOCIDEnvVar       string                            `yaml:"user_ocid_envvar"`
	FingerprintEnvVar    string                            `yaml:"oci_fingerprint_envvar"`
	PrivateKeyPathEnvVar string                            `yaml:"oci_private_key_path_envvar"`
	Type                 string                            `yaml:"type"`
	CredentialsEnvVar    string                            `yaml:"credentialsenvvar"`
	KeyIDEnvVar          string                            `yaml:"keyIDenvvar"`
	Name                 string                            `yaml:"name"`
	Location             string                            `yaml:"location"`
	ValuePrefix          string                            `yaml:"valuePrefix"`
	UsernameVar          string                            `yaml:"username_var"`
	PasswordVar          string                            `yaml:"password_var"`
	ClientIDEnvVar       string                            `yaml:"client_id_env_var"`
	ClientSecretEnvVar   string                            `yaml:"client_secret_env_var"`
	TokenURL             string                            `yaml:"token_url"`
	Variables            map[string]aot.ServerVariableSpec `yaml:"variables"`
	Scopes               []string                          `yaml:"scopes"`
	GrantType            string                            `yaml:"grant_type"`
	Successor            *authConfig                       `yaml:"successor"`

	ApplicationKeyEnvVar    string `yaml:"application_key_env_var"`
	ApplicationSecretEnvVar string `yaml:"application_secret_env_var"`
	ConsumerKeyEnvVar       string `yaml:"consumer_key_env_var"`
	TimeURL                 string `yaml:"time_url"`

	Alternatives []*authConfig `yaml:"alternatives"`
	Selection    string        `yaml:"selection"`
}

func (a *authConfig) defaults() *aot.AuthDefaults {
	if a == nil {
		return nil
	}
	return &aot.AuthDefaults{TenancyOCIDEnvVar: a.TenancyOCIDEnvVar, UserOCIDEnvVar: a.UserOCIDEnvVar, FingerprintEnvVar: a.FingerprintEnvVar, PrivateKeyPathEnvVar: a.PrivateKeyPathEnvVar, Type: a.Type, Name: a.Name, Location: a.Location, ValuePrefix: a.ValuePrefix,
		CredentialsEnvVar: a.CredentialsEnvVar, UsernameEnvVar: a.UsernameVar, PasswordEnvVar: a.PasswordVar,
		ClientIDEnvVar: a.ClientIDEnvVar, ClientSecretEnvVar: a.ClientSecretEnvVar,
		TokenURL: strings.TrimSpace(a.TokenURL), TokenURLVariables: declaredAuthVariables(a.Variables), Scopes: a.Scopes, GrantType: a.GrantType,
		Successor: a.Successor.defaults(), ApplicationKeyEnvVar: a.ApplicationKeyEnvVar, ApplicationSecretEnvVar: a.ApplicationSecretEnvVar, ConsumerKeyEnvVar: a.ConsumerKeyEnvVar, TimeURL: strings.TrimSpace(a.TimeURL),
		Alternatives: alternativeDefaults(a.alternatives()), Selection: strings.TrimSpace(a.Selection)}
}

// alternatives are the declared alternatives, an empty entry dropped.
func (a *authConfig) alternatives() []*authConfig {
	var out []*authConfig
	for _, alt := range a.Alternatives {
		if alt != nil {
			out = append(out, alt)
		}
	}
	return out
}

func alternativeDefaults(alts []*authConfig) []aot.AuthDefaults {
	var out []aot.AuthDefaults
	for _, alt := range alts {
		out = append(out, *alt.defaults())
	}
	return out
}

// AuthDefaults are the document's auth settings beyond its scheme.
func (p *provider) AuthDefaults() aot.AuthDefaults { return *p.doc.Config.Auth.defaults() }

// WithAuthAlternative is the provider with its i-th declared alternative as its auth.
func (p *provider) WithAuthAlternative(i int) aot.Provider {
	q := *p
	q.doc.Config.Auth = p.doc.Config.Auth.alternatives()[i]
	return &q
}

func (p *provider) Credentials() aot.CredentialSource {
	return credentials{keyID: p.doc.Config.Auth.KeyIDEnvVar, secret: p.doc.Config.Auth.CredentialsEnvVar}
}

type service struct{ s providerService }

func (s service) Name() string        { return s.s.Name }
func (s service) Title() string       { return s.s.Title }
func (s service) Version() string     { return s.s.Version }
func (s service) Ref() string         { return s.s.Service.Ref }
func (s service) ResourceRef() string { return s.s.Resources.Ref }
func (s service) Preferred() bool     { return s.s.Preferred }
func (s service) ID() string          { return s.s.ID }
func (s service) Description() string { return s.s.Description }

type credentials struct{ keyID, secret string }

func (c credentials) KeyIDEnvVar() string  { return c.keyID }
func (c credentials) SecretEnvVar() string { return c.secret }

func declaredAuthVariables(variables map[string]aot.ServerVariableSpec) map[string]aot.ServerVariableSpec {
	var declared map[string]aot.ServerVariableSpec
	for name, spec := range variables {
		if aot.NewServerVariableResolver(spec).Declared() {
			if declared == nil {
				declared = map[string]aot.ServerVariableSpec{}
			}
			declared[name] = spec
		}
	}
	return aot.CloneServerVariableSpecs(declared)
}
