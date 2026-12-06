package omnisdk_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

type recursiveTestPlan func(context.Context) (omnisdk.Rows, error)

func (p recursiveTestPlan) Open(ctx context.Context) (omnisdk.Rows, error) { return p(ctx) }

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
		rows, err := p.Open(t.Context())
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
	rows, err := p.Open(ctx)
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
					return relation.Open(ctx, nil)
				}), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() {
				rows, err := plan.Open(ctx)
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
	if _, err := plan.Open(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("got %v, want %v", err, failure)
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
						return relation.Open(ctx, nil)
					}), nil
				})
			if err != nil {
				t.Fatal(err)
			}
			baseline := heap()
			rows, err := plan.Open(t.Context())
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
