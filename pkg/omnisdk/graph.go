package omnisdk

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stackql-labs/omnisdk/internal/journal"
	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/fn"
	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/internal/system_g/transform"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl/gotemplate"
	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl/schemaxml"
	starlarkdsl "github.com/stackql-labs/omnisdk/pkg/docparse/dsl/starlark"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

// Node is one reference to a document-declared exchange: the address it runs, and the alias naming
// this use of it. Everything else in a graph — wirings, projections — names the alias, as SQL names a
// table reference rather than a table.
//
// It exists because an address is not an identity. A query may run the same address twice — a
// self-join, or one table read in two regions — and each reference is its own exchange, with its own
// inputs and its own rows. Keyed by address, the second reference silently merged into the first.
type Node interface {
	// Alias names this reference; unique within a graph. It is the address when none is given, as
	// an unaliased SQL table is referenced by its own name — so the same address twice needs aliases.
	Alias() string
	// Address is the exchange it runs: a provider resource address or an exact
	// handle registered in Args.Relations.
	Address() string
	// Params are pushdown inputs for this reference alone. They take precedence over Args.Params,
	// which is what lets two references to one address run with different values.
	Params() map[string]string
	// Fanout are inputs taking several values: the reference runs once per value, and once per
	// combination where there are several — an IN list pushed down.
	Fanout() map[string][]string
	// Verb is what the reference does: "select", or "insert", "update", "replace" or "delete" for a
	// mutation — replace being a write of the whole object, a PUT,
	// whose request has an effect and whose rows are what it returns.
	Verb() string
	// Tuples are rows the node runs once each for, each binding its keys together — a multi-row
	// INSERT's VALUES. Unlike Fanout, which runs every combination, a tuple's values go together.
	Tuples() []map[string]any
	// Outer keeps each upstream row this node matches nothing for, with its columns absent: the
	// right side of a LEFT JOIN.
	Outer() bool
	// On are conditions a row of this node must meet to count as a match. They decide the match, so
	// under Outer a failure keeps the upstream row rather than dropping it — the ON of a LEFT JOIN,
	// as opposed to a WHERE. A column of this node is named by its alias; one of another node is
	// read from this node's inbox, where a wiring delivers it under that node's private key.
	On() []query.Predicate
	// Body is the request-body fields: a field's value is the constant it is sent with, typed as JSON
	// types it, or nil where the value arrives some other way — a param, a wiring, a fanout.
	Body() map[string]any
}

// NewNode declares one reference to an address. alias may be empty, meaning the address itself;
// params may be nil.
func NewNode(alias, address string, params map[string]string) Node {
	return NewFanoutNode(alias, address, params, nil)
}

// NewFanoutNode declares a reference with multi-valued inputs as well. fanout may be nil.
func NewFanoutNode(alias, address string, params map[string]string, fanout map[string][]string) Node {
	return NewMutationNode(alias, address, "select", params, fanout, nil)
}

// NewMutationNode declares a reference running the methods of verb. A mutating verb's node is never
// replayed and its requests are never retried: each would repeat the effect.
// NewOuterNode makes n the right side of a LEFT JOIN, matching its rows by on.
func NewOuterNode(n Node, on []query.Predicate) Node {
	return node{alias: n.Alias(), address: n.Address(), verb: n.Verb(), params: n.Params(),
		fanout: n.Fanout(), body: n.Body(), tuples: n.Tuples(), outer: true, on: on}
}

// NewMatchedNode makes n an inner join matched on its rows by on: a row before it survives only
// with a match, and nothing in on is sent as a parameter — n is listed once and looked up. It is the
// graph form of query.Listed.
func NewMatchedNode(n Node, on []query.Predicate) Node { return innerOn(n, on) }

// innerOn gives n match conditions without keeping unmatched upstream rows: an inner join's ON
// placed on its node, so an equality can probe the node's rows rather than filter every pair.
func innerOn(n Node, on []query.Predicate) Node {
	return node{alias: n.Alias(), address: n.Address(), verb: n.Verb(), params: n.Params(),
		fanout: n.Fanout(), body: n.Body(), tuples: n.Tuples(), outer: n.Outer(), on: on}
}

// NewTupleNode makes n run once per tuple, each binding its keys together.
func NewTupleNode(n Node, tuples []map[string]any) Node {
	return node{alias: n.Alias(), address: n.Address(), verb: n.Verb(), params: n.Params(),
		fanout: n.Fanout(), body: n.Body(), tuples: tuples, outer: n.Outer(), on: n.On()}
}

// body is the request-body fields, see Node.Body.
func NewMutationNode(alias, address, verb string, params map[string]string, fanout map[string][]string, body map[string]any) Node {
	if alias == "" {
		alias = address
	}
	return node{alias: alias, address: address, verb: verb, params: params, fanout: fanout, body: body}
}

// NewExecNode runs exactly the named document method for legacy EXEC callers.
// Named execution still validates required inputs and never retries an effect.
func NewExecNode(alias, address, method string, params map[string]string, body map[string]any) Node {
	if alias == "" {
		alias = address
	}
	return node{alias: alias, address: address, verb: "exec", pin: method, params: params, body: body}
}

type node struct {
	alias, address, verb string
	params               map[string]string
	fanout               map[string][]string
	body                 map[string]any
	outer                bool
	on                   []query.Predicate
	tuples               []map[string]any
	// What converging desired state states about a node beyond Node. pin is the method to run, where
	// the graph rather than the analyzer chooses; whole takes the response whole rather than rows
	// out of it; requires are inputs without which the node makes no request.
	pin      string
	whole    bool
	requires []string
}

// tuningOf is what n states beyond Node, if it states anything.
func tuningOf(n Node) (pin string, whole bool, requires []string) {
	if bound, ok := n.(boundProviderNode); ok {
		return tuningOf(bound.Node)
	}
	if x, ok := n.(node); ok {
		return x.pin, x.whole, x.requires
	}
	return "", false, nil
}

func (n node) Tuples() []map[string]any { return n.tuples }

func (n node) Outer() bool           { return n.outer }
func (n node) On() []query.Predicate { return n.on }

func (n node) Alias() string               { return n.alias }
func (n node) Address() string             { return n.address }
func (n node) Params() map[string]string   { return n.params }
func (n node) Fanout() map[string][]string { return n.fanout }
func (n node) Body() map[string]any        { return n.body }
func (n node) Verb() string                { return n.verb }

// Inbound is one value arriving at a consumer: an attribute a producer emits, landing in the
// consumer's inbox. It is a β edge stated from the consuming side, which is where a caller thinks
// about it — "this call needs the id that call produced".
//
// It exists because a document describes one provider and cannot state a relationship spanning two,
// or one its author simply did not write down.
type Inbound interface {
	// From is the producing node's alias.
	From() string
	// Src is the attribute it emits.
	Src() string
	// As is the name the value takes in the consumer's inbox; empty means Src unchanged.
	As() string
}

// NewInbound declares one arriving value.
func NewInbound(from, src, as string) Inbound {
	if as == "" {
		as = src
	}
	return inbound{from: from, src: src, as: as}
}

type inbound struct{ from, src, as string }

func (i inbound) From() string { return i.from }
func (i inbound) Src() string  { return i.src }
func (i inbound) As() string   { return i.as }

// Wiring is everything arriving at one consumer, and how its inbox becomes its inputs.
//
// Via is T_in. It belongs to the consumer rather than to any single edge because one input may be
// built from values several producers supplied — an identifier from one call wrapped into the
// filter expression another call's API actually accepts. A per-edge transform could not express
// that, and β itself carries none: it is pure value transfer.
type Wiring interface {
	// To is the consuming node's alias.
	To() string
	Inbound() []Inbound
	// Via names a DSL program mapping the inbox to the consumer's inputs, in the same language a
	// document's transforms are written in. Empty is identity: the inbox IS the input, by name.
	Via() (dslType, program string)
	// Provides names the inputs Via builds. It has to be stated because placement happens when the
	// plan is built and the program does not run until a row arrives: an optional parameter nobody
	// supplied is dropped from the request, so without this the program would produce a value with
	// nowhere to go. With no Via the inbox names itself, and this is unnecessary.
	Provides() []string
}

