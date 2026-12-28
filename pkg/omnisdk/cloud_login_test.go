package omnisdk_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

func TestAzureDeviceLoginAndRefresh(t *testing.T) {
	var polls, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.PostForm.Get("client_id") != "public-app" || r.PostForm.Get("client_secret") != "" {
			t.Error("expected a public-client form")
		}
		switch r.URL.Path {
		case "/devicecode":
			if r.PostForm.Get("scope") != "https://management.azure.com/.default offline_access" {
				t.Errorf("unexpected scopes: %s", r.PostForm.Get("scope"))
			}
			fmt.Fprint(w, `{"device_code":"private-code","user_code":"TEST","verification_uri":"https://microsoft.com/devicelogin","interval":1,"expires_in":60}`)
		case "/token":
			switch r.PostForm.Get("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if r.PostForm.Get("device_code") != "private-code" {
					t.Error("wrong device code")
				}
				if polls.Add(1) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":"authorization_pending"}`)
					return
				}
				fmt.Fprint(w, `{"access_token":"initial","refresh_token":"refresh","expires_in":1}`)
			case "refresh_token":
				refreshes.Add(1)
				if r.PostForm.Get("refresh_token") != "refresh" {
					t.Error("wrong refresh token")
				}
				fmt.Fprint(w, `{"access_token":"renewed","expires_in":3600}`)
			default:
				t.Error("incorrect token grant")
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	t.Setenv("AZURE_CLIENT_ID", "public-app")
	t.Setenv("AZURE_TENANT_ID", "organizations")
	config := omnisdk.Auth{
		AzureDeviceCode: &omnisdk.AzureDeviceCode{DeviceAuthorizationURL: server.URL + "/devicecode"},
		TokenURL:        server.URL + "/token",
	}
	login, prompt, err := config.BeginAzureDeviceLogin(testClient(ctx))
	if err != nil || prompt.UserCode != "TEST" || prompt.VerificationURI != "https://microsoft.com/devicelogin" {
		t.Fatalf("invalid Azure device prompt: %+v, %v", prompt, err)
	}
	session, err := login.Complete(testClient(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for range 2 {
		bearer, err := session.Auth(testClient(ctx))
		if err != nil || bearer.Type != "bearer" || bearer.Credentials != "renewed" {
			t.Fatalf("Azure session did not return a refreshed bearer credential: %v", err)
		}
	}
	if polls.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("unexpected calls: polls=%d refreshes=%d", polls.Load(), refreshes.Load())
	}
}

func TestGoogleDesktopLoginAuthorizesRegistryQuery(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/token") {
			_ = r.ParseForm()
			if calls.Add(1) != 1 || r.PostForm.Get("code_verifier") == "" ||
				r.PostForm.Get("code") != "authorization-code" || r.PostForm.Get("client_id") != "desktop" ||
				r.PostForm.Get("client_secret") != "desktop-client-secret" {
				t.Error("unexpected Google token exchange")
			}
			fmt.Fprint(w, `{"access_token":"google-user-token","refresh_token":"google-refresh","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer google-user-token" {
			t.Error("Google query did not use the signed-in user's access token")
		}
		fmt.Fprint(w, `{"items":[{"name":"b"}]}`)
	}))
	defer server.Close()
	config := omnisdk.Auth{
		Type: "google_sso", ClientID: "desktop", ClientSecret: "desktop-client-secret",
		TokenURL: server.URL + "/token", RedirectURI: "http://127.0.0.1:8765/callback",
	}
	login, raw, err := config.BeginOAuthLogin(testClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	params := u.Query()
	if u.Host != "accounts.google.com" || params.Get("scope") != "https://www.googleapis.com/auth/cloud-platform" ||
		params.Get("access_type") != "offline" || params.Get("prompt") != "consent" || params.Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected Google authorization URL: %s", raw)
	}
	session, err := login.Complete(testClient(ctx), url.Values{"state": {params.Get("state")}, "code": {"authorization-code"}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	bearer, err := session.Auth(testClient(ctx))
	if err != nil {
		t.Fatal(err)
	}
	bucketsOnce(t, server, omnisdk.Args{AuthByProvider: map[string]*omnisdk.Auth{"google": &bearer}})
}
