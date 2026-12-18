package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	encoder "github.com/stackql-labs/omnisdk/internal/system_g/endec"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/record"
	"github.com/stackql-labs/omnisdk/internal/system_g/retry"
	"github.com/stackql-labs/omnisdk/internal/system_g/transform"
	"github.com/stackql-labs/omnisdk/internal/system_g/value"
)

type partitionTransport func(*http.Request) (*http.Response, error)

func (f partitionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func partitionResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func partitionContext(t *testing.T, transport partitionTransport, tries int) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ctx = WithClient(ctx, &http.Client{Transport: transport})
	return retry.WithPolicy(ctx, retry.New(retry.Config{
		Tries: tries, Backoff: retry.NewFullJitter(time.Millisecond, time.Millisecond),
	}))
}

func TestHTTPXDetailFanoutDuringNetworkPartition(t *testing.T) {
	const details, tries = 12, 3
	var disconnected atomic.Bool
	disconnected.Store(true)
	var attempts [details]atomic.Int32
	ctx := partitionContext(t, func(req *http.Request) (*http.Response, error) {
		id, err := strconv.Atoi(req.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= details {
			return nil, errors.New("unexpected detail request")
		}
		attempts[id].Add(1)
		if disconnected.Load() {
			return nil, syscall.ENETUNREACH
		}
		return partitionResponse(req.URL.Query().Get("id")), nil
	}, tries)

	var wg sync.WaitGroup
	for id := range details {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			op := Make(Request{Method: http.MethodGet, URL: "https://bucket.test/detail",
				Query: map[string]string{"id": strconv.Itoa(id)}}, nil)(nil)
			rows := op.Open(ctx)
			defer rows.Close()
			if rows.Next(ctx) || !errors.Is(rows.Err(), syscall.ENETUNREACH) {
				t.Errorf("detail %d: expected a network error, got %v", id, rows.Err())
			}
			if got := attempts[id].Load(); got != tries {
				t.Errorf("detail %d: got %d attempts, want %d", id, got, tries)
			}
		}(id)
	}
	wg.Wait()

	disconnected.Store(false)
	for id := range details {
		want := strconv.Itoa(id)
		op := Make(Request{Method: http.MethodGet, URL: "https://bucket.test/detail",
			Query: map[string]string{"id": want}}, nil)(nil)
		if got := collect(t, ctx, op); !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("detail %d after reconnect: got %v", id, got)
		}
		if got := attempts[id].Load(); got != tries+1 {
			t.Errorf("detail %d after reconnect: got %d total attempts, want %d", id, got, tries+1)
		}
	}
}

func TestHTTPXPageRetryAfterNetworkPartition(t *testing.T) {
	var tokens []string
	ctx := partitionContext(t, func(req *http.Request) (*http.Response, error) {
		token := req.URL.Query().Get("page")
		tokens = append(tokens, token)
		switch token {
		case "":
			return partitionResponse(`{"id":1,"next":"p2"}`), nil
		case "p2":
			if len(tokens) <= 3 {
				return nil, syscall.ENETUNREACH
			}
			return partitionResponse(`{"id":2,"next":"p3"}`), nil
		case "p3":
			return partitionResponse(`{"id":3}`), nil
		default:
			return nil, errors.New("unexpected page token")
		}
	}, 3)

	op := Make(Request{Method: http.MethodGet, URL: "https://query.test/rows",
		Continuation: Continuation{Kind: ContPaginate, NextTokenPath: "next", TokenParam: "page"}}, nil)(nil)
	// Only the failed page should be retried, and each successful page should be emitted once.
	observed := collect(t, ctx, op)
	if want := []string{`{"id":1,"next":"p2"}`, `{"id":2,"next":"p3"}`, `{"id":3}`}; !reflect.DeepEqual(observed, want) {
		t.Errorf("pages = %v, want %v", observed, want)
	}
	if want := []string{"", "p2", "p2", "p2", "p3"}; !reflect.DeepEqual(tokens, want) {
		t.Errorf("requested tokens = %v, want %v", tokens, want)
	}
}