// NewWiring declares a consumer's inbox. via may be empty, which is the common case: a value that
// already has the shape the consumer needs passes straight through.
func NewWiring(to string, in []Inbound, viaType, viaProgram string, provides ...string) Wiring {
	return wiring{to: to, in: in, viaType: viaType, viaProgram: viaProgram, provides: provides}
}

type wiring struct {
	to                  string
	in                  []Inbound
	viaType, viaProgram string
	provides            []string
	admission           *dsl.Program
	required            []string
	candidates          []InboundCandidate
}

// NewWiringWithTransform declares shaping and admission together. Admission nil
// preserves the existing requirement for all incoming producers to finish.
func NewWiringWithTransform(to string, in []Inbound, transform dsl.Transform, provides ...string) Wiring {
	return wiring{to: to, in: in, viaType: transform.Type, viaProgram: transform.Body, provides: provides, admission: transform.Admission, required: slices.Clone(transform.Required)}
}

func (w wiring) Admission() *dsl.Program        { return w.admission }
func (w wiring) Required() []string             { return slices.Clone(w.required) }
func (w wiring) Candidates() []InboundCandidate { return slices.Clone(w.candidates) }

func (w wiring) To() string            { return w.to }
func (w wiring) Inbound() []Inbound    { return w.in }
func (w wiring) Via() (string, string) { return w.viaType, w.viaProgram }
func (w wiring) Provides() []string    { return w.provides }

// Override corrects what a document says about one exchange's response.
//
// A document can be wrong for this engine rather than wrong in itself: AWS's EC2 bundle declares a
// row path of "$.line_items", a shape produced by a schema-driven reshape that is named but not
// implemented here, so the query returns nothing and says nothing about why. Editing the bundle is
// not the remedy — a caller states what the document should have said, for this query.
type Override interface {
	// Address is the exchange being corrected.
	Address() string
	// ObjectKey replaces the document's row path; empty leaves it.
	ObjectKey() string
	// MediaType replaces what the document says the body is; empty leaves it.
	MediaType() string
	// Program replaces the document's response transform; empty type leaves it.
	Program() (dslType, body string)
	// Poll, where set, re-requests the exchange until its response matures; the zero Poll sends once.
	Poll() Poll
}

// Poll is a response that matures: re-request until the value at StatusPath equals Done, waiting
// Interval between attempts, at most MaxAttempts times. A create's long-running operation is the
// case — polled until DONE, so what it made can be read.
type Poll struct {
	StatusPath  string
	Done        string
	Interval    time.Duration
	MaxAttempts int
}

// NewPollOverride makes an exchange poll until its response matures. Every bound is required: how
// long a query may wait is the caller's to say.
func NewPollOverride(address string, p Poll) (Override, error) {
	switch {
	case p.StatusPath == "" || p.Done == "":
		return nil, fmt.Errorf("omnisdk: poll on %s needs a status path and a done value", address)
	case p.Interval <= 0 || p.MaxAttempts <= 0:
		return nil, fmt.Errorf("omnisdk: poll on %s needs an interval and a maximum number of attempts", address)
	}
	return override{address: address, poll: &p}, nil
}

// NewOverride corrects one exchange's response handling.
func NewOverride(address, objectKey, mediaType, programType, programBody string) Override {
	return override{address: address, objectKey: objectKey, mediaType: mediaType,
		programType: programType, programBody: programBody}
}

type override struct {
	address, objectKey, mediaType string
	programType, programBody      string
	poll                          *Poll
}

func (o override) Poll() Poll {
	if o.poll == nil {
		return Poll{}
	}
	return *o.poll
}

func (o override) Address() string           { return o.address }
func (o override) ObjectKey() string         { return o.objectKey }
func (o override) MediaType() string         { return o.mediaType }
func (o override) Program() (string, string) { return o.programType, o.programBody }

// Graph is a query over several document-declared exchanges, wired by the caller.
type Graph interface {
	// Nodes are the references taking part, in declaration order.
	Nodes() []Node
	// Addresses are the nodes' addresses, in node order.
	//
	// Deprecated: use Nodes; an address may appear under several aliases.
	Addresses() []string
	Wirings() []Wiring
	// Overrides correct what the documents say, per address.
	Overrides() []Override
	// Projections are select lists applied per node, replacing the document's row.
	Projections() []Projection
	// Filters are conditions every returned row meets. Columns are qualified by alias and name a
	// node's row as it leaves that node — after its projection, where it has one.
	Filters() []query.Predicate
	// Fanout are query-wide inputs taking several values, e.g. region IN (...): the whole query
	// runs once per value, and every node in one run sees the same value.
	Fanout() map[string][]string
	// Outputs are columns computed on each finished row, from several nodes' columns.
	Outputs() []query.Output
	// Terminations bound the graph's cycles, keyed by alias: a cycle runs under the termination of
	// any node in it that has one, and a cycle with none is refused when the query is planned.
	Terminations() map[string]Termination
	// Branches choose a way for each row; Gates say which nodes run on which arm.
	Branches() []Branch
	Gates() []Gate
}

// RowOps is what a graph does to rows beyond running its nodes: the filters every returned row
// meets, the query-wide fanout, and the columns computed across nodes.
type RowOps interface {
	Filters() []query.Predicate
	Fanout() map[string][]string
	Outputs() []query.Output
}

// NewRowOps bundles row operations; any may be nil.
func NewRowOps(filters []query.Predicate, fanout map[string][]string, outputs []query.Output) RowOps {
	return rowOps{filters: filters, fanout: fanout, outputs: outputs}
}

type rowOps struct {
	filters []query.Predicate
	fanout  map[string][]string
	outputs []query.Output
}

func (o rowOps) Filters() []query.Predicate  { return o.filters }
func (o rowOps) Fanout() map[string][]string { return o.fanout }
func (o rowOps) Outputs() []query.Output     { return o.outputs }

// NewGraph declares a multi-exchange query.
func NewGraph(nodes []Node, wirings []Wiring, overrides ...Override) (Graph, error) {
	return NewGraphWithProjections(nodes, wirings, nil, overrides...)
}

// NewGraphWithProjections declares a multi-exchange query whose nodes may carry select lists.
// A projection is applied to that node's rows BEFORE they travel an edge, so a joined-on value
// may be one a function computed rather than one the document returned.
func NewGraphWithProjections(nodes []Node, wirings []Wiring, projections []Projection, overrides ...Override) (Graph, error) {
	return NewGraphWithFilters(nodes, wirings, projections, NewRowOps(nil, nil, nil), overrides...)
}

