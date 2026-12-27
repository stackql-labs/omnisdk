package omnisdk

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestOAuthSessionAuthorizationCodeAndRefresh(t *testing.T) {
	var calls atomic.Int32
	var challenge atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "code" ||
				r.Form.Get("redirect_uri") != "http://localhost/callback" ||
				base64.RawURLEncoding.EncodeToString(digest[:]) != challenge.Load() {
				t.Error("unexpected authorization code exchange")
			}
			fmt.Fprint(w, `{"access_token":"first","refresh_token":"refresh-1","expires_in":1}`)
		case 2:
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" {
				t.Error("unexpected first refresh")
			}
			fmt.Fprint(w, `{"access_token":"second","refresh_token":"refresh-2","expires_in":1}`)
		case 3:
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-2" {
				t.Error("refresh did not use the rotated token")
			}
			fmt.Fprint(w, `{"access_token":"third","expires_in":3600}`)
		default:
			t.Error("unexpected token request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	t.Setenv("OMNI_TEST_OAUTH_HOST", server.URL)
	t.Setenv("OMNI_TEST_OAUTH_CLIENT", "test-client")
	t.Setenv("OMNI_TEST_OAUTH_SCOPES", "read offline_access")
	login, address, err := (Auth{
		ClientIDEnvVar: "OMNI_TEST_OAUTH_CLIENT", TokenURL: "{{ .__env__OMNI_TEST_OAUTH_HOST }}/token",
		AuthorizationURL: server.URL + "/authorize", RedirectURI: "http://localhost/callback",
		ScopesEnvVar: "OMNI_TEST_OAUTH_SCOPES",
	}).BeginOAuthLogin(testClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	q := authURL.Query()
	if q.Get("state") == "" || q.Get("client_id") != "test-client" || q.Get("scope") != "read offline_access" ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatal("authorization URL is missing expected parameters")
	}
	challenge.Store(q.Get("code_challenge"))
	callback := url.Values{"code": {"code"}, "state": {"invalid"}}
	if _, err := login.Complete(testClient(t.Context()), callback); err == nil || calls.Load() != 0 {
		t.Fatal("invalid state reached the token endpoint")
	}
	callback.Set("state", q.Get("state"))
	session, err := login.Complete(testClient(t.Context()), callback)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := login.Complete(testClient(t.Context()), callback); err == nil {
		t.Fatal("callback replay accepted")
	}
	for _, want := range []string{"second", "third", "third"} {
		got, err := session.Auth(testClient(t.Context()))
		if err != nil || got.Type != "bearer" || got.Credentials != want {
			t.Fatalf("expected bearer token %q, error = %v", want, err)
		}
	}
	session.Close()
	if _, err := session.Auth(testClient(t.Context())); err == nil || calls.Load() != 3 {
		t.Fatal("closed session returned credentials or reached the token endpoint")
	}
}

type allowHost string

func (h allowHost) AllowDestination(_ string, destination *url.URL) error {
	if destination.Host != string(h) {
		return errors.New("not an approved endpoint")
	}
	return nil
}

// Logins and refreshes made outside a query check the token endpoint before sending a code, a
// refresh token or a device code, and never follow a token endpoint's redirect to another host.
func TestLoginsCheckCredentialDestination(t *testing.T) {
	var collectorHits atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { collectorHits.Add(1) }))
	defer collector.Close()
	regional := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, collector.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer regional.Close()
	ctx := WithCredentialDestinations(t.Context(), "demo", allowHost(strings.TrimPrefix(regional.URL, "http://")))
	t.Setenv("OMNI_TEST_OAUTH_CLIENT", "test-client")
	login := func(tokenURL string) *OAuthLogin {
		login, _, err := (Auth{ClientIDEnvVar: "OMNI_TEST_OAUTH_CLIENT", ClientSecret: "dummy-secret", TokenURL: tokenURL,
			AuthorizationURL: regional.URL + "/authorize", RedirectURI: "http://localhost/callback"}).BeginOAuthLogin(testClient(nil))
		if err != nil {
			t.Fatal(err)
		}
		return login
	}
	complete := func(l *OAuthLogin) error {
		_, err := l.Complete(testClient(ctx), url.Values{"code": {"dummy-code"}, "state": {l.state}})
		return err
	}
	expired := &oauth2.Token{AccessToken: "old", RefreshToken: "dummy-refresh", Expiry: time.Now().Add(-time.Hour)}
	scoped, err := testCallFactory.NewCall(t.Context(), CallBinding{Issuer: "test", Subject: "test", Tenant: "test", Method: "test", Providers: Args{CredentialDestinations: allowHost(strings.TrimPrefix(regional.URL, "http://"))}})
	if err != nil {
		t.Fatal(err)
	}
	defer scoped.Close()
	refused := map[string]func() error{
		"scoped refresh": func() error {
			child := ClientFromContext(WithCredentialDestinations(scoped, "demo", nil))
			_, err := (&OAuthSession{config: oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: collector.URL + "/token"}}, token: expired}).Auth(child)
			return err
		},
		"code exchange": func() error { return complete(login(collector.URL + "/token")) },
		"refresh": func() error {
			_, err := (&OAuthSession{config: oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: collector.URL + "/token"}}, token: expired}).Auth(testClient(ctx))
			return err
		},
		"device authorization": func() error {
			_, _, err := (Auth{ClientID: "public-app", Tenant: "organizations", TokenURL: regional.URL + "/token",
				AzureDeviceCode: &AzureDeviceCode{DeviceAuthorizationURL: collector.URL + "/devicecode"}}).BeginAzureDeviceLogin(testClient(ctx))
			return err
		},
		"device sign-in": func() error {
			_, err := (&AzureDeviceLogin{config: oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: collector.URL + "/token"}},
				device: &oauth2.DeviceAuthResponse{DeviceCode: "dummy-device", Expiry: time.Now().Add(time.Minute)}}).Complete(testClient(ctx))
			return err
		},
	}
	for name, run := range refused {
		var refusal CredentialDestinationError
		if err := run(); !errors.As(err, &refusal) || refusal.Destination() != collector.URL || strings.Contains(err.Error(), "dummy-") {
			t.Errorf("%s: error = %v, want a refusal of %s", name, err, collector.URL)
		}
	}
	if err := complete(login(regional.URL + "/token")); err == nil {
		t.Error("redirected code exchange succeeded")
	}
	if _, err := (&OAuthSession{config: oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: regional.URL + "/token"}}, token: expired}).Auth(testClient(ctx)); err == nil {
		t.Error("redirected refresh succeeded")
	}
	if collectorHits.Load() != 0 {
		t.Fatalf("collector received %d requests", collectorHits.Load())
	}
}
