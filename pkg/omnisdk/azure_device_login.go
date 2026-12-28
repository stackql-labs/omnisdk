package omnisdk

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/secret"
	"golang.org/x/oauth2"
)

// AzureDeviceCode configures an optional Entra device authorization endpoint override.
type AzureDeviceCode struct {
	DeviceAuthorizationURL string `json:"device_authorization_url,omitempty" yaml:"device_authorization_url,omitempty"`
}

// AzureDeviceLogin holds a single pending Entra login.
type AzureDeviceLogin struct {
	owner  string
	mu     sync.Mutex
	config oauth2.Config
	device *oauth2.DeviceAuthResponse
}

var azureTenantSegment = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)

// BeginAzureDeviceLogin starts public-client authorization for the requested scopes.
// If omitted, the scope targets Azure Resource Manager.
func (a Auth) BeginAzureDeviceLogin(call ClientContext) (*AzureDeviceLogin, DevicePrompt, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return nil, DevicePrompt{}, entryErr
	}

	clientID, err := secret.Require("Azure public client ID", secret.Literal(a.ClientID), secret.Env(orStr(a.ClientIDEnvVar, "AZURE_CLIENT_ID"))).Resolve()
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	clientID, err = expandEnvReferences(clientID)
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	tenant := secret.Optional(secret.Literal(a.Tenant), secret.Env(orStr(a.TenantEnvVar, "AZURE_TENANT_ID")))
	tenant, err = expandEnvReferences(orStr(tenant, "organizations"))
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	if !azureTenantSegment.MatchString(tenant) {
		return nil, DevicePrompt{}, errors.New("omnisdk: invalid Azure tenant")
	}
	base := "https://login.microsoftonline.com/" + tenant + "/oauth2/v2.0"
	deviceURL := base + "/devicecode"
	if a.AzureDeviceCode != nil {
		deviceURL = orStr(a.AzureDeviceCode.DeviceAuthorizationURL, deviceURL)
	}
	tokenURL := a.TokenURL
	if tokenURL == "" && a.TokenURLEnvVar == "" {
		tokenURL = base + "/token"
	}
	tokenURL, err = resolveOAuthURL("token URL", tokenURL, a.TokenURLEnvVar)
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	deviceURL, err = resolveOAuthURL("device authorization URL", deviceURL, "")
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	scopes, err := a.loginScopes()
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	if len(scopes) == 0 {
		scopes = []string{azureManagementResource + ".default"}
	}
	if !slices.Contains(scopes, "offline_access") {
		scopes = append(scopes, "offline_access")
	}
	config := oauth2.Config{ClientID: clientID, Scopes: scopes,
		Endpoint: oauth2.Endpoint{DeviceAuthURL: deviceURL, TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInParams}}
	if err := requestpolicy.CheckDestination(ctx, deviceURL); err != nil {
		return nil, DevicePrompt{}, err
	}
	form := url.Values{"client_id": {clientID}, "scope": {strings.Join(scopes, " ")}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, DevicePrompt{}, errors.New("omnisdk: invalid Azure device authorization request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := nativeOAuthHTTPClient(ctx).Do(req)
	if err != nil {
		return nil, DevicePrompt{}, oauthSessionError(ctx, "omnisdk: Azure device authorization failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, DevicePrompt{}, errors.New("omnisdk: Azure rejected device authorization")
	}
	var device oauth2.DeviceAuthResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&device); err != nil ||
		device.DeviceCode == "" || device.UserCode == "" || !time.Now().Before(device.Expiry) ||
		device.Interval < 0 || device.Interval > int64(time.Hour/time.Second) {
		return nil, DevicePrompt{}, errors.New("omnisdk: invalid Azure device authorization response")
	}
	if _, err := resolveOAuthURL("verification URL", device.VerificationURI, ""); err != nil {
		return nil, DevicePrompt{}, err
	}
	login := &AzureDeviceLogin{owner: identityKey(call.Scope()), config: config, device: &device}
	return login, DevicePrompt{VerificationURI: device.VerificationURI, UserCode: device.UserCode, ExpiresAt: device.Expiry}, nil
}

// Complete waits for the device sign-in and returns the in-memory OAuth session.
func (l *AzureDeviceLogin) Complete(call ClientContext) (*OAuthSession, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return nil, entryErr
	}
	if l.owner != "" && l.owner != identityKey(call.Scope()) {
		return nil, facade.ErrAccessDenied
	}

	l.mu.Lock()
	device := l.device
	l.device = nil
	l.mu.Unlock()
	if device == nil {
		return nil, errors.New("omnisdk: Azure device login already used")
	}
	if err := requestpolicy.CheckDestination(ctx, l.config.Endpoint.TokenURL); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, nativeOAuthHTTPClient(ctx))
	token, err := l.config.DeviceAccessToken(ctx, device)
	if err != nil {
		return nil, oauthSessionError(ctx, "omnisdk: Azure device sign-in failed or expired")
	}
	return &OAuthSession{owner: identityKey(call.Scope()), config: l.config, token: token, useNativeClient: true}, nil
}
