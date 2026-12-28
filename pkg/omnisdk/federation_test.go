package omnisdk_test

import (
	"encoding/json"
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

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

func TestWorkloadFederationThroughPlan(t *testing.T) {
	for _, source := range []string{"github", "gitlab", "kubernetes", "bitbucket", "keycloak"} {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rejected=%t", source, rejected), func(t *testing.T) {
				target := "gcp"
				assertionField := "subject_token"
				if source == "bitbucket" || source == "keycloak" {
					target, assertionField = "entra", "client_assertion"
				}
				var acquisitions, assertions, requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/runner":
						assertions.Add(1)
						if r.Header.Get("Authorization") != "Bearer runner-credential" || r.URL.Query().Get("audience") != "test-audience" {
							t.Error("incorrect GitHub request")
						}
						fmt.Fprint(w, `{"value":"workload-assertion"}`)
					case "/issuer":
						assertions.Add(1)
						if r.FormValue("grant_type") != "client_credentials" || r.FormValue("client_secret") != "test-secret" {
							t.Error("incorrect issuer request")
						}
						fmt.Fprint(w, `{"access_token":"workload-assertion"}`)
					case "/exchange":
						acquisitions.Add(1)
						if r.FormValue(assertionField) != "workload-assertion" {
							t.Error("assertion missing from exchange")
						}
						if target == "gcp" && r.FormValue("audience") != "//iam.googleapis.com/test-provider" {
							t.Error("incorrect Google STS audience")
						}
						if target == "entra" && (r.FormValue("grant_type") != "client_credentials" || r.FormValue("client_id") != "entra-app") {
							t.Error("incorrect Entra assertion grant")
						}
						if rejected {
							http.Error(w, "workload-assertion", http.StatusBadRequest)
							return
						}
						fmt.Fprint(w, `{"access_token":"cloud-token","expires_in":3600}`)
					default:
						requests.Add(1)
						if r.Header.Get("Authorization") != "Bearer cloud-token" {
							t.Error("API received incorrect credentials")
						}
						if r.URL.Query().Get("pageToken") == "" {
							fmt.Fprint(w, `{"items":[{"id":"one"}],"nextPageToken":"second"}`)
						} else {
							fmt.Fprint(w, `{"items":[{"id":"two"}]}`)
						}
					}
				}))
				defer server.Close()
				path := filepath.Join(t.TempDir(), "token")
				if err := os.WriteFile(path, []byte("workload-assertion\n"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", server.URL+"/runner")
				t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner-credential")
				t.Setenv("BITBUCKET_STEP_OIDC_TOKEN", "workload-assertion")
				t.Setenv("GITLAB_WORKLOAD_TOKEN", "workload-assertion")
				t.Setenv("OMNI_TEST_ISSUER_ID", "client")
				t.Setenv("OMNI_TEST_ISSUER_SECRET", "test-secret")
				config := &omnisdk.FederationConfig{
					Source: source, Target: target, Audience: "test-audience", ExchangeURL: server.URL + "/exchange",
					TokenEnvVar: "GITLAB_WORKLOAD_TOKEN", TokenFile: path, GoogleAudience: "//iam.googleapis.com/test-provider",
					IssuerTokenURL: server.URL + "/issuer", IssuerClientIDEnvVar: "OMNI_TEST_ISSUER_ID",
					IssuerClientSecretEnvVar: "OMNI_TEST_ISSUER_SECRET",
				}
				if source == "bitbucket" {
					config.TokenEnvVar = ""
				}
				plan, err := omnisdk.NewSelectFromCatalog(testClient(nil), authRegistry, "stackql_unstable_pager.things.things", omnisdk.Args{
					Endpoint: server.URL, AuthByProvider: map[string]*omnisdk.Auth{"pager": {ClientID: "entra-app", Federation: config}},
					Tuning: omnisdk.Tuning{RetryTries: 1},
				})
				if err != nil {
					t.Fatal(err)
				}
				if acquisitions.Load() != 0 || assertions.Load() != 0 {
					t.Fatal("plan construction acquired credentials")
				}
				rows, err := plan.Open(testClient(t.Context()))
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				count := 0
				for rows.Next() {
					count++
				}
				if rejected {
					if err := rows.Err(); err == nil || strings.Contains(err.Error(), "workload-assertion") || requests.Load() != 0 {
						t.Fatalf("rejected grant result: err=%v API calls=%d", err, requests.Load())
					}
				} else if err := rows.Err(); err != nil || count != 2 || requests.Load() != 2 {
					t.Fatalf("plan rows=%d API calls=%d err=%v", count, requests.Load(), err)
				}
				if acquisitions.Load() != 1 {
					t.Fatalf("credential exchange calls = %d, want 1", acquisitions.Load())
				}
			})
		}
	}
}

