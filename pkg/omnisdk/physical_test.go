package omnisdk_test

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/pkg/sqlfn"
)

type estimatedRelation struct {
	omnisdk.Relation
	scan, lookup omnisdk.ReadEstimate
	equivalent   bool
}

func (r estimatedRelation) EquivalentScan(key string) bool { return key == "owner" && r.equivalent }
func (r estimatedRelation) ReadCost(bound bool) omnisdk.ReadEstimate {
	if bound {
		return r.lookup
	}
	return r.scan
}

type observedStages struct{ rows atomic.Uint64 }

func (o *observedStages) ObserveSite(site string, requests, bytes, rows uint64) {
	if site != "" {
		o.rows.Add(rows)
	}
}

func TestPhysicalCandidates(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		required, restricted bool
		budget               omnisdk.PlanningBudget
		method               string
		calls                int32
	}{
		{"scan", false, false, omnisdk.PlanningBudget{}, "hash", 1},
		{"small working set", false, false, omnisdk.PlanningBudget{MaxPeakBytes: 32}, "bind", 3},
		{"transfer cost", false, false, omnisdk.PlanningBudget{ByteWeight: 1}, "bind", 3},
		{"mandatory input", true, false, omnisdk.PlanningBudget{}, "bind", 3},
		{"different visibility", false, true, omnisdk.PlanningBudget{}, "bind", 3},
		{"neither fits", false, false, omnisdk.PlanningBudget{MaxRequests: 2, MaxPeakBytes: 32}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, drivers atomic.Int32
			left, err := omnisdk.NewRelation("local.keys", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}}, func(context.Context, map[string]any) (omnisdk.Rows, error) {
				drivers.Add(1)
				return &handleRows{rows: []omnisdk.Row{{"id": "a"}, {"id": "b"}, {"id": "a"}}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			right, err := omnisdk.NewRelation("local.items", []omnisdk.Param{{Name: "owner", Required: tc.required}}, map[string]omnisdk.ColumnType{"owner": {Type: "string"}, "value": {Type: "string"}}, func(_ context.Context, in map[string]any) (omnisdk.Rows, error) {
				calls.Add(1)
				var rows []omnisdk.Row
				for _, key := range []string{"a", "a", "b", "z"} {
					if v, ok := in["owner"]; !ok || v == key {
						rows = append(rows, omnisdk.Row{"owner": key, "value": key})
					}
				}
				return &handleRows{rows: rows}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			q, err := query.New([]query.Join{
				query.NewJoin(query.NewResource("k", left.Address()), query.Base),
				query.NewJoin(query.NewResource("i", right.Address()), query.Inner, query.NewEq(query.NewColumn("k", "id"), query.NewColumn("i", "owner"))),
			}, nil, []query.Output{query.NewOutput("v", query.NewColumn("i", "value"))})
			if err != nil {
				t.Fatal(err)
			}
			tables := map[string]omnisdk.Table{
				"k": estimatedRelation{Relation: left, scan: omnisdk.ReadEstimate{Rows: 3, TransferBytes: 60, WorkingBytes: 8}},
				"i": estimatedRelation{Relation: right, equivalent: !tc.restricted, scan: omnisdk.ReadEstimate{Rows: 4, TransferBytes: 120, WorkingBytes: 8}, lookup: omnisdk.ReadEstimate{Rows: 2, TransferBytes: 10, WorkingBytes: 8}},
			}
			res, reports, err := omnisdk.ResolveWithBudget(testClient(nil), q, tables, sqlfn.SQLite, tc.budget)
			if tc.method == "" {
				if !errors.Is(err, omnisdk.ErrNoCandidate) || res != nil {
					t.Fatalf("%v %v", reports, err)
				}
				for _, r := range reports {
					if r.Selected {
						t.Fatal("selected rejected plan")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.required || tc.restricted {
				if len(reports) != 1 {
					t.Fatalf("unsafe alternative: %v", reports)
				}
			} else if len(reports) != 3 {
				t.Fatalf("expected bind and both hash orientations: %v", reports)
			}
			if tc.name == "scan" {
				// A more expensive scan changes the decision without any I/O.
				item := tables["i"].(estimatedRelation)
				changed := item
				changed.scan.Requests = 10
				tables["i"] = changed
				_, alt, err := omnisdk.ResolveWithBudget(testClient(nil), q, tables, sqlfn.SQLite, tc.budget)
				if err != nil || len(alt) == 0 || !alt[0].Selected || alt[0].Sites[1].Method != "bind" {
					t.Fatalf("scan cost ignored: %v %v", alt, err)
				}
				tables["i"] = item
			}
			selected := 0
			for _, r := range reports {
				if r.Selected {
					selected++
					if r.Sites[1].Method != tc.method || r.Requests != uint64(tc.calls+1) {
						t.Fatalf("wrong candidate: %+v", r)
					}
				}
			}
			if selected != 1 || calls.Load() != 0 || drivers.Load() != 0 {
				t.Fatal("planning must select once without I/O")
			}
			usage := new(observedStages)
			args := omnisdk.Args{SiteObserver: usage, Relations: map[string]omnisdk.Relation{left.Address(): left, right.Address(): right}, SQLPlanning: tc.budget}
			p, err := omnisdk.Prepare(testClient(nil), "unused", omnisdk.SQLStatement(q, tables), omnisdk.NoWAL(), args)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[any]int{}
			for _, row := range drain(t, p) {
				counts[row["v"]]++
			}
			if usage.rows.Load() < 5 {
				t.Fatalf("missing stage outputs: %d", usage.rows.Load())
			}
			if len(counts) != 2 || counts["a"] != 4 || counts["b"] != 1 || calls.Load() != tc.calls || drivers.Load() != 1 {
				t.Fatalf("rows=%v reads=%d,%d candidates=%+v", counts, drivers.Load(), calls.Load(), reports)
			}
		})
	}
}

func TestPlanningRejectsOverflow(t *testing.T) {
	r, err := omnisdk.NewRelation("local.data", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}}, func(context.Context, map[string]any) (omnisdk.Rows, error) {
		t.Fatal("unexpected read")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{query.NewJoin(query.NewResource("x", r.Address()), query.Base), query.NewJoin(query.NewResource("y", r.Address()), query.Cross)}, nil, []query.Output{query.NewOutput("id", query.NewColumn("x", "id"))})
	if err != nil {
		t.Fatal(err)
	}
	tbl := estimatedRelation{Relation: r, scan: omnisdk.ReadEstimate{Requests: math.MaxUint64}}
	_, reports, err := omnisdk.ResolveWithBudget(testClient(nil), q, map[string]omnisdk.Table{"x": tbl, "y": tbl}, sqlfn.SQLite, omnisdk.PlanningBudget{MaxRequests: math.MaxUint64})
	if !errors.Is(err, omnisdk.ErrNoCandidate) || len(reports) != 1 || !reports[0].Overflow {
		t.Fatalf("reports=%v err=%v", reports, err)
	}
}
