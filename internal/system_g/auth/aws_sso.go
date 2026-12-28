package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

var ErrAWSSignInRequired = errors.New("AWS IAM Identity Center sign-in required; run AUTH LOGIN aws INTERACTIVE with the selected SSO profile")

const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

type AWSSSOProfile struct {
	Session, Region, StartURL, Account, Role string
	Scopes                                   []string
}

var ssoRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$`)
var ssoAccount = regexp.MustCompile(`^[0-9]{12}$`)

func (p AWSSSOProfile) validate() error {
	if !ssoRegion.MatchString(p.Region) {
		return errors.New("sso-session requires a valid sso_region")
	}
	u, err := url.Parse(p.StartURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("sso-session requires a valid HTTPS sso_start_url")
	}
	if !ssoAccount.MatchString(p.Account) || p.Role == "" {
		return errors.New("SSO profile requires a 12-digit sso_account_id and sso_role_name")
	}
	return nil
}

func (p AWSSSOProfile) scopes() []string {
	if len(p.Scopes) == 0 {
		return []string{"sso:account:access"}
	}
	return p.Scopes
}

type AWSDevicePrompt struct {
	VerificationURI, VerificationURIComplete, UserCode string
	ExpiresAt                                          time.Time
}

type AWSSSOEndpoints struct {
	OIDC, Portal string
}

type ssoRegistration struct {
	ClientID              string
	ClientSecret          string
	ClientSecretExpiresAt int64
}

type ssoToken struct {
	AccessToken, RefreshToken string
	ExpiresIn                 int64
}

type ssoDevice struct {
	DeviceCode, UserCode, VerificationURI, VerificationURIComplete string
	ExpiresIn, Interval                                            int64
}

type AWSSSOSession struct {
	cache        *ssoCache
	profile      AWSSSOProfile
	endpoints    AWSSSOEndpoints
	now          func() time.Time
	lock         chan struct{}
	registration ssoRegistration
	token        ssoToken
	tokenExpiry  time.Time
	roles        map[[2]string]facade.AWSCredentials
}

type AWSDeviceLogin struct {
	session   *AWSSSOSession
	device    ssoDevice
	expiresAt time.Time
	used      atomic.Bool
	wait      func(context.Context, time.Duration) error
}

func BeginAWSDeviceLogin(ctx context.Context, profile AWSSSOProfile, endpoints AWSSSOEndpoints, cacheDir string) (*AWSDeviceLogin, AWSDevicePrompt, error) {
	if err := profile.validate(); err != nil {
		return nil, AWSDevicePrompt{}, err
	}
	resolved, err := resolveSSOEndpoints(profile.Region, endpoints)
	if err != nil {
		return nil, AWSDevicePrompt{}, err
	}
	s := newSSOSession(profile, resolved, cacheDir)
	if err := s.post(ctx, "/client/register", map[string]any{
		"clientName": "omnisdk", "clientType": "public", "scopes": profile.scopes(),
		"grantTypes": []string{deviceGrant, "refresh_token"},
	}, &s.registration); err != nil {
		return nil, AWSDevicePrompt{}, err
	}
	if s.registration.ClientID == "" || s.registration.ClientSecret == "" || !s.registrationValid() {
		return nil, AWSDevicePrompt{}, errors.New("AWS Identity Center returned an invalid client registration")
	}
	var device ssoDevice
	if err := s.post(ctx, "/device_authorization", map[string]string{
		"clientId": s.registration.ClientID, "clientSecret": s.registration.ClientSecret, "startUrl": profile.StartURL,
	}, &device); err != nil {
		return nil, AWSDevicePrompt{}, err
	}
	if device.DeviceCode == "" || device.UserCode == "" || !isWebURL(device.VerificationURI, false) ||
		(device.VerificationURIComplete != "" && !isWebURL(device.VerificationURIComplete, false)) || !validSSOSeconds(device.ExpiresIn) {
		return nil, AWSDevicePrompt{}, errors.New("AWS Identity Center returned an invalid device authorization")
	}
	expires := s.now().Add(time.Duration(device.ExpiresIn) * time.Second)
	l := &AWSDeviceLogin{session: s, device: device, expiresAt: expires, wait: waitSSOPoll}
	return l, AWSDevicePrompt{device.VerificationURI, device.VerificationURIComplete, device.UserCode, expires}, nil
}

func (l *AWSDeviceLogin) Complete(ctx context.Context) (*AWSSSOSession, error) {
	if !l.used.CompareAndSwap(false, true) {
		return nil, errors.New("AWS Identity Center device login already used")
	}
	s := l.session
	device := l.device
	l.session, l.device = nil, ssoDevice{}
	interval := 5 * time.Second
	if validSSOSeconds(device.Interval) {
		interval = time.Duration(device.Interval) * time.Second
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := l.expiresAt.Sub(s.now())
		if remaining <= 0 {
			return nil, ssoExpired
		}
		if err := l.wait(ctx, min(interval, remaining)); err != nil {
			return nil, err
		}
		remaining = l.expiresAt.Sub(s.now())
		if remaining <= 0 {
			return nil, ssoExpired
		}
		pollCtx, cancel := context.WithTimeout(ctx, remaining)
		err := s.exchange(pollCtx, deviceGrant, "deviceCode", device.DeviceCode)
		cancel()
		switch err {
		case nil:
			if s.cache != nil {
				if err := s.cache.locked(ctx, true, func(root *os.Root) error {
					return s.cache.write(root, s.cacheRecord())
				}); err != nil {
					return nil, err
				}
			}
			return s, nil
		case ssoPending:
		case ssoSlowDown:
			interval += 5 * time.Second
		default:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !s.now().Before(l.expiresAt) {
				return nil, ssoExpired
			}
			return nil, err
		}
	}
}

func waitSSOPoll(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *AWSSSOSession) registrationValid() bool {
	return s.now().Before(time.Unix(s.registration.ClientSecretExpiresAt, 0))
}

func (s *AWSSSOSession) exchange(ctx context.Context, grant, field, value string) error {
	var token ssoToken
	err := s.post(ctx, "/token", map[string]string{
		"clientId": s.registration.ClientID, "clientSecret": s.registration.ClientSecret,
		"grantType": grant, field: value,
	}, &token)
	if err != nil {
		return err
	}
	if token.AccessToken == "" || !validSSOSeconds(token.ExpiresIn) {
		return errors.New("AWS Identity Center returned an invalid access token")
	}
	if token.RefreshToken == "" {
		token.RefreshToken = s.token.RefreshToken
	}
	s.token, s.tokenExpiry = token, s.now().Add(time.Duration(token.ExpiresIn)*time.Second)
	return nil
}

func (s *AWSSSOSession) Source(p AWSSSOProfile, overrides AWSSSOEndpoints) (facade.AWSCredentialSource, error) {
	endpoints, err := resolveSSOEndpoints(p.Region, overrides)
	if err != nil {
		return nil, err
	}
	if p.Session != s.profile.Session || p.Region != s.profile.Region || p.StartURL != s.profile.StartURL ||
		!slices.Equal(p.scopes(), s.profile.scopes()) || endpoints != s.endpoints {
		return nil, ErrAWSSignInRequired
	}
	return ssoRoleSource{s, p.Account, p.Role}, nil
}

type ssoRoleSource struct {
	session       *AWSSSOSession
	account, role string
}

func (r ssoRoleSource) Retrieve(ctx context.Context) (facade.AWSCredentials, error) {
	s := r.session
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return facade.AWSCredentials{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return facade.AWSCredentials{}, err
	}
	key := [2]string{r.account, r.role}
	if s.cache != nil {
		if err := s.loadCachedToken(ctx, key); err != nil {
			return facade.AWSCredentials{}, err
		}
	}
	if s.token.AccessToken == "" {
		return facade.AWSCredentials{}, ErrAWSSignInRequired
	}
	if c := s.roles[key]; s.now().Add(time.Minute).Before(c.Expiration) {
		return c, nil
	}
	if !s.now().Before(s.tokenExpiry) {
		if err := s.refreshToken(ctx); err != nil {
			return facade.AWSCredentials{}, err
		}
	}
	params := url.Values{"account_id": {r.account}, "role_name": {r.role}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoints.Portal+"/federation/credentials?"+params.Encode(), nil)
	if err != nil {
		return facade.AWSCredentials{}, errors.New("invalid AWS Identity Center portal request")
	}
	req.Header.Set("x-amz-sso_bearer_token", s.token.AccessToken)
	var result struct {
		RoleCredentials struct {
			AccessKeyID, SecretAccessKey, SessionToken string
			Expiration                                 int64
		}
	}
	if err := s.do(req, &result); err != nil {
		if err == ssoInvalidGrant {
			return facade.AWSCredentials{}, ErrAWSSignInRequired
		}
		return facade.AWSCredentials{}, err
	}
	role := result.RoleCredentials
	c := facade.AWSCredentials{AccessKeyID: role.AccessKeyID, SecretAccessKey: role.SecretAccessKey,
		SessionToken: role.SessionToken, Expiration: time.UnixMilli(role.Expiration)}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" || c.SessionToken == "" || !s.now().Before(c.Expiration) {
		return facade.AWSCredentials{}, errors.New("AWS Identity Center returned invalid role credentials")
	}
	s.roles[key] = c
	return c, nil
}

func (s *AWSSSOSession) refreshToken(ctx context.Context) error {
	if s.token.RefreshToken == "" || !s.registrationValid() {
		return ErrAWSSignInRequired
	}
	err := s.exchange(ctx, "refresh_token", "refreshToken", s.token.RefreshToken)
	if err == ssoInvalidGrant || err == ssoDenied || err == ssoExpired || err == ssoInvalidClient {
		s.token = ssoToken{}
		return ErrAWSSignInRequired
	}
	return err
}

func (s *AWSSSOSession) Close() {
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	s.registration, s.token = ssoRegistration{}, ssoToken{}
	clear(s.roles)
}

func resolveSSOEndpoints(region string, overrides AWSSSOEndpoints) (AWSSSOEndpoints, error) {
	suffix := "amazonaws.com"
	if strings.HasPrefix(region, "cn-") {
		suffix += ".cn"
	}
	if overrides.OIDC == "" {
		overrides.OIDC = "https://oidc." + region + "." + suffix
	}
	if overrides.Portal == "" {
		overrides.Portal = "https://portal.sso." + region + "." + suffix
	}
	if !isWebURL(overrides.OIDC, true) || !isWebURL(overrides.Portal, true) {
		return AWSSSOEndpoints{}, errors.New("AWS Identity Center endpoints require HTTPS or loopback HTTP")
	}
	return AWSSSOEndpoints{strings.TrimRight(overrides.OIDC, "/"), strings.TrimRight(overrides.Portal, "/")}, nil
}

func validSSOSeconds(seconds int64) bool {
	return seconds > 0 && seconds <= int64((1<<63-1)/time.Second)
}

var (
	ssoPending       = errors.New("AWS Identity Center authorization pending")
	ssoSlowDown      = errors.New("AWS Identity Center requested slower polling")
	ssoDenied        = errors.New("AWS Identity Center access denied")
	ssoExpired       = errors.New("AWS Identity Center device authorization expired")
	ssoInvalidGrant  = errors.New("AWS Identity Center grant is invalid")
	ssoInvalidClient = errors.New("AWS Identity Center client registration is invalid")
)

func (s *AWSSSOSession) post(ctx context.Context, path string, payload any, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return errors.New("invalid AWS Identity Center request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoints.OIDC+path, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid AWS Identity Center request")
	}
	req.Header.Set("Content-Type", "application/json")
	return s.do(req, result)
}

func (s *AWSSSOSession) do(req *http.Request, result any) error {
	ctx := req.Context()
	if err := requestpolicy.CheckDestination(ctx, req.URL.String()); err != nil {
		return err
	}
	if err := facade.CheckTransport(ctx, "transport/http/"+req.URL.Host, req.Method); err != nil {
		return err
	}
	client := *httpx.ClientFrom(ctx, http.DefaultClient)
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	client.Transport = httpx.AdmittedTransport(client.Transport)
	res, err := client.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return req.Context().Err()
		}
		return errors.New("AWS Identity Center request failed")
	}
	defer res.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if decoder.Decode(result) != nil {
			return errors.New("AWS Identity Center returned an invalid response")
		}
		return nil
	}
	if req.Method == http.MethodGet {
		if res.StatusCode == http.StatusUnauthorized {
			return ssoInvalidGrant
		}
		return errors.New("AWS Identity Center could not get credentials for the configured account and role")
	}
	var failure struct{ Error string }
	_ = decoder.Decode(&failure)
	switch failure.Error {
	case "authorization_pending":
		return ssoPending
	case "slow_down":
		return ssoSlowDown
	case "access_denied":
		return ssoDenied
	case "expired_token":
		return ssoExpired
	case "invalid_grant":
		return ssoInvalidGrant
	case "invalid_client", "invalid_client_metadata", "unauthorized_client":
		return ssoInvalidClient
	default:
		return errors.New("AWS Identity Center rejected the OIDC request")
	}
}

func isWebURL(raw string, endpoint bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if endpoint && (u.RawQuery != "" || u.ForceQuery) {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" &&
		(u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))
}
