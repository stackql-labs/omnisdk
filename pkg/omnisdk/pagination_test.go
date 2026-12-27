package omnisdk_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

// countRows plans one node against dir and counts what it returns.
func countRows(t *testing.T, dir, address string, args omnisdk.Args) int {
	t.Helper()
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("n", address, nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), dir, g, args)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return n
}

func TestPageNumberPagination(t *testing.T) {
	for _, terminated := range []bool{true, false} {
		t.Run(fmt.Sprintf("terminator=%t", terminated), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := r.URL.Query().Get("page")
				if page == "" {
					page = "1"
				}
				call := calls.Add(1)
				if page != strconv.Itoa(int(call)) || call > 3 {
					t.Errorf("request %d has page=%q; want successive pages", call, page)
					http.Error(w, "page repeated", http.StatusBadRequest)
					return
				}
				terminator := ""
				if terminated {
					terminator = `,"total_pages":3`
				}
				fmt.Fprintf(w, `{"items":[{"id":"%s"}],"result_info":{"page":%s%s}}`, page, page, terminator)
			}))
			defer srv.Close()
			want := 1
			if terminated {
				want = 3
			}
			got := countRows(t, authRegistry, "stackql_unstable_numbered.things.items", omnisdk.Args{
				Endpoint: srv.URL, Tuning: omnisdk.Tuning{Timeout: 2 * time.Second, RetryTries: 1},
			})
			if got != want || calls.Load() != int32(want) {
				t.Fatalf("rows=%d requests=%d, want %d of each", got, calls.Load(), want)
			}
		})
	}
}

// Zero-based pages: the first request names no page, so page 0 is read, and paging continues from the
// page each response echoes until it reaches the total.
func TestPageNumberPaginationFromZero(t *testing.T) {
	for _, tc := range []struct {
		rows  int
		pages string
	}{{5, ",1,2,3"}, {2, ",1"}} {
		t.Run(fmt.Sprintf("rows=%d", tc.rows), func(t *testing.T) {
			var mu sync.Mutex
			var pages []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := r.URL.Query().Get("page")
				mu.Lock()
				pages = append(pages, page)
				mu.Unlock()
				n, _ := strconv.Atoi(page) // no page is page 0
				items := []string{}
				for i := 2 * n; i < min(2*n+2, tc.rows); i++ {
					items = append(items, fmt.Sprintf(`{"id":"%d"}`, i))
				}
				fmt.Fprintf(w, `{"items":[%s],"result_info":{"page":%d,"total_pages":%d}}`, strings.Join(items, ","), n, (tc.rows+1)/2)
			}))
			defer srv.Close()
			got := countRows(t, authRegistry, "stackql_unstable_numbered.things.items", omnisdk.Args{
				Endpoint: srv.URL, Tuning: omnisdk.Tuning{Timeout: 2 * time.Second, RetryTries: 1},
			})
			mu.Lock()
			defer mu.Unlock()
			if sent := strings.Join(pages, ","); got != tc.rows || sent != tc.pages {
				t.Fatalf("rows=%d pages sent=%q, want %d rows over pages %q", got, sent, tc.rows, tc.pages)
			}
		})
	}
}

