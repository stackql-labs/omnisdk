package jsonpath_test

import (
	"github.com/stackql-labs/omnisdk/pkg/jsonpath"
	"reflect"
	"testing"
)

func TestSelectionsPreserveCardinalityAndCursorSlices(t *testing.T) {
	links := []any{map[string]any{"rel": "self", "href": "s"}, map[string]any{"rel": "next", "href": "n"}, map[string]any{"rel": "a.b]", "href": "q"}, map[string]any{"rel": 1, "href": "x"}}
	doc := map[string]any{"data": map[string]any{"edges": []any{map[string]any{"node": map[string]any{"name": "first"}, "cursor": "c1"}, map[string]any{"node": map[string]any{"name": "second"}, "cursor": "c2"}}}, "@odata.nextLink": "next", "links": links}
	for path, want := range map[string][]any{"$.data.edges[*].node.name": {"first", "second"}, "$.data.edges[-1:].cursor": {"c2"}, "$.data.edges[0].cursor": {"c1"}, "$.data.edges[7].cursor": {}, "$.data.edges[-9:1].cursor": {"c1"}, "$['@odata.nextLink']": {"next"}, "$.missing": {}, `$.links[?(@.rel=="next")].href`: {"n"}, `$.links[?(@.rel == 'next')].href`: {"n"}, `$.links[?(@.rel=="a.b]")].href`: {"q"}, `$.links[?(@.rel=="none")].href`: {}, `$.data[?(@.rel=="next")]`: {}} {
		selection, err := jsonpath.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := selection.Values(doc); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
	for _, path := range []string{"$.data[?(@.x)]", "$.data[", "$.data[1:2:3]", "$.data.", `$.links[?(@.rel!="next")]`, `$.links[?(@.n==1)]`, `$.links[?(@.a.b=="x")]`, `$.links[?(@.rel=="a" || @.rel=="b")]`, `$.links[?(@.rel=='a' || @.rel=='b')]`, `$.links[?(@.rel=="next"]`} {
		if _, err := jsonpath.Parse(path); err == nil {
			t.Errorf("unsupported path accepted: %s", path)
		}
	}
	filtered, err := jsonpath.Parse(`$.links[?(@.rel=="next")].href`)
	if err != nil {
		t.Fatal(err)
	}
	if segments := filtered.Segments(); len(segments) != 3 || segments[0].Array() || !segments[1].Array() || segments[2].Name() != "href" {
		t.Errorf("filter segments = %v, want links, an array step, href", segments)
	}
}
