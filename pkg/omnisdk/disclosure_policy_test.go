package omnisdk

import "testing"

func TestProjectionCannotRenameProtectedField(t *testing.T) {
	p, err := NewProjection("a", []SelectColumn{NewSelectColumn("other", NewCall("lower", NewField("private"))), NewSelectColumn("safe", NewField("id"))})
	if err != nil {
		t.Fatal(err)
	}
	g, err := NewGraphWithProjections([]Node{NewNode("a", "widgets", nil)}, nil, []Projection{p})
	if err != nil {
		t.Fatal(err)
	}
	policy := projectionPolicy(g, redactor{policy: RedactAlso(DefaultRedaction(), "private")})
	if !policy.Drop("other", false) || policy.Drop("safe", false) || !policy.Drop("key", true) {
		t.Fatal("incorrect projection policy")
	}
}
