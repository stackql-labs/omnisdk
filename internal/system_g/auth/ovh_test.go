package auth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

const (
	ovhTestSecret   = "EXAMPLEapplicationSecret0000000001"
	ovhTestConsumer = "EXAMPLEconsumerKey00000000000001"
)

func TestOVHSignatureVectors(t *testing.T) {
	for _, v := range []struct{ method, url, body, want string }{
		{"GET", "https://api.eu.ovhcloud.com/v1/me?x=1", "", "$1$cdd0054e95a6bbefad4c1c1dd6039f2510d7402d"},
		{"POST", "https://api.eu.ovhcloud.com/v1/cloud/project/abc/sshkey", `{"name":"k","publicKey":"ssh-ed25519 AAAA"}`, "$1$46d9af6c4d1d4d475a1f11959b03372a3e0cd3b0"},
	} {
		if got := ovhSignature(ovhTestSecret, ovhTestConsumer, v.method, v.url, []byte(v.body), "1700000000"); got != v.want {
			t.Errorf("%s %s: %s, want %s", v.method, v.url, got, v.want)
		}
	}
}

// ovhServer answers the clock at /1.0/auth/time, offset from local time, and checks every other
// request's signature against the URL and body it received.
func ovhServer(t *testing.T, offset time.Duration, lookups *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0/auth/time" {
			lookups.Add(1)
			if r.Header.Get("X-Ovh-Application") != "" {
				t.Error("time lookup carried credentials")
			}
			fmt.Fprint(w, time.Now().Add(offset).Unix())
			return
		}
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get("X-Ovh-Timestamp")
		sent, _ := strconv.ParseInt(ts, 10, 64)
		want := ovhSignature(ovhTestSecret, ovhTestConsumer, r.Method, "http://"+r.Host+r.RequestURI, body, ts)
		if r.Header.Get("X-Ovh-Application") != "ak" || r.Header.Get("X-Ovh-Consumer") != ovhTestConsumer ||
			r.Header.Get("X-Ovh-Signature") != want || time.Until(time.Unix(sent, 0).Add(-offset)).Abs() > 5*time.Second {
			t.Errorf("%s %s: headers %v, want signature %s", r.Method, r.RequestURI, r.Header, want)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ovhTestSigner(t *testing.T, timeURL string) facade.RequestAuthenticator {
	t.Helper()
	m, err := New(AuthStruct{Type: string(KindOVH), ApplicationKey: "ak", ApplicationSecret: ovhTestSecret, ConsumerKey: ovhTestConsumer, TimeURL: timeURL})
	if err != nil {
		t.Fatal(err)
	}
	return m.RequestTransform().(facade.RequestAuthenticator)
}

func TestOVHSignsTheRequestSentWithTheServerClock(t *testing.T) {
	var lookups atomic.Int32
	srv := ovhServer(t, time.Hour, &lookups)
	signer := ovhTestSigner(t, "")
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/me?x=1", ""},
		{http.MethodGet, "/v1/domain?name=a%2Fb&q=x+y%20z", ""},
		{http.MethodPost, "/v1/cloud/project/abc/sshkey", `{"name":"k"}`},
		{http.MethodPut, "/v1/me/contact/1", `{"city":"Lyon"}`},
		{http.MethodDelete, "/v1/cloud/project/abc/sshkey/k", ""},
	} {
		req, err := http.NewRequest(c.method, srv.URL+c.path, bytes.NewReader([]byte(c.body)))
		if err != nil {
			t.Fatal(err)
		}
		if err := signer.Authenticate(context.Background(), req, []byte(c.body)); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s: %d", c.method, c.path, resp.StatusCode)
		}
	}
	if lookups.Load() != 1 {
		t.Errorf("time looked up %d times", lookups.Load())
	}
}

func TestOVHConcurrentRequestsShareOneTimeLookup(t *testing.T) {
	var lookups atomic.Int32
	srv := ovhServer(t, 0, &lookups)
	signer := ovhTestSigner(t, srv.URL+"/1.0/auth/time")
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/me", nil)
			if err := signer.Authenticate(context.Background(), req, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if lookups.Load() != 1 {
		t.Errorf("time looked up %d times", lookups.Load())
	}
}

// API v2 checks the signed host, so a v2 path on a legacy host is signed with that host.
func TestOVHSignsAV2PathWithTheLegacyHostItIsSentTo(t *testing.T) {
	var lookups atomic.Int32
	srv := ovhServer(t, 0, &lookups)
	req, _ := http.NewRequest(http.MethodGet, "https://ca.api.ovh.com/v2/iam/resource", nil)
	if err := ovhTestSigner(t, srv.URL+"/1.0/auth/time").Authenticate(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := req.Header.Get("X-Ovh-Signature"), ovhSignature(ovhTestSecret, ovhTestConsumer, "GET", "https://ca.api.ovh.com/v2/iam/resource", nil, req.Header.Get("X-Ovh-Timestamp")); got != want {
		t.Fatalf("signature %s, want %s", got, want)
	}
}

func TestOVHMissingConsumerKeyNamesItsVariable(t *testing.T) {
	t.Setenv("TEST_OVH_AK", "ak-value")
	t.Setenv("TEST_OVH_AS", "as-value")
	_, err := New(AuthStruct{Type: string(KindOVH), ApplicationKeyEnvVar: "TEST_OVH_AK", ApplicationSecretEnvVar: "TEST_OVH_AS", ConsumerKeyEnvVar: "TEST_OVH_CK"})
	if err == nil || !strings.Contains(err.Error(), "TEST_OVH_CK") || strings.Contains(err.Error(), "TEST_OVH_AK") || strings.Contains(err.Error(), "-value") {
		t.Fatalf("err = %v", err)
	}
}
