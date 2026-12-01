package omnisdk

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/awssts"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/sdk"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/federation"
	"github.com/stackql-labs/omnisdk/internal/system_g/secret"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
)

// FederationConfig describes a workload assertion source and its destination credential exchange.
type FederationConfig struct {
	Source          string `json:"source" yaml:"source"`
	Target          string `json:"target" yaml:"target"`
	Audience        string `json:"audience,omitempty" yaml:"audience,omitempty"`
	TokenEnvVar     string `json:"token_env_var,omitempty" yaml:"token_env_var,omitempty"`
	TokenFile       string `json:"token_file,omitempty" yaml:"token_file,omitempty"`
	TokenFileEnvVar string `json:"token_file_env_var,omitempty" yaml:"token_file_env_var,omitempty"`

	// Issuer credentials are for the client_credentials assertion source (including Keycloak).
	IssuerTokenURL           string `json:"issuer_token_url,omitempty" yaml:"issuer_token_url,omitempty"`
	IssuerClientIDEnvVar     string `json:"issuer_client_id_env_var,omitempty" yaml:"issuer_client_id_env_var,omitempty"`
	IssuerClientSecretEnvVar string `json:"issuer_client_secret_env_var,omitempty" yaml:"issuer_client_secret_env_var,omitempty"`
	IssuerScope              string `json:"issuer_scope,omitempty" yaml:"issuer_scope,omitempty"`

	ExchangeURL          string `json:"exchange_url,omitempty" yaml:"exchange_url,omitempty"`
	RoleARN              string `json:"role_arn,omitempty" yaml:"role_arn,omitempty"`
	RoleARNEnvVar        string `json:"role_arn_env_var,omitempty" yaml:"role_arn_env_var,omitempty"`
	Region               string `json:"region,omitempty" yaml:"region,omitempty"`
	SessionName          string `json:"session_name,omitempty" yaml:"session_name,omitempty"`
	GoogleAudience       string `json:"google_audience,omitempty" yaml:"google_audience,omitempty"`
	GoogleServiceAccount string `json:"google_service_account,omitempty" yaml:"google_service_account,omitempty"`
}

func (c FederationConfig) assertion() (federation.Assertion, error) {
	switch c.Source {
	case "github":
		if c.Audience == "" {
			return nil, fmt.Errorf("GitHub federation requires an explicit audience")
		}
		return federation.GitHub(c.Audience), nil
	case "bitbucket":
		return federation.Environment(orStr(c.TokenEnvVar, "BITBUCKET_STEP_OIDC_TOKEN")), nil
	case "gitlab", "env":
		if c.TokenEnvVar == "" {
			return nil, fmt.Errorf("federation source %s requires token_env_var", c.Source)
		}
		return federation.Environment(c.TokenEnvVar), nil
	case "kubernetes", "file":
		path := orStr(c.TokenFile, os.Getenv(c.TokenFileEnvVar))
		if path == "" {
			return nil, fmt.Errorf("federation source %s requires a projected token file", c.Source)
		}
		return federation.File(path), nil
	case "keycloak", "client_credentials":
		endpoint, err := expandEnv(c.IssuerTokenURL)
		if err != nil {
			return nil, err
		}
		if _, err := federation.Endpoint(endpoint); err != nil {
			return nil, err
		}
		id, err := secret.Require("issuer client ID", secret.Env(c.IssuerClientIDEnvVar)).Resolve()
		if err != nil {
			return nil, err
		}
		password, err := secret.Require("issuer client secret", secret.Env(c.IssuerClientSecretEnvVar)).Resolve()
		if err != nil {
			return nil, err
		}
		return federation.ClientCredentials(endpoint, id, password, c.IssuerScope), nil
	default:
		return nil, fmt.Errorf("unknown workload assertion source %q", c.Source)
	}
}