func TestKeycloakWorkloadFederation(t *testing.T) {
	issuer := os.Getenv("OMNI_TEST_KEYCLOAK_ISSUER")
	if issuer == "" {
		t.Skip("run through the Keycloak Robot suite")
	}
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", rejected), func(t *testing.T) {
			var calls, exchanges atomic.Int32
			cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/exchange":
					exchanges.Add(1)
					// Verify the assertion against the real issuer before the mock cloud grants access.
					req, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
						issuer+"/protocol/openid-connect/token/introspect",
						strings.NewReader(url.Values{"token": {r.FormValue("subject_token")}}.Encode()))
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					req.SetBasicAuth("omni-workload", "omni-workload-secret")
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					client := &http.Client{Timeout: 5 * time.Second}
					resp, err := client.Do(req)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					defer resp.Body.Close()
					var result struct{ Active bool }
					if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || !result.Active {
						t.Errorf("Keycloak did not recognize the workload assertion (HTTP %d)", resp.StatusCode)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if rejected {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					fmt.Fprint(w, `{"access_token":"cloud-token","expires_in":3600}`)
				default:
					calls.Add(1)
					if r.Header.Get("Authorization") != "Bearer cloud-token" {
						t.Error("API received incorrect credentials")
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"items":[{"id":"one"}]}`)
				}
			}))
			defer cloud.Close()
			t.Setenv("OMNI_TEST_ISSUER_ID", "omni-workload")
			t.Setenv("OMNI_TEST_ISSUER_SECRET", "omni-workload-secret")
			cfg := &omnisdk.FederationConfig{Source: "keycloak", Target: "gcp",
				IssuerTokenURL: issuer + "/protocol/openid-connect/token", IssuerClientIDEnvVar: "OMNI_TEST_ISSUER_ID",
				IssuerClientSecretEnvVar: "OMNI_TEST_ISSUER_SECRET", ExchangeURL: cloud.URL + "/exchange",
				GoogleAudience: "//iam.googleapis.com/test-provider"}
			plan, err := omnisdk.NewSelectFromCatalog(testClient(nil), authRegistry, "stackql_unstable_pager.things.things", omnisdk.Args{
				Endpoint: cloud.URL, AuthByProvider: map[string]*omnisdk.Auth{"pager": {Federation: cfg}},
				Tuning: omnisdk.Tuning{RetryTries: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := plan.Open(testClient(t.Context()))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
			}
			if exchanges.Load() != 1 {
				t.Fatalf("STS calls = %d, want 1 (plan error: %v)", exchanges.Load(), rows.Err())
			}
			if rejected {
				if rows.Err() == nil || calls.Load() != 0 {
					t.Fatal("cloud rejection did not prevent the dependent request")
				}
			} else if rows.Err() != nil || calls.Load() != 1 {
				t.Fatalf("expected an authenticated request, got %v", rows.Err())
			}
		})
	}
}

func TestBitbucketFederationSignsS3Request(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/sts" {
			if r.FormValue("Action") != "AssumeRoleWithWebIdentity" ||
				r.FormValue("WebIdentityToken") != "bitbucket-assertion" || r.Header.Get("Authorization") != "" {
				t.Error("incorrect unsigned STS request")
			}
			fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials>
<AccessKeyId>TEMPKEY</AccessKeyId><SecretAccessKey>TEMPSECRET</SecretAccessKey><SessionToken>session-token</SessionToken>
<Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=TEMPKEY/") ||
			r.Header.Get("X-Amz-Security-Token") != "session-token" {
			t.Error("S3 request was not signed with the temporary role credentials")
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets><Bucket><Name>fixture</Name></Bucket></Buckets></ListAllMyBucketsResult>`)
	}))
	defer server.Close()
	t.Setenv("BITBUCKET_STEP_OIDC_TOKEN", "bitbucket-assertion")
	plan, err := omnisdk.NewSelectFromCatalog(testClient(nil), "../docparse/stackqldoc/testdata", "stackql_unstable_aws.s3.buckets", omnisdk.Args{
		Endpoint: server.URL, Params: map[string]string{"region": "us-east-1"},
		AuthByProvider: map[string]*omnisdk.Auth{"aws": {Federation: &omnisdk.FederationConfig{
			Source: "bitbucket", Target: "aws", Region: "us-east-1", ExchangeURL: server.URL + "/sts",
			RoleARN: "arn:aws:iam::123456789012:role/fixture",
		}}},
		Tuning: omnisdk.Tuning{RetryTries: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil || calls.Load() != 2 {
		t.Fatalf("Bitbucket to S3 calls=%d error=%v", calls.Load(), err)
	}
}