// Token paths with a slice or a filter are JSONPath, as in godaddy's documents: the v1 marker is the
// last domain of the previous page, until an empty page; the v3 list follows the link whose rel is next.
func TestPaginationTokenSliceAndFilter(t *testing.T) {
	domains := []string{"alpha.example", "bravo.example", "charlie.example", "delta.example", "echo.example"}
	var mu sync.Mutex
	var requests []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		start := 0
		if marker := r.URL.Query().Get("marker"); marker != "" {
			start = slices.Index(domains, marker) + 1
		}
		if token := r.URL.Query().Get("pageToken"); token != "" {
			start, _ = strconv.Atoi(token)
		}
		end := min(start+2, len(domains))
		items := []string{}
		for _, d := range domains[start:end] {
			items = append(items, fmt.Sprintf(`{"domain":%q}`, d))
		}
		page := "[" + strings.Join(items, ",") + "]"
		if r.URL.Path == "/v1/domains" {
			fmt.Fprint(w, page)
			return
		}
		links := fmt.Sprintf(`{"rel":"self","href":"%s%s"}`, srv.URL, r.URL.RequestURI())
		if end < len(domains) {
			links += fmt.Sprintf(`,{"rel":"next","href":"%s/v3/domains?pageToken=%d"}`, srv.URL, end)
		}
		fmt.Fprintf(w, `{"items":%s,"links":[%s]}`, page, links)
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider.yaml"), []byte("name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	doc := `openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /v1/domains:
    get:
      responses:
        '200':
          content:
            application/json:
              schema: {type: array, items: {type: object, properties: {domain: {type: string}}}}
  /v3/domains:
    get:
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  items: {type: array, items: {type: object, properties: {domain: {type: string}}}}
components:
  x-stackQL-resources:
    domains:
      config:
        pagination:
          requestToken: {key: marker, location: query}
          responseToken: {key: '$[-1:].domain', location: body}
      methods:
        list:
          operation: {$ref: '#/paths/~1v1~1domains/get'}
          response: {mediaType: application/json}
    domains_v3:
      config:
        pagination:
          requestToken: {key: '', location: request}
          responseToken: {key: '$.links[?(@.rel=="next")].href', location: body}
      methods:
        list:
          operation: {$ref: '#/paths/~1v3~1domains/get'}
          response: {mediaType: application/json, objectKey: '$.items'}
    broken:
      config:
        pagination:
          requestToken: {key: '', location: request}
          responseToken: {key: '$.links[?(@.rel!="next")].href', location: body}
      methods:
        list:
          operation: {$ref: '#/paths/~1v3~1domains/get'}
          response: {mediaType: application/json, objectKey: '$.items'}
`
	if err := os.WriteFile(filepath.Join(dir, "services/s.yaml"), []byte(doc), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ resource, requests string }{
		{"domains", "/v1/domains,/v1/domains?marker=bravo.example,/v1/domains?marker=delta.example,/v1/domains?marker=echo.example"},
		{"domains_v3", "/v3/domains,/v3/domains?pageToken=2,/v3/domains?pageToken=4"},
	} {
		mu.Lock()
		requests = nil
		mu.Unlock()
		n := countRows(t, dir, "stackql_unstable_p.s."+tc.resource, omnisdk.Args{Endpoint: srv.URL})
		mu.Lock()
		if sent := strings.Join(requests, ","); n != len(domains) || sent != tc.requests {
			t.Errorf("%s: rows=%d requests=%q, want %d rows from %q", tc.resource, n, sent, len(domains), tc.requests)
		}
		mu.Unlock()
	}
	// A bracketed token path that does not parse is a plan error, not a one-page read.
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("n", "stackql_unstable_p.s.broken", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := omnisdk.NewGraphQuery(testClient(nil), dir, g, omnisdk.Args{Endpoint: srv.URL}); err == nil || !strings.Contains(err.Error(), "unsupported filter") {
		t.Fatalf("plan error = %v, want the unsupported filter", err)
	}
}

// A document declaring Link-header pagination follows rel="next" until there is none.
func TestPaginationFollowsTheLinkHeader(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+srv.URL+`/linked/items?page=2>; rel="next", <`+srv.URL+`/linked/items?page=2>; rel="last"`)
			fmt.Fprint(w, `[{"id":"1"},{"id":"2"}]`)
			return
		}
		fmt.Fprint(w, `[{"id":"3"}]`)
	}))
	defer srv.Close()
	if n := countRows(t, authRegistry, "stackql_unstable_linked.things.items", omnisdk.Args{Endpoint: srv.URL}); n != 3 {
		t.Errorf("rows = %d, want both pages", n)
	}
}

