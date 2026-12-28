package omnisdk_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

type observedHTTP struct {
	mu                         sync.Mutex
	requests, responses, pages int
	target                     string
}

func (o *observedHTTP) HTTPRequest(method, url string, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.requests++
	o.target = url
}
func (o *observedHTTP) HTTPResponse(status int, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.responses++
}
func (o *observedHTTP) HTTPRows(rows any) { o.mu.Lock(); defer o.mu.Unlock(); o.pages++ }

func TestDocumentObserverExcludesCredentialExchange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"secret-token"}`)
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"one"}]}`)
	}))
	defer server.Close()
	observer := &observedHTTP{}
	args := omnisdk.Args{Endpoint: server.URL, HTTPObserver: observer, AuthByProvider: map[string]*omnisdk.Auth{"oauthp": {Type: "client_credentials", ClientID: "id", ClientSecret: "secret", TokenURL: server.URL + "/token"}}}
	graph, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("n", "stackql_unstable_oauthp.things.items", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, graph, args)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.requests != 1 || observer.responses != 1 || observer.pages != 1 || strings.Contains(observer.target, "/token") {
		t.Fatalf("observer counts=%d/%d/%d target=%s", observer.requests, observer.responses, observer.pages, observer.target)
	}
}

func TestOAuthFailureRetainsTargetAndTypedCause(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"msg":"auth failed"}`)
	}))
	defer server.Close()
	graph, _ := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("n", "stackql_unstable_oauthp.things.items", nil)}, nil)
	plan, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, graph, omnisdk.Args{Endpoint: server.URL, AuthByProvider: map[string]*omnisdk.Auth{"oauthp": {Type: "client_credentials", ClientID: "id", ClientSecret: "secret", TokenURL: server.URL + "/token"}}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	var authentication omnisdk.AuthenticationError
	var response omnisdk.HTTPStatusError
	if !errors.As(rows.Err(), &authentication) || !errors.As(rows.Err(), &response) || response.StatusCode() != 401 {
		t.Fatalf("untyped authentication failure: %v", rows.Err())
	}
	if !strings.Contains(rows.Err().Error(), server.URL+"/oauthp/items") {
		t.Fatalf("missing resource request context: %v", rows.Err())
	}
}

type observedHeaders struct {
	observedHTTP
	headers []http.Header
}

func (o *observedHeaders) HTTPRequestHeader(header http.Header) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.headers = append(o.headers, header)
}

var _ omnisdk.HTTPRequestHeaderObserver = (*observedHeaders)(nil)

// The document's own auth, successor included, is redacted for the header observer; a query key is
// redacted from the URL any observer and the wire log see.
func TestDocumentObserverRedactsConfiguredCredentials(t *testing.T) {
	t.Setenv("TEST_DD_API_KEY", "api-secret")
	t.Setenv("TEST_DD_APP_KEY", "app-secret")
	rc := newRecorder()
	srv := httptest.NewServer(http.HandlerFunc(rc.handler))
	defer srv.Close()
	headers, plain := &observedHeaders{}, &observedHTTP{}
	var wire strings.Builder
	runNodes(t, omnisdk.Args{Endpoint: srv.URL, HTTPObserver: headers}, omnisdk.NewNode("d", "stackql_unstable_dualkey.things.items", nil))
	runNodes(t, omnisdk.Args{Endpoint: srv.URL, HTTPObserver: plain, Log: &wire, AuthByProvider: map[string]*omnisdk.Auth{
		"keyed": {Type: "api_key", Location: "query", Name: "api_key", Credentials: "query-secret"},
	}}, omnisdk.NewNode("k", "stackql_unstable_keyed.things.items", nil))
	headers.mu.Lock()
	defer headers.mu.Unlock()
	if len(headers.headers) != 1 || rc.reqs["dualkey"].Header.Get("DD-APPLICATION-KEY") != "app-secret" {
		t.Fatalf("observed %v", headers.headers)
	}
	for _, name := range []string{"DD-API-KEY", "DD-APPLICATION-KEY"} {
		if got := headers.headers[0].Values(name); len(got) != 1 || got[0] != "[redacted]" {
			t.Errorf("%s observed %q", name, got)
		}
	}
	plain.mu.Lock()
	defer plain.mu.Unlock()
	if rc.reqs["keyed"].URL.Query().Get("api_key") != "query-secret" || !strings.Contains(plain.target, "api_key=[redacted]") || !strings.Contains(wire.String(), "api_key=[redacted]") || strings.Contains(plain.target+wire.String(), "query-secret") {
		t.Fatalf("observer %s; wire %q", plain.target, wire.String())
	}
}
