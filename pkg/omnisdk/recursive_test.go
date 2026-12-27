package omnisdk_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

type recursiveTestPlan func(context.Context) (omnisdk.Rows, error)

func (p recursiveTestPlan) Open(ctx omnisdk.ClientContext) (omnisdk.Rows, error) { return p(ctx) }

func recursiveValues(ids ...string) omnisdk.Plan {
	return recursiveTestPlan(func(context.Context) (omnisdk.Rows, error) {
		rows := make([]omnisdk.Row, 0, len(ids))
		for _, id := range ids {
			rows = append(rows, omnisdk.Row{"id": id})
		}
		return &handleRows{rows: rows}, nil
	})
}

func TestRecursiveFullFrontierAndDistinct(t *testing.T) {
	var frontiers [][]string
	p, err := omnisdk.NewRecursivePlan(recursiveValues("a", "a", "b"),
		func(_ context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
			var ids []string
			for _, row := range frontier {
				ids = append(ids, row["id"].(string))
			}
			frontiers = append(frontiers, ids)
			if len(frontiers) == 1 {
				return recursiveValues("b", "c", "c"), nil
			}
			return recursiveValues("a"), nil
		}, omnisdk.RecursiveOptions{MaxIterations: 4, MaxRows: 20},
		func(row omnisdk.Row) (string, error) { return row["id"].(string), nil })
	if err != nil {
		t.Fatal(err)
	}
	rows := drain(t, p)
	if !reflect.DeepEqual(frontiers, [][]string{{"a", "b"}, {"c"}}) || len(rows) != 3 {
		t.Fatalf("frontiers = %v, rows = %v", frontiers, rows)
	}
}

func TestRecursiveBagLimits(t *testing.T) {
	for _, options := range []omnisdk.RecursiveOptions{
		{MaxIterations: 1, MaxRows: 30}, {MaxIterations: 10, MaxRows: 4},
	} {
		p, err := omnisdk.NewRecursivePlan(recursiveValues("a", "a"),
			func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
				return recursiveValues("a", "a"), nil
			}, options, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := p.Open(testClient(t.Context()))
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for rows.Next() {
			count++
		}
		if rows.Err() == nil || !strings.Contains(rows.Err().Error(), "limit") || count != 4 {
			t.Errorf("rows = %d, error = %v", count, rows.Err())
		}
		_ = rows.Close()
	}
}

func TestRecursiveParallelFrontierCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan string, 3)
	ended := make(chan string, 3)
	p, err := omnisdk.NewRecursivePlan(recursiveValues("a", "b", "c"),
		func(ctx context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
			id := frontier[0]["id"].(string)
			started <- id
			<-ctx.Done()
			ended <- id
			return nil, ctx.Err()
		}, omnisdk.RecursiveOptions{MaxIterations: 5, MaxRows: 10, PerRow: true, Parallelism: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := p.Open(testClient(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for range 3 {
		if !rows.Next() {
			t.Fatalf("seed ended early: %v", rows.Err())
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("two partitions did not execute concurrently")
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(started) != 0 || len(ended) != 2 {
		t.Fatalf("started beyond bound or left active workers: extra started=%d, ended=%d", len(started), len(ended))
	}
}

func TestRecursiveQueryMainEffectBarrier(t *testing.T) {
	for _, relaxed := range []bool{false, true} {
		t.Run(fmt.Sprint(relaxed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stepStarted, release, mainStarted := make(chan struct{}), make(chan struct{}), make(chan struct{})
			source, err := omnisdk.NewRecursivePlan(recursiveValues("seed"),
				func(ctx context.Context, _ []omnisdk.Row) (omnisdk.Plan, error) {
					close(stepStarted)
					select {
					case <-release:
						return recursiveValues(), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}, omnisdk.RecursiveOptions{MaxIterations: 2, MaxRows: 10}, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{
				Address: "test.cte", Columns: map[string]omnisdk.ColumnType{"id": {Type: "string"}},
				Materialize: !relaxed,
			}, func(relation omnisdk.Relation) (omnisdk.Plan, error) {
				return recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
					close(mainStarted)
					return relation.Open(omnisdk.ClientFromContext(ctx), nil)
				}), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() {
				rows, err := plan.Open(testClient(ctx))
				if err == nil {
					if !rows.Next() || rows.Row()["id"] != "seed" || rows.Next() {
						err = errors.New("main received wrong relation rows")
					}
					err = errors.Join(err, rows.Err(), rows.Close())
				}
				finished <- err
			}()
			select {
			case <-stepStarted:
			case <-ctx.Done():
				t.Fatal("recursive term did not start")
			}
			if relaxed {
				select {
				case <-mainStarted:
				case <-ctx.Done():
					t.Fatal("independent main work did not start during recursion")
				}
			} else {
				select {
				case <-mainStarted:
					t.Fatal("main work crossed the materialization barrier")
				default:
				}
			}
			close(release)
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecursiveFailurePreventsMaterializedMainOpen(t *testing.T) {
	failure := errors.New("recursive lookup failed")
	source, err := omnisdk.NewRecursivePlan(recursiveValues("root"),
		func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
			return nil, failure
		}, omnisdk.RecursiveOptions{MaxIterations: 2, MaxRows: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{Address: "test.cte", Materialize: true},
		func(omnisdk.Relation) (omnisdk.Plan, error) {
			return recursiveTestPlan(func(context.Context) (omnisdk.Rows, error) {
				t.Error("main opened after recursive failure")
				return &handleRows{}, nil
			}), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Open(testClient(t.Context())); !errors.Is(err, failure) {
		t.Fatalf("got %v, want %v", err, failure)
	}
}

// requestingValues makes one request attempt, as the transport gate sees it, before returning ids.
func requestingValues(sent *atomic.Int32, ids ...string) omnisdk.Plan {
	return recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
		if err := facade.CheckTransport(ctx, "transport/http/test", http.MethodGet); err != nil {
			return nil, err
		}
		sent.Add(1)
		return recursiveValues(ids...).Open(testClient(ctx))
	})
}

func recursiveIDs(ctx context.Context, p omnisdk.Plan) ([]string, error) {
	rows, err := p.Open(testClient(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		ids = append(ids, fmt.Sprint(rows.Row()["id"]))
	}
	return ids, rows.Err()
}

func TestRecursiveRejectsNegativeBudgets(t *testing.T) {
	for _, options := range []omnisdk.RecursiveOptions{
		{MaxIterations: 1, MaxRows: 1, MaxRequests: -1}, {MaxIterations: 1, MaxRows: 1, MaxDuration: -time.Second},
	} {
		if _, err := omnisdk.NewRecursivePlan(recursiveValues(), func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
			return recursiveValues(), nil
		}, options, nil); err == nil {
			t.Errorf("%+v accepted", options)
		}
	}
}

func TestRecursiveRequestLimitCountsRetriesAndPagesNotTheMainQuery(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  string
	}{{4, ""}, {3, "recursive request limit 3 exceeded"}} {
		t.Run(strconv.Itoa(tc.limit), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				page := r.URL.Query().Get("page")
				if page == "" {
					page = "1"
				}
				fmt.Fprintf(w, `{"items":[{"id":"%s"}],"result_info":{"page":%s,"total_pages":3}}`, page, page)
			}))
			defer srv.Close()
			pages := func() omnisdk.Plan {
				g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("n", "stackql_unstable_numbered.things.items", nil)}, nil)
				if err != nil {
					t.Fatal(err)
				}
				p, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, g, omnisdk.Args{
					Endpoint: srv.URL, Tuning: omnisdk.Tuning{Timeout: 5 * time.Second, RetryTries: 2},
				})
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			// The anchor's first attempt is retried, then it reads three pages: four requests.
			source, err := omnisdk.NewRecursivePlan(pages(), func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
				return recursiveValues(), nil
			}, omnisdk.RecursiveOptions{MaxIterations: 2, MaxRows: 10, MaxRequests: tc.limit}, nil)
			if err != nil {
				t.Fatal(err)
			}
			mainPages, mainOpened := pages(), false
			plan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{
				Address: "test.cte", Columns: map[string]omnisdk.ColumnType{"id": {Type: "string"}}, Materialize: true,
			}, func(relation omnisdk.Relation) (omnisdk.Plan, error) {
				return recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
					mainOpened = true
					if _, err := recursiveIDs(ctx, mainPages); err != nil {
						return nil, err
					}
					return relation.Open(omnisdk.ClientFromContext(ctx), nil)
				}), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ids, err := recursiveIDs(t.Context(), plan)
			if tc.want == "" {
				if err != nil || !reflect.DeepEqual(ids, []string{"1", "2", "3"}) || calls.Load() != 7 {
					t.Fatalf("ids = %v, err = %v, requests = %d; want 3 rows, 4 recursive and 3 main requests", ids, err, calls.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || calls.Load() != 3 || mainOpened {
				t.Fatalf("err = %v, requests = %d, main opened = %t; want %q after 3 requests", err, calls.Load(), mainOpened, tc.want)
			}
		})
	}
}

func TestRecursiveRequestLimitIsSharedByParallelSteps(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  string
	}{{5, ""}, {4, "recursive request limit 4 exceeded"}} {
		t.Run(strconv.Itoa(tc.limit), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var sent, active atomic.Int32
			release := make(chan struct{})
			if tc.want == "" {
				close(release)
			}
			// Over the limit, two leaves hold their requests open until the third is refused.
			leaf := recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
				if err := facade.CheckTransport(ctx, "transport/http/test", http.MethodGet); err != nil {
					return nil, err
				}
				sent.Add(1)
				active.Add(1)
				defer active.Add(-1)
				select {
				case <-release:
					return recursiveValues().Open(testClient(ctx))
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			p, err := omnisdk.NewRecursivePlan(requestingValues(&sent, "root"),
				func(_ context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
					if frontier[0]["id"] == "root" {
						return requestingValues(&sent, "a", "b", "c"), nil
					}
					return leaf, nil
				}, omnisdk.RecursiveOptions{MaxIterations: 5, MaxRows: 10, PerRow: true, Parallelism: 3, MaxRequests: tc.limit}, nil)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := recursiveIDs(ctx, p)
			if active.Load() != 0 {
				t.Fatalf("%d steps still running after the cursor ended", active.Load())
			}
			if tc.want == "" {
				if err != nil || len(ids) != 4 || sent.Load() != 5 {
					t.Fatalf("ids = %v, err = %v, requests = %d", ids, err, sent.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || sent.Load() > int32(tc.limit) {
				t.Fatalf("err = %v, requests = %d; want %q", err, sent.Load(), tc.want)
			}
		})
	}
}

func TestRecursiveRequestLimitCancelsWorkInProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var sent atomic.Int32
	p, err := omnisdk.NewRecursivePlan(requestingValues(&sent, "root"),
		func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
			return recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
				if err := facade.CheckTransport(ctx, "transport/http/test", http.MethodGet); err != nil {
					return nil, err
				}
				refused := facade.CheckTransport(ctx, "transport/http/test", http.MethodGet)
				<-ctx.Done() // the first request is still in flight
				return nil, errors.Join(refused, ctx.Err())
			}), nil
		}, omnisdk.RecursiveOptions{MaxIterations: 5, MaxRows: 10, MaxRequests: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = recursiveIDs(ctx, p)
	if ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), "recursive request limit 2 exceeded") {
		t.Fatalf("err = %v, caller context = %v; want the limit error without waiting for the caller", err, ctx.Err())
	}
}

func TestRecursiveDurationLimit(t *testing.T) {
	for _, tc := range []struct {
		limit time.Duration
		want  string
	}{{3*time.Second + time.Millisecond, ""}, {3*time.Second - time.Millisecond, "recursive duration limit 2.999s exceeded"}} {
		t.Run(tc.limit.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var active atomic.Int32
				// Each of the three steps takes a second.
				p, err := omnisdk.NewRecursivePlan(recursiveValues("0"),
					func(ctx context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
						active.Add(1)
						defer active.Add(-1)
						select {
						case <-time.After(time.Second):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						depth, _ := strconv.Atoi(frontier[0]["id"].(string))
						if depth == 2 {
							return recursiveValues(), nil
						}
						return recursiveValues(strconv.Itoa(depth + 1)), nil
					}, omnisdk.RecursiveOptions{MaxIterations: 10, MaxRows: 10, MaxDuration: tc.limit}, nil)
				if err != nil {
					t.Fatal(err)
				}
				ids, err := recursiveIDs(t.Context(), p)
				if active.Load() != 0 || !reflect.DeepEqual(ids, []string{"0", "1", "2"}) {
					t.Fatalf("ids = %v, %d steps still running", ids, active.Load())
				}
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
			})
		})
	}
}

