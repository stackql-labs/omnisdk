package docx_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/auth"
	"github.com/stackql-labs/omnisdk/internal/system_g/awsv4"
	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/internal/system_g/trace"
)

const transformedGraphQLDocument = `openapi: 3.0.0
info: {title: GraphQL response transform regression, version: '1'}
servers: [{url: 'https://example.invalid'}]
paths:
  /graphql:
    post:
      operationId: analytics
      x-stackql-protocol: graphql
      x-stackQL-graphQL:
        url: https://example.invalid/graphql
        httpVerb: POST
        query: 'query { viewer { zones(first: {{ .limit }}{{ .cursor }}) { httpRequests1hGroups { dimensions { datetime } sum { requests } } } } }'
        responseSelection: {jsonPath: '$.result[*]'}
        cursor:
          strategy: page_info
          jsonPath: $.next
          terminateOnJsonPath: $.more
      responses:
        '200':
          description: Analytics
          content:
            application/json:
              schema: {$ref: '#/components/schemas/Envelope'}
components:
  schemas:
    Envelope:
      type: object
      properties:
        result:
          type: array
          items:
            type: object
            properties:
              datetime: {type: string}
              requests: {type: integer}
        next: {type: string}
        more: {type: boolean}
  x-stackQL-resources:
    analytics:
      id: demo.analytics
      name: analytics
      methods:
        list:
          operation: {$ref: '#/paths/~1graphql/post'}
          response:
            mediaType: application/json
            openAPIDocKey: '200'
            objectKey: $.result
            transform:
              type: golang_template_json_v0.3.0
              body: '__PROGRAM__'
      sqlVerbs:
        select: [{$ref: '#/components/x-stackQL-resources/analytics/methods/list'}]
`
const graphQLFlattenProgram = `{{ $zone := index . "data" "viewer" "zones" 0 }}{"result":[{{ $sep := separator "," }}{{ range index $zone "httpRequests1hGroups" }}{{ call $sep }}{"datetime":{{ toJson (index . "dimensions" "datetime") }},"requests":{{ toJson (index . "sum" "requests") }}}{{ end }}],"next":{{ toJson (index $zone "cursor") }},"more":{{ toJson (index $zone "more") }}}`

func graphQLResult(t *testing.T, server *httptest.Server, body string, strict bool, extra ...docx.Option) ([]map[string]any, error) {
	t.Helper()
	document := strings.Replace(transformedGraphQLDocument, "__PROGRAM__", body, 1)
	options := append([]docx.Option{docx.WithBaseURL(server.URL)}, extra...)
	if strict {
		options = append(options, docx.WithStrictSelection())
	}
	p, err := docx.SelectPlan([]byte(document), "analytics", nil, registry(t), options...)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	records := plan.ComposeRows(1, p).Open(ctx)
	defer records.Close()
	var rows []map[string]any
	for records.Next(ctx) {
		row, _ := bind.DocMap(records.Record())
		rows = append(rows, row)
	}
	return rows, records.Err()
}