// Model a reader that persists its next page token after writing a complete page.
func TestHTTPXBigQueryJSONLResumeFromSavedToken(t *testing.T) {
	const tries = 3
	dir := t.TempDir()
	output, checkpoint := filepath.Join(dir, "rows.jsonl"), filepath.Join(dir, "page-token")
	var tokens []string
	disconnected := true
	transport := func(req *http.Request) (*http.Response, error) {
		token := req.URL.Query().Get("pageToken")
		tokens = append(tokens, token)
		switch token {
		case "":
			return partitionResponse(`{"rows":[{"f":[{"v":"a"}]},{"f":[{"v":"b"}]}],"pageToken":"p2"}`), nil
		case "p2":
			if disconnected {
				return nil, syscall.ENETUNREACH
			}
			return partitionResponse(`{"rows":[{"f":[{"v":"c"}]}]}`), nil
		default:
			return nil, errors.New("unexpected BigQuery page token")
		}
	}

	run := func(token string) error {
		ctx := partitionContext(t, transport, tries)
		req := Request{Method: http.MethodGet,
			URL:          "https://bigquery.test/bigquery/v2/projects/p/datasets/d/tables/t/data",
			Query:        map[string]string{"pageToken": token},
			Continuation: Continuation{Kind: ContPaginate, NextTokenPath: "pageToken", TokenParam: "pageToken"}}
		rows := Make(req, nil)(nil).Open(ctx)
		defer rows.Close()
		file, err := os.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		enc := encoder.NewJSONLEncoder()
		for rows.Next(ctx) {
			var page struct {
				Rows      []any  `json:"rows"`
				PageToken string `json:"pageToken"`
			}
			payload := rows.Record().Get(facade.AnonymousPayload)
			if err := json.NewDecoder(payload.Reader()).Decode(&page); err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Rows {
				rec := record.NewRecord(map[string]facade.Value{
					facade.AnonymousPayload: value.NewDocValue([]any{row}),
				})
				if _, err := enc.Encode(file, rec); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(checkpoint, []byte(page.PageToken), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		return rows.Err()
	}

	if err := run(""); !errors.Is(err, syscall.ENETUNREACH) {
		t.Fatalf("first run error = %v, want network unreachable", err)
	}
	saved, err := os.ReadFile(checkpoint)
	if err != nil || string(saved) != "p2" {
		t.Fatalf("saved checkpoint = %q, err = %v", saved, err)
	}
	disconnected = false
	if err := run(string(saved)); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if want := []string{"", "p2", "p2", "p2", "p2"}; !reflect.DeepEqual(tokens, want) {
		t.Errorf("requested tokens = %v, want %v", tokens, want)
	}
	got, err := os.ReadFile(output)
	want := "{\"f\":[{\"v\":\"a\"}]}\n{\"f\":[{\"v\":\"b\"}]}\n{\"f\":[{\"v\":\"c\"}]}\n"
	if err != nil || string(got) != want {
		t.Fatalf("JSONL = %q, err = %v, want %q", got, err, want)
	}
}

// eofConn is one server connection; requests counts the requests read on it.
type eofConn struct {
	net.Conn
	requests atomic.Int32
}

type eofConnKey struct{}

// eofServer serves handle over HTTP/1.1, or HTTP/2 over TLS, to a clone of the default transport:
// the one the SDK sends with. It returns the server URL, the connection count and the transport.
func eofServer(t *testing.T, h2 bool, handle func(http.ResponseWriter, *http.Request, *eofConn)) (string, *atomic.Int32, partitionTransport) {
	t.Helper()
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h2 != (r.ProtoMajor == 2) {
			t.Errorf("served over %s", r.Proto)
		}
		c := r.Context().Value(eofConnKey{}).(*eofConn)
		c.requests.Add(1)
		handle(w, r, c)
	}))
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		conns.Add(1)
		return context.WithValue(ctx, eofConnKey{}, &eofConn{Conn: c})
	}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	t.Cleanup(tr.CloseIdleConnections)
	return srv.URL, &conns, tr.RoundTrip
}

// dropBody sends the headers and half of body, then drops the connection.
func dropBody(w http.ResponseWriter, c *eofConn, body string) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = io.WriteString(w, body[:len(body)/2])
	w.(http.Flusher).Flush()
	_ = c.Close()
}

func eofProtocols(t *testing.T, test func(t *testing.T, h2 bool)) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP/1.1", true: "HTTP/2"}[h2], func(t *testing.T) { test(t, h2) })
	}
}

// The server closes a keep-alive connection as the client reuses it: a read still succeeds.
func TestHTTPXReadOnStaleKeepAliveConnection(t *testing.T) {
	eofProtocols(t, func(t *testing.T, h2 bool) {
		var closed atomic.Int32
		url, conns, transport := eofServer(t, h2, func(w http.ResponseWriter, r *http.Request, c *eofConn) {
			// Closing on arrival stands in for the close racing reuse: an idle close the client
			// sees first never reaches a request.
			if c.requests.Load() == 2 {
				closed.Add(1)
				_ = c.Close()
				return
			}
			fmt.Fprint(w, r.URL.Path)
		})
		ctx := partitionContext(t, transport, 3)
		for _, path := range []string{"/first", "/second"} {
			op := Make(Request{Method: http.MethodGet, URL: url + path}, nil)(nil)
			if got := collect(t, ctx, op); !reflect.DeepEqual(got, []string{path}) {
				t.Errorf("%s: got %v", path, got)
			}
		}
		if c, n := closed.Load(), conns.Load(); c != 1 || n != 2 {
			t.Errorf("closed %d reused connections over %d connections, want 1 over 2", c, n)
		}
	})
}

