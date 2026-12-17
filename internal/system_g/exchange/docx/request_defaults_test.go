package docx_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stackql-labs/omnisdk/internal/system_g/awsv4"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/pkg/docparse/stackqldoc"
)

func TestRequestFallbackPreservesVendorMediaTypeAndExplicitBody(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "fallback", true: "explicit"}[explicit], func(t *testing.T) {
			want := `{"Filters":{}}`
			if explicit {
				want = `{"Filters":{"name":"caller"}}`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Content-Type"); got != "application/x-amz-json-1.1" {
					t.Errorf("Content-Type = %q", got)
				}
				var got, expected any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				_ = json.NewDecoder(strings.NewReader(want)).Decode(&expected)
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(expected)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("body = %s, want %s", gotJSON, wantJSON)
				}
				_, _ = w.Write([]byte(`{"items":[{"id":"one"}]}`))
			}))
			defer srv.Close()
			doc := []byte(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /items:
    post:
      requestBody:
        content:
          application/x-amz-json-1.1:
            schema: {type: object}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object}
components:
  x-stackQL-resources:
    items:
      methods:
        select:
          request: {mediaType: application/x-amz-json-1.1, default: '{"Filters":{}}'}
          operation: {$ref: '#/paths/~1items/post'}
          response: {mediaType: application/json, objectKey: '$.items'}
`)
			opts := []docx.Option{docx.WithBaseURL(srv.URL)}
			if explicit {
				opts = append(opts, docx.WithBody([]byte(want)))
			}
			p, err := docx.SelectPlan(doc, "items", nil, registry(t), opts...)
			if err != nil {
				t.Fatal(err)
			}
			if rows := drain(t, p); len(rows) != 1 {
				t.Fatalf("rows = %v", rows)
			}
		})
	}
}

func TestDeclaredHeaderDefaultsAndJSONBodyInputs(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "override"}[override], func(t *testing.T) {
			want := "CloudApiService.ListResources"
			if override {
				want = "custom.target"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RawQuery != "" || r.Header.Get("X-Amz-Target") != want {
					t.Errorf("request method/target = %s/%s", r.Method, r.Header.Get("X-Amz-Target"))
				}
				wantAccept := "application/json"
				if override {
					wantAccept = "application/custom"
				}
				if r.Header.Get("Accept") != wantAccept {
					t.Errorf("Accept = %s, want %s", r.Header.Get("Accept"), wantAccept)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				expectedType := "AWS::S3::Bucket"
				if override {
					expectedType = "AWS::Raw"
				}
				if body["TypeName"] != expectedType {
					t.Errorf("body = %v", body)
				}
				if !override && body["ClientToken"] != "from-base" {
					t.Errorf("base default absent: %v", body)
				}
				if override {
					if _, present := body["ClientToken"]; present {
						t.Errorf("explicit raw body was merged: %v", body)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"items":[{"id":"one"}]}`))
			}))
			defer srv.Close()
			doc := []byte(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
x-stackQL-config:
  requestTranslate: {algorithm: drop_double_underscore_params}
paths:
  /?__X-Amz-Target=CloudApiService.ListResources:
    post:
      parameters:
        - name: accept
          in: header
          schema: {type: string}
        - name: X-Amz-Target
          in: header
          schema: {type: string, default: CloudApiService.ListResources}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                TypeName: {type: string}
                ClientToken: {type: string}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object}
components:
  x-stackQL-resources:
    items:
      methods:
        select:
          request: {base: '{"TypeName":"AWS::Default","ClientToken":"from-base"}'}
          operation: {$ref: '#/paths/~1?__X-Amz-Target=CloudApiService.ListResources/post'}
          response: {mediaType: application/json, objectKey: '$.items'}
`)
			inputs := map[string]any{"TypeName": "AWS::S3::Bucket"}
			if override {
				inputs["accept"] = "application/custom"
				inputs["X-Amz-Target"] = want
				delete(inputs, "TypeName")
			}
			opts := []docx.Option{docx.WithBaseURL(srv.URL)}
			if override {
				opts = append(opts, docx.WithBody([]byte(`{"TypeName":"AWS::Raw"}`)))
			}
			p, err := docx.SelectPlan(doc, "items", inputs, registry(t), opts...)
			if err != nil {
				t.Fatal(err)
			}
			if rows := drain(t, p); len(rows) != 1 {
				t.Fatalf("rows = %v", rows)
			}
		})
	}
}

func TestSigningDistinguishesDeclaredAndGeneratedAccept(t *testing.T) {
	for _, declared := range []bool{false, true} {
		t.Run(map[bool]string{false: "generated", true: "declared"}[declared], func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept") != "application/json" {
					t.Errorf("Accept=%q", r.Header.Get("Accept"))
				}
				signed := strings.Contains(r.Header.Get("Authorization"), "SignedHeaders=accept;")
				if signed != declared {
					t.Errorf("declared=%v authorization=%s", declared, r.Header.Get("Authorization"))
				}
				_, _ = w.Write([]byte(`{"items":[{"id":"one"}]}`))
			}))
			defer srv.Close()
			header := ""
			if declared {
				header = "      parameters: [{name: Accept, in: header, schema: {type: string, default: application/json}}]\n"
			}
			document := []byte(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
security: [{sig: []}]
paths:
  /items:
    get:
` + header + `      responses:
        '200':
          content:
            application/json:
              schema: {type: object}
components:
  securitySchemes:
    sig: {type: apiKey, in: header, name: Authorization, x-amazon-apigateway-authtype: awsSigv4}
  x-stackQL-resources:
    items:
      methods:
        select:
          operation: {$ref: '#/paths/~1items/get'}
          response: {mediaType: application/json, objectKey: items}
`)
			p, err := docx.SelectPlan(document, "items", map[string]any{"region": "ap-southeast-1"}, registry(t), docx.WithBaseURL(srv.URL), docx.WithAWSCredentials(awsv4.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}))
			if err != nil {
				t.Fatal(err)
			}
			if rows := drain(t, p); len(rows) != 1 {
				t.Fatalf("rows=%v", rows)
			}
		})
	}
}

