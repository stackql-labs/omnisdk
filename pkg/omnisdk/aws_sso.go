package omnisdk

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"

	"github.com/stackql-labs/omnisdk/internal/system_g/auth"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/sdk"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// AWSIdentityCenter configures optional endpoint overrides for the selected AWS profile.
type AWSIdentityCenter struct {
	OIDCEndpoint   string `json:"oidc_endpoint,omitempty" yaml:"oidc_endpoint,omitempty"`
	PortalEndpoint string `json:"portal_endpoint,omitempty" yaml:"portal_endpoint,omitempty"`
}

// AWSDeviceLogin holds a single pending Identity Center login.
type AWSDeviceLogin struct {
	owner   string
	pending *auth.AWSDeviceLogin
}

// DevicePrompt contains the user-facing instructions for an explicit login.
type DevicePrompt = auth.AWSDevicePrompt

// AWSSSOSession holds AWS Identity Center tokens and role credentials in memory.
type AWSSSOSession struct {
	session *auth.AWSSSOSession
}

// Complete waits for the user to approve the device authorization.
func (l *AWSDeviceLogin) Complete(call ClientContext) (*AWSSSOSession, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return nil, entryErr
	}
	if l.owner != "" && l.owner != identityKey(call.Scope()) {
		return nil, facade.ErrAccessDenied
	}

	if l.pending == nil {
		return nil, errors.New("AWS Identity Center device login has not been started")
	}
	session, err := l.pending.Complete(ctx)
	if err != nil {
		return nil, err
	}
	return &AWSSSOSession{session: session}, nil
}

// Close discards the tokens and role credentials associated with this login.
func (s *AWSSSOSession) Close() {
	if s.session != nil {
		s.session.Close()
	}
}

// ErrAWSSignInRequired indicates that the selected profile needs interactive login.
var ErrAWSSignInRequired = auth.ErrAWSSignInRequired

// BeginAWSDeviceLogin starts a login for the selected shared-config profile.
// The caller displays the prompt and calls Complete to obtain its in-memory session.
func (a Auth) BeginAWSDeviceLogin(call ClientContext) (*AWSDeviceLogin, DevicePrompt, error) {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return nil, DevicePrompt{}, entryErr
	}

	p, err := auth.AWSLoginProfile(ctx, orStr(a.Profile, os.Getenv("AWS_PROFILE")))
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	pending, prompt, err := auth.BeginAWSDeviceLogin(ctx, *p, a.ssoEndpoints(), a.AWSSSOCacheDir)
	if err != nil {
		return nil, DevicePrompt{}, err
	}
	return &AWSDeviceLogin{owner: identityKey(call.Scope()), pending: pending}, prompt, nil
}

func (a Auth) ssoEndpoints() auth.AWSSSOEndpoints {
	if a.AWSIdentityCenter == nil {
		return auth.AWSSSOEndpoints{}
	}
	return auth.AWSSSOEndpoints{OIDC: a.AWSIdentityCenter.OIDCEndpoint, Portal: a.AWSIdentityCenter.PortalEndpoint}
}

// RevokeAWSSSO removes the saved login for the selected Identity Center session.
func (a Auth) RevokeAWSSSO(call ClientContext) error {
	ctx, entryErr := executionCall(call)
	if entryErr != nil {
		return entryErr
	}

	p, err := auth.AWSLoginProfile(ctx, orStr(a.Profile, os.Getenv("AWS_PROFILE")))
	if err != nil {
		return err
	}
	return auth.RevokeCachedAWSSSO(ctx, *p, a.ssoEndpoints(), a.AWSSSOCacheDir)
}

func (a Auth) ssoCredentials(profile auth.AWSSSOProfile, args Args) (sdk.Credentials, error) {
	if a.AWSSSOSession != nil && a.AWSSSOSession.session != nil {
		source, err := a.AWSSSOSession.session.Source(profile, a.ssoEndpoints())
		if err == nil || a.AWSSSOCacheDir == "" || !errors.Is(err, ErrAWSSignInRequired) {
			return sdk.Credentials{Source: source}, err
		}
	}
	if a.AWSSSOCacheDir == "" {
		return sdk.Credentials{}, ErrAWSSignInRequired
	}
	endpoints := a.ssoEndpoints()
	create := func() (facade.AWSCredentialSource, error) {
		return auth.CachedAWSSSOSource(profile, endpoints, a.AWSSSOCacheDir)
	}
	if args.awsRoleSources == nil {
		source, err := create()
		return sdk.Credentials{Source: source}, err
	}
	raw, _ := json.Marshal([]any{profile, endpoints, a.AWSSSOCacheDir})
	source, err := args.awsRoleSources.Source("aws-sso/"+args.awsCredentialScope, sha256.Sum256(raw), create)
	return sdk.Credentials{Source: source}, err
}