// A bare token in a response header is sent back verbatim at the request token's place, and an
// absent or empty header ends the read. A Link header, by name or by algorithm, is still a link.
func TestPaginationByResponseHeaderToken(t *testing.T) {
	const cursor = "c2+/="
	var mu sync.Mutex
	var requests []string
	repeat := false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sent := r.URL.Query().Get("page")
		switch r.URL.Path {
		case "/headed":
			sent = r.Header.Get("X-Pagination-Cursor")
			if r.URL.RawQuery != "" {
				t.Errorf("header token also sent in the query: %s", r.URL.RawQuery)
			}
		case "/bodied":
			var body struct{ Cursor string }
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			sent = body.Cursor
		}
		mu.Lock()
		requests = append(requests, r.URL.Path+" "+sent)
		mu.Unlock()
		if sent != "" && !repeat {
			if r.URL.Path == "/queried" {
				w.Header().Set("X-Next-Page", "") // GitLab's last page
			}
			fmt.Fprint(w, `[{"id":"2"}]`)
			return
		}
		switch r.URL.Path {
		case "/headed":
			w.Header().Set("X-Pagination-Cursor-Next", cursor)
		case "/queried":
			w.Header().Set("X-Next-Page", "2")
		case "/bodied":
			w.Header().Set("X-Next-Cursor", cursor)
		case "/linked", "/defaulted":
			w.Header().Set("Link", `<`+srv.URL+r.URL.Path+`?page=2>; rel="next"`)
		case "/named":
			w.Header().Set("X-Next-Link", `<`+srv.URL+`/named?page=2>; rel="next"`)
		}
		fmt.Fprint(w, `[{"id":"1"}]`)
	}))
	defer srv.Close()
	for resource, second := range map[string]string{"headed": cursor, "queried": "2", "bodied": cursor, "linked": "2", "named": "2", "defaulted": "2"} {
		mu.Lock()
		requests = nil
		mu.Unlock()
		if n := countRows(t, authRegistry, "stackql_unstable_cursor.things."+resource, omnisdk.Args{Endpoint: srv.URL}); n != 2 {
			t.Errorf("%s: rows = %d, want both pages", resource, n)
		}
		if want := []string{"/" + resource + " ", "/" + resource + " " + second}; !slices.Equal(requests, want) {
			t.Errorf("%s: requests = %q, want %q", resource, requests, want)
		}
	}
	repeat = true
	plan, err := omnisdk.NewSelectFromCatalog(testClient(nil), authRegistry, "stackql_unstable_cursor.things.headed", omnisdk.Args{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("repeated cursor: error = %v", err)
	}
}

// Google declares no pagination, but a list taking pageToken whose response has nextPageToken
// states it: every page is read.
func TestPaginationByPageToken(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"tok"}`)
		case r.URL.Query().Get("pageToken") == "":
			fmt.Fprint(w, `{"items":[{"name":"a"}],"nextPageToken":"p2"}`)
		case r.URL.Query().Get("pageToken") == "p2":
			fmt.Fprint(w, `{"items":[{"name":"b"}]}`)
		default:
			http.Error(w, "unexpected token", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	n := countRows(t, corpus, "stackql_unstable_google.storage.buckets",
		omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"project": "demo"}})
	if n != 2 {
		t.Errorf("rows = %d, want both pages", n)
	}
}

// Microsoft Graph's x-ms-pageable next link is followed.
func TestPaginationFollowsODataNextLink(t *testing.T) {
	requireCorpus(t)
	t.Setenv("AZURE_TENANT_ID", "t")
	t.Setenv("AZURE_CLIENT_ID", "c")
	t.Setenv("AZURE_CLIENT_SECRET", "s")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"tok"}`)
		case r.URL.Query().Get("skiptoken") == "":
			fmt.Fprintf(w, `{"value":[{"displayName":"a"}],"@odata.nextLink":"%s/v1.0/directoryRoles?skiptoken=2"}`, srv.URL)
		default:
			fmt.Fprint(w, `{"value":[{"displayName":"b"}]}`)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		legacy bool
		want   int
	}{{false, 2}, {true, 1}} {
		args := omnisdk.Args{Endpoint: srv.URL, LegacyPagination: tc.legacy}
		if n := countRows(t, corpus, "stackql_unstable_entra_id.directory_roles.directory_roles", args); n != tc.want {
			t.Errorf("legacy=%v: rows = %d, want %d", tc.legacy, n, tc.want)
		}
	}
}

