package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/retry"
)

func TestHTTPXPageNumberRejectsRepeatedPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"page":1,"total":3}`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req := Request{Method: http.MethodGet, URL: srv.URL, Continuation: Continuation{
		Kind: ContPageNumber, TokenParam: "page", NextTokenPath: "page", TerminatorPath: "total",
	}}
	rows := Make(req, nil)(nil).Open(ctx)
	defer rows.Close()
	for rows.Next(ctx) {
	}
	if err := rows.Err(); err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("error=%v, want repeated-page error", err)
	}
}

func TestHTTPXCursorEncoding(t *testing.T) {
	for _, encoding := range []string{"", "none"} {
		t.Run("encoding="+encoding, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					fmt.Fprint(w, `{"next":"page_AAAA=="}`)
					return
				}
				want := "group_by=project+id&page=page_AAAA%3D%3D"
				if encoding == "none" {
					want = "group_by=project+id&page=page_AAAA=="
				}
				if r.URL.RawQuery != want {
					t.Errorf("query=%q, want %q", r.URL.RawQuery, want)
				}
				fmt.Fprint(w, `{}`)
			}))
			defer srv.Close()
			req := Request{Method: http.MethodGet, URL: srv.URL,
				Query:        map[string]string{"group_by": "project id"},
				Continuation: Continuation{Kind: ContPaginate, NextTokenPath: "next", TokenParam: "page", TokenEncoding: encoding}}
			if bodies := drive(t, Make(req, nil)(nil)); len(bodies) != 2 {
				t.Fatalf("got %d pages, want 2", len(bodies))
			}
		})
	}
}

func drive(t *testing.T, op facade.Operator) []string {
	t.Helper()
	ctx := context.Background()
	rs := op.Open(ctx)
	defer rs.Close()
	var bodies []string
	for rs.Next(ctx) {
		v := rs.Record().Get(facade.AnonymousPayload)
		b, _ := io.ReadAll(v.Reader())
		bodies = append(bodies, string(b))
	}
	if err := rs.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	return bodies
}

// Single request: {name} templates fill from the bound row, bearer auth is applied, and the
// response body is emitted.
func TestHTTPXSingleBearerSubst(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	req := Request{
		Method:  http.MethodGet,
		URL:     "{base}/things/{id}",
		Headers: map[string]string{"Authorization": "Bearer {token}"}, // bearer = templated header
	}
	bound := map[string]any{"base": srv.URL, "id": "42", "token": "secret-tok"}
	bodies := drive(t, Make(req, nil)(bound))

	if len(bodies) != 1 || bodies[0] != `{"ok":true}` {
		t.Fatalf("bodies = %v, want one {\"ok\":true}", bodies)
	}
	if gotAuth != "Bearer secret-tok" {
		t.Errorf("Authorization = %q, want Bearer secret-tok", gotAuth)
	}
	if gotPath != "/things/42" {
		t.Errorf("path = %q, want /things/42 (template not substituted)", gotPath)
	}
}

// A sign transform composes: httpx applies it to the built request record before sending, so
// its headers reach the wire. (This is exactly how SigV4 plugs in — no special-casing.)
func TestHTTPXSignTransformComposes(t *testing.T) {
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-Signed")
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	req := Request{Method: http.MethodGet, URL: "{base}/x"}
	bodies := drive(t, Make(req, nil, signStub{})(map[string]any{"base": srv.URL}))

	if len(bodies) != 1 {
		t.Fatalf("want 1 response, got %d", len(bodies))
	}
	if gotSig != "yes" {
		t.Errorf("X-Signed = %q, want yes — sign transform not applied", gotSig)
	}
}

// Follow: paginate by chasing an absolute next-link URL from each response until it's absent.
func TestHTTPXFollowNextLink(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("p") == "2" {
			fmt.Fprint(w, `{"value":"b"}`)
			return
		}
		fmt.Fprintf(w, `{"value":"a","nextLink":"%s/x?p=2"}`, srv.URL)
	}))
	defer srv.Close()

	req := Request{
		Method:       http.MethodGet,
		URL:          "{base}/x",
		Continuation: Continuation{Kind: ContFollow, NextTokenPath: "nextLink"},
	}
	bodies := drive(t, Make(req, nil)(map[string]any{"base": srv.URL}))
	if len(bodies) != 2 {
		t.Fatalf("emitted %d pages, want 2 (follow both links)", len(bodies))
	}
	if JSONPath([]byte(bodies[0]), "value") != "a" || JSONPath([]byte(bodies[1]), "value") != "b" {
		t.Errorf("pages = %v, want [a, b]", bodies)
	}
}

// signStub is a stand-in sign transform: it adds a header to the request page, like SigV4.
type signStub struct{}

func (signStub) Apply(in facade.Page) (facade.Record, error) {
	h := Header(in)
	h.Set("X-Signed", "yes")
	return NewRequestRecord(Method(in), URL(in), h, ReqBody(in)), nil
}

// Poll: re-request until status reaches DONE, then emit that response.
func TestHTTPXPollUntilDone(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			fmt.Fprint(w, `{"status":"RUNNING"}`)
			return
		}
		fmt.Fprint(w, `{"status":"DONE","targetId":"vpc-1"}`)
	}))
	defer srv.Close()

	req := Request{
		Method: http.MethodGet,
		URL:    "{op}",
		Continuation: Continuation{
			Kind: ContPoll, StatusPath: "status", DoneValue: "DONE",
			Interval: time.Millisecond, MaxAttempts: 10,
		},
	}
	bodies := drive(t, Make(req, nil)(map[string]any{"op": srv.URL}))

	if len(bodies) != 1 {
		t.Fatalf("emitted %d responses, want 1 (only the DONE one)", len(bodies))
	}
	if calls != 3 {
		t.Errorf("server hit %d times, want 3 (polled to DONE)", calls)
	}
	if JSONPath([]byte(bodies[0]), "targetId") != "vpc-1" {
		t.Errorf("final body = %q, want the DONE operation", bodies[0])
	}
}

// A query parameter that is one input with no value is left off the request, not sent blank.
func TestHTTPXOmitsAnInputWithNoValue(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	req := Request{Method: http.MethodGet, URL: "{base}/things",
		Query: map[string]string{"parent": "{parent}", "depth": "{depth}"}}
	drive(t, Make(req, nil)(map[string]any{"base": srv.URL, "parent": "root"}))
	if got != "parent=root" {
		t.Errorf("query = %q, want parent only", got)
	}
}

func TestHTTPXContinuationCyclesStopBeforeCallerDeadline(t *testing.T) {
	for _, kind := range []ContinuationKind{ContPaginate, ContFollow, ContLink} {
		t.Run(string(kind), func(t *testing.T) {
			calls := 0
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				next := srv.URL + "/same"
				if kind == ContPaginate {
					next = "same-token"
				}
				w.Header().Set("Link", "<"+next+">; rel=\"next\"")
				fmt.Fprintf(w, `{"next":%q}`, next)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			rows := Make(Request{Method: "GET", URL: srv.URL, Continuation: Continuation{Kind: kind, NextTokenPath: "next", TokenParam: "page"}}, nil)(nil).Open(ctx)
			defer rows.Close()
			for rows.Next(ctx) {
			}
			if err := rows.Err(); err == nil || !strings.Contains(err.Error(), "did not advance") {
				t.Fatalf("continuation error = %v", err)
			}
			if calls != 2 {
				t.Fatalf("requests = %d, want 2", calls)
			}
		})
	}
}

func TestHTTPXPageLimitStopsWithoutError(t *testing.T) {
	for _, kind := range []ContinuationKind{ContPaginate, ContFollow, ContLink, ContPageNumber} {
		t.Run(string(kind), func(t *testing.T) {
			calls := 0
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				next := fmt.Sprintf("%s/page/%d", srv.URL, calls+1)
				w.Header().Set("Link", "<"+next+">; rel=\"next\"")
				fmt.Fprintf(w, `{"next":%q,"page":%d,"total":100}`, next, calls)
			}))
			defer srv.Close()
			continuation := Continuation{Kind: kind, NextTokenPath: "next", TokenParam: "page"}
			if kind == ContPageNumber {
				continuation.NextTokenPath = "page"
				continuation.TerminatorPath = "total"
			}
			ctx := WithPageLimit(context.Background(), 2)
			rows := Make(Request{Method: "GET", URL: srv.URL, Continuation: continuation}, nil)(nil).Open(ctx)
			defer rows.Close()
			pages := 0
			for rows.Next(ctx) {
				pages++
			}
			if rows.Err() != nil || calls != 2 || pages != 2 {
				t.Fatalf("calls=%d pages=%d error=%v", calls, pages, rows.Err())
			}
		})
	}
}

// The budget is per response: pages each under it are all read, however large the total.
func TestHTTPXResponseBudgetIsPerPage(t *testing.T) {
	const limit = 128
	calls := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			fmt.Fprintf(w, `{"pad":%q,"next":"%s/x?p=%d"}`, strings.Repeat("a", 40), srv.URL, calls+1)
			return
		}
		fmt.Fprintf(w, `{"pad":%q}`, strings.Repeat("a", 40))
	}))
	defer srv.Close()
	ctx := WithMaxResponseBytes(context.Background(), limit)
	rows := Make(Request{Method: "GET", URL: srv.URL, Continuation: Continuation{Kind: ContFollow, NextTokenPath: "next"}}, nil)(nil).Open(ctx)
	defer rows.Close()
	pages, total := 0, 0
	for rows.Next(ctx) {
		b, _ := io.ReadAll(rows.Record().Get(facade.AnonymousPayload).Reader())
		if len(b) > limit {
			t.Fatalf("page of %d bytes is over the limit", len(b))
		}
		pages++
		total += len(b)
	}
	if rows.Err() != nil || pages != 3 || total <= limit {
		t.Fatalf("pages=%d total=%d error=%v, want 3 pages over %d bytes in all", pages, total, rows.Err(), limit)
	}
}

type ignoreServerFailures struct{}

func (ignoreServerFailures) IsIgnored(status int) bool { return status == 503 }

func TestReadErrorPolicyNeverSuppressesMutationOrOtherStatuses(t *testing.T) {
	for _, tc := range []struct {
		read         bool
		status, want int
	}{{true, 503, 0}, {false, 503, 1}, {true, 403, 1}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); fmt.Fprint(w, "unavailable") }))
		ctx := WithReadErrors(context.Background(), ignoreServerFailures{})
		rows := Make(Request{Read: tc.read, Method: "POST", URL: srv.URL}, nil)(nil).Open(ctx)
		count := 0
		for rows.Next(ctx) {
			count++
		}
		err := rows.Err()
		rows.Close()
		srv.Close()
		if err != nil || count != tc.want {
			t.Fatalf("read=%v status=%d rows=%d error=%v", tc.read, tc.status, count, err)
		}
	}
}

// destinationAllowList allows the listed hosts and records what it was asked.
type destinationAllowList struct {
	mu      sync.Mutex
	allowed map[string]bool
	asked   []string
}

func (p *destinationAllowList) AllowDestination(provider string, destination *url.URL) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, provider+" "+destination.String())
	if p.allowed[destination.Host] {
		return nil
	}
	return errors.New("not an approved endpoint")
}

type countingSign struct{ n *atomic.Int32 }

func (s countingSign) Apply(in facade.Page) (facade.Record, error) {
	s.n.Add(1)
	return signStub{}.Apply(in)
}

// A refused collector receives no request and nothing is signed for it, whether it is named
// directly, by a next link, a Link header or a redirect; the refusal is terminal and carries no secret.
func TestHTTPXCredentialDestinationPolicy(t *testing.T) {
	var collectorHits, regionalHits atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		collectorHits.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer collector.Close()
	stolen := collector.URL + "/steal?key=dummy-secret"
	regional := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		regionalHits.Add(1)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, stolen, http.StatusTemporaryRedirect)
		case "/link":
			w.Header().Set("Link", "<"+stolen+">; rel=\"next\"")
			fmt.Fprint(w, `{}`)
		default:
			fmt.Fprintf(w, `{"next":%q}`, stolen)
		}
	}))
	defer regional.Close()
	for _, tc := range []struct {
		name                   string
		url                    string
		cont                   Continuation
		pages, regional, signs int32
	}{
		{"allowed", regional.URL + "/items", Continuation{}, 1, 1, 1},
		{"refused", stolen, Continuation{}, 0, 0, 0},
		{"next link", regional.URL + "/items", Continuation{Kind: ContFollow, NextTokenPath: "next"}, 1, 1, 1},
		{"link header", regional.URL + "/link", Continuation{Kind: ContLink}, 1, 1, 1},
		{"redirect", regional.URL + "/redirect", Continuation{}, 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collectorHits.Store(0)
			regionalHits.Store(0)
			var signs atomic.Int32
			policy := &destinationAllowList{allowed: map[string]bool{strings.TrimPrefix(regional.URL, "http://"): true}}
			ctx := requestpolicy.WithCredentialDestinations(context.Background(), "demo", policy)
			ctx = retry.WithPolicy(ctx, retry.New(retry.Config{Tries: 3, Backoff: retry.NewConstant(time.Millisecond)}))
			req := Request{Method: http.MethodGet, URL: tc.url, Continuation: tc.cont, Headers: map[string]string{"X-Api-Key": "dummy-secret"}}
			rows := Make(req, nil, countingSign{&signs})(nil).Open(ctx)
			var pages int32
			for rows.Next(ctx) {
				pages++
			}
			err := rows.Err()
			rows.Close()
			if collectorHits.Load() != 0 || pages != tc.pages || regionalHits.Load() != tc.regional || signs.Load() != tc.signs {
				t.Fatalf("collector=%d pages=%d regional=%d signed=%d error=%v", collectorHits.Load(), pages, regionalHits.Load(), signs.Load(), err)
			}
			if tc.name == "allowed" {
				if err != nil || len(policy.asked) != 1 || policy.asked[0] != "demo "+regional.URL {
					t.Fatalf("asked=%v error=%v", policy.asked, err)
				}
				return
			}
			var refused facade.CredentialDestinationError
			if !errors.As(err, &refused) || refused.Provider() != "demo" || refused.Destination() != collector.URL {
				t.Fatalf("error = %v, want a refusal of %s", err, collector.URL)
			}
			if strings.Contains(err.Error(), "dummy-secret") {
				t.Fatalf("error carries a secret: %v", err)
			}
		})
	}
}

// queryKey places an API key in the query, as an api_key auth method does.
type queryKey struct{}

func (queryKey) Apply(in facade.Page) (facade.Record, error) {
	u, err := url.Parse(URL(in))
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("api_key", "dummy-secret")
	u.RawQuery = q.Encode()
	return NewRequestRecord(Method(in), u.String(), Header(in), ReqBody(in)), nil
}

func (queryKey) CredentialNames() ([]string, []string) { return nil, []string{"api_key"} }

// An error naming the request's URL names it with the query credentials redacted.
func TestHTTPXErrorsRedactQueryCredentials(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat("x", 512))
	}))
	defer large.Close()
	for name, tc := range map[string]struct {
		url string
		ctx context.Context
	}{
		"transport error": {closed.URL + "/items?page=2", context.Background()},
		"over the budget": {large.URL + "/items?page=2", WithMaxResponseBytes(context.Background(), 100)},
	} {
		t.Run(name, func(t *testing.T) {
			rows := Make(Request{Method: http.MethodGet, URL: tc.url}, nil, queryKey{})(nil).Open(tc.ctx)
			for rows.Next(tc.ctx) {
			}
			err := rows.Err()
			rows.Close()
			if err == nil || strings.Contains(err.Error(), "dummy-secret") ||
				!strings.Contains(err.Error(), "api_key="+Redacted) || !strings.Contains(err.Error(), "page=2") {
				t.Fatalf("error = %v, want the URL with only its api_key redacted", err)
			}
		})
	}
}

func TestHTTPXRedactQueryKeepsOtherParameters(t *testing.T) {
	for raw, want := range map[string]string{
		"https://h.test/p?b=2&api_key=s3cret&a=1&api_key=again": "https://h.test/p?b=2&api_key=[redacted]&a=1&api_key=[redacted]",
		"https://h.test/p?api%5Fkey=s3cret&API_KEY=other":       "https://h.test/p?api%5Fkey=[redacted]&API_KEY=other",
		"https://h.test/p": "https://h.test/p",
	} {
		if got := RedactQuery(raw, []string{"api_key"}); got != want {
			t.Errorf("RedactQuery(%s) = %s, want %s", raw, got, want)
		}
	}
}
