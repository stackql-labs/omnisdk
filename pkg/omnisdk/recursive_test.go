package omnisdk_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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
				AllowIndependentWork: relaxed,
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
					t.Fatal("main work crossed the default barrier")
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

func TestRecursiveFailurePreventsDefaultMainOpen(t *testing.T) {
	failure := errors.New("recursive lookup failed")
	source, err := omnisdk.NewRecursivePlan(recursiveValues("root"),
		func(context.Context, []omnisdk.Row) (omnisdk.Plan, error) {
			return nil, failure
		}, omnisdk.RecursiveOptions{MaxIterations: 2, MaxRows: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{Address: "test.cte"},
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