func TestGraphQLResponseProgramPrecedesRowsAndPagination(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := calls.Add(1)
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if page == 2 && !strings.Contains(body["query"], `after: "next-1"`) {
			t.Errorf("transformed cursor missing: %s", body["query"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"viewer":{"zones":[{"httpRequests1hGroups":[{"dimensions":{"datetime":"hour-%d"},"sum":{"requests":%d}}],"cursor":"next-%d","more":%t}]}}}`, page, page*10, page, page < 2)
	}))
	defer server.Close()
	rows, err := graphQLResult(t, server, graphQLFlattenProgram, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || calls.Load() != 2 {
		t.Fatalf("rows=%v requests=%d; want two transformed pages", rows, calls.Load())
	}
	if rows[0]["datetime"] != "hour-1" || rows[1]["datetime"] != "hour-2" || fmt.Sprint(rows[1]["requests"]) != "20" {
		t.Fatalf("wrong transformed rows: %v", rows)
	}
}

func TestGraphQLResponseProgramFailuresAndEmptySelection(t *testing.T) {
	for _, test := range []struct {
		name, reply, program string
		strict               bool
		missing              bool
		wantError            string
	}{
		{"missing transformed key", `{"data":{}}`, `{}`, true, true, "unknown key result"},
		{"transformed document replaces raw keys", `{"result":[{"datetime":"raw"}],"data":{}}`, `{}`, true, true, "unknown key result"},
		{"empty transformed list", `{"data":{}}`, `{"result":[]}`, true, false, ""},
		{"permissive missing key", `{"data":{}}`, `{}`, false, false, ""},
		{"invalid program", `{"data":{}}`, `{{`, true, false, "parse:"},
		{"invalid transformed JSON", `{"data":{}}`, `not-json`, true, false, "graphql response"},
		{"GraphQL errors cannot be hidden", `{"errors":[{"message":"denied"}]}`, `{"result":[{"datetime":"fabricated"}],"more":false}`, true, false, "graphql response errors"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, test.reply)
			}))
			defer server.Close()
			rows, err := graphQLResult(t, server, test.program, test.strict)
			if len(rows) != 0 {
				t.Fatalf("unexpected rows: %v", rows)
			}
			if test.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error=%v want %q", err, test.wantError)
			}
			if test.missing {
				var selection facade.ResponseSelectionError
				if !errors.As(err, &selection) || selection.MissingKey() != "result" {
					t.Fatalf("missing-selection error type lost: %v", err)
				}
			}
		})
	}
}

func TestGraphQLResponseProgramMayProduceArray(t *testing.T) {
	document := strings.Replace(transformedGraphQLDocument, "__PROGRAM__", `[{"datetime":"flattened","requests":7}]`, 1)
	document = strings.Replace(document, "responseSelection: {jsonPath: '$.result[*]'}", "responseSelection: {jsonPath: '$[*]'}", 1)
	document = strings.Replace(document, "objectKey: $.result", "objectKey: $", 1)
	// This single-page declaration has no cursor or termination metadata.
	begin := strings.Index(document, "        cursor:\n")
	end := strings.Index(document[begin:], "      responses:") + begin
	document = document[:begin] + document[end:]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{}}`)
	}))
	defer server.Close()
	p, err := docx.SelectPlan([]byte(document), "analytics", nil, registry(t), docx.WithBaseURL(server.URL), docx.WithStrictSelection())
	if err != nil {
		t.Fatal(err)
	}
	rows := drain(t, p)
	if len(rows) != 1 || rows[0]["datetime"] != "flattened" {
		t.Fatalf("array transform lost rows: %v", rows)
	}
}