// Rows stream: the first page's rows reach the caller while the second page has not been answered.
func TestRowsArriveBeforeTheLastPage(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"tok"}`)
		case r.URL.Query().Get("pageToken") == "":
			fmt.Fprint(w, `{"items":[{"name":"a"}],"nextPageToken":"p2"}`)
		default:
			<-release
			fmt.Fprint(w, `{"items":[{"name":"b"}]}`)
		}
	}))
	defer srv.Close()
	defer close(release)
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("b", "stackql_unstable_google.storage.buckets", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, g, omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"project": "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := make(chan bool, 1)
	go func() { got <- rows.Next() }()
	select {
	case ok := <-got:
		if !ok {
			t.Fatalf("no first row: %v", rows.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first row waited for the last page")
	}
}

// IAM declares no pagination, but its Marker parameter pages: a truncated reply carries the next
// Marker, and every page is read.
func TestPaginationByAWSMarker(t *testing.T) {
	requireCorpus(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		if r.Form.Get("Marker") == "" {
			fmt.Fprint(w, `<ListUsersResponse><ListUsersResult><Users><member><UserName>a</UserName></member></Users>`+
				`<IsTruncated>true</IsTruncated><Marker>m2</Marker></ListUsersResult></ListUsersResponse>`)
			return
		}
		fmt.Fprint(w, `<ListUsersResponse><ListUsersResult><Users><member><UserName>b</UserName></member></Users>`+
			`<IsTruncated>false</IsTruncated></ListUsersResult></ListUsersResponse>`)
	}))
	defer srv.Close()
	n := countRows(t, corpus, iamUsers, omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"region": "us-east-1"}})
	if n != 2 {
		t.Errorf("rows = %d, want both pages", n)
	}
}

// Memory is bounded by a page, not by the result: a query resolved as stackql resolves it streams
// several times the bound through the caller while the heap stays under it.
//
// It measures in a fresh process: in a shared one, what earlier tests left behind is collected
// during the stream and swamps what the stream itself holds.
func TestResolvedQueryStreamsInBoundedMemory(t *testing.T) {
	const pages, perPage, bound = 200, 500, 35 << 20
	if testing.Short() {
		t.Skip("streams ~100 MiB")
	}
	requireCorpus(t)
	if os.Getenv("OMNISDK_MEMTEST") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestResolvedQueryStreamsInBoundedMemory$", "-test.v")
		cmd.Env = append(os.Environ(), "OMNISDK_MEMTEST=1")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("measuring process: %v", err)
		}
		transactional := exec.Command(os.Args[0], "-test.run=^TestResolvedQueryStreamsInBoundedMemory$", "-test.v")
		transactional.Env = append(os.Environ(), "OMNISDK_MEMTEST=1", "OMNISDK_MEMTEST_TXN=1")
		transactionalOutput, transactionalErr := transactional.CombinedOutput()
		t.Logf("transaction streaming:\n%s", transactionalOutput)
		if transactionalErr != nil {
			t.Fatalf("transaction measuring process: %v", transactionalErr)
		}
		// Negative control: deliberately retaining every output row must breach the limit.
		retaining := exec.Command(os.Args[0], "-test.run=^TestResolvedQueryStreamsInBoundedMemory$", "-test.v")
		retaining.Env = append(os.Environ(), "OMNISDK_MEMTEST=1", "OMNISDK_MEMTEST_RETAIN=1")
		control, err := retaining.CombinedOutput()
		if err == nil || !strings.Contains(string(control), fmt.Sprintf("exceeds %d bytes", bound)) {
			t.Fatalf("full-retention control did not trigger the memory limit: %v\n%s", err, control)
		}
		t.Logf("full-retention control correctly failed:\n%s", control)
		return
	}
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	// Distinct deterministic pseudorandom payloads; no shared filler or stored dataset.
	payload := func(row int) string {
		var raw [768]byte
		var seed [16]byte
		binary.LittleEndian.PutUint64(seed[:8], uint64(row))
		for block := range len(raw) / sha256.Size {
			binary.LittleEndian.PutUint64(seed[8:], uint64(block))
			sum := sha256.Sum256(seed[:])
			copy(raw[block*sha256.Size:], sum[:])
		}
		return base64.StdEncoding.EncodeToString(raw[:])
	}
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/token") {
			fmt.Fprint(w, `{"access_token":"tok"}`)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
		var b strings.Builder
		b.WriteString(`{"items":[`)
		for i := 0; i < perPage; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"name":"b-%d-%d","location":%q}`, page, i, payload(page*perPage+i))
		}
		b.WriteString(`]`)
		if page+1 < pages {
			fmt.Fprintf(&b, `,"nextPageToken":"%d"`, page+1)
		}
		b.WriteString(`}`)
		served.Add(int64(b.Len()))
		fmt.Fprint(w, b.String())
	}))
	defer srv.Close()

	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_google.storage.buckets")
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New(
		[]query.Join{query.NewJoin(query.NewResource("b", "google.storage.buckets"), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("", "project"), query.NewLiteral("demo"))},
		[]query.Output{
			query.NewOutput("name", query.NewColumn("b", "name")),
			query.NewOutput("location", query.NewColumn("b", "location")),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"b": tbl})
	if err != nil {
		t.Fatal(err)
	}
	// Pin read-ahead for this fixed heap budget; the separate read-ahead test
	// covers the configured producer/consumer limits. Do not depend on defaults
	// and scheduler timing while sampling process-wide heap use.
	streamArgs := omnisdk.Args{Endpoint: srv.URL, Params: res.Params(), Tuning: omnisdk.Tuning{RowsAhead: 128, PagesAhead: 1}}
	call := testClient(nil)
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, res.Graph(), streamArgs)
	if os.Getenv("OMNISDK_MEMTEST_TXN") == "1" {
		caller, _ := accessContractCaller(t, true)
		session, sessionErr := omnisdk.NewTransactionSession(caller)
		if sessionErr != nil {
			t.Fatal(sessionErr)
		}
		defer session.Close()
		handle, beginErr := session.Begin(callerClient(nil, caller), omnisdk.TransactionConfig{Collection: "memory", State: t.TempDir()})
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		call = callerClient(nil, caller)
		pl = session.Plan(handle, corpus, res.Graph(), nil, streamArgs)
	}
	if err != nil {
		t.Fatal(err)
	}

	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	base := heap()
	rows, err := pl.Open(call)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	retainAll := os.Getenv("OMNISDK_MEMTEST_RETAIN") == "1"
	var retained []omnisdk.Row
	var outputBytes int64
	var peak uint64
	// Track live heap against cumulative verified output, without retaining output rows.
	var samples []struct{ output, heap int64 }
	for rows.Next() {
		row := rows.Row()
		name, nameOK := row["name"].(string)
		location, locationOK := row["location"].(string)
		if !nameOK || !locationOK || name != fmt.Sprintf("b-%d-%d", n/perPage, n%perPage) || location != payload(n) {
			t.Fatalf("output row %d is missing, duplicated, reordered or corrupted", n)
		}
		if retainAll {
			retained = append(retained, omnisdk.Row{"name": name, "location": location})
		}
		outputBytes += int64(len(name) + len(location))
		n++
		if n%perPage == 0 {
			h := heap()
			if h > peak {
				peak = h
			}
			samples = append(samples, struct{ output, heap int64 }{outputBytes, int64(h)})
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != pages*perPage {
		t.Fatalf("rows = %d, want %d", n, pages*perPage)
	}
	if outputBytes < 2*bound {
		t.Fatalf("verified output %d bytes is insufficient for the %d-byte retention limit", outputBytes, bound)
	}
	runtime.KeepAlive(retained)
	grew := int64(peak) - int64(base)
	t.Logf("verified %d rows, %d output bytes; served %d bytes; sampled post-GC heap growth %d bytes (limit %d)", n, outputBytes, served.Load(), grew, bound)
	if grew > bound {
		t.Errorf("sampled post-GC heap growth %d exceeds %d bytes", grew, bound)
	}
	// Require reclamation over substantial output intervals in both halves,
	// despite transient heap fluctuations already constrained by the peak limit.
	plateaus, shrinks := 0, 0
	for half := range 2 {
		section := samples[half*len(samples)/2 : (half+1)*len(samples)/2]
		stable := false
		for start := range section {
			for end := start + 1; end < len(section); end++ {
				if section[end].output-section[start].output >= 8<<20 && section[end].heap <= section[start].heap {
					t.Logf("half %d: output advanced %d bytes; live heap changed %+d bytes", half+1, section[end].output-section[start].output, section[end].heap-section[start].heap)
					stable = true
					break
				}
			}
			if stable {
				plateaus++
				break
			}
		}
	}
	for i := 1; i < len(samples); i++ {
		if samples[i].heap < samples[i-1].heap && samples[i].output > samples[i-1].output {
			shrinks++
		}
	}
	t.Logf("memory trace: %d page checkpoints, %d non-growing output intervals, %d shrinking intervals while output advanced", len(samples), plateaus, shrinks)
	if plateaus != 2 || shrinks == 0 {
		t.Errorf("expected no net heap growth over an 8 MiB output interval in both halves and shrinking heap during output; plateaus=%d shrinking=%d", plateaus, shrinks)
	}
}

// Read-ahead is the caller's: bounded, a reader that stops after one row stops the paging a few
// pages on; unbounded, every page is fetched whether or not anyone reads it.
func TestReadAheadIsTunable(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	const pages = 200
	fetched := func(tuning omnisdk.Tuning) int64 {
		var served atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/token") {
				fmt.Fprint(w, `{"access_token":"tok"}`)
				return
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
			served.Add(1)
			if page+1 < pages {
				fmt.Fprintf(w, `{"items":[{"name":"b-%d"}],"nextPageToken":"%d"}`, page, page+1)
				return
			}
			fmt.Fprintf(w, `{"items":[{"name":"b-%d"}]}`, page)
		}))
		defer srv.Close()
		g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("b", "stackql_unstable_google.storage.buckets", nil)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, g, omnisdk.Args{Endpoint: srv.URL,
			Params: map[string]string{"project": "demo"}, Tuning: tuning})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := pl.Open(testClient(context.Background()))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("no first row: %v", rows.Err())
		}
		// Let the producers run as far ahead as they are allowed.
		deadline := time.Now().Add(3 * time.Second)
		for last := int64(-1); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			n := served.Load()
			if n == last || n == pages {
				break
			}
			last = n
		}
		return served.Load()
	}
	if n := fetched(omnisdk.Tuning{RowsAhead: 1, PagesAhead: 1}); n > pages/4 {
		t.Errorf("bounded: fetched %d of %d pages for one row read", n, pages)
	}
	if n := fetched(omnisdk.Tuning{RowsAhead: -1, PagesAhead: -1}); n != pages {
		t.Errorf("unbounded: fetched %d of %d pages", n, pages)
	}
}

