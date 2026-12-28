package omnisdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/pkg/sqlfn"
)

type handleRows struct {
	rows   []omnisdk.Row
	index  int
	closed *atomic.Int32
	err    error
}

func (r *handleRows) Next() bool       { r.index++; return r.index <= len(r.rows) }
func (r *handleRows) Row() omnisdk.Row { return r.rows[r.index-1] }
func (r *handleRows) Err() error       { return r.err }
func (r *handleRows) Close() error {
	if r.closed != nil {
		r.closed.Add(1)
	}
	return nil
}

func TestRelationHandlesResolveAndBindDependentReads(t *testing.T) {
	var opened, closed atomic.Int32
	source, err := omnisdk.NewRelation("local.source", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) {
			opened.Add(1)
			return &handleRows{rows: []omnisdk.Row{{"id": "a"}, {"id": "b"}}, closed: &closed}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	detail, err := omnisdk.NewRelation("nested.details", []omnisdk.Param{{Name: "owner", Required: true}}, map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		func(_ context.Context, inputs map[string]any) (omnisdk.Rows, error) {
			if len(inputs) != 1 {
				return nil, fmt.Errorf("undeclared inputs leaked: %v", inputs)
			}
			opened.Add(1)
			return &handleRows{rows: []omnisdk.Row{{"id": "detail-" + inputs["owner"].(string)}}, closed: &closed}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{
		query.NewJoin(query.NewResource("s", "local.source"), query.Base),
		query.NewJoin(query.NewResource("d", "nested.details"), query.Inner, query.NewCompare(query.Eq, query.NewColumn("d", "owner"), query.NewColumn("s", "id"))),
	}, nil, []query.Output{query.NewOutput("source", query.NewColumn("s", "id")), query.NewOutput("detail", query.NewColumn("d", "id"))})
	if err != nil {
		t.Fatal(err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": source, "d": detail})
	if err != nil {
		t.Fatal(err)
	}
	p, err := omnisdk.NewGraphQuery(testClient(nil), "not-a-registry", res.Graph(), omnisdk.Args{Params: res.Params(), Relations: map[string]omnisdk.Relation{source.Address(): source, detail.Address(): detail}})
	if err != nil {
		t.Fatal(err)
	}
	if opened.Load() != 0 {
		t.Fatal("planning performed IO")
	}
	rows, err := p.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	var got []omnisdk.Row
	for rows.Next() {
		got = append(got, rows.Row())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	want := []omnisdk.Row{{"source": "a", "detail": "detail-a"}, {"source": "b", "detail": "detail-b"}}
	// Independent dependent reads may complete in either order.
	sort.Slice(got, func(i, j int) bool { return got[i]["source"].(string) < got[j]["source"].(string) })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows=%v, want %v", got, want)
	}
	if opened.Load() != 3 || closed.Load() != 3 {
		t.Fatalf("opens=%d closes=%d", opened.Load(), closed.Load())
	}
}

func TestRelationHandlesPreserveErrorsAndRejectMutation(t *testing.T) {
	sentinel := errors.New("database read failed")
	relation, err := omnisdk.NewRelation("db.rows", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}}, func(context.Context, map[string]any) (omnisdk.Rows, error) {
		return &handleRows{rows: []omnisdk.Row{{"id": "first"}}, err: sentinel}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("r", relation.Address(), nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	args := omnisdk.Args{Relations: map[string]omnisdk.Relation{relation.Address(): relation}}
	p, err := omnisdk.NewGraphQuery(testClient(nil), "", g, args)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := p.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	completed := 0
	for rows.Next() {
		completed++
		if rows.Row()["id"] != "first" {
			t.Fatalf("completed row = %v", rows.Row())
		}
	}
	if completed != 1 {
		t.Fatalf("completed rows = %d, want one row before the error", completed)
	}
	if !errors.Is(rows.Err(), sentinel) {
		t.Fatalf("error=%v", rows.Err())
	}
	g, err = omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewMutationNode("r", relation.Address(), "delete", nil, nil, nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = omnisdk.NewGraphQuery(testClient(nil), "", g, args); err == nil {
		t.Fatal("mutation accepted for a read handle")
	}
}

func TestRelationHandlesRequireInputsAndHonorCanceledOpen(t *testing.T) {
	var opened atomic.Int32
	relation, err := omnisdk.NewRelation("db.scoped", []omnisdk.Param{{Name: "account", Required: true}},
		map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) {
			opened.Add(1)
			return &handleRows{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	args := omnisdk.Args{Relations: map[string]omnisdk.Relation{relation.Address(): relation}}
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("r", relation.Address(), nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = omnisdk.NewGraphQuery(testClient(nil), "", g, args); err == nil {
		t.Fatal("missing required input accepted")
	}
	g, err = omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("r", relation.Address(), map[string]string{"account": "explicit"})}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := omnisdk.NewGraphQuery(testClient(nil), "", g, args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rows, err := p.Open(testClient(ctx))
	if err == nil {
		defer rows.Close()
		for rows.Next() {
		}
		err = rows.Err()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
	if opened.Load() != 0 {
		t.Fatal("canceled query opened the relation")
	}
}

func TestRelationReadProjectsConstantsAfterFiltering(t *testing.T) {
	relation, err := omnisdk.NewRelation("local.constants", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) {
			return &handleRows{rows: []omnisdk.Row{{"id": "keep"}, {"id": "drop"}}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{query.NewJoin(query.NewResource("s", relation.Address()), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("s", "id"), query.NewLiteral("keep"))},
		[]query.Output{query.NewOutput("id", query.NewColumn("s", "id")), query.NewOutput("scope", query.NewLiteral("explicit")), query.NewOutput("empty", query.NewLiteral(nil))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": relation})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := omnisdk.NewGraphQuery(testClient(nil), "", resolved.Graph(), omnisdk.Args{Params: resolved.Params(), Relations: map[string]omnisdk.Relation{relation.Address(): relation}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || !reflect.DeepEqual(rows.Row(), omnisdk.Row{"id": "keep", "scope": "explicit", "empty": nil}) {
		t.Fatalf("row=%v err=%v", rows.Row(), rows.Err())
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("continuation=%v", rows.Err())
	}
}

func TestRelationLeftAntiJoinPreservesUnmatchedSource(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprint(empty), func(t *testing.T) {
			left, err := omnisdk.NewRelation("local.left", nil, map[string]omnisdk.ColumnType{"bucket": {Type: "string"}}, func(context.Context, map[string]any) (omnisdk.Rows, error) {
				return &handleRows{rows: []omnisdk.Row{{"bucket": "missing"}}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			right, err := omnisdk.NewRelation("local.right", nil, map[string]omnisdk.ColumnType{"name": {Type: "string"}}, func(context.Context, map[string]any) (omnisdk.Rows, error) {
				values := []omnisdk.Row{{"name": "other"}}
				if empty {
					values = nil
				}
				return &handleRows{rows: values}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			q, err := query.New([]query.Join{
				query.NewJoin(query.NewResource("l", left.Address()), query.Base),
				query.NewJoin(query.NewResource("r", right.Address()), query.Left, query.NewEq(query.NewColumn("l", "bucket"), query.NewColumn("r", "name"))),
			}, []query.Predicate{query.NewTest(query.NewCall("is_null", query.NewColumn("r", "name")))}, []query.Output{query.NewOutput("bucket", query.NewColumn("l", "bucket"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"l": left, "r": right})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := omnisdk.NewGraphQuery(testClient(nil), "", resolved.Graph(), omnisdk.Args{Params: resolved.Params(), Relations: map[string]omnisdk.Relation{left.Address(): left, right.Address(): right}})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := plan.Open(testClient(context.Background()))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("lost unmatched source: %v", rows.Err())
			}
			if rows.Row()["bucket"] != "missing" {
				t.Fatalf("row=%v", rows.Row())
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("continuation=%v", rows.Err())
			}

		})
	}
}

func TestBoundInboxInputIsNotWiredAgainWhenAnotherInputIsMissing(t *testing.T) {
	for _, form := range []query.JoinForm{query.Inner, query.Left} {
		for _, multiple := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/fanout=%v", form, multiple), func(t *testing.T) {
				columns := map[string]omnisdk.ColumnType{"id": {Type: "string"}, "region": {Type: "string"}}
				source, err := omnisdk.NewRelation("local.listing", []omnisdk.Param{{Name: "region", Required: true}}, columns,
					func(_ context.Context, inputs map[string]any) (omnisdk.Rows, error) {
						return &handleRows{rows: []omnisdk.Row{{"id": "one", "region": inputs["region"]}}}, nil
					})
				if err != nil {
					t.Fatal(err)
				}
				detail, err := omnisdk.NewRelation("local.detail", []omnisdk.Param{{Name: "region", Required: true}, {Name: "owner", Required: true}}, columns,
					func(_ context.Context, inputs map[string]any) (omnisdk.Rows, error) {
						if inputs["owner"] != "one" {
							return nil, fmt.Errorf("owner inbox=%v", inputs)
						}
						return &handleRows{rows: []omnisdk.Row{{"id": inputs["owner"], "region": inputs["region"]}}}, nil
					})
				if err != nil {
					t.Fatal(err)
				}
				var predicates []query.Predicate
				for _, alias := range []string{"s", "d"} {
					col := query.NewColumn(alias, "region")
					if multiple {
						predicates = append(predicates, query.NewIn(col, query.NewCollection(query.NewLiteral("east"), query.NewLiteral("west"))))
					} else {
						predicates = append(predicates, query.NewEq(col, query.NewLiteral("east")))
					}
				}
				q, err := query.New([]query.Join{
					query.NewJoin(query.NewResource("s", source.Address()), query.Base),
					query.NewJoin(query.NewResource("d", detail.Address()), form,
						query.NewEq(query.NewColumn("d", "region"), query.NewColumn("s", "region")),
						query.NewEq(query.NewColumn("d", "owner"), query.NewColumn("s", "id"))),
				}, predicates, []query.Output{query.NewOutput("region", query.NewColumn("d", "region"))})
				if err != nil {
					t.Fatal(err)
				}
				res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": source, "d": detail})
				if err != nil {
					t.Fatal(err)
				}
				plan, err := omnisdk.NewGraphQuery(testClient(nil), "unused", res.Graph(), omnisdk.Args{Params: res.Params(), Relations: map[string]omnisdk.Relation{source.Address(): source, detail.Address(): detail}})
				if err != nil {
					t.Fatal(err)
				}
				rows, err := plan.Open(testClient(context.Background()))
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				got := map[any]int{}
				for rows.Next() {
					got[rows.Row()["region"]]++
				}
				if rows.Err() != nil {
					t.Fatal(rows.Err())
				}
				want := map[any]int{"east": 1}
				if multiple {
					want["west"] = 1
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("rows=%v want=%v", got, want)
				}
			})
		}
	}
}

func TestPostgresRelationReadReturnsNativeLiteralValues(t *testing.T) {
	relation, err := omnisdk.NewRelation("local.constants", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) {
			return &handleRows{rows: []omnisdk.Row{{"id": "keep"}, {"id": "drop"}}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{query.NewJoin(query.NewResource("s", relation.Address()), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("s", "id"), query.NewLiteral("keep"))},
		[]query.Output{query.NewOutput("id", query.NewColumn("s", "id")), query.NewOutput("scope", query.NewLiteral("explicit")), query.NewOutput("empty", query.NewLiteral(nil)), query.NewOutput("priority", query.NewLiteral(int64(3000)))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": relation})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := omnisdk.NewGraphQuery(testClient(nil), "", resolved.Graph(), omnisdk.Args{Dialect: sqlfn.Postgres, Params: resolved.Params(), Relations: map[string]omnisdk.Relation{relation.Address(): relation}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || !reflect.DeepEqual(rows.Row(), omnisdk.Row{"id": "keep", "scope": "explicit", "empty": nil, "priority": int64(3000)}) {
		t.Fatalf("row=%v err=%v", rows.Row(), rows.Err())
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("continuation=%v", rows.Err())
	}
}

func TestPostgresRelationFiltersWithColumnExpression(t *testing.T) {
	relation, err := omnisdk.NewRelation("local.constants", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}, "size": {Type: "integer"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) {
			return &handleRows{rows: []omnisdk.Row{{"id": "keep", "size": json.Number("8")}, {"id": "drop", "size": json.Number("-8")}}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{query.NewJoin(query.NewResource("s", relation.Address()), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("s", "size"), query.NewCall("abs", query.NewColumn("s", "size")))},
		[]query.Output{query.NewOutput("id", query.NewColumn("s", "id")), query.NewOutput("scope", query.NewLiteral("explicit")), query.NewOutput("empty", query.NewLiteral(nil)), query.NewOutput("priority", query.NewLiteral(int64(3000)))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": relation})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := omnisdk.NewGraphQuery(testClient(nil), "", resolved.Graph(), omnisdk.Args{Dialect: sqlfn.Postgres, Params: resolved.Params(), Relations: map[string]omnisdk.Relation{relation.Address(): relation}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || !reflect.DeepEqual(rows.Row(), omnisdk.Row{"id": "keep", "scope": "explicit", "empty": nil, "priority": int64(3000)}) {
		t.Fatalf("row=%v err=%v", rows.Row(), rows.Err())
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("continuation=%v", rows.Err())
	}
}

func TestKeyedLeftJoinPartitionsPreserveDuplicatesAndUnmatchedRows(t *testing.T) {
	input := []omnisdk.Row{{"id": "one"}, {"id": "one"}, {"id": "missing"}, {"id": "two"}}
	joined := func(part []omnisdk.Row) map[string]int {
		t.Helper()
		left, err := omnisdk.NewRelation("local.parents", nil, map[string]omnisdk.ColumnType{"id": {Type: "string"}},
			func(context.Context, map[string]any) (omnisdk.Rows, error) { return &handleRows{rows: part}, nil })
		if err != nil {
			t.Fatal(err)
		}
		right, err := omnisdk.NewRelation("local.children", []omnisdk.Param{{Name: "owner", Required: true}}, map[string]omnisdk.ColumnType{"name": {Type: "string"}},
			func(_ context.Context, in map[string]any) (omnisdk.Rows, error) {
				var rows []omnisdk.Row
				if in["owner"] != "missing" {
					rows = []omnisdk.Row{{"name": in["owner"]}, {"name": in["owner"]}}
				}
				return &handleRows{rows: rows}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		q, err := query.New([]query.Join{
			query.NewJoin(query.NewResource("p", left.Address()), query.Base),
			query.NewJoin(query.NewResource("c", right.Address()), query.Left,
				query.NewEq(query.NewColumn("c", "owner"), query.NewColumn("p", "id"))),
		}, nil, []query.Output{query.NewOutput("id", query.NewColumn("p", "id")), query.NewOutput("name", query.NewColumn("c", "name"))})
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"p": left, "c": right})
		if err != nil {
			t.Fatal(err)
		}
		planned, err := omnisdk.NewGraphQuery(testClient(nil), "unused", resolved.Graph(), omnisdk.Args{Params: resolved.Params(), Relations: map[string]omnisdk.Relation{left.Address(): left, right.Address(): right}})
		if err != nil {
			t.Fatal(err)
		}
		bag := map[string]int{}
		for _, row := range drain(t, planned) {
			data, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			bag[string(data)]++
		}
		return bag
	}
	whole := joined(input)
	if whole[`{"id":"one","name":"one"}`] != 4 || whole[`{"id":"missing","name":null}`] != 1 {
		t.Fatalf("incorrect duplicate/unmatched semantics: %v", whole)
	}
	for _, width := range []int{1, 2, 3} {
		parts := map[string]int{}
		for start := 0; start < len(input); start += width {
			for row, count := range joined(input[start:min(start+width, len(input))]) {
				parts[row] += count
			}
		}
		if !reflect.DeepEqual(whole, parts) {
			t.Errorf("partition width %d changed the result: whole=%v parts=%v", width, whole, parts)
		}
	}
}

type costedRelation struct {
	omnisdk.Relation
	rows, bytes uint64
}

func (r costedRelation) JoinCost() (uint64, uint64) { return r.rows, r.bytes }

func TestResolveCostsJoinsAndDefersCrossInput(t *testing.T) {
	for _, dependent := range []bool{false, true} {
		name := "hash"
		if dependent {
			name = "dependent"
		}
		t.Run(name, func(t *testing.T) {
			var step atomic.Int32
			makeSource := func(alias string, position int32, params []omnisdk.Param) omnisdk.Relation {
				t.Helper()
				source, err := omnisdk.NewRelation("local."+alias, params,
					map[string]omnisdk.ColumnType{"id": {Type: "string"}},
					func(_ context.Context, inputs map[string]any) (omnisdk.Rows, error) {
						if got := step.Add(1); got != position {
							return nil, fmt.Errorf("%s opened at step %d, want %d", alias, got, position)
						}
						if len(params) > 0 && inputs["owner"] != "one" {
							return nil, fmt.Errorf("wrong owner: %v", inputs)
						}
						return &handleRows{rows: []omnisdk.Row{{"id": "one"}}}, nil
					})
				if err != nil {
					t.Fatal(err)
				}
				return source
			}

			var params []omnisdk.Param
			joinColumn := "id"
			if dependent {
				params = []omnisdk.Param{{Name: "owner", Required: true}}
				joinColumn = "owner"
			}
			// An unrelated source is first in FROM. In the hash case the smaller
			// input is also declared before the larger one.
			cross := makeSource("cross", 3, nil)
			small := costedRelation{makeSource("small", 2, params), 1, 64}
			large := costedRelation{makeSource("large", 1, nil), 20, 1280}
			q, err := query.New([]query.Join{
				query.NewJoin(query.NewResource("x", cross.Address()), query.Base),
				query.NewJoin(query.NewResource("s", small.Address()), query.Cross),
				query.NewJoin(query.NewResource("l", large.Address()), query.Inner,
					query.NewEq(query.NewColumn("s", joinColumn), query.NewColumn("l", "id"))),
			}, nil, []query.Output{query.NewOutput("id", query.NewColumn("l", "id"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"x": cross, "s": small, "l": large})
			if err != nil {
				t.Fatal(err)
			}
			planned, err := omnisdk.NewGraphQuery(testClient(nil), "unused", resolved.Graph(), omnisdk.Args{
				Relations: map[string]omnisdk.Relation{cross.Address(): cross, small.Address(): small, large.Address(): large},
			})
			if err != nil {
				t.Fatal(err)
			}
			if rows := drain(t, planned); len(rows) != 1 || rows[0]["id"] != "one" {
				t.Fatalf("unexpected rows: %v", rows)
			}
		})
	}
}

// inSubquery runs SELECT w.id FROM widgets w WHERE w.id IN (SELECT v FROM values): the subquery is a
// relation joined onto the required id, which is how a host lowers IN (SELECT ...). It returns the
// rows, the ids requested and the run's error.
func inSubquery(ctx context.Context, t *testing.T, values []any, tuning omnisdk.Tuning, answer func(id string) error) ([]string, []string, error) {
	t.Helper()
	var mu sync.Mutex
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		mu.Lock()
		requested = append(requested, id)
		mu.Unlock()
		if err := answer(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `[{"id":%q}]`, id)
	}))
	defer srv.Close()
	rows := make([]omnisdk.Row, 0, len(values))
	for _, v := range values {
		rows = append(rows, omnisdk.Row{"v": v})
	}
	subquery, err := omnisdk.NewRelation("local.subquery", nil, map[string]omnisdk.ColumnType{"v": {Type: "string"}},
		func(context.Context, map[string]any) (omnisdk.Rows, error) { return &handleRows{rows: rows}, nil })
	if err != nil {
		t.Fatal(err)
	}
	widgets, err := omnisdk.DescribeTable(testClient(nil), authRegistry, "stackql_unstable_widgets.things.widgets")
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{
		query.NewJoin(query.NewResource("s", "local.subquery"), query.Base),
		query.NewJoin(query.NewResource("w", "stackql_unstable_widgets.things.widgets"), query.Inner,
			query.NewEq(query.NewColumn("w", "id"), query.NewColumn("s", "v"))),
	}, nil, []query.Output{query.NewOutput("id", query.NewColumn("w", "id"))})
	if err != nil {
		t.Fatal(err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"s": subquery, "w": widgets})
	if err != nil {
		t.Fatal(err)
	}
	p, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, res.Graph(), omnisdk.Args{Endpoint: srv.URL, Params: res.Params(), Tuning: tuning,
		Relations: map[string]omnisdk.Relation{subquery.Address(): subquery}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	open, err := p.Open(testClient(ctx))
	if err == nil {
		for open.Next() {
			got = append(got, fmt.Sprint(open.Row()["id"]))
		}
		err = errors.Join(open.Err(), open.Close())
	}
	sort.Strings(got)
	mu.Lock()
	defer mu.Unlock()
	sort.Strings(requested)
	return got, requested, err
}

// IN (SELECT ...) needs nothing new from the SDK: a relation of the subquery's values joined onto a
// required parameter sends one request per value it yields, and a null value sends none. The host
// makes the values distinct (SELECT DISTINCT), since a repeated value is a repeated row of a join.
func TestInSubqueryRelationFeedsARequiredParameter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []any
		want   []string
	}{
		{"distinct", []any{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"null", []any{"a", nil, "b"}, []string{"a", "b"}},
		{"empty", nil, nil},
		{"duplicate", []any{"a", "a", "b"}, []string{"a", "a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, requested, err := inSubquery(t.Context(), t, tc.values, omnisdk.Tuning{}, func(string) error { return nil })
			if err != nil || !reflect.DeepEqual(rows, tc.want) || !reflect.DeepEqual(requested, tc.want) {
				t.Fatalf("rows = %v, requested = %v, err = %v; want %v for both", rows, requested, err, tc.want)
			}
		})
	}
}

func TestInSubqueryRequestsAreBoundedCancellableAndFail(t *testing.T) {
	values := []any{"a", "b", "c", "d", "e", "f"}
	t.Run("bounded", func(t *testing.T) {
		var active, peak atomic.Int32
		_, requested, err := inSubquery(t.Context(), t, values, omnisdk.Tuning{Parallelism: 2}, func(string) error {
			n := active.Add(1)
			defer active.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			return nil
		})
		if err != nil || len(requested) != len(values) || peak.Load() > 2 {
			t.Fatalf("requested = %v, peak = %d, err = %v; want %d requests, at most 2 at once", requested, peak.Load(), err, len(values))
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		_, requested, err := inSubquery(ctx, t, values, omnisdk.Tuning{Parallelism: 1}, func(string) error {
			cancel()
			select {
			case <-release:
			case <-time.After(time.Second):
			}
			return nil
		})
		// A caller's cancel ends a cursor without an error (#108), so only the stop is checked.
		if (err != nil && !errors.Is(err, context.Canceled)) || len(requested) >= len(values) {
			t.Fatalf("requested = %v, err = %v; want the run stopped before every request", requested, err)
		}
	})
	t.Run("failing child", func(t *testing.T) {
		_, _, err := inSubquery(t.Context(), t, values, omnisdk.Tuning{Parallelism: 2}, func(id string) error {
			if id == "c" {
				return errors.New("boom")
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("err = %v, want the failed request's error", err)
		}
	})
}