// NewGraphWithFilters declares a multi-exchange query whose rows must also meet filters —
// conditions no request can apply, evaluated on each row the query returns — and which may run
// once per value of a query-wide fanout.
func NewGraphWithFilters(nodes []Node, wirings []Wiring, projections []Projection, rows RowOps, overrides ...Override) (Graph, error) {
	filters, fanout, outputs := rows.Filters(), rows.Fanout(), rows.Outputs()
	if len(nodes) == 0 {
		return nil, fmt.Errorf("omnisdk: a graph needs at least one node")
	}
	known := make(map[string]bool, len(nodes))
	addresses := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		switch {
		case n.Alias() == "":
			return nil, fmt.Errorf("omnisdk: a node has neither an alias nor an address")
		case strings.ContainsRune(n.Alias(), 0):
			return nil, fmt.Errorf("omnisdk: alias %q contains a NUL byte", n.Alias())
		case n.Address() == "" && n.Verb() != verbRecall && n.Verb() != verbDiff && n.Verb() != verbFunction && n.Verb() != verbShape:
			return nil, fmt.Errorf("omnisdk: node %q has no address", n.Alias())
		case !contains([]string{"select", "insert", "update", "replace", "delete", "exec", verbRecall, verbDiff, verbFunction, verbShape}, n.Verb()):
			return nil, fmt.Errorf("omnisdk: node %q has unknown verb %q", n.Alias(), n.Verb())
		case n.Verb() == "exec" && func() bool { pin, _, _ := tuningOf(n); return pin == "" }():
			return nil, fmt.Errorf("omnisdk: EXEC requires a named method")
		case known[n.Alias()]:
			return nil, fmt.Errorf("omnisdk: %q is referenced twice; give each reference an alias", n.Alias())
		}
		known[n.Alias()] = true
		addresses[n.Address()] = true
	}
	wired := make(map[string]bool, len(wirings))
	for _, w := range wirings {
		// An edge naming a node the query does not run is a mistake worth catching here, where
		// it can name the alias, rather than as a missing binding at execution.
		if !known[w.To()] {
			return nil, fmt.Errorf("omnisdk: wiring targets %q, which the graph does not include", w.To())
		}
		// One consumer, one inbox: a second wiring would otherwise be ignored without a word.
		if wired[w.To()] {
			return nil, fmt.Errorf("omnisdk: %q has two wirings; state every arrival in one", w.To())
		}
		wired[w.To()] = true
		if len(w.Inbound()) == 0 && len(wiringCandidates(w)) == 0 && len(wiringRequired(w)) == 0 {
			return nil, fmt.Errorf("omnisdk: wiring for %q declares nothing arriving", w.To())
		}
		if t, _ := w.Via(); t != "" && len(w.Provides()) == 0 {
			return nil, fmt.Errorf("omnisdk: wiring for %q shapes its inbox but names no input it provides", w.To())
		}
		for _, in := range w.Inbound() {
			if !known[in.From()] {
				return nil, fmt.Errorf("omnisdk: %s expects a value from %q, which the graph does not include", w.To(), in.From())
			}
			if in.Src() == "" {
				return nil, fmt.Errorf("omnisdk: %s declares an arrival from %s with no source attribute", w.To(), in.From())
			}
		}
	}
	// An override corrects a document, not one use of it, so it names an address.
	for _, o := range overrides {
		if !addresses[o.Address()] {
			return nil, fmt.Errorf("omnisdk: override targets %q, which the graph does not include", o.Address())
		}
	}
	projected := make(map[string]bool, len(projections))
	for _, p := range projections {
		if !known[p.Alias()] {
			return nil, fmt.Errorf("omnisdk: projection targets %q, which the graph does not include", p.Alias())
		}
		if projected[p.Alias()] {
			return nil, fmt.Errorf("omnisdk: %q has two projections", p.Alias())
		}
		projected[p.Alias()] = true
	}
	for _, f := range filters {
		for _, c := range predicateColumns(f) {
			switch {
			case c.Qualifier() == "":
				return nil, fmt.Errorf("omnisdk: filter reads %q unqualified; name its node", c.Name())
			case !known[c.Qualifier()]:
				return nil, fmt.Errorf("omnisdk: filter reads %s.%s, which the graph does not include", c.Qualifier(), c.Name())
			}
		}
	}
	for _, o := range outputs {
		for _, c := range predicateColumns(query.NewTest(o.Expr())) {
			if c.Qualifier() == "" || !known[c.Qualifier()] {
				return nil, fmt.Errorf("omnisdk: output %q reads %s.%s, which the graph does not include", o.Name(), c.Qualifier(), c.Name())
			}
		}
	}
	for k, vs := range fanout {
		if len(vs) == 0 {
			return nil, fmt.Errorf("omnisdk: query-wide %q has no values", k)
		}
	}
	wirings, err := deliverOn(nodes, wirings, known)
	if err != nil {
		return nil, err
	}
	return graph{nodes: nodes, wirings: wirings, overrides: overrides, projections: projections, filters: filters, fanout: fanout, outputs: outputs}, nil
}

// deliverOn wires every column a node's match conditions read from another node into that node's
// inbox, under the other node's private key, where the conditions look for it. It is never sent: a
// left join's ON reads it, as a filter would, and the caller states only the ON.
func deliverOn(nodes []Node, wirings []Wiring, known map[string]bool) ([]Wiring, error) {
	out := slices.Clone(wirings)
	for _, n := range nodes {
		var add []Inbound
		for _, p := range n.On() {
			for _, c := range predicateColumns(p) {
				if c.Qualifier() == n.Alias() {
					continue
				}
				if !known[c.Qualifier()] {
					return nil, fmt.Errorf("omnisdk: %s matches on %s.%s, which the graph does not include", n.Alias(), c.Qualifier(), c.Name())
				}
				as := hidden(c.Qualifier(), c.Name())
				if !slices.ContainsFunc(add, func(i Inbound) bool { return i.As() == as }) {
					add = append(add, NewInbound(c.Qualifier(), c.Name(), as))
				}
			}
		}
		if len(add) == 0 {
			continue
		}
		i := slices.IndexFunc(out, func(w Wiring) bool { return w.To() == n.Alias() })
		if i < 0 {
			out = append(out, NewWiring(n.Alias(), add, "", ""))
			continue
		}
		w := out[i]
		in := slices.Clone(w.Inbound())
		for _, a := range add {
			if !slices.ContainsFunc(in, func(x Inbound) bool { return x.As() == a.As() }) {
				in = append(in, a)
			}
		}
		out[i] = copyWiring(w, in)
	}
	return out, nil
}

type graph struct {
	resolvedParams map[string]string
	empty          bool
	costedJoins    bool
	nodes          []Node
	wirings        []Wiring
	overrides      []Override
	projections    []Projection
	filters        []query.Predicate
	fanout         map[string][]string
	outputs        []query.Output
	terminate      map[string]Termination
	branches       []Branch
	gates          []Gate
}

func (g graph) resolvedInputs() map[string]string { return g.resolvedParams }

func (g graph) Empty() bool { return g.empty }

func (g graph) Outputs() []query.Output { return g.outputs }

func (g graph) Terminations() map[string]Termination { return g.terminate }
func (g graph) Branches() []Branch                   { return g.branches }
func (g graph) Gates() []Gate                        { return g.gates }

// WithTermination is g with the cycle through alias bounded by t. A node wired to itself, or to
// nodes that wire back to it, forms a cycle; this is what stops it.
func WithTermination(g Graph, alias string, t Termination) (Graph, error) {
	if t == nil {
		return nil, fmt.Errorf("omnisdk: termination for %q is nil", alias)
	}
	gr, ok := g.(graph)
	if !ok {
		return nil, fmt.Errorf("omnisdk: WithTermination needs a graph built by NewGraph")
	}
	if !slices.ContainsFunc(gr.nodes, func(n Node) bool { return n.Alias() == alias }) {
		return nil, fmt.Errorf("omnisdk: termination targets %q, which the graph does not include", alias)
	}
	terminate := maps.Clone(gr.terminate)
	if terminate == nil {
		terminate = map[string]Termination{}
	}
	terminate[alias] = t
	gr.terminate = terminate
	return gr, nil
}

func (g graph) Fanout() map[string][]string { return g.fanout }
func (g graph) Filters() []query.Predicate  { return g.filters }
func (g graph) Nodes() []Node               { return g.nodes }
func (g graph) Wirings() []Wiring           { return g.wirings }
func (g graph) Overrides() []Override       { return g.overrides }
func (g graph) Projections() []Projection   { return g.projections }

