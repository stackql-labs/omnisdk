package federation

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

func TestBearerRenewalReadsRotatedAssertionAndImpersonates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	writeToken := func(token string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeToken("first")
	var exchanges, impersonations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sts":
			count := exchanges.Add(1)
			want := "first"
			if count == 2 {
				want = "rotated"
			}
			if r.FormValue("subject_token") != want {
				t.Error("STS did not receive the current projected token")
			}
			fmt.Fprintf(w, `{"access_token":"federated-%d","expires_in":3600}`, count)
		case "/impersonate":
			count := impersonations.Add(1)
			var request struct{ Scope []string }
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer federated-%d", count) ||
				json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Scope) != 1 || request.Scope[0] != "read" {
				t.Error("unexpected impersonation request")
			}
			fmt.Fprintf(w, `{"accessToken":"service-%d","expireTime":%q}`, count,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	source := NewBearer(File(path), server.URL+"/sts", url.Values{}, "subject_token", server.URL+"/impersonate", []string{"read"})
	for _, want := range []string{"Bearer service-1", "Bearer service-1", "Bearer service-2"} {
		if want == "Bearer service-2" {
			writeToken("rotated")
			source.refreshAt = time.Now().Add(-time.Second)
		}
		req, err := http.NewRequest(http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := source.Authenticate(t.Context(), req, nil); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("bearer = %q, want %q", got, want)
		}
	}
	if exchanges.Load() != 2 || impersonations.Load() != 2 {
		t.Fatal("expected one exchange and impersonation per credential lifetime")
	}
}

type refuseAll struct{}

func (refuseAll) AllowDestination(string, *url.URL) error { return errors.New("not approved") }

// A refused token exchange endpoint receives neither the assertion nor any request.
func TestBearerRefusedEndpointIsNeverContacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("dummy-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	source := NewBearer(File(path), server.URL+"/sts", url.Values{}, "subject_token", "", nil)
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = source.Authenticate(requestpolicy.WithCredentialDestinations(t.Context(), "google", refuseAll{}), req, nil)
	var refused facade.CredentialDestinationError
	if !errors.As(err, &refused) || strings.Contains(err.Error(), "dummy-secret") || calls.Load() != 0 {
		t.Fatalf("requests = %d, error = %v", calls.Load(), err)
	}
}
