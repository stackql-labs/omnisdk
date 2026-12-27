// Command recursive is a black-box Robot test adapter for the public SDK.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("expected registry, mock URL, and execution mode")
	}
	registry, endpoint, mode := args[0], args[1], args[2]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	factory := omnisdk.NewClientContextFactory(omnisdk.ClientOptions{TrustedLocal: true})
	binding, err := omnisdk.LocalBinding()
	if err != nil {
		return err
	}
	call, err := factory.NewCall(ctx, binding)
	if err != nil {
		return err
	}
	defer call.Close()

	folders := func(parent string) (omnisdk.Plan, error) {
		graph, err := omnisdk.NewGraph([]omnisdk.Node{
			omnisdk.NewNode("folder", "stackql_unstable_tree.things.folders", map[string]string{"parent": parent}),
		}, nil)
		if err != nil {
			return nil, err
		}
		return omnisdk.NewGraphQuery(call, registry, graph, omnisdk.Args{Endpoint: endpoint})
	}
	seed, err := folders("root")
	if err != nil {
		return err
	}
	source, err := omnisdk.NewRecursivePlan(seed, func(_ context.Context, frontier []omnisdk.Row) (omnisdk.Plan, error) {
		return folders(frontier[0]["id"].(string))
	}, omnisdk.RecursiveOptions{MaxRows: 100, MaxIterations: 10, PerRow: true, Parallelism: 4},
		func(row omnisdk.Row) (string, error) { return row["id"].(string), nil })
	if err != nil {
		return err
	}
	mainPlan, err := source.WithQuery(omnisdk.RecursiveQueryOptions{
		Address: "robot.cte", Columns: map[string]omnisdk.ColumnType{"id": {Type: "string"}},
		Materialize: mode == "strict",
	}, func(rel omnisdk.Relation) (omnisdk.Plan, error) {
		graph, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("cte", rel.Address(), nil)}, nil)
		if err != nil {
			return nil, err
		}
		dependent, err := omnisdk.NewGraphQuery(call, registry, graph, omnisdk.Args{Relations: map[string]omnisdk.Relation{rel.Address(): rel}})
		if err != nil {
			return nil, err
		}
		independent, err := folders("independent")
		if err != nil {
			return nil, err
		}
		return omnisdk.UnionAll(dependent, independent)
	})
	if err != nil {
		return err
	}
	rows, err := mainPlan.Open(call)
	if err != nil {
		return err
	}
	defer rows.Close()
	encoder := json.NewEncoder(os.Stdout)
	for rows.Next() {
		if err := encoder.Encode(rows.Row()); err != nil {
			return err
		}
	}
	return rows.Err()
}