func federationOption(args Args, scheme aot.Scheme) (docx.Option, error) {
	auth := authOf(args)
	config := *auth.Federation
	assertion, err := config.assertion()
	if err != nil {
		return nil, err
	}
	if config.ExchangeURL != "" {
		if _, err := federation.Endpoint(config.ExchangeURL); err != nil {
			return nil, err
		}
	}
	if config.Target == "aws" {
		if scheme != aot.SchemeAWSSigV4 {
			return nil, fmt.Errorf("AWS federation requires a SigV4 provider")
		}
		role := awssts.Config{
			RoleARN: orStr(config.RoleARN, os.Getenv(config.RoleARNEnvVar)),
			Region:  config.Region, SessionName: orStr(config.SessionName, "omnisdk"),
			Endpoint: config.ExchangeURL,
		}
		source, err := federatedAWS(args, config, role, assertion)
		if err != nil {
			return nil, err
		}
		return docx.WithAWSCredentials(sdk.Credentials{Source: source}), nil
	}
	if scheme == aot.SchemeAWSSigV4 {
		return nil, fmt.Errorf("SigV4 provider requires AWS federation credentials")
	}
	return federatedBearer(auth, config, assertion)
}

func federatedAWS(args Args, config FederationConfig, role awssts.Config, assertion federation.Assertion) (facade.AWSCredentialSource, error) {
	if args.awsRoleSources == nil {
		return awssts.NewWebIdentity(role, assertion)
	}
	raw, err := json.Marshal(struct {
		Federation FederationConfig
		Role       awssts.Config
	}{config, role})
	if err != nil {
		return nil, err
	}
	return args.awsRoleSources.Source("federation/"+args.awsCredentialScope, sha256.Sum256(raw), func() (facade.AWSCredentialSource, error) {
		return awssts.NewWebIdentity(role, assertion)
	})
}

func federatedBearer(auth Auth, config FederationConfig, assertion federation.Assertion) (docx.Option, error) {
	var bearer *federation.Bearer
	switch config.Target {
	case "gcp":
		if config.GoogleAudience == "" {
			return nil, fmt.Errorf("Google federation requires google_audience")
		}
		scopes := slices.Clone(auth.Scopes)
		if len(scopes) == 0 {
			scopes = []string{"https://www.googleapis.com/auth/cloud-platform"}
		}
		fields := url.Values{
			"grant_type":           {"urn:ietf:params:oauth:grant-type:token-exchange"},
			"subject_token_type":   {"urn:ietf:params:oauth:token-type:jwt"},
			"requested_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
			"audience":             {config.GoogleAudience}, "scope": {strings.Join(scopes, " ")},
		}
		impersonate := ""
		if config.GoogleServiceAccount != "" {
			impersonate = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" +
				url.PathEscape(config.GoogleServiceAccount) + ":generateAccessToken"
		}
		bearer = federation.NewBearer(assertion, orStr(config.ExchangeURL, "https://sts.googleapis.com/v1/token"),
			fields, "subject_token", impersonate, scopes)
	case "entra":
		id, err := secret.Require("Entra client ID", secret.Literal(auth.ClientID), secret.Env(auth.ClientIDEnvVar)).Resolve()
		if err != nil {
			return nil, err
		}
		endpoint := config.ExchangeURL
		if endpoint == "" {
			tenant := orStr(auth.Tenant, os.Getenv(auth.TenantEnvVar))
			if tenant == "" {
				return nil, fmt.Errorf("Entra federation requires a tenant or exchange_url")
			}
			endpoint = "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
		}
		scopes := strings.Join(auth.Scopes, " ")
		fields := url.Values{
			"grant_type": {"client_credentials"}, "client_id": {id},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
			"scope":                 {orStr(scopes, azureManagementResource+".default")},
		}
		bearer = federation.NewBearer(assertion, endpoint, fields, "client_assertion", "", nil)
	default:
		return nil, fmt.Errorf("unknown federation target %q", config.Target)
	}
	return docx.WithRequestTransform(bearer), nil
}
