package omnisdk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

func TestExplicitReadBodyBindingsDoNotLeakIntoSameNamedQueryParameter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("body binding leaked into query: %s", r.URL.RawQuery)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["limit"] != float64(2) || body["startTime"] != float64(123) {
			t.Errorf("body=%#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"events":[{"timestamp":7}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\n",
		"services/s.yaml": `openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /events:
    post:
      parameters: [{name: limit, in: query, schema: {type: string}}]
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                limit: {type: integer}
                startTime: {type: integer}
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  events:
                    type: array
                    items: {type: object, properties: {timestamp: {type: integer}}}
components:
  x-stackQL-resources:
    events:
      methods:
        list:
          operation: {$ref: '#/paths/~1events/post'}
          response: {mediaType: application/json, objectKey: events}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/events/methods/list'}]
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.events")
	if err != nil {
		t.Fatal(err)
	}
	unresolved, err := query.New([]query.Join{query.NewJoin(query.NewResource("e", "p.s.events"), query.Base)}, []query.Predicate{
		query.NewEq(query.NewColumn("e", "data__limit"), query.NewLiteral(int64(2))),
		query.NewEq(query.NewColumn("e", "data__startTime"), query.NewLiteral(int64(123))),
	}, []query.Output{query.NewOutput("timestamp", query.NewColumn("e", "timestamp")), query.NewOutput("input_limit", query.NewColumn("e", "data__limit")), query.NewOutput("input_time", query.NewColumn("e", "data__startTime"))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"e": table})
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
	if !rows.Next() {
		t.Fatalf("no result: %v", rows.Err())
	}
	if got := rows.Row(); fmt.Sprint(got["input_limit"]) != "2" || fmt.Sprint(got["input_time"]) != "123" {
		t.Fatalf("body alias projection lost its value: %#v", got)
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected continuation: %v", rows.Err())
	}
}

// A SELECT input sent in the body or a header is an argument to the call, so the row comes back
// when the response answers with another value in the same-named column. A query parameter is
// still checked again on the rows.
func TestRequestInputIsNotReappliedToRows(t *testing.T) {
	for _, c := range []struct{ name, column, in string }{
		{"body", "model", "body"},
		{"data__", "data__model", "body"},
		{"header", "model", "header"},
		{"query", "model", "query"},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				sent := map[string]any{"body": body["model"], "header": r.Header.Get("model"), "query": r.URL.Query().Get("model")}[c.in]
				if sent != "jev-latest" || body["state"] != "s" {
					t.Errorf("model %s = %v, body = %#v", c.in, sent, body)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"model":"jev-1.13.0","answers":{"is_urgent":{"noul":0.95}}}`)
			}))
			defer server.Close()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
				t.Fatal(err)
			}
			parameters, bodyModel := "", "model: {type: string}"
			if c.in != "body" {
				parameters, bodyModel = fmt.Sprintf("      parameters: [{name: model, in: %s, required: true, schema: {type: string}}]\n", c.in), ""
			}
			files := map[string]string{
				"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\n",
				"services/s.yaml": fmt.Sprintf(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /v1/systemone:
    post:
%s      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                state: {type: string}
                %s
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  model: {type: string}
                  answers: {type: object}
components:
  x-stackQL-resources:
    evaluations:
      methods:
        evaluate:
          operation: {$ref: '#/paths/~1v1~1systemone/post'}
          response: {mediaType: application/json}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/evaluations/methods/evaluate'}]
`, parameters, bodyModel),
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.evaluations")
			if err != nil {
				t.Fatal(err)
			}
			unresolved, err := query.New([]query.Join{query.NewJoin(query.NewResource("e", "p.s.evaluations"), query.Base)}, []query.Predicate{
				query.NewEq(query.NewColumn("e", "state"), query.NewLiteral("s")),
				query.NewEq(query.NewColumn("e", c.column), query.NewLiteral("jev-latest")),
			}, []query.Output{query.NewOutput("model", query.NewColumn("e", "model"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"e": table})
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
			var got []any
			for rows.Next() {
				got = append(got, rows.Row()["model"])
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			want := []any{"jev-1.13.0"}
			if c.in == "query" {
				want = nil
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("models = %v, want %v", got, want)
			}
		})
	}
}

// A query parameter's alias is sent even when an earlier select method has a response column of that name.
func TestQueryParameterAliasIsSentInEitherSelectOrder(t *testing.T) {
	for _, order := range [][2]string{{"get", "list"}, {"list", "get"}} {
		t.Run(order[0]+"_first", func(t *testing.T) {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.URL.Path+"?"+r.URL.RawQuery)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":{"items":[{"id":"a1","group_id":"decent_dropsy"}]}}`)
			}))
			defer server.Close()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\nconfig: {snake_case_aliases: true}\n",
				"services/s.yaml": fmt.Sprintf(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /v1/agents:
    get:
      parameters: [{name: groupId, in: query, schema: {type: string}}]
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  data:
                    type: object
                    properties:
                      items: {type: array, items: {type: object, properties: {id: {type: string}, group_id: {type: string}}}}
  /v1/agents/{agent_id}:
    get:
      parameters: [{name: agent_id, in: path, required: true, schema: {type: string}}]
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  data: {type: object, properties: {id: {type: string}, group_id: {type: string}}}
components:
  x-stackQL-resources:
    agents:
      methods:
        get:
          operation: {$ref: '#/paths/~1v1~1agents~1{agent_id}/get'}
          response: {mediaType: application/json, objectKey: $.data}
        list:
          operation: {$ref: '#/paths/~1v1~1agents/get'}
          request: {nativeCasing: camel}
          response: {mediaType: application/json, objectKey: $.data.items}
      sqlVerbs:
        select:
          - $ref: '#/components/x-stackQL-resources/agents/methods/%s'
          - $ref: '#/components/x-stackQL-resources/agents/methods/%s'
`, order[0], order[1]),
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.agents")
			if err != nil {
				t.Fatal(err)
			}
			unresolved, err := query.New([]query.Join{query.NewJoin(query.NewResource("a", "p.s.agents"), query.Base)}, []query.Predicate{
				query.NewEq(query.NewColumn("a", "group_id"), query.NewLiteral("decent_dropsy")),
			}, []query.Output{query.NewOutput("id", query.NewColumn("a", "id"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"a": table})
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
			var got []any
			for rows.Next() {
				got = append(got, rows.Row()["id"])
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(sent) != "[/v1/agents?groupId=decent_dropsy]" || fmt.Sprint(got) != "[a1]" {
				t.Fatalf("sent = %v, ids = %v", sent, got)
			}
		})
	}
}

// A dotted query parameter answers to its snake_case alias; an exact declared name still wins.
func TestDottedQueryParameterAlias(t *testing.T) {
	for _, c := range []struct {
		declared      []string
		column, query string
	}{
		{[]string{"date.from"}, "date_from", "date.from=2026-01-01"},
		{[]string{"date.from"}, "date.from", "date.from=2026-01-01"},
		{[]string{"creationDatetime.from"}, "creation_datetime_from", "creationDatetime.from=2026-01-01"},
		{[]string{"date.from", "date_from"}, "date_from", "date_from=2026-01-01"},
		{[]string{"date.from", "date_from"}, "date.from", "date.from=2026-01-01"},
	} {
		t.Run(strings.Join(c.declared, "+")+"/"+c.column, func(t *testing.T) {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.URL.RawQuery)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `[{"bill_id":"b1"}]`)
			}))
			defer server.Close()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
				t.Fatal(err)
			}
			var parameters []string
			for _, name := range c.declared {
				parameters = append(parameters, fmt.Sprintf("{name: %s, in: query, schema: {type: string}}", name))
			}
			files := map[string]string{
				"provider.yaml": "name: p\nproviderServices:\n  s:\n    service: {$ref: 'services/s.yaml'}\nconfig: {snake_case_aliases: true}\n",
				"services/s.yaml": fmt.Sprintf(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /me/bill:
    get:
      parameters: [%s]
      responses:
        '200':
          content:
            application/json:
              schema: {type: array, items: {type: object, properties: {bill_id: {type: string}}}}
components:
  x-stackQL-resources:
    bills:
      methods:
        list:
          operation: {$ref: '#/paths/~1me~1bill/get'}
          request: {nativeCasing: camel}
          response: {mediaType: application/json}
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/bills/methods/list'}]
`, strings.Join(parameters, ", ")),
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			table, err := omnisdk.DescribeTable(testClient(nil), dir, "stackql_unstable_p.s.bills")
			if err != nil {
				t.Fatal(err)
			}
			unresolved, err := query.New([]query.Join{query.NewJoin(query.NewResource("b", "p.s.bills"), query.Base)}, []query.Predicate{
				query.NewEq(query.NewColumn("b", c.column), query.NewLiteral("2026-01-01")),
			}, []query.Output{query.NewOutput("bill_id", query.NewColumn("b", "bill_id"))})
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"b": table})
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
			var got []any
			for rows.Next() {
				got = append(got, rows.Row()["bill_id"])
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(sent) != "["+c.query+"]" || fmt.Sprint(got) != "[b1]" {
				t.Fatalf("sent = %v, bills = %v", sent, got)
			}
		})
	}
}
