package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

func TestIdentityCenterPollingAndRefresh(t *testing.T) {
	ctx := context.Background()
	var deviceCalls, refreshCalls, roleCalls atomic.Int32
	var roleExpiry atomic.Int64
	var failRefresh atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func(v map[string]any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/client/register":
			send(map[string]any{"clientId": "client", "clientSecret": "secret", "clientSecretExpiresAt": time.Now().Add(time.Hour).Unix()})
		case "/device_authorization":
			send(map[string]any{"deviceCode": "device", "userCode": "TEST", "verificationUri": "https://example.test", "interval": 2, "expiresIn": 60})
		case "/token":
			var form map[string]string
			_ = json.NewDecoder(r.Body).Decode(&form)
			if form["grantType"] == "refresh_token" {
				if form["refreshToken"] != "refresh" {
					t.Error("refresh token was not preserved")
				}
				n := refreshCalls.Add(1)
				if failRefresh.Load() {
					w.WriteHeader(http.StatusBadRequest)
					send(map[string]any{"error": "invalid_grant", "error_description": "secret"})
					return
				}
				send(map[string]any{"accessToken": "refreshed" + strconv.Itoa(int(n)), "expiresIn": 120})
				return
			}
			switch deviceCalls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				send(map[string]any{"error": "authorization_pending"})
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				send(map[string]any{"error": "slow_down"})
			default:
				send(map[string]any{"accessToken": "original", "refreshToken": "refresh", "expiresIn": 120})
			}
		case "/federation/credentials":
			n := roleCalls.Add(1)
			want := "original"
			if refreshCalls.Load() > 0 {
				want = "refreshed" + strconv.Itoa(int(refreshCalls.Load()))
			}
			if r.Header.Get("x-amz-sso_bearer_token") != want || r.URL.Query().Get("role_name") != "Operator" ||
				r.URL.Query().Get("account_id") != "123456789012" {
				t.Error("unexpected portal authorization")
			}
			send(map[string]any{"roleCredentials": map[string]any{"accessKeyId": "KEY" + strconv.Itoa(int(n)),
				"secretAccessKey": "secret", "sessionToken": "session", "expiration": roleExpiry.Load()}})
		default:
			t.Error("unexpected Identity Center request")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	profile := AWSSSOProfile{Session: "corp", Region: "us-east-1", StartURL: "https://example.test/start", Account: "123456789012", Role: "Operator"}
	endpoints := AWSSSOEndpoints{OIDC: server.URL, Portal: server.URL}
	login, prompt, err := BeginAWSDeviceLogin(ctx, profile, endpoints, "")
	if err != nil || prompt.UserCode != "TEST" {
		t.Fatalf("device prompt: %+v, %v", prompt, err)
	}

	now := time.Now()
	login.session.now = func() time.Time { return now }
	var waits []time.Duration
	login.wait = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		now = now.Add(delay)
		return nil
	}
	session, err := login.Complete(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second}; !reflect.DeepEqual(waits, want) {
		t.Fatalf("polling delays = %v, want %v", waits, want)
	}
	source, err := session.Source(profile, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	roleExpiry.Store(now.Add(80 * time.Second).UnixMilli())
	retrieve := func(want string) {
		t.Helper()
		c, err := source.Retrieve(ctx)
		if err != nil || c.AccessKeyID != want {
			t.Errorf("role key did not match %s: %v", want, err)
		}
	}
	retrieve("KEY1")
	retrieve("KEY1")
	now = now.Add(20*time.Second + time.Millisecond) // At the role refresh boundary.
	roleExpiry.Store(now.Add(90 * time.Second).UnixMilli())
	retrieve("KEY2")
	if refreshCalls.Load() != 0 {
		t.Fatal("role refresh should reuse the current token")
	}

	now = session.tokenExpiry // At the access token expiry boundary.
	roleExpiry.Store(now.Add(time.Hour).UnixMilli())
	var callers sync.WaitGroup
	for range 12 {
		callers.Go(func() { retrieve("KEY3") })
	}
	callers.Wait()
	if refreshCalls.Load() != 1 || roleCalls.Load() != 3 {
		t.Fatalf("concurrent refresh counts: token=%d role=%d", refreshCalls.Load(), roleCalls.Load())
	}

	now = session.tokenExpiry
	// An expired registration matters when the access token needs refresh.
	registrationExpiry := session.registration.ClientSecretExpiresAt
	session.registration.ClientSecretExpiresAt = now.Unix()
	otherRole := profile
	otherRole.Role = "Other"
	otherSource, err := session.Source(otherRole, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherSource.Retrieve(ctx); !errors.Is(err, ErrAWSSignInRequired) {
		t.Fatalf("expired registration returned %v", err)
	}
	session.registration.ClientSecretExpiresAt = registrationExpiry
	session.roles[[2]string{profile.Account, profile.Role}] = facade.AWSCredentials{}
	failRefresh.Store(true)
	if _, err := source.Retrieve(ctx); !errors.Is(err, ErrAWSSignInRequired) {
		t.Fatalf("rejected refresh returned %v", err)
	}
	if roleCalls.Load() != 3 {
		t.Fatal("portal called after rejected refresh")
	}
	session.Close()
	if _, err := source.Retrieve(ctx); !errors.Is(err, ErrAWSSignInRequired) {
		t.Fatalf("closed session returned %v", err)
	}
}

func TestIdentityCenterPollingStops(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name   string
		expiry time.Duration
		cancel bool
		want   error
	}{
		{"expires before next poll", time.Second, false, ssoExpired},
		{"canceled during wait", time.Minute, true, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := now
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			login := &AWSDeviceLogin{
				session:   &AWSSSOSession{now: func() time.Time { return clock }},
				expiresAt: now.Add(test.expiry),
				wait: func(ctx context.Context, delay time.Duration) error {
					clock = clock.Add(delay)
					if test.cancel {
						cancel()
					}
					return ctx.Err()
				},
			}
			if _, err := login.Complete(ctx); !errors.Is(err, test.want) {
				t.Fatalf("Complete returned %v, want %v", err, test.want)
			}
		})
	}
}

type refuseAll struct{}

func (refuseAll) AllowDestination(string, *url.URL) error { return errors.New("not approved") }

// Every Identity Center call is checked before it is sent; a refused one is never contacted.
func TestIdentityCenterRefusedEndpointIsNeverContacted(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	profile := AWSSSOProfile{Session: "corp", Region: "us-east-1", StartURL: "https://example.test/start", Account: "123456789012", Role: "Operator"}
	ctx := requestpolicy.WithCredentialDestinations(t.Context(), "aws", refuseAll{})
	_, _, err := BeginAWSDeviceLogin(ctx, profile, AWSSSOEndpoints{OIDC: server.URL, Portal: server.URL}, "")
	var refused facade.CredentialDestinationError
	if !errors.As(err, &refused) || refused.Destination() != server.URL || calls.Load() != 0 {
		t.Fatalf("requests = %d, error = %v", calls.Load(), err)
	}
}
