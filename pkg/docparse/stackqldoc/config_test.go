package stackqldoc

import (
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
	"testing/fstest"
)

func configFrom(t *testing.T, text string) config {
	t.Helper()
	var c config
	if err := yaml.Unmarshal([]byte(text), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestConfigDeepestPathWinsForEveryMember(t *testing.T) {
	original := configDefaults
	defer func() { configDefaults = original }()
	configDefaults = []configDefault{
		{Path: []string{"p"}, Config: map[string]any{"future": map[string]any{"a": "provider", "b": "inherited"}}},
		{Path: []string{"p", "s", "r"}, Config: map[string]any{"future": map[string]any{"a": "resource"}}},
		{Path: []string{"p", "s", "renamed"}, Config: map[string]any{"future": map[string]any{"a": "wrong"}}},
	}
	provider := configFrom(t, "future: {a: provider-document}")
	resource := configFrom(t, "future: {c: false}")
	method := configFrom(t, "future: {a: method, b: null}")
	resolved, err := resolveConfig([]string{"p", "s", "r", "m"}, provider, config{}, resource, method)
	if err != nil {
		t.Fatal(err)
	}
	future := resolved.raw["future"].(map[string]any)
	if future["a"] != "method" || future["b"] != nil || future["c"] != false {
		t.Fatalf("resolved=%v", future)
	}
	resolved, err = resolveConfig([]string{"p", "s", "r"}, provider, config{}, resource)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.raw["future"].(map[string]any)["a"] != "resource" {
		t.Fatal("broad document overrode finer default")
	}
	resource = configFrom(t, "future: {a: resource-document}")
	resolved, err = resolveConfig([]string{"p", "s", "r"}, provider, config{}, resource)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.raw["future"].(map[string]any)["a"] != "resource-document" {
		t.Fatal("default overrode document at same depth")
	}
}

func TestGoogleDefaultsAndDisable(t *testing.T) {
	for _, provider := range []string{"google", "stackql_unstable_google"} {
		c, err := resolveConfig([]string{provider, "compute", "networks", "insert"})
		if err != nil || c.Lifecycle == nil || c.Lifecycle.StateDerivation != "self_read_returns_data" {
			t.Fatalf("config=%v err=%v", c, err)
		}
		c, err = resolveConfig([]string{provider, "compute", "networks", "insert"}, config{}, config{}, configFrom(t, "lifecycle: null"))
		if err != nil || c.Lifecycle != nil {
			t.Fatalf("disable config=%v err=%v", c, err)
		}
	}
	c, err := resolveConfig([]string{"other", "compute", "networks", "insert"})
	if err != nil || c.Lifecycle != nil {
		t.Fatalf("unmatched config=%v err=%v", c, err)
	}
}

// The google default needs a read only where the resource has one; the document declaring the same
// lifecycle still needs one. The default reaches a method directly, or merged into the provider's config.
func TestGoogleDefaultLifecycleWithoutARead(t *testing.T) {
	service := func(declared string) []byte {
		resource := func(name, read string) string {
			methods := "      methods:\n" +
				"        create: {operation: {$ref: '#/paths/~1items/post'}, response: {mediaType: application/json}}\n" +
				"        " + read + ": {operation: {$ref: '#/paths/~1items~1{id}/get'}, response: {mediaType: application/json}}\n"
			if read == "list" {
				methods = strings.Replace(methods, "~1items~1{id}/get", "~1items/get", 1)
			}
			return "    " + name + ":\n" + declared + methods + "      sqlVerbs:\n" +
				"        insert: [{$ref: '#/components/x-stackQL-resources/" + name + "/methods/create'}]\n" +
				"        select: [{$ref: '#/components/x-stackQL-resources/" + name + "/methods/" + read + "'}]\n"
		}
		return []byte(`openapi: 3.0.0
servers: [{url: https://example.test}]
paths:
  /items:
    get: {responses: {'200': {content: {application/json: {schema: {type: object}}}}}}
    post: {responses: {'200': {content: {application/json: {schema: {type: object}}}}}}
  /items/{id}:
    get:
      parameters: [{name: id, in: path, required: true, schema: {type: string}}]
      responses: {'200': {content: {application/json: {schema: {type: object}}}}}
components:
  x-stackQL-resources:
` + resource("tag_bindings", "list") +
			resource("listings", "projects_locations_data_exchanges_listings_get") +
			resource("url_lists", "projects_locations_url_lists_get"))
	}
	paths := map[string]func(t *testing.T, data []byte, resource string) ([]aot.AOTExchange, error){
		"document": func(t *testing.T, data []byte, resource string) ([]aot.AOTExchange, error) {
			doc, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			doc.(*document).providerName = "google"
			return doc.Verb(resource, "insert")
		},
		"provider": func(t *testing.T, data []byte, resource string) ([]aot.AOTExchange, error) {
			catalog, err := Open(fstest.MapFS{
				"provider.yaml": {Data: []byte("name: google\nconfig: {auth: {type: service_account}}\nproviderServices:\n  svc:\n    service: {$ref: svc.yaml}\n")},
				"svc.yaml":      {Data: data},
			})
			if err != nil {
				t.Fatal(err)
			}
			address, _ := catalog.Address("svc", resource)
			return catalog.Operations(address, "insert")
		},
	}
	const declared = "      config: {lifecycle: {state_derivation: self_read_returns_data, interval: 2s, max_attempts: 3}}\n"
	for name, insert := range paths {
		creates, err := insert(t, service(""), "tag_bindings")
		if err != nil || creates[0].(aot.LifecycleConfigured).Lifecycle() != nil {
			t.Errorf("%s: default without a read: err = %v, want no lifecycle", name, err)
		}
		for _, resource := range []string{"listings", "url_lists"} {
			creates, err := insert(t, service(""), resource)
			if err != nil {
				t.Fatalf("%s: %s: %v", name, resource, err)
			}
			if lifecycle := creates[0].(aot.LifecycleConfigured).Lifecycle(); lifecycle == nil || !strings.HasSuffix(lifecycle.Method.Name(), "_get") {
				t.Errorf("%s: %s: lifecycle = %v, want its get", name, resource, lifecycle)
			}
		}
		if _, err := insert(t, service(declared), "tag_bindings"); err == nil || !strings.Contains(err.Error(), "self_read_returns_data needs a get/select detail method") {
			t.Errorf("%s: declared without a read: err = %v", name, err)
		}
	}
}
