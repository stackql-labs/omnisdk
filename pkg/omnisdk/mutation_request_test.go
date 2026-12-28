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
	table, err := omnisdk.DescribeMutation(testClient(nil), root, address, "insert")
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
	resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"i": table})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := omnisdk.NewGraphQuery(testClient(nil), root, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := planned.Open(testClient(context.Background()))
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
		table, err := omnisdk.DescribeMutation(testClient(nil), root, address, verb)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"p": table})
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
		planned, err := omnisdk.NewGraphQuery(testClient(nil), root, graph, omnisdk.Args{Endpoint: server.URL})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows, err := planned.Open(testClient(context.Background()))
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
	methods, err := omnisdk.DocMethods(testClient(nil), root, "stackql_unstable_demo", "service", "purchases")
	if err != nil {
		t.Fatal(err)
	}
	if len(methods) != 1 || !slices.Equal(slices.Sorted(slices.Values(methods[0].RequiredParams)), []string{"data__consent", "data__domain"}) {
		t.Fatalf("methods = %+v", methods)
	}
	address := "stackql_unstable_demo.service.purchases"
	table, err := omnisdk.DescribeMutation(testClient(nil), root, address, "insert")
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
	resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"p": table})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := omnisdk.NewGraphQuery(testClient(nil), root, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := planned.Open(testClient(context.Background()))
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

// runMutation resolves and runs one statement against document, served by handler.
func runMutation(t *testing.T, document, address, verb string, target query.Target, where []query.Predicate, returning []query.Output, handler http.HandlerFunc) ([]map[string]any, error) {
	t.Helper()
	root := t.TempDir()
	provider := []byte("name: demo\nproviderServices:\n  service:\n    service: {$ref: service.yaml}\n")
	for name, data := range map[string][]byte{"provider.yaml": provider, "service.yaml": []byte(document)} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	unresolved, err := query.NewMutation(target, nil, where, returning)
	if err != nil {
		t.Fatal(err)
	}
	table, err := omnisdk.DescribeMutation(testClient(nil), root, address, verb)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := omnisdk.Resolve(testClient(nil), unresolved, map[string]omnisdk.Table{"t": table})
	if err != nil {
		return nil, err
	}
	planned, err := omnisdk.NewGraphQuery(testClient(nil), root, resolved.Graph(), omnisdk.Args{Endpoint: server.URL, Params: resolved.Params()})
	if err != nil {
		return nil, err
	}
	rows, err := planned.Open(testClient(context.Background()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		out = append(out, rows.Row())
	}
	return out, rows.Err()
}

// An explicit ” on a required body field is a value, sent as ""; an empty path segment is not.
func TestEmptyStringSatisfiesRequiredBodyField(t *testing.T) {
	const document = `openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /things/{id}:
    put:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [name, filter]
              properties: {name: {type: string}, filter: {type: string}}
      responses:
        '200': {content: {application/json: {schema: {type: object, properties: {id: {type: string}}}}}}
components:
  x-stackQL-resources:
    things:
      methods:
        replace:
          operation: {$ref: '#/paths/~1things~1{id}/put'}
          request: {mediaType: application/json}
          response: {mediaType: application/json}
      sqlVerbs:
        replace: [{$ref: '#/components/x-stackQL-resources/things/methods/replace'}]
`
	const address = "stackql_unstable_demo.service.things"
	var bodies []map[string]any
	handler := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"1"}`)
	}
	replace := query.NewReplace(query.NewResource("t", address),
		query.NewAssignment("name", query.NewLiteral("n")), query.NewAssignment("filter", query.NewLiteral("")))
	byID := func(id string) []query.Predicate {
		return []query.Predicate{query.NewEq(query.NewColumn("", "id"), query.NewLiteral(id))}
	}
	if _, err := runMutation(t, document, address, "replace", replace, byID("1"), nil, handler); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 1 || bodies[0]["filter"] != "" || bodies[0]["name"] != "n" {
		t.Fatalf("bodies = %v", bodies)
	}
	_, err := runMutation(t, document, address, "replace", replace, byID(""), nil, handler)
	if err == nil || !strings.Contains(err.Error(), "id is empty") {
		t.Fatalf("err = %v, want id is empty", err)
	}
}

// cloudControlDocument mirrors awscc: request and response shapes are reached by $ref into
// components/x-cloud-control-schemas, and the resource has no select method.
const cloudControlDocument = `openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /?Action=CreateResource:
    post:
      requestBody:
        required: true
        content: {application/x-amz-json-1.0: {schema: {$ref: '#/components/x-cloud-control-schemas/CreateResourceInput'}}}
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/x-cloud-control-schemas/ProgressEventResponse'}}}}
  /?Action=DeleteResource:
    post:
      requestBody:
        required: true
        content: {application/x-amz-json-1.0: {schema: {$ref: '#/components/x-cloud-control-schemas/DeleteResourceInput'}}}
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/x-cloud-control-schemas/ProgressEventResponse'}}}}
components:
  x-cloud-control-schemas:
    Identifier: {type: string}
    CreateResourceInput:
      type: object
      required: [DesiredState]
      properties: {DesiredState: {type: string}, TypeName: {type: string}}
    DeleteResourceInput:
      type: object
      required: [Identifier]
      properties: {Identifier: {$ref: '#/components/x-cloud-control-schemas/Identifier'}, TypeName: {type: string}}
    ProgressEvent:
      type: object
      properties: {ErrorCode: {type: string}, Identifier: {type: string}, OperationStatus: {type: string}}
    ProgressEventResponse:
      type: object
      properties: {ProgressEvent: {$ref: '#/components/x-cloud-control-schemas/ProgressEvent'}}
  x-stackQL-resources:
    vpcs:
      methods:
        create_resource:
          operation: {$ref: '#/paths/~1?Action=CreateResource/post'}
          request: {mediaType: application/x-amz-json-1.0, base: '{"TypeName": "AWS::EC2::VPC"}'}
          response: {mediaType: application/json, openAPIDocKey: '200', objectKey: $.ProgressEvent}
        delete_resource:
          operation: {$ref: '#/paths/~1?Action=DeleteResource/post'}
          request: {mediaType: application/x-amz-json-1.0, base: '{"TypeName": "AWS::EC2::VPC"}'}
          response: {mediaType: application/json, openAPIDocKey: '200', objectKey: $.ProgressEvent}
      sqlVerbs:
        insert: [{$ref: '#/components/x-stackQL-resources/vpcs/methods/create_resource'}]
        delete: [{$ref: '#/components/x-stackQL-resources/vpcs/methods/delete_resource'}]
`

func cloudControlHandler(t *testing.T, bodies *[]map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		*bodies = append(*bodies, body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ProgressEvent":{"ErrorCode":"","Identifier":"vpc-1","OperationStatus":"IN_PROGRESS"}}`)
	}
}

