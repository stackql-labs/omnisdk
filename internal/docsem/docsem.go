// Package docsem derives resource semantics from provider documents.
//
// Most of what an IaC run needs about a resource is already stated in the document: which operation
// creates it, which deletes it, which reads it. Deriving those removes the hand-authored table that
// is otherwise written once per provider — the difference between semantics as data and semantics as
// code.
//
// It sits apart from the semantics package so that package stays a leaf on facade alone: this one
// depends on the document contract as well, and the direction only runs one way.
package docsem

import (
	"fmt"
	"slices"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/semantics"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
)

// Resource is one derived resource: the operations that act on it, named as the document names them.
type Resource interface {
	// Path is the document's address, e.g. "aws.ec2.vpcs".
	Path() string
	// Create, Read, Update and Delete are operation ids, empty where the document declares none.
	Create() string
	Read() string
	Update() string
	Delete() string
}

type resource struct {
	path                          string
	create, read, update, deleteX string
}

func (r resource) Path() string   { return r.path }
func (r resource) Create() string { return r.create }
func (r resource) Read() string   { return r.read }
func (r resource) Update() string { return r.update }
func (r resource) Delete() string { return r.deleteX }

// Derive reads what the document states about each named resource. Passing no names sweeps the whole
// service, which for a large provider means parsing every resource it declares — name the ones you
// need unless you actually want the sweep.
func Derive(cat aot.Catalog, service string, names ...string) ([]Resource, error) {
	if len(names) == 0 {
		all, err := cat.Resources(service)
		if err != nil {
			return nil, fmt.Errorf("docsem: resources of %s: %w", service, err)
		}
		names = all
	}
	provider := cat.Provider().Name()
	out := make([]Resource, 0, len(names))
	for _, name := range names {
		methods, err := cat.Methods(service, name)
		if err != nil {
			return nil, fmt.Errorf("docsem: methods of %s.%s: %w", service, name, err)
		}
		r := resource{path: provider + "." + service + "." + name}
		for _, m := range methods {
			// First declaration of a verb wins. That is right for a resource with one operation per
			// verb and wrong where a document binds several — ec2.subnets declares both
			// CreateSubnet and CreateDefaultSubnet, and only the caller's inputs decide which is
			// meant. Candidates, not conclusions: a caller that knows better names the operation.
			switch semantics.FormOf(m.SQLVerb()) {
			case facade.FormCreate:
				if r.create == "" {
					r.create = m.OperationID()
				}
			case facade.FormUpdate:
				if r.update == "" {
					r.update = m.OperationID()
				}
			case facade.FormDelete:
				if r.deleteX == "" {
					r.deleteX = m.OperationID()
				}
			case facade.FormRead:
				// FormOf defaults unknown verbs to read, so only an explicit select counts.
				if m.SQLVerb() == "select" && r.read == "" {
					r.read = m.OperationID()
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// Declarations turns derived resources into semantics declarations.
//
// The inverse of a create is the same resource's delete, and its absence is what declares the create
// non-invertible — no hand-authored link. Fidelity is not derivable: a document does not say whether
// a delete loses anything, so every derived inverse is lossy until something states otherwise, which
// errs toward asking rather than assuming.
//
// No update path is declared here. Drift is routed when it is found, by the fields actually being
// sent: a document maps several unrelated operations to the update verb — AssociateSecurityGroupVpc
// is an update of a VPC in SQL terms — and only one that accepts every changed field qualifies.
func Declarations(resources []Resource) []semantics.Declaration {
	var out []semantics.Declaration
	for _, r := range resources {
		if r.Create() == "" {
			continue
		}
		out = append(out, semantics.Declaration{
			Exchange: r.Create(),
			Form:     "insert",
			Inverse:  r.Delete(),
		})
	}
	return out
}

// Capabilities states what each operation in cat can do, as a facade.Capabilities: its required
// inputs, the inputs it accepts and whether it takes a body. The analyzer chooses among them; this
// only reports what the document says.
func Capabilities(cat aot.Catalog) facade.Capabilities { return capabilities{cat: cat} }

type capabilities struct{ cat aot.Catalog }

func (c capabilities) Methods(resource, verb string) ([]facade.Method, error) {
	ops, err := c.cat.Operations(resource, verb)
	if err != nil {
		return nil, fmt.Errorf("docsem: %s %s: %w", resource, verb, err)
	}
	out := make([]facade.Method, len(ops))
	for i, op := range ops {
		out[i] = method{op: op}
	}
	return out, nil
}

// Exchange is the operation behind a method these Capabilities returned, for compiling it.
func Exchange(m facade.Method) (aot.AOTExchange, bool) {
	dm, ok := m.(method)
	if !ok {
		return nil, false
	}
	return dm.op, true
}

type method struct{ op aot.AOTExchange }

func (m method) Name() string        { return m.op.Name() }
func (m method) TakesBody() bool     { return m.op.Request().BodyMediaType() != "" }
func (m method) PartialUpdate() bool { return strings.EqualFold(m.op.Request().Method(), "PATCH") }

func (m method) Required() []string {
	var out []string
	for _, p := range m.op.Request().Parameters() {
		if p.Required() {
			out = append(out, p.Name())
		}
	}
	return out
}

// Accepts reports whether the operation declares somewhere for input to go. Inputs count alongside
// parameters: a server variable such as a region is supplied by the caller exactly as a parameter
// is, and it is not in the parameter list.
func (m method) Accepts(input string) bool {
	if m.TakesBody() {
		return true
	}
	name := baseName(input)
	return slices.Contains(m.op.Inputs(), name) ||
		slices.ContainsFunc(m.op.Request().Parameters(), func(p aot.Parameter) bool { return p.Name() == name })
}

func (m method) InPath(input string) bool {
	return slices.ContainsFunc(m.op.Request().Parameters(), func(p aot.Parameter) bool {
		return p.Name() == input && p.In() == aot.InPath
	})
}

// baseName is the parameter a supplied name belongs to. A list parameter is sent indexed —
// TagSpecification.1.Tag.2.Key is a member of TagSpecification, Filter.1.Name of Filter — and a
// document declares the parameter, never its members. Matching the whole name would rule out every
// operation that accepts a list.
func baseName(name string) string {
	if i := strings.Index(name, "."); i > 0 {
		return name[:i]
	}
	return name
}

// Outlier is an operation a document describes incompletely. It is reported rather than tolerated
// silently: the engine can run such an operation — an undocumented response is assumed empty and
// answered with the status code — but a caller deciding whether a resource is safely manageable
// needs to know which of its operations the document does not fully describe.
type Outlier interface {
	// Path is the resource address.
	Path() string
	// Verb is the SQL verb the operation is bound to.
	Verb() string
	// Operation is the document's own id for it.
	Operation() string
	// Reason says what the document leaves unstated.
	Reason() string
}

type outlier struct{ path, verb, op, reason string }

func (o outlier) Path() string      { return o.path }
func (o outlier) Verb() string      { return o.verb }
func (o outlier) Operation() string { return o.op }
func (o outlier) Reason() string    { return o.reason }

// Outliers reports every operation of a resource whose response the document does not describe well
// enough to read. Verbs are examined in turn; a verb the resource does not declare is not an
// outlier, it is simply absent.
func Outliers(cat aot.Catalog, path string, verbs ...string) ([]Outlier, error) {
	if len(verbs) == 0 {
		verbs = []string{"select", "insert", "update", "delete"}
	}
	var out []Outlier
	for _, verb := range verbs {
		ops, err := cat.Operations(path, verb)
		if err != nil {
			// A verb the resource does not bind is not a finding.
			continue
		}
		for _, op := range ops {
			resp := op.Response()
			switch {
			case resp == nil:
				out = append(out, outlier{path, verb, op.OperationID(), "declares no response"})
			case resp.MediaType() == "" && resp.OverrideMediaType() == "":
				out = append(out, outlier{path, verb, op.OperationID(), "declares no response media type, so the body cannot be decoded"})
			case resp.ObjectKey() == "" && verb == "select":
				out = append(out, outlier{path, verb, op.OperationID(), "declares no objectKey, so the item list cannot be located"})
			}
		}
	}
	return out, nil
}
