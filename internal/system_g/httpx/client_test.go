package httpx

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

func TestRequestTimeoutCoversHeadersAndBody(t *testing.T) {
	for _, body := range []bool{false, true} {
		for _, sendNode := range []bool{false, true} {
			t.Run(fmtTimeoutCase(body, sendNode), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if body {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				defer srv.Close()
				ctx := WithRequestTimeout(context.Background(), 50*time.Millisecond)
				// A safety deadline also makes regressions finish without hanging the suite.
				ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				rec := NewRequestRecord(http.MethodGet, srv.URL, nil, nil)
				start := time.Now()
				var err error
				if sendNode {
					_, _, err = (&sendExchange{}).send(ctx, rec)
				} else {
					_, _, _, err = (&op{}).sendOnce(ctx, rec)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want deadline exceeded", err)
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Fatalf("request took %s; per-request deadline was not applied", elapsed)
				}
			})
		}
	}
}

// The budget caps each body after decompression, on both send paths; over it nothing is returned.
func TestResponseBudgetAtAndOverLimit(t *testing.T) {
	const limit = 1024
	for _, shape := range []string{"declared", "chunked", "gzip"} {
		for _, size := range []int{limit, limit + 1} {
			for _, sendNode := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/send=%v", shape, size, sendNode), func(t *testing.T) {
					body := strings.Repeat("a", size)
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch shape {
						case "declared":
							w.Header().Set("Content-Length", strconv.Itoa(size))
						case "chunked":
							w.(http.Flusher).Flush()
						case "gzip":
							var zipped bytes.Buffer
							zw := gzip.NewWriter(&zipped)
							_, _ = io.WriteString(zw, body)
							_ = zw.Close()
							if zipped.Len() >= limit {
								t.Errorf("compressed body is %d bytes; only the expanded size may exceed the limit", zipped.Len())
							}
							w.Header().Set("Content-Encoding", "gzip")
							w.Header().Set("Content-Length", strconv.Itoa(zipped.Len()))
							_, _ = w.Write(zipped.Bytes())
							return
						}
						_, _ = io.WriteString(w, body)
					}))
					defer srv.Close()
					ctx := WithMaxResponseBytes(context.Background(), limit)
					rec := NewRequestRecord(http.MethodGet, srv.URL, nil, nil)
					var payload []byte
					var err error
					if sendNode {
						_, payload, err = (&sendExchange{}).send(ctx, rec)
					} else {
						_, payload, _, err = (&op{}).sendOnce(ctx, rec)
					}
					if size <= limit {
						if err != nil || string(payload) != body {
							t.Fatalf("payload=%d bytes error=%v, want the whole body", len(payload), err)
						}
						return
					}
					var budget facade.ResponseBudgetError
					if !errors.As(err, &budget) || budget.ResponseLimit() != limit || budget.RequestURL() != srv.URL || payload != nil {
						t.Fatalf("payload=%d bytes error=%v, want a budget error and no payload", len(payload), err)
					}
				})
			}
		}
	}
}

// A declared oversize fails before the body is read; an undeclared stalled body still hits the request timeout.
func TestResponseBudgetWithStalledBody(t *testing.T) {
	for _, declared := range []bool{true, false} {
		for _, sendNode := range []bool{false, true} {
			t.Run(fmt.Sprintf("declared=%v/send=%v", declared, sendNode), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if declared {
						w.Header().Set("Content-Length", "65")
					}
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				defer srv.Close()
				ctx := WithMaxResponseBytes(WithRequestTimeout(context.Background(), 100*time.Millisecond), 64)
				ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				rec := NewRequestRecord(http.MethodGet, srv.URL, nil, nil)
				var err error
				if sendNode {
					_, _, err = (&sendExchange{}).send(ctx, rec)
				} else {
					_, _, _, err = (&op{}).sendOnce(ctx, rec)
				}
				var budget facade.ResponseBudgetError
				if declared && !errors.As(err, &budget) {
					t.Fatalf("error = %v, want a budget error before reading", err)
				}
				if !declared && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want deadline exceeded", err)
				}
			})
		}
	}
}

func fmtTimeoutCase(body, sendNode bool) string {
	name := "headers"
	if body {
		name = "body"
	}
	if sendNode {
		return name + "/send"
	}
	return name + "/inline"
}

func TestRequestTimeoutPreservesClientOverrideAndParentDeadline(t *testing.T) {
	base := WithRequestTimeout(context.Background(), time.Millisecond)
	client := &http.Client{Timeout: time.Hour}
	ctx, cancel := requestContext(base, client)
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < 59*time.Minute {
		t.Fatal("explicit client timeout was not preserved")
	}
	parent, stop := context.WithTimeout(base, 10*time.Millisecond)
	defer stop()
	ctx, cancel = requestContext(parent, client)
	defer cancel()
	if deadline, _ := ctx.Deadline(); deadline != mustDeadline(parent) {
		t.Fatal("client override extended parent deadline")
	}
	ctx, cancel = requestContext(context.Background(), http.DefaultClient)
	defer cancel()
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 29*time.Second || time.Until(deadline) > DefaultRequestTimeout {
		t.Fatal("unset timeout should use the finite default")
	}
	ctx, cancel = requestContext(WithRequestTimeout(context.Background(), -1), http.DefaultClient)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("negative timeout should explicitly disable the deadline")
	}
}

func mustDeadline(ctx context.Context) time.Time {
	d, _ := ctx.Deadline()
	return d
}

// The send node checks its destination, and every redirect hop, before credentials leave.
func TestSendNodeCredentialDestination(t *testing.T) {
	var collectorHits atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { collectorHits.Add(1) }))
	defer collector.Close()
	stolen := collector.URL + "/steal?key=dummy-secret"
	regional := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, stolen, http.StatusTemporaryRedirect)
	}))
	defer regional.Close()
	policy := &destinationAllowList{allowed: map[string]bool{strings.TrimPrefix(regional.URL, "http://"): true}}
	ctx := requestpolicy.WithCredentialDestinations(context.Background(), "demo", policy)
	for _, target := range []string{stolen, regional.URL + "/redirect"} {
		rec := NewRequestRecord(http.MethodGet, target, http.Header{"X-Api-Key": {"dummy-secret"}}, nil)
		_, _, err := (&sendExchange{}).send(ctx, rec)
		var refused facade.CredentialDestinationError
		if !errors.As(err, &refused) || strings.Contains(err.Error(), "dummy-secret") {
			t.Fatalf("%s: error = %v, want a refusal without the secret", target, err)
		}
	}
	if collectorHits.Load() != 0 {
		t.Fatalf("collector received %d requests", collectorHits.Load())
	}
}

// Checking redirect hops keeps the client's own redirect policy, or net/http's limit of 10.
func TestCheckedRedirectsKeepClientPolicy(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer server.Close()
	allowAll := &destinationAllowList{allowed: map[string]bool{strings.TrimPrefix(server.URL, "http://"): true}}
	ctx := requestpolicy.WithCredentialDestinations(context.Background(), "demo", allowAll)
	rec := NewRequestRecord(http.MethodGet, server.URL+"/loop", nil, nil)
	if _, _, err := (&sendExchange{}).send(ctx, rec); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || hits.Load() != 10 {
		t.Fatalf("hits = %d, error = %v", hits.Load(), err)
	}
	hits.Store(0)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	status, _, err := (&sendExchange{}).send(WithClient(ctx, noFollow), rec)
	if err != nil || status != http.StatusFound || hits.Load() != 1 {
		t.Fatalf("status = %d, hits = %d, error = %v", status, hits.Load(), err)
	}
}
