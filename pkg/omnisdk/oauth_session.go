package omnisdk

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/secret"
	"golang.org/x/oauth2"
)

// OAuthLoginConfig carries the original host login configuration.
//
// Deprecated: Put the OAuth settings on Auth and use Auth.BeginOAuthLogin.
type OAuthLoginConfig struct {
	Auth
	AuthorizationURL       string `json:"authorization_url,omitempty"`
	AuthorizationURLEnvVar string `json:"authorization_url_env_var,omitempty"`
	TokenURLEnvVar         string `json:"token_url_env_var,omitempty"`
	RedirectURI            string `json:"redirect_uri,omitempty"`
	RedirectURIEnvVar      string `json:"redirect_uri_env_var,omitempty"`
	ScopesEnvVar           string `json:"scopes_env_var,omitempty"`
}

// OAuthLogin is a single pending browser authorization.
type OAuthLogin struct {
	owner           string
	mu              sync.Mutex
	config          oauth2.Config
	state           string
	verifier        string
	useNativeClient bool
}

// BeginOAuthLogin starts a host login using the original configuration.
//
// Deprecated: Use Auth.BeginOAuthLogin.
func BeginOAuthLogin(call ClientContext, cfg OAuthLoginConfig) (*OAuthLogin, string, error) {
	auth := cfg.Auth
	auth.AuthorizationURL = orStr(cfg.AuthorizationURL, auth.AuthorizationURL)
	auth.AuthorizationURLEnvVar = orStr(cfg.AuthorizationURLEnvVar, auth.AuthorizationURLEnvVar)
	auth.TokenURLEnvVar = orStr(cfg.TokenURLEnvVar, auth.TokenURLEnvVar)
	auth.RedirectURI = orStr(cfg.RedirectURI, auth.RedirectURI)
	auth.RedirectURIEnvVar = orStr(cfg.RedirectURIEnvVar, auth.RedirectURIEnvVar)
	auth.ScopesEnvVar = orStr(cfg.ScopesEnvVar, auth.ScopesEnvVar)
	return auth.BeginOAuthLogin(call)
}

// BeginOAuthLogin returns a pending login and the URL the host should open.
func (a Auth) BeginOAuthLogin(call ClientContext) (*OAuthLogin, string, error) {
	if err := validateCall(call); err != nil {
		return nil, "", err
	}
	cfg := a.internal()
	google := strings.EqualFold(a.Type, "google_sso")
	if google {
		if cfg.AuthorizationURL == "" && cfg.AuthorizationURLEnvVar == "" {
			cfg.AuthorizationURL = "https://accounts.google.com/o/oauth2/v2/auth"
		}
		if cfg.TokenURL == "" && cfg.TokenURLEnvVar == "" {
			cfg.TokenURL = "https://oauth2.googleapis.com/token"
		}
	}

	authURL, err := resolveOAuthURL("authorization URL", cfg.AuthorizationURL, cfg.AuthorizationURLEnvVar)
	if err != nil {
		return nil, "", err
	}
	tokenURL, err := resolveOAuthURL("token URL", cfg.TokenURL, cfg.TokenURLEnvVar)
	if err != nil {
		return nil, "", err
	}
	redirectURI, err := resolveOAuthURL("redirect URI", cfg.RedirectURI, cfg.RedirectURIEnvVar)
	if err != nil {
		return nil, "", err
	}
	clientID, err := secret.Require("OAuth client ID", secret.Literal(cfg.ClientID), secret.Env(cfg.ClientIDEnvVar)).Resolve()
	if err != nil {
		return nil, "", err
	}
	clientID, err = expandEnvReferences(clientID)
	if err != nil {
		return nil, "", err
	}
	clientSecret, err := expandEnvReferences(secret.Optional(secret.Literal(cfg.ClientSecret), secret.Env(cfg.ClientSecretEnvVar)))
	if err != nil {
		return nil, "", err
	}
	scopes, err := a.loginScopes()
	if err != nil {
		return nil, "", err
	}
	if google && len(scopes) == 0 {
		scopes = []string{"https://www.googleapis.com/auth/cloud-platform"}
	}

	login := &OAuthLogin{owner: identityKey(call.Scope()),
		config: oauth2.Config{
			ClientID: clientID, ClientSecret: clientSecret,
			Endpoint:    oauth2.Endpoint{AuthURL: authURL, TokenURL: tokenURL},
			RedirectURL: redirectURI, Scopes: scopes,
		},
		state:           rand.Text(),
		verifier:        oauth2.GenerateVerifier(),
		useNativeClient: google,
	}
	options := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(login.verifier)}
	if google {
		login.config.Endpoint.AuthStyle = oauth2.AuthStyleInParams
		options = append(options, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"))
	}
	return login, login.config.AuthCodeURL(login.state, options...), nil
}