// The server drops the connection partway through the body: the read is retried and the body
// is emitted once.
func TestHTTPXReadRetriedAfterBodyEOF(t *testing.T) {
	eofProtocols(t, func(t *testing.T, h2 bool) {
		body := strings.Repeat(`{"key":"object"}`, 64)
		var attempts atomic.Int32
		url, _, transport := eofServer(t, h2, func(w http.ResponseWriter, _ *http.Request, c *eofConn) {
			if attempts.Add(1) == 1 {
				dropBody(w, c, body)
				return
			}
			_, _ = io.WriteString(w, body)
		})
		ctx := partitionContext(t, transport, 3)
		op := Make(Request{Method: http.MethodGet, URL: url + "/objects"}, nil)(nil)
		if got := collect(t, ctx, op); !reflect.DeepEqual(got, []string{body}) {
			t.Errorf("got %d records, want the whole body once", len(got))
		}
		if got := attempts.Load(); got != 2 {
			t.Errorf("attempts = %d, want 2", got)
		}
	})
}

// S3 ListObjectsV2 shape: page two drops mid-body once; each page is emitted exactly once.
func TestHTTPXXMLPageRetriedAfterBodyEOF(t *testing.T) {
	page := func(token string, keys ...string) string {
		var b strings.Builder
		b.WriteString("<ListBucketResult>")
		for _, k := range keys {
			fmt.Fprintf(&b, "<Contents><Key>%s</Key></Contents>", k)
		}
		if token != "" {
			fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", token)
		}
		b.WriteString("</ListBucketResult>")
		return b.String()
	}
	pages := map[string]string{"": page("p2", "a", "b"), "p2": page("p3", "c", "d"), "p3": page("", "e")}
	var mu sync.Mutex
	var tokens []string
	url, _, transport := eofServer(t, false, func(w http.ResponseWriter, r *http.Request, c *eofConn) {
		token := r.URL.Query().Get("continuation-token")
		mu.Lock()
		tokens = append(tokens, token)
		first := token == "p2" && len(tokens) == 2
		mu.Unlock()
		if first {
			dropBody(w, c, pages[token])
			return
		}
		_, _ = io.WriteString(w, pages[token])
	})
	ctx := partitionContext(t, transport, 3)
	op := Make(Request{Method: http.MethodGet, URL: url + "/bucket",
		Continuation: Continuation{Kind: ContPaginate, NextTokenPath: "NextContinuationToken",
			TokenParam: "continuation-token"}}, transform.NewXMLToAgnostic())(nil)
	if got, want := collect(t, ctx, op), []string{pages[""], pages["p2"], pages["p3"]}; !reflect.DeepEqual(got, want) {
		t.Errorf("pages = %v, want %v", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"", "p2", "p2", "p3"}; !reflect.DeepEqual(tokens, want) {
		t.Errorf("requested tokens = %v, want %v", tokens, want)
	}
}

// A mutation that reached the server and got an EOF may have taken effect: it is sent once.
// Effects run with retries disabled (pkg/omnisdk retryNever) over a policy that would retry.
func TestHTTPXMutationEOFIsNotRetried(t *testing.T) {
	var posts atomic.Int32
	url, conns, transport := eofServer(t, false, func(w http.ResponseWriter, r *http.Request, c *eofConn) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			_ = c.Close()
			return
		}
		fmt.Fprint(w, "ok")
	})
	ctx := partitionContext(t, transport, 3)
	// Warm a keep-alive connection, so the mutation goes out on a reused one.
	collect(t, ctx, Make(Request{Method: http.MethodGet, URL: url + "/warm"}, nil)(nil))
	rows := Make(Request{Method: http.MethodPost, URL: url + "/objects"}, nil)(nil).Open(retry.Disable(ctx))
	defer rows.Close()
	if rows.Next(ctx) || rows.Err() == nil {
		t.Fatalf("mutation: want a transport error, got err = %v", rows.Err())
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("mutation sent %d times, want 1", got)
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("connections = %d, want 1 (no replay)", got)
	}
}
