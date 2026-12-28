package omnisdk

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

func TestKeycloakOAuthSession(t *testing.T) {
	issuer := os.Getenv("OMNI_TEST_KEYCLOAK_ISSUER")
	if issuer == "" {
		t.Skip("run through the Keycloak Robot suite")
	}
	endpoint := issuer + "/protocol/openid-connect"
	const redirect = "http://127.0.0.1:8765/callback"
	login, address, err := (Auth{
		ClientID: "omni", TokenURL: endpoint + "/token", Scopes: []string{"openid"},
		AuthorizationURL: endpoint + "/auth",
		RedirectURI:      redirect,
	}).BeginOAuthLogin(testClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{
		Jar: jar, Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if strings.HasPrefix(req.URL.String(), redirect+"?") {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	form, err := browser.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer form.Body.Close()
	if form.StatusCode != http.StatusOK {
		t.Fatalf("login form HTTP status = %d", form.StatusCode)
	}
	var action string
	tokens := html.NewTokenizer(form.Body)
	for action == "" && tokens.Next() != html.ErrorToken {
		tag := tokens.Token()
		if tag.Data != "form" {
			continue
		}
		for _, attr := range tag.Attr {
			if attr.Key == "action" {
				action = attr.Val
			}
		}
	}
	if action == "" {
		t.Fatal("Keycloak did not return a login form")
	}
	target, err := form.Request.URL.Parse(action)
	if err != nil || target.Host != form.Request.URL.Host || target.Scheme != form.Request.URL.Scheme {
		t.Fatal("unexpected Keycloak login form destination")
	}
	callback, err := browser.PostForm(target.String(), url.Values{
		"username": {"omni-test"}, "password": {"omni-test-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Body.Close()
	location, err := callback.Location()
	if err != nil || !strings.HasPrefix(location.String(), redirect+"?") {
		t.Fatalf("login did not reach the callback (HTTP %d)", callback.StatusCode)
	}
	session, err := login.Complete(testClient(t.Context()), location.Query())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	userInfo := func(auth Auth) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+"/userinfo", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+auth.Credentials)
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var info struct {
			Username string `json:"preferred_username"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&info) != nil || info.Username != "omni-test" {
			t.Fatalf("Keycloak userinfo check failed (HTTP %d)", resp.StatusCode)
		}
	}
	first, err := session.Auth(testClient(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	userInfo(first)
	cached, err := session.Auth(testClient(t.Context()))
	if err != nil || cached.Credentials != first.Credentials {
		t.Fatal("session did not deliver the cached access token")
	}
	// Expire the local token to exercise a real refresh without waiting for Keycloak's lifetime.
	session.token.Expiry = time.Now().Add(-time.Second)
	refreshed, err := session.Auth(testClient(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Credentials == first.Credentials {
		t.Fatal("Keycloak did not return a new access token")
	}
	userInfo(refreshed)
}