// NewGraphQuery plans a multi-exchange query over a registry root or bundle directory: reads and
// writes alike.
//
// Every exchange is compiled exactly as a single-address run compiles one, so auth, signing and
// response handling are unchanged. What the caller adds is the data flow between them — the part a
// document cannot state, because it describes one provider and a relationship may span two.
func NewGraphQuery(call ClientContext, dir string, g Graph, args Args) (Plan, error) {
	args, err := configureCall(call, args)
	if err != nil {
		return nil, err
	}
	p, err := compileNewGraphQuery(dir, g, args)
	return bindPlan(call, p, err)
}
func compileNewGraphQuery(dir string, g Graph, args Args) (Plan, error) {
	resolved, _ := g.(graph)
	args = withAWSRoleCache(args)
	if args.TxnRollback && args.managed == nil {
		for _, node := range g.Nodes() {
			if node.Verb() != "select" && node.Verb() != verbRecall && node.Verb() != verbDiff && node.Verb() != verbShape && node.Verb() != verbFunction {
				return nil, fmt.Errorf("omnisdk: TxnRollback needs an explicit transaction scope and mutation targets: use Prepare with NewLedger and GraphStatement/SQLStatement managed declarations")
			}
		}
	}

	for alias := range args.ReadHintsByAlias {
		if !slices.ContainsFunc(g.Nodes(), func(n Node) bool { return n.Alias() == alias }) {
			return nil, fmt.Errorf("omnisdk: read hints name unknown alias %q", alias)
		}
	}
	var bindingErr error
	g, bindingErr = bindProviderNodes(g, args)
	if bindingErr != nil {
		return nil, bindingErr
	}
	g, bindingErr = selectCanonicalInputs(g, args)
	if bindingErr != nil {
		return nil, bindingErr
	}
	if err := checkEndpoint(args); err != nil {
		return nil, err
	}
	reg, err := dsl.NewRegistry(append(gotemplate.Evaluators(), schemaxml.New(), starlarkdsl.New())...)
	if err != nil {
		return nil, err
	}
	fns, err := fn.BuiltinsWith(args.Dialect, args.Functions)
	if err != nil {
		return nil, err
	}

	if empty, ok := g.(facade.EmptyRelation); ok && empty.Empty() {
		return emptyPlan{}, nil
	}
	remoteOffset := 0
	inputs := docInputs(args)
	wal, err := openJournal(g, args)
	if err != nil {
		return nil, err
	}

	// A value arriving over an edge is not one the caller supplied, and an optional parameter nobody
	// supplied is dropped. Declaring the inbox names keeps the placeholders on the wire so the edge
	// has somewhere to bind. Where T_in reshapes the inbox, it is the transform's OUTPUT names that
	// must survive — but those are not knowable here, so an identity wiring declares its own and a
	// reshaping one relies on the consumer's required parameters.
	bound, provided, inbox := map[string][]string{}, map[string][]string{}, map[string][]string{}
	for _, w := range g.Wirings() {
		inbox[w.To()] = append(inbox[w.To()], wiringRequired(w)...)
		if t, _ := w.Via(); t != "" {
			// T_in reshapes the inbox, so it is the program's OUTPUT names that reach the wire. They
			// are placed but not bound: nothing emits them, they are made from the inbox.
			provided[w.To()] = append(provided[w.To()], w.Provides()...)
			for _, in := range w.Inbound() {
				inbox[w.To()] = append(inbox[w.To()], in.As())
			}
			continue
		}
		for _, in := range w.Inbound() {
			// A value delivered under a private key is for the node's own conditions, not its
			// request: bound so it arrives, never placed on the wire.
			if strings.HasPrefix(in.As(), "\x00") {
				inbox[w.To()] = append(inbox[w.To()], in.As())
				continue
			}
			bound[w.To()] = append(bound[w.To()], in.As())
		}
	}
	// A multi-valued input, or a tuple's value, arrives per row from the node's values exchange, as a
	// wired one does. A body field is placed by the body, not bound as a parameter.
	for _, n := range g.Nodes() {
		if len(n.Tuples()) > 0 && len(n.Fanout()) > 0 {
			return nil, fmt.Errorf("omnisdk: %s has both tuples and a fanout; state one", n.Alias())
		}
		for _, k := range tupleKeys(n) {
			if contains(bound[n.Alias()], k) || contains(provided[n.Alias()], k) {
				return nil, fmt.Errorf("omnisdk: %s: %q is both a tuple value and a wired input", n.Alias(), k)
			}
			if _, isBody := n.Body()[k]; !isBody {
				bound[n.Alias()] = append(bound[n.Alias()], k)
			}
			inbox[n.Alias()] = append(inbox[n.Alias()], hidden(n.Alias(), k))
		}
		for k := range n.Fanout() {
			if contains(bound[n.Alias()], k) || contains(provided[n.Alias()], k) {
				return nil, fmt.Errorf("omnisdk: %s: %q is both a multi-valued input and a wired one", n.Alias(), k)
			}
			bound[n.Alias()] = append(bound[n.Alias()], k)
		}
	}

	// An edge reads its value from the node it names. The running row is one flat map every exchange
	// merges into, so two nodes emitting the same attribute — every column of a self-join — would
	// otherwise overwrite each other, and the edge would read whichever merged last. Each producer
	// therefore also writes the attributes its edges read under a key private to its alias.
	emits := map[string][]string{}
	for _, w := range g.Wirings() {
		for _, in := range w.Inbound() {
			emits[in.From()] = append(emits[in.From()], in.Src())
		}
	}
	// A filter and a computed output read the node they name by the same means.
	reads := append([]query.Predicate(nil), g.Filters()...)
	for _, o := range g.Outputs() {
		reads = append(reads, query.NewTest(o.Expr()))
	}
	for _, b := range g.Branches() {
		for _, a := range b.Arms() {
			if a.When() != nil {
				reads = append(reads, a.When())
			}
		}
	}
	for _, n := range g.Nodes() {
		if in, ok := n.(intrinsicNode); ok && n.Verb() == verbDiff {
			for _, f := range append(slices.Sorted(maps.Keys(n.Body())), in.liveIdentity) {
				if !contains(emits[in.live], f) {
					emits[in.live] = append(emits[in.live], f)
				}
			}
		}
	}
	for _, f := range reads {
		for _, c := range predicateColumns(f) {
			if !contains(emits[c.Qualifier()], c.Name()) {
				emits[c.Qualifier()] = append(emits[c.Qualifier()], c.Name())
			}
		}
	}

	var specs []plan.ExchangeSpec
	var betas []plan.BetaEdge
	// Auth values travel on the row so exchanges can bind them. They are credentials, not data, and
	// never leave in a result. Which names they are is whatever each auth expansion declares.
	plumbing := map[string]bool{}
	planned := make(map[string]string, len(g.Nodes()))
	solos := map[string]*bool{}
	taken := map[string]string{}
	// A query-wide fanout runs first and merges one value per row, so every node in that row binds
	// the same value by name. Each node compiles as though the value were supplied, which it is.
	const queryValues = "query_values"
	if fan := g.Fanout(); len(fan) > 0 {
		taken[queryValues] = ""
		specs = append(specs, valuesSpec(queryValues, "", fan))
		for k, vs := range fan {
			if _, clash := inputs[k]; clash {
				return nil, fmt.Errorf("omnisdk: %q is both a param and a query-wide multi-valued input", k)
			}
			inputs[k] = vs[0]
		}
	}
	for _, n := range g.Nodes() {
		alias, addr := n.Alias(), n.Address()
		if in, ok := n.(intrinsicNode); ok {
			name := n.Verb() + "__" + planName(alias)
			if other, clash := taken[name]; clash {
				return nil, fmt.Errorf("omnisdk: aliases %q and %q name the same plan exchange %q", other, alias, name)
			}
			taken[name] = alias
			planned[alias] = name
			if n.Verb() == verbFunction {
				spec, err := functionSpec(name, in.call, wiredNames(g, alias), fns)
				if err != nil {
					return nil, fmt.Errorf("omnisdk: %s: %w", alias, err)
				}
				// The same wrappers a document node takes, in the same order: its select list, its
				// match conditions, its outer join, and the columns other nodes read from it.
				if p, ok := projectionFor(g, alias); ok {
					t, err := transform.NewSelection(p.internal(), fns)
					if err != nil {
						return nil, fmt.Errorf("omnisdk: %s: %w", alias, err)
					}
					spec = plan.WithProject(spec, t)
				}
				if on := n.On(); len(on) > 0 {
					spec = matched{ExchangeSpec: spec, alias: alias, on: on, fns: fns}
				}
				if n.Outer() {
					spec = leftOuter{ExchangeSpec: spec}
				}
				if attrs := emits[alias]; len(attrs) > 0 {
					spec = tagged{ExchangeSpec: spec, alias: alias, attrs: attrs}
				}
				specs = append(specs, spec)
				continue
			}
			if n.Verb() == verbDiff {
				live := slices.IndexFunc(g.Nodes(), func(x Node) bool { return x.Alias() == in.live })
				if live < 0 || !g.Nodes()[live].Outer() {
					return nil, fmt.Errorf("omnisdk: diff %q reads %q, which must be an outer node declared before it, so an absent object still reaches the diff", alias, in.live)
				}
			}
			spec, b, err := intrinsicSpec(name, in, args.managed, planned, reg)
			if err == nil {
				spec = plan.WithInternal(spec)
			}
			if err != nil {
				return nil, err
			}
			if run := args.managed; run != nil && run.locks != nil {
				spec = plan.WithCheckpoint(spec, func(ctx context.Context) error { return run.locks.complete(ctx, alias) })
			}
			specs = append(specs, spec)
			betas = append(betas, b...)
			continue
		}
		// Two documents routinely name a method the same thing — "list" above all — and a plan names
		// its exchanges. The alias is what tells them apart; the address keeps a trace readable.
		name := planName(addr) + "__" + planName(alias)
		for _, nm := range []string{name, name + "_auth", name + "_values"} {
			if other, clash := taken[nm]; clash {
				return nil, fmt.Errorf("omnisdk: aliases %q and %q name the same plan exchange %q", other, alias, nm)
			}
			taken[nm] = alias
		}
		planned[alias] = name
		for k := range g.Fanout() {
			betas = append(betas, plan.NewBetaEdge(queryValues, name, k, k))
		}

		// This reference's own pushdown overlays the query-wide inputs. It is compiled with the
		// merged view, and bound from the seed row through a key private to the alias, so a second
		// reference to the same address can carry a different value under the same name.
		local := make(map[string]any, len(inputs)+len(n.Params()))
		for k, v := range inputs {
			local[k] = v
		}
		for k, v := range n.Params() {
			// In a cycle, a param and an arrival from the cycle are one input over time: the param is
			// its first value, and each round supplies the next.
			rawRequired := false
			if wiring, ok := wiringFor(g, alias); ok {
				rawRequired = slices.Contains(wiringRequired(wiring), k)
			}
			if (contains(bound[alias], k) && !cyclicArrival(g, alias, k)) || (contains(provided[alias], k) && !rawRequired) {
				return nil, fmt.Errorf("omnisdk: %s: %q is both a param and a wired input", alias, k)
			}
			if _, multi := n.Fanout()[k]; multi {
				return nil, fmt.Errorf("omnisdk: %s: %q is both a param and a multi-valued input", alias, k)
			}
			local[k] = v
			inputs[hidden(alias, k)] = v
			betas = append(betas, plan.NewBetaEdge("", name, hidden(alias, k), k))
		}
		// A body constant keeps its type all the way to the wire, bound like a param.
		for k, v := range n.Body() {
			if v == nil {
				continue
			}
			if _, clash := n.Params()[k]; clash {
				return nil, fmt.Errorf("omnisdk: %s: %q is both a param and a body constant", alias, k)
			}
			local[k] = v
			inputs[hidden(alias, k)] = v
			betas = append(betas, plan.NewBetaEdge("", name, hidden(alias, k), k))
		}
		arrivals := withArrivals(local, g, alias)
		if fan := n.Fanout(); len(fan) > 0 {
			arrivals = maps.Clone(arrivals)
			for k, vs := range fan {
				if len(vs) == 0 {
					return nil, fmt.Errorf("omnisdk: %s: %q has no values", alias, k)
				}
				arrivals[k] = "<bound>"
				betas = append(betas, plan.NewBetaEdge(name+"_values", name, hidden(alias, k), k))
			}
			specs = append(specs, valuesSpec(name+"_values", alias, fan))
		}
		if tuples := n.Tuples(); len(tuples) > 0 {
			arrivals = maps.Clone(arrivals)
			for _, k := range tupleKeys(n) {
				arrivals[k] = "<bound>"
				betas = append(betas, plan.NewBetaEdge(name+"_values", name, hidden(alias, k), k))
				// Also privately, so a condition on the row can read the value this request was sent.
				betas = append(betas, plan.NewBetaEdge(name+"_values", name, hidden(alias, k), hidden(alias, k)))
			}
			specs = append(specs, tupleSpec(name+"_values", alias, tuples))
		}

		var c aot.Catalog
		var ex aot.AOTExchange
		var spec plan.ExchangeSpec
		pin, whole, requires := tuningOf(n)
		mutating := n.Verb() != "select"
		var required []string
		requestedAddress := addr
		nodeArgs := args
		var providerBinding *ProviderBinding
		if _, relation := args.Relations[addr]; !relation {
			addr, nodeArgs, providerBinding, err = args.binding(addr)
			if err != nil {
				return nil, err
			}
		}
		if relation, supplied := args.Relations[addr]; supplied {
			if relation == nil || relation.Address() != addr {
				return nil, fmt.Errorf("omnisdk: invalid relation handle %q", addr)
			}
			if mutating || pin != "" || whole || len(n.Body()) > 0 {
				return nil, fmt.Errorf("omnisdk: relation %s is a read-only handle", addr)
			}
			spec, required, err = relationSpec(name, relation, arrivals, wiredNames(g, alias))
			if err != nil {
				return nil, err
			}
		} else {
			c, err = openDocs(dir, addr, args.documentOptions()...)
			if err != nil {
				return nil, err
			}
			// Selection must count what ARRIVES, not only what the caller supplied. Azure's Subnets_list
			// needs a resource group and a VNet name, both of which come over the edge — judged on
			// supplied inputs alone, no select is satisfiable and the query fails before its wiring is
			// ever considered.
			ex, err = chooseExchange(c, principalOf(args), addr, n.Verb(), arrivals, sentBy(n), pin)
			if err != nil {
				return nil, fmt.Errorf("omnisdk: %s (%s): %w", alias, addr, err)
			}
			opts, err := providerOptions(nodeArgs, c.Provider())
			if err != nil {
				return nil, err
			}
			if mutating {
				// A mutation's reply is often undocumented; the effect is the point.
				opts = append(opts, docx.WithoutResponseDecode())
			}
			if whole {
				opts = append(opts, docx.WithWholeResponse())
			}
			// What the server can do instead of the rows: a projection, a filter, a cap. Each value is a
			// constant of the run, bound through a slot of its own so its wire name is sent as written.
			if n.Verb() == "select" && !canCacheRead(nodeArgs, c.Provider().Name()) {
				needed := slices.Clone(emits[alias])
				for _, p := range n.On() {
					for _, c := range predicateColumns(p) {
						if c.Qualifier() == alias {
							needed = append(needed, c.Name())
						}
					}
				}
				if qp, offset := pushdown(ex, g, alias, needed, args.Tuning.Limit, args.ReadHintsByAlias[alias]); len(qp) > 0 {
					if offset > 0 {
						remoteOffset = offset
					}
					slots := map[string]string{}
					for i, wire := range slices.Sorted(maps.Keys(qp)) {
						slot := fmt.Sprintf("pushdown_%d", i)
						slots[wire] = slot
						inputs[hidden(alias, slot)] = qp[wire]
						betas = append(betas, plan.NewBetaEdge("", name, hidden(alias, slot), slot))
					}
					opts = append(opts, docx.WithQuerySlots(slots))
				}
			}
			if body := n.Body(); len(body) > 0 {
				opts = append(opts, docx.WithBodyFields(slices.Sorted(maps.Keys(body))...))
			}
			if names := bound[alias]; len(names) > 0 {
				opts = append(opts, docx.WithBound(names...))
			}
			// A list parameter is sent indexed — TagSpecification.1.Tag.2.Key, Filter.1.Name — and a
			// document declares the parameter, never its members, so placement by declared name would
			// drop every member. They are the caller's values, so they are bound as well as placed.
			var indexed []string
			for k := range n.Params() {
				if strings.Contains(k, ".") {
					indexed = append(indexed, k)
				}
			}
			if len(indexed) > 0 {
				slices.Sort(indexed)
				opts = append(opts, docx.WithBound(indexed...))
			}
			if names := provided[alias]; len(names) > 0 {
				opts = append(opts, docx.WithProvided(names...))
			}
			if names := inbox[alias]; len(names) > 0 {
				opts = append(opts, docx.WithInbox(names...))
			}
			for _, o := range g.Overrides() {
				if o.Address() != addr && o.Address() != requestedAddress {
					continue
				}
				if o.ObjectKey() != "" {
					opts = append(opts, docx.WithObjectKey(o.ObjectKey()))
				}
				if o.MediaType() != "" {
					opts = append(opts, docx.WithMediaType(o.MediaType()))
				}
				if typ, body := o.Program(); typ != "" {
					opts = append(opts, docx.WithResponseProgram(typ, body))
				}
				if p := o.Poll(); p.StatusPath != "" {
					opts = append(opts, docx.WithPoll(p.StatusPath, p.Done, p.Interval, p.MaxAttempts))
				}
			}
			if !mutating && !whole {
				opts = appendReadCache(opts, nodeArgs, addr, c.Provider().Name())
			}
			spec, err = docx.Spec(ex, local, reg, opts...)
			if err != nil {
				return nil, fmt.Errorf("omnisdk: %s (%s): %w", alias, addr, err)
			}
			// Renaming happens BEFORE the auth edge is built, or the edge points at a name the plan no
			// longer has.
			// A document that declares service-account auth compiles to two exchanges — a token exchange
			// and the call, joined by a β edge carrying the bearer. A single-address run gets that wiring
			// for free; composing several means doing it per exchange, or the plan cannot build because
			// nothing supplies the token.
			if auth, authInputs, needs := docx.Expand(spec); needs {
				auth = docx.Rename(auth, name+"_auth")
				for _, attr := range auth.Out() {
					plumbing[attr] = true
				}
				// The token, too, is read from the exchange that made it: two providers' tokens share a
				// name on the row, and a call must carry its own.
				authAlias := name + "_auth"
				specs = append(specs, tagged{ExchangeSpec: scopedExchange(auth, providerBinding), alias: authAlias, attrs: []string{docx.TokenAttr}, extracted: true})
				betas = append(betas, plan.NewBetaEdge(auth.Name(), name, hidden(authAlias, docx.TokenAttr), docx.TokenAttr))
				// A token exchange's inputs are this node's alone: two providers exchanging tokens in
				// one query each bind their own client id and secret, never whichever merged last.
				for k, v := range authInputs {
					key := hidden(authAlias, k)
					inputs[key] = v
					betas = append(betas, plan.NewBetaEdge("", auth.Name(), key, k))
				}
			}
			spec = docx.Rename(spec, name)
			// T_in is attached LAST. Wrapping the spec hides the compiled form Expand reads, so a
			// consumer with an inbound transform would silently lose its auth exchange — and the plan
			// would refuse to build for want of a token.

			required = requiredOf(ex, wiredInputs(g, alias))
		}

		if w, ok := wiringFor(g, alias); ok {
			typ, body := w.Via()
			var admission *dsl.Program
			if declared, ok := w.(interface{ Admission() *dsl.Program }); ok {
				admission = declared.Admission()
			}
			if typ != "" || admission != nil || len(wiringRequired(w)) > 0 {
				hardRequired := wiringRequired(w)
				if previous, ok := spec.Inbound().(interface{ Required() []string }); ok {
					for _, name := range previous.Required() {
						if !slices.Contains(hardRequired, name) {
							hardRequired = append(hardRequired, name)
						}
					}
				}
				transform, err := docx.InboundTransform(reg, dsl.Transform{Type: typ, Body: body, Admission: admission, Required: hardRequired})
				if err != nil {
					return nil, fmt.Errorf("omnisdk: %s transform: %w", alias, err)
				}
				if previous, ok := spec.Inbound().(facade.InboxTransform); ok {
					transform = docx.RequireAdmission(transform, previous.Admission())
				}
				spec = plan.WithInbound(spec, transform)
			}
		}
		if mutating && args.MutationCompletion != nil {
			spec = plan.WithMutationCompletion(spec, completionBridge{completion: args.MutationCompletion}, addr, n.Verb())
		}
		managedEffect := false
		if mutating {
			if run := args.managed; run != nil && run.ledger != nil {
				if m, ok := run.nodes[alias]; ok {
					spec = effect{ExchangeSpec: spec, alias: alias, verb: n.Verb(), exchange: exchangeOf(addr, n.Verb()), journal: wal,
						durable: &durable{run: run, resource: m, address: addr, provider: c.Provider().Name(), deletes: deleteInputs(c, addr), dependsOn: dependsOn(g, run.nodes, m)}}
					managedEffect = true
				}
			}
		}
		// The select list is applied to this node's rows before they travel an edge, so a join
		// may be on a value a function computed. Attached after T_in for the same reason T_in is
		// attached last: wrapping Make hides the compiled form the auth expansion reads.
		if p, ok := projectionFor(g, alias); ok {
			t, err := transform.NewSelection(p.internal(), fns)
			if err != nil {
				return nil, fmt.Errorf("omnisdk: %s (%s): %w", alias, addr, err)
			}
			spec = plan.WithProject(spec, t)
		}
		// Reject source-only WHERE rows before they feed dependent requests.
		// Optional sides retain final WHERE evaluation: filtering them here could
		// fabricate an unmatched left-join row that the original WHERE accepts.
		if n.Verb() == "select" && !n.Outer() {
			if filters, _ := ownFilters(g, alias); len(filters) > 0 {
				spec = matched{ExchangeSpec: spec, alias: alias, on: filters, fns: fns}
			}
		}
		// Nothing wired in means the same inputs for every upstream row: run once, replay the rest.
		switch consumer := requestWired(g, alias); {
		case mutating:
			if !managedEffect {
				spec = effect{ExchangeSpec: spec, alias: alias, verb: n.Verb(), exchange: exchangeOf(addr, n.Verb()), journal: wal}
			}
		case !consumer:
			solo := new(bool)
			solos[name] = solo
			spec = replayed{ExchangeSpec: spec, probe: probeOf(alias, n.On()), solo: solo}
		}
		// Match conditions run on this node's rows, so the join sees only matches and keeps an
		// upstream row that has none.
		if on := n.On(); len(on) > 0 {
			spec = matched{ExchangeSpec: spec, alias: alias, on: on, fns: fns}
		}
		if n.Outer() {
			spec = leftOuter{ExchangeSpec: spec}
		}
		// A required input with no value means nothing to ask about: the node has no match for that
		// row, and no request is made. An optional input with no value is simply not sent.
		if names := append(required, requires...); len(names) > 0 {
			spec = guarded{ExchangeSpec: spec, names: names}
		}
		if attrs := emits[alias]; len(attrs) > 0 {
			spec = tagged{ExchangeSpec: spec, alias: alias, attrs: attrs}
		}
		spec = scopedExchange(spec, providerBinding)
		if run := args.managed; run != nil && run.locks != nil {
			spec = plan.WithCheckpoint(spec, func(ctx context.Context) error { return run.locks.complete(ctx, alias) })
		}
		specs = append(specs, spec)
	}

	for _, w := range g.Wirings() {
		for _, in := range w.Inbound() {
			betas = append(betas, plan.NewBetaEdge(planned[in.From()], planned[w.To()], hidden(in.From(), in.Src()), in.As()))
		}
	}
	// The first node to run is opened once per distinct set of inputs: only a token exchange or a
	// list of values runs before it, and neither repeats an identical request. Recording its rows
	// for replay would hold the whole result in memory for nothing, so it streams instead.
	for _, x := range plan.Order(specs, betas, resolved.costedJoins) {
		if x == queryValues || strings.HasSuffix(x, "_auth") || strings.HasSuffix(x, "_values") {
			continue
		}
		if solo, ok := solos[x]; ok {
			*solo = true
		}
		break
	}

	// Branches choose after the nodes they read; gates are α edges from the chosen arm to the nodes
	// that run on it.
	var alphas []plan.AlphaEdge
	for _, b := range g.Branches() {
		name := "branch__" + planName(b.Alias())
		if other, clash := taken[name]; clash {
			return nil, fmt.Errorf("omnisdk: branch %q and %q name the same plan exchange %q", b.Alias(), other, name)
		}
		taken[name] = b.Alias()
		planned[b.Alias()] = name
		var in []string
		for _, a := range b.Arms() {
			if a.When() == nil {
				continue
			}
			for _, c := range predicateColumns(a.When()) {
				key := hidden(c.Qualifier(), c.Name())
				if !slices.Contains(in, key) {
					in = append(in, key)
					betas = append(betas, plan.NewBetaEdge(planned[c.Qualifier()], name, key, key))
				}
			}
		}
		specs = append(specs, plan.NewBranchSpec(name, in, chooser(b, fns)))
	}
	for _, x := range g.Gates() {
		alphas = append(alphas, plan.NewAlphaEdge(planned[x.Branch()], planned[x.To()], bind.NewGateEdge(x.Arm())))
	}
	// Read-only markers are needed only when an admitting consumer can race
	// observations. Ordinary graphs retain their original, unwrapped specs.
	hasAdmission := slices.ContainsFunc(specs, func(spec plan.ExchangeSpec) bool {
		inbound, ok := spec.Inbound().(facade.InboxTransform)
		return ok && inbound.Admission() != nil
	})
	if hasAdmission {
		for _, node := range g.Nodes() {
			if node.Verb() != "select" {
				continue
			}
			name := planned[node.Alias()]
			for index, spec := range specs {
				if spec.Name() == name {
					specs[index] = plan.WithReadOnly(spec)
					break
				}
			}
		}
	}
	pl := plan.NewPlan(specs, betas, alphas, inputs, egress(g, fns, redactor{policy: args.Redaction, credentials: plumbing}), nil)
	if ts := g.Terminations(); len(ts) > 0 {
		specs := make(map[string]facade.TerminationSpec, len(ts))
		for alias, t := range ts {
			specs[planned[alias]] = t.spec()
		}
		pl = plan.WithTerminations(pl, specs)
	}
	if resolved.costedJoins {
		pl = plan.WithExchangePriority(pl)
	}
	if err := plan.CheckCycles(pl); err != nil {
		// The plan names its exchanges; the caller named aliases.
		msg := err.Error()
		aliases := slices.Collect(maps.Keys(planned))
		// Longest first, so one plan name that extends another is replaced whole.
		slices.SortFunc(aliases, func(a, b string) int { return len(planned[b]) - len(planned[a]) })
		for _, alias := range aliases {
			msg = strings.ReplaceAll(msg, planned[alias], alias)
		}
		return nil, fmt.Errorf("omnisdk: %s", strings.TrimPrefix(msg, "plan: "))
	}
	return &cannedPlan{plan: pl, args: args, remoteOffset: remoteOffset}, nil
}