func TestRecursiveCycleUnderRequestLimit(t *testing.T) {
	for _, union := range []bool{true, false} {
		t.Run(fmt.Sprintf("union=%t", union), func(t *testing.T) {
			var sent atomic.Int32
			var distinct func(omnisdk.Row) (string, error)
			if union {
				distinct = func(row omnisdk.Row) (string, error) { return row["id"].(string), nil }
			}
			p, err := omnisdk.NewRecursivePlan(requestingValues(&sent, "a"),
				func(_ context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
					if frontier[0]["id"] == "a" {
						return requestingValues(&sent, "b"), nil
					}
					return requestingValues(&sent, "a"), nil
				}, omnisdk.RecursiveOptions{MaxIterations: 100, MaxRows: 100, MaxRequests: 5}, distinct)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := recursiveIDs(t.Context(), p)
			if union {
				if err != nil || !reflect.DeepEqual(ids, []string{"a", "b"}) || sent.Load() != 3 {
					t.Fatalf("ids = %v, err = %v, requests = %d; want the cycle closed by UNION", ids, err, sent.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "recursive request limit 5 exceeded") ||
				!reflect.DeepEqual(ids, []string{"a", "b", "a", "b", "a"}) || sent.Load() != 5 {
				t.Fatalf("ids = %v, err = %v, requests = %d; want UNION ALL stopped by the request limit", ids, err, sent.Load())
			}
		})
	}
}

const recursiveHeapIsolationEnv = "OMNISDK_TEST_RECURSIVE_HEAP_ISOLATED"

// recursiveHeapIsolated reports whether the heap profile may run in this
// process. The live heap metric is process-wide, so allocations and frees
// by other tests in the same binary distort it. Outside an isolated
// process this re-runs only the calling test in a fresh one and relays
// its outcome.
func recursiveHeapIsolated(t *testing.T) bool {
	t.Helper()
	if os.Getenv(recursiveHeapIsolationEnv) != "" {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe,
		"-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1", "-test.timeout=10m")
	cmd.Env = append(os.Environ(), recursiveHeapIsolationEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("isolated run:\n%s", out)
	if err != nil {
		t.Fatalf("isolated run failed: %v", err)
	}
	if !bytes.Contains(out, []byte("--- PASS: "+t.Name()+" ")) {
		t.Fatal("isolated run did not execute the heap profile")
	}
	return false
}

func TestRecursiveQueryWorkingSetHeap(t *testing.T) {
	if !recursiveHeapIsolated(t) {
		return
	}
	const pages, pageRows, payloadBytes = 128, 8, 64 << 10
	const pageBytes = pageRows * payloadBytes
	page := func(number int) omnisdk.Plan {
		return recursiveTestPlan(func(context.Context) (omnisdk.Rows, error) {
			rows := make([]omnisdk.Row, pageRows)
			for i := range rows {
				rows[i] = omnisdk.Row{"page": number, "payload": strings.Repeat(string(rune('a'+i)), payloadBytes)}
			}
			return &handleRows{rows: rows}, nil
		})
	}
	heap := func() uint64 {
		runtime.GC()
		samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		metrics.Read(samples)
		return samples[0].Value.Uint64()
	}
	for _, materialize := range []bool{false, true} {
		t.Run(fmt.Sprintf("materialize=%v", materialize), func(t *testing.T) {
			source, err := omnisdk.NewRecursivePlan(page(0),
				func(_ context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
					next := frontier[0]["page"].(int) + 1
					if next == pages {
						return recursiveValues(), nil
					}
					return page(next), nil
				}, omnisdk.RecursiveOptions{MaxIterations: pages, MaxRows: pages * pageRows}, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{Address: "test.cte", Materialize: materialize},
				func(relation omnisdk.Relation) (omnisdk.Plan, error) {
					return recursiveTestPlan(func(ctx context.Context) (omnisdk.Rows, error) {
						return relation.Open(omnisdk.ClientFromContext(ctx), nil)
					}), nil
				})
			if err != nil {
				t.Fatal(err)
			}
			baseline := heap()
			rows, err := plan.Open(testClient(t.Context()))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			halves := [2]uint64{baseline, baseline}
			count := 0
			for rows.Next() {
				if row := rows.Row(); row["page"] != count/pageRows || len(row["payload"].(string)) != payloadBytes {
					t.Fatalf("unexpected row at index %d", count)
				}
				if count%pageRows == 0 {
					half := count / (pages * pageRows / 2)
					halves[half] = max(halves[half], heap())
				}
				count++
			}
			if err := rows.Err(); err != nil || count != pages*pageRows {
				t.Fatalf("read %d rows: %v", count, err)
			}
			peak := max(halves[0], halves[1])
			growth := peak - baseline
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			finished := heap()
			t.Logf("live heap bytes: baseline=%d first-half peak=%d second-half peak=%d after close=%d; expanded page=%d",
				baseline, halves[0], halves[1], finished, pageBytes)
			if materialize && growth < pages*pageBytes/2 {
				t.Fatalf("materialized control did not retain the collection: %d bytes", growth)
			}
			if !materialize {
				if growth > 8*pageBytes {
					t.Fatalf("heap growth %d exceeds eight expanded pages (%d bytes)", growth, 8*pageBytes)
				}
				if halves[0] < baseline+pageBytes/4 || halves[1] > halves[0]+pageBytes || peak < finished+pageBytes/2 {
					t.Fatal("expected heap growth, a steady second half, and reclamation after close")
				}
			}
		})
	}
}