// DELETE binds a request-body field from WHERE, by its name or its data__ name.
func TestDeleteBindsRequiredBodyFieldFromWhere(t *testing.T) {
	const address = "stackql_unstable_demo.service.vpcs"
	for _, column := range []string{"Identifier", "data__Identifier"} {
		var bodies []map[string]any
		where := []query.Predicate{query.NewEq(query.NewColumn("", column), query.NewLiteral("vpc-1"))}
		if _, err := runMutation(t, cloudControlDocument, address, "delete", query.NewDelete(query.NewResource("t", address)), where, nil, cloudControlHandler(t, &bodies)); err != nil {
			t.Fatalf("%s: %v", column, err)
		}
		if len(bodies) != 1 || bodies[0]["Identifier"] != "vpc-1" || bodies[0]["TypeName"] != "AWS::EC2::VPC" {
			t.Fatalf("%s: bodies = %v", column, bodies)
		}
	}
}

// RETURNING names, and *, resolve against the mutation's own response schema.
func TestReturningResolvesAgainstMutationResponse(t *testing.T) {
	const address = "stackql_unstable_demo.service.vpcs"
	insert := query.NewInsert(query.NewResource("t", address), query.NewAssignment("data__DesiredState", query.NewLiteral(`{"CidrBlock":"10.0.0.0/16"}`)))
	deleteWhere := []query.Predicate{query.NewEq(query.NewColumn("", "Identifier"), query.NewLiteral("vpc-1"))}
	named := []query.Output{
		query.NewOutput("ErrorCode", query.NewColumn("", "ErrorCode")),
		query.NewOutput("OperationStatus", query.NewColumn("", "OperationStatus")),
	}
	star := []query.Output{query.NewOutput("*", query.NewStar(""))}
	for name, tc := range map[string]struct {
		verb      string
		target    query.Target
		where     []query.Predicate
		returning []query.Output
	}{
		"insert named": {"insert", insert, nil, named},
		"insert star":  {"insert", insert, nil, star},
		"delete named": {"delete", query.NewDelete(query.NewResource("t", address)), deleteWhere, named},
	} {
		var bodies []map[string]any
		rows, err := runMutation(t, cloudControlDocument, address, tc.verb, tc.target, tc.where, tc.returning, cloudControlHandler(t, &bodies))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(rows) != 1 || rows[0]["OperationStatus"] != "IN_PROGRESS" {
			t.Fatalf("%s: rows = %v", name, rows)
		}
		if tc.returning[0].Name() == "*" && rows[0]["Identifier"] != "vpc-1" {
			t.Fatalf("%s: rows = %v", name, rows)
		}
	}
}

