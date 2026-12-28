package omnisdk_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

func TestStarUsesSelectedOperationSchema(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"provider.yaml": "name: p\nproviderServices:\n  s:\n    name: s\n    service: {$ref: 'services/s.yaml'}\n",
		"services/s.yaml": `openapi: 3.0.0
servers: [{url: 'https://{region}.example.test', variables: {region: {}}}]
paths:
  /items:
    get:
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {listOnly: {type: string}}}
  /items/{id}:
    get:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {detailOnly: {type: string}}}
components:
  x-stackQL-resources:
    items:
      methods:
        list: {operation: {$ref: '#/paths/~1items/get'}}
        get: {operation: {$ref: '#/paths/~1items~1{id}/get'}}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.items")
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []bool{false, true} {
		predicates := []query.Predicate{query.NewEq(query.NewColumn("i", "region"), query.NewLiteral("east"))}
		want := []string{"listOnly"}
		if detail {
			predicates = append(predicates, query.NewEq(query.NewColumn("i", "id"), query.NewLiteral("one")))
			want = []string{"detailOnly"}
		}
		q, err := query.New([]query.Join{query.NewJoin(query.NewResource("i", table.Address()), query.Base)}, predicates, []query.Output{query.NewOutput("", query.NewStar("i"))})
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"i": table})
		if err != nil {
			t.Fatal(err)
		}
		methods := resolved.(omnisdk.SelectedMethods).SelectedMethods()
		variables := methods["i"].(omnisdk.ServerBindings).ServerVariables()
		if !reflect.DeepEqual(variables, []string{"region"}) {
			t.Fatalf("server variables=%v; path id must not be included", variables)
		}
		delete(methods, "i")
		if len(resolved.(omnisdk.SelectedMethods).SelectedMethods()) != 1 {
			t.Fatal("selected methods exposed mutable resolution state")
		}
		var names []string
		for _, col := range resolved.Graph().Projections()[0].Columns() {
			if !strings.HasPrefix(col.Out(), "\x00") {
				names = append(names, col.Out())
			}
		}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("detail=%v: columns=%v want=%v", detail, names, want)
		}
	}
}

func TestStarKeepsDeclaredFieldOverUndeclaredAlias(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"identifier":"ref","pool_mode":"transaction","connection_string":"snake","connectionString":"camel"}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\nconfig: {snake_case_aliases: true}\n",
		"services/s.yaml": `openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /pooler:
    get:
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  data:
                    type: array
                    items: {type: object, properties: {identifier: {type: string}, pool_mode: {type: string}, connection_string: {type: string}}}
components:
  x-stackQL-resources:
    pooler_configs:
      methods:
        list:
          operation: {$ref: '#/paths/~1pooler/get'}
          response: {mediaType: application/json, objectKey: $.data}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/pooler_configs/methods/list'}]
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.pooler_configs")
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.New([]query.Join{query.NewJoin(query.NewResource("c", table.Address()), query.Base)}, nil, []query.Output{query.NewOutput("", query.NewStar("c"))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"c": table})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := omnisdk.NewGraphQuery(testClient(nil), dir, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := plan.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []map[string]any
	for rows.Next() {
		got = append(got, rows.Row())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"identifier": "ref", "pool_mode": "transaction", "connection_string": "snake"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

func TestStarOverScalarRows(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, map[string]string{
			"/abilities": `{"abilities":["teams","sso","advanced_permissions"]}`,
			"/names":     `["one","two"]`,
			"/graphql":   `{"data":{"deploymentRestart":true}}`,
			"/teams":     `{"teams":[{"id":"t1","name":"one"}]}`,
		}[r.URL.Path])
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\n",
		"services/s.yaml": `openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /abilities:
    get:
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {abilities: {type: array, items: {type: string}}}}
  /names:
    get:
      responses:
        '200':
          content:
            application/json:
              schema: {type: array, items: {type: string}}
  /graphql:
    post:
      x-stackQL-graphQL:
        query: 'mutation { deploymentRestart }'
        responseSelection: {jsonPath: '$.data.deploymentRestart'}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {data: {type: object, properties: {deploymentRestart: {type: boolean}}}}}
  /teams:
    get:
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {teams: {type: array, items: {type: object, properties: {id: {type: string}, name: {type: string}}}}}}
components:
  x-stackQL-resources:
    abilities:
      methods:
        list:
          operation: {$ref: '#/paths/~1abilities/get'}
          response: {mediaType: application/json, openAPIDocKey: '200', objectKey: $.abilities}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/abilities/methods/list'}]
    names:
      methods:
        list:
          operation: {$ref: '#/paths/~1names/get'}
          response: {mediaType: application/json, openAPIDocKey: '200', objectKey: '$[*]'}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/names/methods/list'}]
    restarts:
      methods:
        list:
          operation: {$ref: '#/paths/~1graphql/post'}
          response: {mediaType: application/json, openAPIDocKey: '200'}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/restarts/methods/list'}]
    teams:
      methods:
        list:
          operation: {$ref: '#/paths/~1teams/get'}
          response: {mediaType: application/json, openAPIDocKey: '200', objectKey: $.teams}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/teams/methods/list'}]
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		resource string
		columns  map[string]string
		want     []omnisdk.Row
	}{
		{"abilities", map[string]string{"abilities": "string"}, []omnisdk.Row{{"abilities": "teams"}, {"abilities": "sso"}, {"abilities": "advanced_permissions"}}},
		{"names", map[string]string{"column_anon": "string"}, []omnisdk.Row{{"column_anon": "one"}, {"column_anon": "two"}}},
		{"restarts", map[string]string{"deploymentRestart": "boolean"}, []omnisdk.Row{{"deploymentRestart": true}}},
		{"teams", map[string]string{"id": "string", "name": "string"}, []omnisdk.Row{{"id": "t1", "name": "one"}}},
	} {
		t.Run(test.resource, func(t *testing.T) {
			address := "stackql_unstable_p.s." + test.resource
			fields, err := omnisdk.DescribeMethodFields(testClient(nil), dir, address, "list", omnisdk.MethodSchemaOptions{ParamType: "output"})
			if err != nil {
				t.Fatal(err)
			}
			columns := map[string]string{}
			for _, field := range fields {
				columns[field.Name] = field.Type
			}
			if !reflect.DeepEqual(columns, test.columns) {
				t.Fatalf("described columns = %v, want %v", columns, test.columns)
			}
			table, err := omnisdk.DescribeTable(testClient(nil), dir, address)
			if err != nil {
				t.Fatal(err)
			}
			q, err := query.New([]query.Join{query.NewJoin(query.NewResource("r", table.Address()), query.Base)}, nil, []query.Output{query.NewOutput("", query.NewStar("r"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"r": table})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := omnisdk.NewGraphQuery(testClient(nil), dir, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
			if err != nil {
				t.Fatal(err)
			}
			if rows := drain(t, plan); !reflect.DeepEqual(rows, test.want) {
				t.Fatalf("rows = %v, want %v", rows, test.want)
			}
		})
	}
}