// Complete consumes the code and state from the host's registered callback.
func (l *OAuthLogin) Complete(call ClientContext, callback url.Values) (*OAuthSession, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return nil, entryErr
	}
	if l.owner != "" && l.owner != identityKey(call.Scope()) {
		return nil, facade.ErrAccessDenied
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == "" || len(callback["state"]) != 1 ||
		subtle.ConstantTimeCompare([]byte(callback.Get("state")), []byte(l.state)) != 1 {
		return nil, errors.New("omnisdk: invalid or consumed OAuth login state")
	}
	verifier := l.verifier
	l.state, l.verifier = "", ""
	if callback.Has("error") || len(callback["code"]) != 1 || callback.Get("code") == "" {
		return nil, errors.New("omnisdk: OAuth authorization did not return a code")
	}
	if err := requestpolicy.CheckDestination(ctx, l.config.Endpoint.TokenURL); err != nil {
		return nil, err
	}
	if l.useNativeClient || requestpolicy.HasCredentialDestinations(ctx) {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, nativeOAuthHTTPClient(ctx))
	}
	token, err := l.config.Exchange(ctx, callback.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, oauthSessionError(ctx, "omnisdk: OAuth code exchange failed")
	}
	return &OAuthSession{owner: identityKey(call.Scope()), config: l.config, token: token, useNativeClient: l.useNativeClient}, nil
}

// OAuthSession holds OAuth tokens in memory for one host session.
type OAuthSession struct {
	owner           string
	mu              sync.Mutex
	config          oauth2.Config
	token           *oauth2.Token
	useNativeClient bool
}

// Auth returns bearer credentials for an Omni operation, refreshing as needed.
func (s *OAuthSession) Auth(call ClientContext) (Auth, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return Auth{}, entryErr
	}
	if s.owner != "" && s.owner != identityKey(call.Scope()) {
		return Auth{}, facade.ErrAccessDenied
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == nil {
		return Auth{}, errors.New("omnisdk: OAuth session is closed")
	}
	if !s.token.Valid() {
		if err := requestpolicy.CheckDestination(ctx, s.config.Endpoint.TokenURL); err != nil {
			return Auth{}, err
		}
	}
	if s.useNativeClient || requestpolicy.HasCredentialDestinations(ctx) {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, nativeOAuthHTTPClient(ctx))
	}
	token, err := s.config.TokenSource(ctx, s.token).Token()
	if err != nil {
		return Auth{}, oauthSessionError(ctx, "omnisdk: OAuth token refresh failed; run AUTH again")
	}
	s.token = token
	return Auth{Type: "bearer", Credentials: token.AccessToken}, nil
}

// Close discards credentials held by the session.
func (s *OAuthSession) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = nil
	s.config = oauth2.Config{}
}

func oauthSessionError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Provider error bodies can contain credentials.
	return errors.New(message)
}

func resolveOAuthURL(label, inline, env string) (string, error) {
	raw, err := secret.Require(label, secret.Literal(inline), secret.Env(env)).Resolve()
	if err != nil {
		return "", err
	}
	expanded, err := expandEnv(raw)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(expanded)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("omnisdk: invalid OAuth " + label)
	}
	ip := net.ParseIP(parsed.Hostname())
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || ip.IsLoopback())) {
		return "", errors.New("omnisdk: OAuth " + label + " requires HTTPS or loopback HTTP")
	}
	return expanded, nil
}

func (a Auth) loginScopes() ([]string, error) {
	var err error
	scopes := slices.Clone(a.Scopes)
	if len(scopes) == 0 {
		scopes = strings.Fields(secret.Optional(secret.Env(a.ScopesEnvVar)))
	}
	for i, scope := range scopes {
		scopes[i], err = expandEnvReferences(scope)
		if err != nil {
			return nil, err
		}
	}
	return scopes, nil
}

// nativeOAuthHTTPClient applies the host transport and blocks credential-bearing redirects.
func nativeOAuthHTTPClient(ctx context.Context) *http.Client {
	fallback, _ := ctx.Value(oauth2.HTTPClient).(*http.Client)
	if fallback == nil {
		fallback = http.DefaultClient
	}
	client := *httpx.ClientFrom(ctx, fallback)
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = oauthLoginTransport{transport}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

type oauthLoginTransport struct{ base http.RoundTripper }

func (t oauthLoginTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := facade.CheckTransport(request.Context(), "transport/http/"+request.URL.Host, request.Method); err != nil {
		return nil, err
	}
	return httpx.AdmittedTransport(t.base).RoundTrip(request)
}
