package omnisdk

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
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
	login, address, err := BeginOAuthLogin(OAuthLoginConfig{
		Auth:             Auth{ClientIDEnvVar: "OMNI_TEST_OAUTH_CLIENT", TokenURL: "{{ .__env__OMNI_TEST_OAUTH_HOST }}/token"},
		AuthorizationURL: server.URL + "/authorize", RedirectURI: "http://localhost/callback",
		ScopesEnvVar: "OMNI_TEST_OAUTH_SCOPES",
	})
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
	if _, err := login.Complete(t.Context(), callback); err == nil || calls.Load() != 0 {
		t.Fatal("invalid state reached the token endpoint")
	}
	callback.Set("state", q.Get("state"))
	session, err := login.Complete(t.Context(), callback)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := login.Complete(t.Context(), callback); err == nil {
		t.Fatal("callback replay accepted")
	}
	for _, want := range []string{"second", "third", "third"} {
		got, err := session.Auth(t.Context())
		if err != nil || got.Type != "bearer" || got.Credentials != want {
			t.Fatalf("expected bearer token %q, error = %v", want, err)
		}
	}
	session.Close()
	if _, err := session.Auth(t.Context()); err == nil || calls.Load() != 3 {
		t.Fatal("closed session returned credentials or reached the token endpoint")
	}
}