// armDocument mirrors an ARM PUT: the response nests provisioningState in properties.
const armDocument = `openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /groups/{name}:
    put:
      parameters: [{name: name, in: path, required: true, schema: {type: string}}]
      requestBody:
        required: true
        content: {application/json: {schema: {type: object, properties: {location: {type: string}}}}}
      responses:
        '200': {content: {application/json: {schema: {$ref: '#/components/schemas/Group'}}}}
components:
  schemas:
    Group:
      type: object
      properties:
        id: {type: string}
        properties: {type: object, properties: {provisioningState: {type: string}}}
  x-stackQL-resources:
    groups:
      methods:
        create_or_update:
          operation: {$ref: '#/paths/~1groups~1{name}/put'}
          request: {mediaType: application/json}
          response: {mediaType: application/json, openAPIDocKey: '200'}
      sqlVerbs:
        insert: [{$ref: '#/components/x-stackQL-resources/groups/methods/create_or_update'}]
`

// RETURNING reads a name the response declares only inside one top-level object.
func TestReturningReadsAFieldNestedInTheResponse(t *testing.T) {
	const address = "stackql_unstable_demo.service.groups"
	insert := query.NewInsert(query.NewResource("t", address),
		query.NewAssignment("name", query.NewLiteral("rg1")), query.NewAssignment("location", query.NewLiteral("eastus")))
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"g1","properties":{"provisioningState":"Succeeded"}}`)
	}
	returning := []query.Output{
		query.NewOutput("id", query.NewColumn("", "id")),
		query.NewOutput("provisioningState", query.NewColumn("", "provisioningState")),
	}
	rows, err := runMutation(t, armDocument, address, "insert", insert, nil, returning, handler)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["id"] != "g1" || rows[0]["provisioningState"] != "Succeeded" {
		t.Fatalf("rows = %v", rows)
	}
	ambiguous := strings.Replace(armDocument, "        id: {type: string}\n",
		"        id: {type: string}\n        sku: {type: object, properties: {provisioningState: {type: string}}}\n", 1)
	_, err = runMutation(t, ambiguous, address, "insert", insert, nil, returning[1:], handler)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("err = %v, want ambiguous", err)
	}
}
