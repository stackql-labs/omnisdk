package omnisdk

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"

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
	mu       sync.Mutex
	config   oauth2.Config
	state    string
	verifier string
}

// BeginOAuthLogin starts a host login using the original configuration.
//
// Deprecated: Use Auth.BeginOAuthLogin.
func BeginOAuthLogin(cfg OAuthLoginConfig) (*OAuthLogin, string, error) {
	auth := cfg.Auth
	auth.AuthorizationURL = orStr(cfg.AuthorizationURL, auth.AuthorizationURL)
	auth.AuthorizationURLEnvVar = orStr(cfg.AuthorizationURLEnvVar, auth.AuthorizationURLEnvVar)
	auth.TokenURLEnvVar = orStr(cfg.TokenURLEnvVar, auth.TokenURLEnvVar)
	auth.RedirectURI = orStr(cfg.RedirectURI, auth.RedirectURI)
	auth.RedirectURIEnvVar = orStr(cfg.RedirectURIEnvVar, auth.RedirectURIEnvVar)
	auth.ScopesEnvVar = orStr(cfg.ScopesEnvVar, auth.ScopesEnvVar)
	return auth.BeginOAuthLogin()
}

// BeginOAuthLogin returns a pending login and the URL the host should open.
func (a Auth) BeginOAuthLogin() (*OAuthLogin, string, error) {
	cfg := a.internal()
	resolveURL := func(label, inline, env string) (string, error) {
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
	authURL, err := resolveURL("authorization URL", cfg.AuthorizationURL, cfg.AuthorizationURLEnvVar)
	if err != nil {
		return nil, "", err
	}
	tokenURL, err := resolveURL("token URL", cfg.TokenURL, cfg.TokenURLEnvVar)
	if err != nil {
		return nil, "", err
	}
	redirectURI, err := resolveURL("redirect URI", cfg.RedirectURI, cfg.RedirectURIEnvVar)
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
	scopes := slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = strings.Fields(secret.Optional(secret.Env(cfg.ScopesEnvVar)))
	}
	for i, scope := range scopes {
		scopes[i], err = expandEnvReferences(scope)
		if err != nil {
			return nil, "", err
		}
	}
	login := &OAuthLogin{
		config: oauth2.Config{
			ClientID: clientID, ClientSecret: clientSecret,
			Endpoint:    oauth2.Endpoint{AuthURL: authURL, TokenURL: tokenURL},
			RedirectURL: redirectURI, Scopes: scopes,
		},
		state:    rand.Text(),
		verifier: oauth2.GenerateVerifier(),
	}
	return login, login.config.AuthCodeURL(login.state, oauth2.S256ChallengeOption(login.verifier)), nil
}

// Complete consumes the code and state from the host's registered callback.
func (l *OAuthLogin) Complete(ctx context.Context, callback url.Values) (*OAuthSession, error) {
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
	token, err := l.config.Exchange(ctx, callback.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, oauthSessionError(ctx, "omnisdk: OAuth code exchange failed")
	}
	return &OAuthSession{config: l.config, token: token}, nil
}

// OAuthSession holds OAuth tokens in memory for one host session.
type OAuthSession struct {
	mu     sync.Mutex
	config oauth2.Config
	token  *oauth2.Token
}

// Auth returns bearer credentials for an Omni operation, refreshing as needed.
func (s *OAuthSession) Auth(ctx context.Context) (Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == nil {
		return Auth{}, errors.New("omnisdk: OAuth session is closed")
	}
	token, err := s.config.TokenSource(ctx, s.token).Token()
	if err != nil {
		return Auth{}, oauthSessionError(ctx, "omnisdk: OAuth token refresh failed")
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