// cyclicArrival reports whether every value arriving at alias as name comes from alias's own cycle:
// from alias itself, or from a node alias's values reach.
func cyclicArrival(g Graph, alias, name string) bool {
	feeds := map[string][]string{}
	for _, w := range g.Wirings() {
		for _, in := range w.Inbound() {
			feeds[in.From()] = append(feeds[in.From()], w.To())
		}
	}
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		stack := []string{from}
		for len(stack) > 0 {
			at := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, next := range feeds[at] {
				if next == to {
					return true
				}
				if !seen[next] {
					seen[next] = true
					stack = append(stack, next)
				}
			}
		}
		return false
	}
	w, ok := wiringFor(g, alias)
	if !ok {
		return false
	}
	any := false
	for _, in := range w.Inbound() {
		if in.As() != name {
			continue
		}
		if in.From() != alias && !reaches(alias, in.From()) {
			return false
		}
		any = true
	}
	return any
}

// openJournal opens the write-ahead journal a query's mutations record into, where the caller opted
// in and the query has any. Opting in without saying where, or for which run, is an error: both are
// scope.
func openJournal(g Graph, args Args) (facade.Journal, error) {
	j := args.Journal
	if j == nil {
		return nil, nil
	}
	mutates := false
	for _, n := range g.Nodes() {
		mutates = mutates || n.Verb() != "select"
	}
	switch {
	case !mutates:
		return nil, nil
	case j.State == "":
		return nil, fmt.Errorf("omnisdk: a journal needs a state directory")
	case j.RunID == "":
		return nil, fmt.Errorf("omnisdk: a journal needs a run id")
	}
	journals, err := journal.NewFiles(filepath.Join(j.State, "journal"))
	if err != nil {
		return nil, err
	}
	return journals.For(context.Background(), j.RunID)
}

