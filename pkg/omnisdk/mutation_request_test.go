package omnisdk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

func TestMutationSeparatesBodyFieldsFromURLScope(t *testing.T) {
	root := t.TempDir()
	provider := []byte("name: demo\nproviderServices:\n  service:\n    service: {$ref: service.yaml}\n")
	document := []byte(`openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /zones/{zone}/items:
    post:
      parameters:
        - {name: zone, in: path, required: true, schema: {type: string}}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                zone: {type: string}
                name: {type: string}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {name: {type: string}}}
components:
  x-stackQL-resources:
    items:
      methods:
        insert:
          operation: {$ref: '#/paths/~1zones~1{zone}~1items/post'}
          request: {required: [name]}
          response: {mediaType: application/json}
      sqlVerbs:
        insert: [{$ref: '#/components/x-stackQL-resources/items/methods/insert'}]
`)
	for name, data := range map[string][]byte{"provider.yaml": provider, "service.yaml": document} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	address := "stackql_unstable_demo.service.items"
	table, err := omnisdk.DescribeMutation(root, address, "insert")
	if err != nil {
		t.Fatal(err)
	}
	method := table.Methods()[0]
	required := method.(omnisdk.RequestMetadata).RequestBodySchema().(aot.RequiredSchema).RequiredProperties()
	if !slices.Contains(required, "name") {
		t.Fatalf("missing method-required field: %v", required)
	}
	for _, parameter := range method.Params() {
		if parameter.Name() == "name" && !parameter.Required() {
			t.Fatal("name is not required")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/zones/z/items" {
			t.Errorf("path=%s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["name"] != "new" || len(body) != 1 {
			t.Errorf("scope leaked into body: %v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"name":"new"}`)
	}))
	defer server.Close()
	unresolved, err := query.NewMutation(query.NewInsert(query.NewResource("i", address),
		query.NewAssignment("zone", query.NewLiteral("z")), query.NewAssignment("data__name", query.NewLiteral("new"))), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(unresolved, map[string]omnisdk.Table{"i": table})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := omnisdk.NewGraphQuery(root, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := planned.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// A GraphQL API answers 200 with an errors array; the document's response transform turns that into
// a failed match, which must fail the statement whether or not it reads the response.
func TestFailingResponseTransformFailsTheMutation(t *testing.T) {
	root := t.TempDir()
	provider := []byte("name: demo\nproviderServices:\n  service:\n    service: {$ref: service.yaml}\n")
	document := []byte(`openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /projects:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/schemas/Project'}}}}
  /projects/{id}:
    patch:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/schemas/Project'}}}}
    delete:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/schemas/Project'}}}}
  /projects/{id}/restart:
    post:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/schemas/Project'}}}}
components:
  schemas:
    Project: {type: object, properties: {id: {type: string}, name: {type: string}}}
  x-stackQL-resources:
    projects:
      methods:
        create:
          operation: {$ref: '#/paths/~1projects/post'}
          request: {mediaType: application/json}
          response: &failing
            mediaType: application/json
            openAPIDocKey: '200'
            transform:
              type: golang_template_json_v0.3.0
              body: '{{- if index . "errors" -}}{{- $m := "" -}}{{- range $i, $e := index . "errors" -}}{{- if $i -}}{{- $m = printf "%s; %v" $m (index $e "message") -}}{{- else -}}{{- $m = printf "%v" (index $e "message") -}}{{- end -}}{{- end -}}{{ getRegexpFirstMatch (printf "graphql error: %s" $m) "^(no_graphql_errors)$" }}{{- else -}}{{ toJson . }}{{- end -}}'
        update:
          operation: {$ref: '#/paths/~1projects~1{id}/patch'}
          request: {mediaType: application/json}
          response: *failing
        delete:
          operation: {$ref: '#/paths/~1projects~1{id}/delete'}
          response: *failing
        restart:
          operation: {$ref: '#/paths/~1projects~1{id}~1restart/post'}
          response: *failing
      sqlVerbs:
        insert: [{$ref: '#/components/x-stackQL-resources/projects/methods/create'}]
        update: [{$ref: '#/components/x-stackQL-resources/projects/methods/update'}]
        delete: [{$ref: '#/components/x-stackQL-resources/projects/methods/delete'}]
`)
	for name, data := range map[string][]byte{"provider.yaml": provider, "service.yaml": document} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"errors":[{"message":"Project name is not available"}],"data":null}`)
	}))
	defer server.Close()
	const address = "stackql_unstable_demo.service.projects"
	returning := []query.Output{query.NewOutput("id", query.NewColumn("p", "id"))}
	byID := []query.Predicate{query.NewEq(query.NewColumn("p", "id"), query.NewLiteral("p1"))}
	statement := func(verb string, target query.Target, where []query.Predicate, ret []query.Output) omnisdk.Graph {
		unresolved, err := query.NewMutation(target, nil, where, ret)
		if err != nil {
			t.Fatal(err)
		}
		table, err := omnisdk.DescribeMutation(root, address, verb)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := omnisdk.Resolve(unresolved, map[string]omnisdk.Table{"p": table})
		if err != nil {
			t.Fatal(err)
		}
		return resolved.Graph()
	}
	exec := func(method string) omnisdk.Graph {
		graph, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewExecNode("p", address, method, map[string]string{"id": "p1"}, nil)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return graph
	}
	insert := query.NewInsert(query.NewResource("p", address), query.NewAssignment("data__name", query.NewLiteral("trigger-error")))
	update := query.NewUpdate(query.NewResource("p", address), query.NewAssignment("data__name", query.NewLiteral("trigger-error")))
	for name, graph := range map[string]omnisdk.Graph{
		"insert":           statement("insert", insert, nil, nil),
		"insert returning": statement("insert", insert, nil, returning),
		"update":           statement("update", update, byID, nil),
		"update returning": statement("update", update, byID, returning),
		"exec":             exec("restart"),
		"exec delete":      exec("delete"),
	} {
		planned, err := omnisdk.NewGraphQuery(root, graph, omnisdk.Args{Endpoint: server.URL})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows, err := planned.Open(context.Background())
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if err == nil || !strings.Contains(err.Error(), `in input "graphql error: Project name is not available"`) {
			t.Errorf("%s: err = %v, want the API message", name, err)
		}
	}
}

func TestInsertSendsARequestBodyDeclaredByReference(t *testing.T) {
	root := t.TempDir()
	provider := []byte("name: demo\nproviderServices:\n  service:\n    service: {$ref: service.yaml}\n")
	document := []byte(`openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /v1/domains/purchase:
    post:
      requestBody: {$ref: '#/components/requestBodies/DomainPurchase'}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object, properties: {orderId: {type: integer}}}
components:
  requestBodies:
    DomainPurchase:
      required: true
      content:
        application/json:
          schema: {$ref: '#/components/schemas/DomainPurchase'}
  schemas:
    DomainPurchase:
      type: object
      required: [domain, consent]
      properties:
        domain: {type: string}
        consent: {type: object, properties: {agreedBy: {type: string}}}
        period: {type: integer}
  x-stackQL-resources:
    purchases:
      methods:
        create:
          operation: {$ref: '#/paths/~1v1~1domains~1purchase/post'}
          request: {mediaType: application/json}
          response: {mediaType: application/json}
      sqlVerbs:
        insert: [{$ref: '#/components/x-stackQL-resources/purchases/methods/create'}]
`)
	for name, data := range map[string][]byte{"provider.yaml": provider, "service.yaml": document} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	methods, err := omnisdk.DocMethods(root, "stackql_unstable_demo", "service", "purchases")
	if err != nil {
		t.Fatal(err)
	}
	if len(methods) != 1 || !slices.Equal(slices.Sorted(slices.Values(methods[0].RequiredParams)), []string{"data__consent", "data__domain"}) {
		t.Fatalf("methods = %+v", methods)
	}
	address := "stackql_unstable_demo.service.purchases"
	table, err := omnisdk.DescribeMutation(root, address, "insert")
	if err != nil {
		t.Fatal(err)
	}
	for _, parameter := range table.Methods()[0].Params() {
		if want := parameter.Name() != "period"; parameter.Required() != want {
			t.Errorf("%s required = %v", parameter.Name(), parameter.Required())
		}
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		consent, _ := body["consent"].(map[string]any)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/domains/purchase" || body["domain"] != "new.example" || consent["agreedBy"] != "203.0.113.5" {
			t.Errorf("%s %s body=%v", r.Method, r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"orderId":1}`)
	}))
	defer server.Close()
	unresolved, err := query.NewMutation(query.NewInsert(query.NewResource("p", address),
		query.NewAssignment("data__domain", query.NewLiteral("new.example")),
		query.NewAssignment("data__consent", query.NewLiteral(`{"agreedBy":"203.0.113.5"}`))), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(unresolved, map[string]omnisdk.Table{"p": table})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := omnisdk.NewGraphQuery(root, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := planned.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("requests = %d", calls)
	}
}
