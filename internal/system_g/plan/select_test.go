package plan

import (
	"context"
	"math"
	"testing"

	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type sampleCost struct{ requests, bytes, peak uint64 }

func (s sampleCost) EstimatedRequests() uint64      { return s.requests }
func (s sampleCost) EstimatedPeakBytes() uint64     { return s.peak }
func (s sampleCost) EstimatedTransferBytes() uint64 { return s.bytes }

func TestChooseWeightedCosts(t *testing.T) {
	offers := []sampleCost{{1, math.MaxUint64, 1}, {2, 3, 4}, {2, 3, 2}, {2, 3, 2}}
	for _, tc := range []struct {
		requests, memory, rw, bw uint64
		want                     int
	}{
		{0, 0, 0, 0, 0},
		{0, 0, math.MaxUint64, math.MaxUint64, 2},
		{1, 1, 1, 1, 0},
		{0, 2, 0, 1, 2},
	} {
		if got := Choose(offers, tc.requests, tc.memory, tc.rw, tc.bw); got != tc.want {
			t.Errorf("Choose(%+v)=%d", tc, got)
		}
	}
	if Choose(offers[1:], 1, 0, 0, 0) != -1 {
		t.Fatal("selected over-budget candidate")
	}
}

func TestPipelineBuildDoesNotInvokeSource(t *testing.T) {
	opens := 0
	root := NewExchangeSpec("source", nil, []string{"x"}, func(map[string]any) facade.Operator {
		opens++
		return seedOp{rec: bind.NewDocRecord(map[string]any{"x": opens})}
	}, nil)
	layout, err := buildPipeline(NewPlan([]ExchangeSpec{root}, nil, nil, nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if opens != 0 {
		t.Fatal("building layout invoked the source")
	}
	for want := 1; want <= 2; want++ {
		op, err := layout.instantiate(1)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		rows := op.Open(ctx)
		if !rows.Next(ctx) {
			t.Fatalf("missing row: %v", rows.Err())
		}
		row, ok := bind.DocMap(rows.Record())
		if !ok || row["x"] != want {
			t.Fatalf("unexpected result %v", row)
		}
		if rows.Next(ctx) || rows.Err() != nil {
			t.Fatalf("expected EOF, err=%v", rows.Err())
		}
		rows.Close()
	}
}