func TestBracketedAndDollarQueryNamesSendTheirValues(t *testing.T) {
	calls := 0
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"one"}]}`))
	}))
	defer srv.Close()
	document := []byte(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /incidents:
    get:
      parameters:
        - {name: 'statuses[]', in: query, schema: {type: string}}
        - {name: 'filter[name]', in: query, schema: {type: string}}
        - {name: $filter, in: query, schema: {type: string}}
        - {name: '@id', in: query, schema: {type: string}}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object}
components:
  x-stackQL-resources:
    incidents:
      methods:
        select:
          operation: {$ref: '#/paths/~1incidents/get'}
          response: {mediaType: application/json, objectKey: '$.items'}
`)
	inputs := map[string]any{"statuses[]": "resolved", "filter[name]": `{"eq":"web"}`, "$filter": "status eq 'resolved'"}
	p, err := docx.SelectPlan(document, "incidents", inputs, registry(t), docx.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	drain(t, p)
	for name, want := range inputs {
		if got.Get(name) != want {
			t.Errorf("%s = %q, want %q (query %v)", name, got.Get(name), want, got)
		}
	}
	inputs["@id"] = "https://graph.example/users/1"
	if _, err := docx.SelectPlan(document, "incidents", inputs, registry(t), docx.WithBaseURL(srv.URL)); err == nil || !strings.Contains(err.Error(), `"@id"`) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("requests = %d", calls)
	}
}

func TestDeclaredRequestMediaTypeChoosesTheBodySchema(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(map[bool]string{false: "sorted", true: "pinned"}[pinned], func(t *testing.T) {
			calls := 0
			var contentType string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				contentType = r.Header.Get("Content-Type")
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			request := ""
			if pinned {
				request = "          request: {mediaType: application/merge-patch+json}\n"
			}
			d, err := stackqldoc.Parse([]byte(`openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /configmaps/{name}:
    patch:
      parameters:
        - {name: name, in: path, required: true, schema: {type: string}}
      requestBody:
        content:
          application/apply-patch+cbor: {schema: {$ref: '#/components/schemas/Patch'}}
          application/apply-patch+yaml: {schema: {$ref: '#/components/schemas/Patch'}}
          application/json-patch+json: {schema: {$ref: '#/components/schemas/Patch'}}
          application/merge-patch+json: {schema: {$ref: '#/components/schemas/ConfigMap'}}
          application/strategic-merge-patch+json: {schema: {$ref: '#/components/schemas/Patch'}}
      responses:
        '200':
          content:
            application/json:
              schema: {type: object}
components:
  schemas:
    Patch: {type: string}
    ConfigMap:
      type: object
      properties:
        data: {type: object, additionalProperties: {type: string}}
  x-stackQL-resources:
    config_maps:
      methods:
        patch:
          operation: {$ref: '#/paths/~1configmaps~1{name}/patch'}
` + request + `          response: {mediaType: application/json}
      sqlVerbs:
        update: [{$ref: '#/components/x-stackQL-resources/config_maps/methods/patch'}]
`))
			if err != nil {
				t.Fatal(err)
			}
			exs, err := d.Verb("config_maps", "update")
			if err != nil {
				t.Fatal(err)
			}
			wantMedia := map[bool]string{false: "application/apply-patch+cbor", true: "application/merge-patch+json"}[pinned]
			if got := exs[0].Request().BodyMediaType(); got != wantMedia {
				t.Fatalf("body media type = %q, want %q", got, wantMedia)
			}
			p, err := docx.PlanFor(exs[0], map[string]any{"name": "it-cm", "data": `{"k2": "v2"}`}, registry(t),
				docx.WithBaseURL(srv.URL), docx.WithBodyFields("data"), docx.WithoutResponseDecode())
			if err != nil {
				t.Fatal(err)
			}
			drain(t, p)
			if calls != 1 {
				t.Fatalf("requests = %d", calls)
			}
			if pinned {
				if data, ok := body["data"].(map[string]any); contentType != wantMedia || !ok || data["k2"] != "v2" {
					t.Fatalf("Content-Type = %q, body = %v", contentType, body)
				}
			} else if body["data"] != `{"k2": "v2"}` {
				t.Fatalf("unpinned body changed: %v", body)
			}
		})
	}
}