// A cursor dropped without Close does not leave its run parked: once the cursor is collected, the run
// is cancelled, and the page request it had in flight is abandoned.
func TestDroppedRowsCancelTheRun(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	cancelled := make(chan struct{}, 1)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"tok"}`)
		case r.URL.Query().Get("pageToken") == "":
			fmt.Fprint(w, `{"items":[{"name":"a"}],"nextPageToken":"p2"}`)
		default:
			// The second page never answers; only the run being cancelled ends this request.
			select {
			case <-r.Context().Done():
				cancelled <- struct{}{}
			case <-stop:
			}
		}
	}))
	defer srv.Close()
	defer close(stop)

	readOneAndDrop(t, srv.URL)
	deadline := time.After(10 * time.Second)
	for {
		runtime.GC()
		select {
		case <-cancelled:
			return
		case <-deadline:
			t.Fatal("the run outlived its dropped cursor")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// A read the caller cancels ends quietly. One cut short by a deadline, or cancelled with a cause, reports
// it: rows are missing that nobody chose to give up.
func TestReadCutShortReportsWhy(t *testing.T) {
	inFlight := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") == "ready" {
			fmt.Fprint(w, `[{"id":"a"}]`)
			return
		}
		select {
		case inFlight <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	expired := errors.New("grant expired")
	timeout := func(ctx context.Context) (context.Context, func()) {
		ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		return ctx, cancel
	}
	for _, tc := range []struct {
		name, id string
		context  func(context.Context) (context.Context, func())
		tuning   omnisdk.Tuning
		stop     bool
		rows     int
		want     error
	}{
		{name: "cancelled", id: "pending", context: func(ctx context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancel(ctx)
			return ctx, cancel
		}, stop: true},
		{name: "cancelled with a cause", id: "pending", context: func(ctx context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(ctx)
			return ctx, func() { cancel(expired) }
		}, stop: true, want: expired},
		{name: "caller deadline", id: "pending", context: timeout, want: context.DeadlineExceeded},
		{name: "run timeout", id: "pending", context: func(ctx context.Context) (context.Context, func()) {
			return ctx, func() {}
		}, tuning: omnisdk.Tuning{Timeout: 200 * time.Millisecond}, want: context.DeadlineExceeded},
		{name: "finished inside the deadline", id: "ready", context: func(ctx context.Context) (context.Context, func()) {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			return ctx, cancel
		}, rows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("w", "stackql_unstable_widgets.things.widgets", map[string]string{"id": tc.id})}, nil)
			if err != nil {
				t.Fatal(err)
			}
			pl, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, g, omnisdk.Args{Endpoint: srv.URL, Tuning: tc.tuning})
			if err != nil {
				t.Fatal(err)
			}
			select { // drop a signal an earlier case left behind
			case <-inFlight:
			default:
			}
			ctx, cancel := tc.context(t.Context())
			defer cancel()
			rows, err := pl.Open(testClient(ctx))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if tc.stop {
				go func() {
					<-inFlight
					cancel()
				}()
			}
			n := 0
			for rows.Next() {
				n++
			}
			if err := rows.Err(); n != tc.rows || !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("%d rows, err = %v; want %d rows, %v", n, err, tc.rows, tc.want)
			}
		})
	}
}

// readOneAndDrop opens a run, reads one row and returns without closing it, so nothing refers to the
// cursor afterwards.
func readOneAndDrop(t *testing.T, endpoint string) {
	t.Helper()
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("b", "stackql_unstable_google.storage.buckets", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, g, omnisdk.Args{Endpoint: endpoint, Params: map[string]string{"project": "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("no first row: %v", rows.Err())
	}
}

// A GitHub document that declares no pagination still follows the Link header, as any-sdk does by
// default for GitHub.
func TestGithubDefaultsToLinkPagination(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+srv.URL+`/orgs/o/members?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"login":"a"}]`)
			return
		}
		fmt.Fprint(w, `[{"login":"b"}]`)
	}))
	defer srv.Close()
	if n := countRows(t, authRegistry, "stackql_unstable_github.orgs.members",
		omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"org": "o"}}); n != 2 {
		t.Errorf("rows = %d, want both pages", n)
	}
}

// Okta, like GitHub, pages by the Link header when its document declares nothing.
func TestOktaDefaultsToLinkPagination(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+srv.URL+`/orgs/o/members?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"login":"a"}]`)
			return
		}
		fmt.Fprint(w, `[{"login":"b"}]`)
	}))
	defer srv.Close()
	if n := countRows(t, authRegistry, "stackql_unstable_okta.orgs.members",
		omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"org": "o"}}); n != 2 {
		t.Errorf("rows = %d, want both pages", n)
	}
}

// Any other provider whose document declares nothing pages as any-sdk does: a nextPageToken in the
// body, sent back as the pageToken query parameter, until a reply carries none.
func TestOtherProvidersDefaultToPageToken(t *testing.T) {
	var mu sync.Mutex
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.URL.Query().Get("pageToken"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprint(w, `{"items":[{"id":"1"}],"nextPageToken":"p2"}`)
		case "p2":
			fmt.Fprint(w, `{"items":[{"id":"2"}],"nextPageToken":"p3"}`)
		default:
			fmt.Fprint(w, `{"items":[{"id":"3"}]}`)
		}
	}))
	defer srv.Close()
	if n := countRows(t, authRegistry, "stackql_unstable_pager.things.things", omnisdk.Args{Endpoint: srv.URL}); n != 3 {
		t.Errorf("rows = %d, want three pages", n)
	}
	if got := strings.Join(tokens, ","); got != ",p2,p3" {
		t.Errorf("pageToken sent = %q, want none, p2, p3", got)
	}
}

// The defaults never page a request with an effect: a create whose reply carries a nextPageToken is
// sent once.
func TestDefaultPaginationNeverRepeatsAMutation(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int64(0)
		if r.Method == http.MethodPost {
			n = posts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		// Only the first reply offers a next page, so a create that were paged would be sent exactly
		// twice and the test would fail rather than loop.
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","nextPageToken":"more"}`)
			return
		}
		fmt.Fprint(w, `{"id":"2"}`)
	}))
	defer srv.Close()
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewMutationNode("c", "stackql_unstable_pager.things.things", "insert",
		nil, nil, map[string]any{"name": "x"})}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, g, omnisdk.Args{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if posts.Load() != 1 {
		t.Errorf("create sent %d times, want once", posts.Load())
	}
}

// A declaration wins over the defaults: the linked provider declares Link-header paging, so a
// nextPageToken in its body is not followed.
func TestDeclaredPaginationWinsOverTheDefault(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":"1"}]`)
	}))
	defer srv.Close()
	if n := countRows(t, authRegistry, "stackql_unstable_linked.things.items", omnisdk.Args{Endpoint: srv.URL}); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
	if calls.Load() != 1 {
		t.Errorf("requests = %d, want 1: no Link header means no next page", calls.Load())
	}
}