// sentBy are the inputs a mutation node sets — its parameters, body fields, fanned-out and tupled
// values — which the method chosen for it must accept. A read sends nothing it must be checked
// against: its parameters narrow what comes back, and a run-wide one such as a region reaches every
// node whether or not that node's method declares it.
func sentBy(n Node) []string {
	if n.Verb() == "select" {
		return nil
	}
	var out []string
	out = append(out, slices.Collect(maps.Keys(n.Params()))...)
	out = append(out, slices.Collect(maps.Keys(n.Body()))...)
	out = append(out, slices.Collect(maps.Keys(n.Fanout()))...)
	out = append(out, tupleKeys(n)...)
	slices.Sort(out)
	return slices.Compact(out)
}

// tupleKeys are the keys a node's tuples bind, sorted; every tuple binds the same ones.
func tupleKeys(n Node) []string {
	if len(n.Tuples()) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(n.Tuples()[0]))
}

// wiredInputs are the request inputs a node's wiring delivers: its identity arrivals, or the inputs
// its T_in provides.
func wiredInputs(g Graph, alias string) []string {
	w, ok := wiringFor(g, alias)
	if !ok {
		return nil
	}
	if t, _ := w.Via(); t != "" {
		return w.Provides()
	}
	var out []string
	for _, in := range w.Inbound() {
		if !strings.HasPrefix(in.As(), "\x00") {
			out = append(out, in.As())
		}
	}
	return out
}