func TestGraphQLQueryTemplateParameters(t *testing.T) {
	const optional = "      parameters:\n        - {name: x, in: query, required: false, schema: {type: string}}\n"
	const withLimit = optional + "        - {name: limit, in: query, required: false, schema: {type: integer}}\n"
	const guardedLimit = `q({{ if .limit }}limit: {{ .limit }}{{ end }})`
	for _, test := range []struct {
		name, params, query string
		inputs              map[string]any
		limit               int
		want, wantError     string
	}{
		{"if omits unsupplied optional", optional, `q({{ if .x }}x: {{ .x }}{{ end }})`, nil, 0, "q()", ""},
		{"if or omits unsupplied optional", optional, `q({{ if or .x }}x: {{ .x }}{{ end }})`, nil, 0, "q()", ""},
		{"supplied optional is sent", optional, `q({{ if .x }}x: {{ .x }}{{ end }})`, map[string]any{"x": "one"}, 0, "q(x: one)", ""},
		{"undeclared name fails", optional, `q({{ if .y }}y{{ end }})`, nil, 0, "", `map has no entry for key "y"`},
		{"unguarded nil fails", optional, `q(x: {{ .x }})`, nil, 0, "", "no value"},
		{"SQL LIMIT is sent", withLimit, guardedLimit, nil, 2, "q(limit: 2)", ""},
		{"supplied limit is sent without SQL LIMIT", withLimit, guardedLimit, map[string]any{"limit": 5}, 0, "q(limit: 5)", ""},
		{"declared limit is left off without SQL LIMIT", withLimit, guardedLimit, nil, 0, "q()", ""},
		{"undeclared limit defaults to 100", optional, `q(first: {{ .limit }})`, nil, 0, "q(first: 100)", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				sent = append(sent, body["query"])
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":{}}`)
			}))
			defer server.Close()
			document := strings.Replace(transformedGraphQLDocument, "__PROGRAM__", `{"result":[{"datetime":"x","requests":1}],"more":false}`, 1)
			document = strings.Replace(document, "query { viewer { zones(first: {{ .limit }}{{ .cursor }}) { httpRequests1hGroups { dimensions { datetime } sum { requests } } } } }", test.query, 1)
			document = strings.Replace(document, "      x-stackQL-graphQL:\n", test.params+"      x-stackQL-graphQL:\n", 1)
			p, err := docx.SelectPlan([]byte(document), "analytics", test.inputs, registry(t), docx.WithBaseURL(server.URL), docx.WithQueryLimit(test.limit))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			records := plan.ComposeRows(1, p).Open(ctx)
			for records.Next(ctx) {
			}
			err = records.Err()
			records.Close()
			server.Close()
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) || len(sent) != 0 {
					t.Fatalf("error=%v sent=%q; want %q before any request", err, sent, test.wantError)
				}
				return
			}
			if err != nil || len(sent) != 1 || sent[0] != test.want {
				t.Fatalf("error=%v sent=%q; want %q", err, sent, test.want)
			}
		})
	}
}

type graphQLRawObserver struct {
	t         *testing.T
	responses atomic.Int32
}

func (*graphQLRawObserver) HTTPRequest(string, string, []byte) {}
func (*graphQLRawObserver) HTTPRows(any)                       {}
func (o *graphQLRawObserver) HTTPResponse(status int, body []byte) {
	o.responses.Add(1)
	if status != 200 || string(body) != `{"data":{"wire":"original"}}` {
		o.t.Errorf("observer saw transformed response: status=%d body=%s", status, body)
	}
}

func TestGraphQLResponseObserverRetainsRawBody(t *testing.T) {
	observer := &graphQLRawObserver{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"wire":"original"}}`)
	}))
	defer server.Close()
	rows, err := graphQLResult(t, server, `{"result":[{"datetime":"transformed","requests":1}],"more":false}`, true, docx.WithHTTPObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["datetime"] != "transformed" || observer.responses.Load() != 1 {
		t.Fatalf("rows=%v observed responses=%d", rows, observer.responses.Load())
	}
}

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// requestURLObserver implements only HTTPObserver.
type requestURLObserver struct {
	mu  sync.Mutex
	out strings.Builder
}

func (o *requestURLObserver) HTTPRequest(method, url string, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(&o.out, "%s %s %s\n", method, url, body)
}
func (o *requestURLObserver) HTTPResponse(status int, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(&o.out, "%d %s\n", status, body)
}
func (*requestURLObserver) HTTPRows(any) {}

type requestHeaderObserver struct {
	requestURLObserver
	headers []http.Header
}

func (o *requestHeaderObserver) HTTPRequestHeader(header http.Header) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.headers = append(o.headers, header)
	_ = header.Write(&o.out)
}

// repeatedCredential names its credential header in mixed case and repeats it, beside repeated cookies.
type repeatedCredential struct{}

func (repeatedCredential) Apply(in facade.Page) (facade.Record, error) {
	h := httpx.Header(in)
	h.Add("X-Secret-Key", "repeat-one")
	h.Add("X-Secret-Key", "repeat-two")
	h.Add("Cookie", "a=cookie-one")
	h.Add("Cookie", "b=cookie-two")
	h.Set("Proxy-Authorization", "proxy-secret")
	return httpx.NewRequestRecord(httpx.Method(in), httpx.URL(in), h, httpx.ReqBody(in)), nil
}

func (repeatedCredential) CredentialNames() ([]string, []string) {
	return []string{"x-SECRET-key"}, nil
}

const observedRESTDocument = `openapi: 3.0.0
servers: [{url: 'https://example.test'}]
paths:
  /items:
    get:
      parameters: [{name: Accept, in: header, schema: {type: string, default: application/json}}]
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
          operation: {$ref: '#/paths/~1items/get'}
          response: {mediaType: application/json, objectKey: items}
