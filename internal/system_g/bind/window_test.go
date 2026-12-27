package bind

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/admit"
	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/schedule"
)

type countedSource struct {
	reads  atomic.Int32
	closed atomic.Bool
}

func (s *countedSource) Open(context.Context) facade.Records { return s }
func (s *countedSource) Next(ctx context.Context) bool {
	return ctx.Err() == nil && s.reads.Add(1) <= 10000
}
func (*countedSource) Record() facade.Record { return NewDocRecord(map[string]any{"id": 1}) }
func (*countedSource) Err() error            { return nil }
func (s *countedSource) Close() error        { s.closed.Store(true); return nil }

func TestBindWindowStalledReader(t *testing.T) {
	for _, stop := range []string{"close", "cancel"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lim := admit.NewSemaphore(2)
				ctx, cancel := context.WithCancel(schedule.WithLimiter(buffer.WithAhead(context.Background(), 1, 1), lim))
				defer cancel()
				outer := new(countedSource)
				join := NewBindJoin(1, outer, nil, func(map[string]any) facade.Operator {
					return sliceOp{recs: []facade.Record{outer.Record()}}
				}, nil, 1)
				rows := join.Open(ctx)
				synctest.Wait()
				// One row in the queue and two workers blocked publishing. The
				// remaining 9,997 inputs have not been pulled into waiting workers.
				if got := outer.reads.Load(); got != 3 {
					t.Errorf("pulled %d rows while stalled, want 3", got)
				}
				if stop == "cancel" {
					cancel()
				} else {
					rows.Close()
				}
				synctest.Wait()
				if !outer.closed.Load() {
					t.Error("producer did not exit")
				}
				rows.Close()
				check, done := context.WithTimeout(context.Background(), time.Second)
				defer done()
				for range 2 {
					tok, err := lim.Acquire(check)
					if err != nil {
						t.Fatal(err)
					}
					defer tok.Release()
				}
			})
		})
	}
}

func TestBindPipelineProgressAtOneSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(schedule.WithLimiter(buffer.WithAhead(context.Background(), 1, 1), admit.NewSemaphore(1)), 3*time.Second)
	defer cancel()
	rec := NewDocRecord(map[string]any{"id": "x"})
	var op facade.Operator = sliceOp{recs: []facade.Record{rec}}
	for i := range 3 {
		op = NewBindJoin(int64(i+1), op, nil, func(map[string]any) facade.Operator {
			return sliceOp{recs: []facade.Record{rec, rec, rec, rec}}
		}, nil, 1)
	}
	rows := op.Open(ctx)
	defer rows.Close()
	n := 0
	for rows.Next(ctx) {
		n++
	}
	if rows.Err() != nil || n != 64 {
		t.Fatalf("rows=%d err=%v ctx=%v", n, rows.Err(), ctx.Err())
	}
}