// chooser is b's choice for one row: the first arm whose condition holds there, an Otherwise arm
// taking what is left. A condition that is unknown — a comparison with a missing value — does not
// hold, as in SQL. No arm holding chooses nothing, and no gate fires.
func chooser(b Branch, fns facade.FnRegistry) func(map[string]any) (string, error) {
	f := filterTransform{fns: fns}
	return func(bound map[string]any) (string, error) {
		for _, a := range b.Arms() {
			if a.When() == nil {
				return a.Label(), nil
			}
			t, err := f.eval(a.When(), bound)
			if err != nil {
				return "", fmt.Errorf("omnisdk: branch %q, arm %q: %w", b.Alias(), a.Label(), err)
			}
			if t == isTrue {
				return a.Label(), nil
			}
		}
		return "", nil
	}
}

// requiredOf is those of names ex requires: the inputs whose absence leaves nothing to ask.
func requiredOf(ex aot.AOTExchange, names []string) []string {
	required := map[string]bool{}
	for _, p := range ex.Request().Parameters() {
		if p.Required() {
			required[p.Name()] = true
		}
	}
	var out []string
	for _, n := range names {
		if required[n] && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// requestWired reports whether anything wired into a node reaches its request. Values delivered only
// for its match conditions do not, so such a node binds the same request for every upstream row.
func requestWired(g Graph, alias string) bool {
	w, ok := wiringFor(g, alias)
	if !ok {
		return false
	}
	if t, _ := w.Via(); t != "" {
		return true
	}
	for _, in := range w.Inbound() {
		if !strings.HasPrefix(in.As(), "\x00") {
			return true
		}
	}
	return false
}

// egress is what every finished row passes through: the filters, then the removal of the keys
// private to each node.
func egress(g Graph, fns facade.FnRegistry, redact redactor) []facade.Transform {
	var out []facade.Transform
	if fs := g.Filters(); len(fs) > 0 {
		out = append(out, filterTransform{filters: fs, fns: fns})
	}
	if os := g.Outputs(); len(os) > 0 {
		out = append(out, outputTransform{outputs: os, fns: fns})
	}
	redact.policy = projectionPolicy(g, redact)
	out = append(out, unhide{}, redact)
	// Where every node states its select list, those lists are the row: the inputs that seeded it
	// are not columns the query asked for.
	if len(g.Projections()) == len(g.Nodes()) {
		keep := map[string]bool{}
		for _, p := range g.Projections() {
			for _, c := range p.Columns() {
				keep[c.Out()] = true
			}
		}
		for _, o := range g.Outputs() {
			keep[o.Name()] = true
		}
		out = append(out, onlyColumns(keep))
	}
	return out
}

// redactor applies a Redaction to each finished row, telling it which columns are credentials.
type redactor struct {
	policy      Redaction
	credentials map[string]bool
}

func (d redactor) Apply(in facade.Page) (facade.Record, error) {
	policy := d.policy
	if policy == nil {
		policy = DefaultRedaction()
	}
	row, ok := bind.DocMap(in)
	if !ok {
		if rec, is := in.(facade.Record); is {
			return rec, nil
		}
		return nil, fmt.Errorf("omnisdk: egress received a %T, not a record", in)
	}
	out := make(map[string]any, len(row))
	for k, v := range row {
		if !policy.Drop(k, d.credentials[k]) {
			out[k] = v
		}
	}
	return bind.NewDocRecord(out), nil
}

// onlyColumns is the row as selected: every column named, NULL where the row has no value — the
// unmatched side of a left join — and nothing else.
type onlyColumns map[string]bool

func (o onlyColumns) Apply(in facade.Page) (facade.Record, error) {
	row, ok := bind.DocMap(in)
	if !ok {
		if rec, is := in.(facade.Record); is {
			return rec, nil
		}
		return nil, fmt.Errorf("omnisdk: egress received a %T, not a record", in)
	}
	out := make(map[string]any, len(o))
	for k := range o {
		// A column kept only for an edge or a filter is not part of what was selected.
		if !strings.HasPrefix(k, "\x00") {
			out[k] = row[k]
		}
	}
	return bind.NewDocRecord(out), nil
}

// hidden is the running-row key a value takes when it belongs to one alias rather than to the row:
// a producer's emitted attribute, or a reference's own param. The NUL prefix keeps it out of any
// namespace a provider or a caller writes, and marks it for removal before a row is returned.
func hidden(alias, attr string) string { return "\x00" + alias + "\x00" + attr }

// tagged makes a producer also write the attributes its edges read under its alias's private keys.
// It wraps Flatten only, so it may sit outside any other wrapper.
type tagged struct {
	plan.ExchangeSpec
	alias string
	attrs []string
	// extracted reads the attributes from the row this exchange's own merge produced, for an exchange
	// whose merge is what extracts them (a token exchange's access_token), rather than from its
	// output as the provider sent it.
	extracted bool
}

func (t tagged) Flatten() facade.Transform {
	inner := t.ExchangeSpec.Flatten()
	if inner == nil {
		inner = bind.NewTupleFlatten()
	}
	return tagFlatten{inner: inner, alias: t.alias, attrs: t.attrs, extracted: t.extracted}
}

type tagFlatten struct {
	inner     facade.Transform
	alias     string
	attrs     []string
	extracted bool
}

// Apply merges as the wrapped flatten does, then copies the attributes from THIS exchange's output —
// not from the merged row, where another node's value of the same name may already sit.
func (f tagFlatten) Apply(in facade.Page) (facade.Record, error) {
	rec, err := f.inner.Apply(in)
	if err != nil || rec == nil {
		return rec, err
	}
	m, ok := bind.DocMap(in)
	if !ok {
		return rec, nil
	}
	out, _ := m[bind.KeyOutput].(map[string]any)
	row, ok := bind.DocMap(rec)
	if f.extracted {
		out = row
	}
	if out == nil || !ok {
		return rec, nil
	}
	merged := make(map[string]any, len(row)+len(f.attrs))
	for k, v := range row {
		merged[k] = v
	}
	for _, a := range f.attrs {
		if v, ok := out[a]; ok {
			merged[hidden(f.alias, a)] = v
		}
	}
	return bind.NewDocRecord(merged), nil
}

// unhide drops the alias-private keys from a finished row: they are plumbing, not columns.
type unhide struct{}

func (unhide) Apply(in facade.Page) (facade.Record, error) {
	row, ok := bind.DocMap(in)
	if !ok {
		if rec, is := in.(facade.Record); is {
			return rec, nil
		}
		return nil, fmt.Errorf("omnisdk: egress received a %T, not a record", in)
	}
	out := make(map[string]any, len(row))
	for k, v := range row {
		if !strings.HasPrefix(k, "\x00") {
			out[k] = v
		}
	}
	return bind.NewDocRecord(out), nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// withArrivals adds the inputs a consumer's wiring will deliver, for the purpose of choosing which
// operation to run. The values are placeholders: only the NAMES matter here, and the real values are
// bound per row. They are deliberately kept out of what the exchange is compiled with, where a
// placeholder would be sent as if it were data.
func withArrivals(inputs map[string]any, g Graph, alias string) map[string]any {
	w, ok := wiringFor(g, alias)
	if !ok {
		return inputs
	}
	out := make(map[string]any, len(inputs)+len(w.Provides()))
	for k, v := range inputs {
		out[k] = v
	}
	names := w.Provides()
	if typ, _ := w.Via(); typ == "" {
		// Identity wiring: the inbox names are the inputs.
		names = nil
		for _, in := range w.Inbound() {
			names = append(names, in.As())
		}
	}
	for _, n := range names {
		out[n] = "<bound>"
	}
	return out
}

// planName makes a string safe as part of a plan exchange name.
func planName(addr string) string {
	return strings.NewReplacer(".", "_", "-", "_").Replace(addr)
}

// wiringFor finds a consumer's declared inbox.
// projectionFor is the select list declared for alias, if any.
func projectionFor(g Graph, alias string) (projection, bool) {
	for _, p := range g.Projections() {
		if p.Alias() == alias {
			q, ok := p.(projection)
			return q, ok
		}
	}
	return projection{}, false
}

func wiringFor(g Graph, alias string) (Wiring, bool) {
	for _, w := range g.Wirings() {
		if w.To() == alias {
			return w, true
		}
	}
	return nil, false
}

// wiredNames are the names values arrive at alias under.
func wiredNames(g Graph, alias string) []string {
	w, ok := wiringFor(g, alias)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(w.Inbound()))
	for _, in := range w.Inbound() {
		if !slices.Contains(out, in.As()) {
			out = append(out, in.As())
		}
	}
	return out
}

// functionSpec runs a table function for each row reaching it, its arguments read from the values
// delivered under the producing node's private keys. A row it returns nothing for is dropped, as for
// any inner join; leftOuter keeps it.
func functionSpec(name string, call query.Call, in []string, fns facade.FnRegistry) (plan.ExchangeSpec, error) {
	expr, err := engineExpr(call, func(c query.Column) fn.Expr { return fn.Field(hidden(c.Qualifier(), c.Name())) })
	if err != nil {
		return nil, err
	}
	if _, ok := fns.Fn(call.Func()); !ok {
		return nil, fmt.Errorf("no function %q", call.Func())
	}
	return plan.WithAccess(plan.NewExchangeSpec(name, in, nil, func(bound map[string]any) facade.Operator {
		v, err := expr.Eval(bound, fns)
		if err != nil {
			return failedOp{err}
		}
		switch rows := v.(type) {
		case nil:
			return staticOp{}
		case []map[string]any:
			return staticOp{rows: rows}
		case []any:
			out := make([]map[string]any, 0, len(rows))
			for _, r := range rows {
				m, ok := r.(map[string]any)
				if !ok {
					return failedOp{fmt.Errorf("%s returned a %T row, not a record", call.Func(), r)}
				}
				out = append(out, m)
			}
			return staticOp{rows: out}
		}
		return failedOp{fmt.Errorf("%s returned %T, not rows", call.Func(), v)}
	}, bind.NewInnerFlatten()), false, facade.Permission{Resource: "function/" + call.Func(), Action: "execute"}), nil
}

// Follow dependencies through renames and functions before final disclosure.
func projectionPolicy(g Graph, d redactor) Redaction {
	policy := d.policy
	if policy == nil {
		policy = DefaultRedaction()
	}
	hidden := map[string]bool{}
	blocked := func(name string) bool { return hidden[name] || policy.Drop(name, d.credentials[name]) }
	for _, projection := range g.Projections() {
		for _, col := range projection.Columns() {
			for _, field := range fn.Fields(col.Expr().internal()) {
				if blocked(field) {
					hidden[col.Out()] = true
				}
			}
		}
	}
	for _, out := range g.Outputs() {
		for _, col := range exprColumns(out.Expr()) {
			if blocked(col.Name()) {
				hidden[out.Name()] = true
			}
		}
	}
	if len(hidden) == 0 {
		return policy
	}
	return redactFunc(func(column string, credential bool) bool { return hidden[column] || policy.Drop(column, credential) })
}