`

// observeRequest runs one resource through observer, returning the request the server got and the wire log.
func observeRequest(t *testing.T, document, resource string, observer facade.HTTPObserver, signer facade.Transform) (*http.Request, string) {
	t.Helper()
	var mu sync.Mutex
	var sent *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0/auth/time" {
			fmt.Fprint(w, time.Now().Unix())
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = r.Clone(context.Background())
		sent.Body = io.NopCloser(bytes.NewReader(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[{"id":"one"}]}`)
	}))
	defer server.Close()
	p, err := docx.SelectPlan([]byte(document), resource, nil, registry(t), docx.WithBaseURL(server.URL), docx.WithHTTPObserver(observer), docx.WithRequestTransform(signer))
	if err != nil {
		t.Fatal(err)
	}
	wire := &lockedLog{}
	ctx := trace.WithWriter(context.Background(), wire)
	records := plan.ComposeRows(1, p).Open(ctx)
	for records.Next(ctx) {
	}
	records.Close()
	if err := records.Err(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if sent == nil {
		t.Fatal("no request sent")
	}
	return sent, wire.String()
}

func TestRequestObserverRedactsCredentials(t *testing.T) {
	method := func(cfg auth.AuthStruct) facade.Transform {
		m, err := auth.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return m.RequestTransform()
	}
	sigv4 := awsv4.NewSigV4Transform(awsv4.NewSigV4Signer("us-east-1", "execute-api",
		awsv4.Credentials{AccessKeyID: "AKIDSIGV4", SecretAccessKey: "sigv4-secret", SessionToken: "session-secret"}, false))
	cases := []struct {
		name    string
		signer  facade.Transform
		headers []string
		query   string
	}{
		{"bearer", method(auth.AuthStruct{Type: "bearer", Credentials: "bearer-secret"}), []string{"Authorization"}, ""},
		{"basic", method(auth.AuthStruct{Type: "basic", Username: "user", Password: "basic-secret"}), []string{"Authorization"}, ""},
		{"api key header", method(auth.AuthStruct{Type: "api_key", Name: "x-api-KEY", Credentials: "header-secret"}), []string{"X-Api-Key"}, ""},
		{"api key query", method(auth.AuthStruct{Type: "api_key", Location: "query", Name: "api_key", Credentials: "query-secret"}), nil, "api_key"},
		{"sigv4", sigv4, []string{"Authorization", "X-Amz-Security-Token"}, ""},
		{"successor", method(auth.AuthStruct{Type: "custom", Name: "DD-API-KEY", Credentials: "api-secret",
			Successor: &auth.AuthStruct{Type: "custom", Location: "query", Name: "application_key", Credentials: "app-secret"}}), []string{"Dd-Api-Key"}, "application_key"},
		{"repeated", repeatedCredential{}, []string{"X-Secret-Key", "Cookie", "Proxy-Authorization"}, ""},
	}
	documents := []struct{ name, document, resource, ordinary string }{
		{"rest", observedRESTDocument, "items", "Accept"},
		{"graphql", strings.Replace(transformedGraphQLDocument, "__PROGRAM__", `{"result":[{"datetime":"d","requests":1}],"more":false}`, 1), "analytics", "Content-Type"},
	}
	for _, c := range cases {
		for _, d := range documents {
			t.Run(c.name+"/"+d.name, func(t *testing.T) {
				observer := &requestHeaderObserver{}
				sent, wire := observeRequest(t, d.document, d.resource, observer, c.signer)
				observer.mu.Lock()
				defer observer.mu.Unlock()
				if len(observer.headers) != 1 {
					t.Fatalf("observed %d header sets", len(observer.headers))
				}
				seen, out := observer.headers[0], observer.out.String()
				var secrets []string
				for _, name := range c.headers {
					values, redacted := sent.Header.Values(name), seen.Values(name)
					if len(values) == 0 || len(redacted) != len(values) {
						t.Fatalf("%s sent %q, observed %q", name, values, redacted)
					}
					for _, v := range redacted {
						if v != httpx.Redacted {
							t.Errorf("%s observed as %q", name, v)
						}
					}
					secrets = append(secrets, values...)
				}
				if c.query != "" {
					value := sent.URL.Query().Get(c.query)
					if value == "" || !strings.Contains(out, c.query+"="+httpx.Redacted) || !strings.Contains(wire, c.query+"="+httpx.Redacted) {
						t.Fatalf("%s sent %q; observer %q; wire %q", c.query, value, out, wire)
					}
					secrets = append(secrets, value)
				}
				if got := seen.Get(d.ordinary); got == "" || got != sent.Header.Get(d.ordinary) {
					t.Errorf("%s observed %q, sent %q", d.ordinary, got, sent.Header.Get(d.ordinary))
				}
				for _, secret := range secrets {
					if strings.Contains(out, secret) || strings.Contains(wire, secret) {
						t.Errorf("secret %q leaked: observer %q; wire %q", secret, out, wire)
					}
				}
			})
		}
	}
}

