package docx

import (
	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql-labs/omnisdk/pkg/namespace"
	"slices"
	"testing"
)

func TestResponseRegionAliasDoesNotCollideWithRequestScope(t *testing.T) {
	names := rowNames{naming: namespace.NewNaming("PascalCase", true), scope: map[string]any{"region": "us-east-1", "AccessKeyId": "key-1"}}
	result, err := names.Apply(bind.NewDocRecord(map[string]any{"Region": "eu-west-1", "LastUsedDate": "2026-10-25"}))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := result.Doc(facade.AnonymousPayload)
	row := doc.(map[string]any)
	for key, want := range map[string]any{"Region": "eu-west-1", "region": "us-east-1", "last_used_date": "2026-10-25", "AccessKeyId": "key-1", "access_key_id": "key-1"} {
		if row[key] != want {
			t.Fatalf("%s = %v, want %v", key, row[key], want)
		}
	}
}

func TestActualResponseAliasCollisionStillRejected(t *testing.T) {
	names := rowNames{naming: namespace.NewNaming("PascalCase", true)}
	if _, err := names.Apply(bind.NewDocRecord(map[string]any{"Region": "a", "region": "b"})); err == nil {
		t.Fatal("accepted ambiguous provider fields")
	}
}

type declaredRow []string

func (r declaredRow) Property(name string) (aot.Schema, bool) { return nil, slices.Contains(r, name) }
func (r declaredRow) Properties() []string                    { return r }
func (r declaredRow) Items() (aot.Schema, bool)               { return nil, false }
func (r declaredRow) WireName() string                        { return "" }

func TestDeclaredResponseFieldOwnsItsAlias(t *testing.T) {
	row := map[string]any{"connection_string": "snake", "connectionString": "camel", "pool_mode": "transaction"}
	for declared, want := range map[string]string{"connection_string": "snake", "connectionString": "camel"} {
		names := rowNames{naming: namespace.NewNaming("", true), row: declaredRow{declared, "pool_mode"}}
		for range 20 {
			result, err := names.Apply(bind.NewDocRecord(row))
			if err != nil {
				t.Fatalf("declared %s: %v", declared, err)
			}
			doc, _ := result.Doc(facade.AnonymousPayload)
			got := doc.(map[string]any)
			if got["connection_string"] != want || got[declared] != want || got["pool_mode"] != "transaction" {
				t.Fatalf("declared %s: row = %v", declared, got)
			}
			if declared == "connection_string" && got["connectionString"] != "camel" {
				t.Fatalf("undeclared field lost its native name: %v", got)
			}
		}
	}
	names := rowNames{naming: namespace.NewNaming("", true), row: declaredRow{"connection_string", "connectionString"}}
	if _, err := names.Apply(bind.NewDocRecord(row)); err == nil {
		t.Fatal("accepted two declared fields at one alias")
	}
}