func TestRequestObserverWithoutHeadersSeesRedactedURL(t *testing.T) {
	m, err := auth.New(auth.AuthStruct{Type: "api_key", Location: "query", Name: "api_key", Credentials: "query-secret"})
	if err != nil {
		t.Fatal(err)
	}
	observer := &requestURLObserver{}
	sent, wire := observeRequest(t, observedRESTDocument, "items", observer, m.RequestTransform())
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if out := observer.out.String(); sent.URL.Query().Get("api_key") != "query-secret" || strings.Contains(out+wire, "query-secret") || !strings.Contains(out, "api_key="+httpx.Redacted) {
		t.Fatalf("sent %s; observer %q; wire %q", sent.URL, out, wire)
	}
}

// OVH signs at dispatch, after the observer has run: it never sees the headers, and the signature covers
// the URL and body sent.
func TestRequestObserverNeverSeesDispatchCredentials(t *testing.T) {
	m, err := auth.New(auth.AuthStruct{Type: "ovh_signing_v1", ApplicationKey: "ovh-app-key", ApplicationSecret: "ovh-app-secret", ConsumerKey: "ovh-consumer-key"})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct{ name, document, resource string }{
		{"rest", observedRESTDocument, "items"},
		{"graphql", strings.Replace(transformedGraphQLDocument, "__PROGRAM__", `{"result":[{"datetime":"d","requests":1}],"more":false}`, 1), "analytics"},
	} {
		t.Run(d.name, func(t *testing.T) {
			observer := &requestHeaderObserver{}
			sent, wire := observeRequest(t, d.document, d.resource, observer, m.RequestTransform())
			body, _ := io.ReadAll(sent.Body)
			ts := sent.Header.Get("X-Ovh-Timestamp")
			sum := sha1.Sum([]byte("ovh-app-secret+ovh-consumer-key+" + sent.Method + "+http://" + sent.Host + sent.RequestURI + "+" + string(body) + "+" + ts))
			if sent.Header.Get("X-Ovh-Signature") != "$1$"+hex.EncodeToString(sum[:]) {
				t.Fatalf("signature does not cover %s %s %q", sent.Method, sent.RequestURI, body)
			}
			observer.mu.Lock()
			defer observer.mu.Unlock()
			out := observer.out.String()
			for _, name := range []string{"X-Ovh-Application", "X-Ovh-Consumer", "X-Ovh-Signature"} {
				if value := sent.Header.Get(name); value == "" || observer.headers[0].Get(name) != "" || strings.Contains(out+wire, value) {
					t.Errorf("%s sent %q; observer %q; wire %q", name, value, out, wire)
				}
			}
		})
	}
}
