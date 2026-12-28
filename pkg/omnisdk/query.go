package omnisdk

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/fn"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql-labs/omnisdk/pkg/docparse/stackqldoc"
	"github.com/stackql-labs/omnisdk/pkg/namespace"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/pkg/sqlfn"
)

// Table describes a read source's address and select signatures. A provider
// document or a caller-resolved Relation can supply it without executing a read.
type Table interface {
	Address() string
	Methods() []MethodSignature
}

// MethodSignature describes one read: its inputs and the columns each row has.
type MethodSignature interface {
	Method() string
	Params() []ParamSignature
	// Columns are the row's declared properties, empty where the document states no schema.
	Columns() []string
	// ColumnTypes are the declared type of each column that declares one.
	ColumnTypes() map[string]ColumnType
	// TakesBody reports whether the method sends a request body. SchemaMethodSignature
	// additionally exposes its declared fields.
	TakesBody() bool
}

// ColumnType is a column's declared type as the document states it: OpenAPI's type ("string",
// "integer", "number", "boolean", "object", "array") and format ("int64", "date-time", …).
type ColumnType struct {
	Type   string `json:"type,omitempty"`
	Format string `json:"format,omitempty"`
}

// ParamSignature is one declared input.
type ParamSignature interface {
	Name() string
	Required() bool
	// In is where it goes: query, path, header, body, or relation for an
	// analyzer-resolved read handle's inputs.
	In() string
}

// DescribeTable reads what the documents under dir say about an address's reads.
func DescribeTable(call ClientContext, dir, address string, opts ...stackqldoc.Option) (Table, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDescribeTable(dir, address, opts...)
}
func lookupDescribeTable(dir, address string, opts ...stackqldoc.Option) (Table, error) {
	return describeTable(dir, address, "select", opts...)
}

// DescribeMethod describes one explicitly named operation, including methods
// that have no SQL verb mapping.
func DescribeMethod(call ClientContext, dir, address, method string, opts ...stackqldoc.Option) (MethodSignature, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDescribeMethod(dir, address, method, opts...)
}
func lookupDescribeMethod(dir, address, method string, opts ...stackqldoc.Option) (MethodSignature, error) {
	described, err := describeTable(dir, address, "exec", opts...)
	if err != nil {
		return nil, err
	}
	for _, signature := range described.Methods() {
		if signature.Method() == method {
			return signature, nil
		}
	}
	if resolver, ok := described.(table).catalog.(aot.MethodOperation); ok {
		if _, declared, err := resolver.Operation(address, method); declared && err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("omnisdk: %s declares no method %q", address, method)
}

// DescribeMutation reads what the documents under dir say about an address's methods for a
// mutating verb: "insert", "update", "replace" or "delete".
func DescribeMutation(call ClientContext, dir, address, verb string, opts ...stackqldoc.Option) (Table, error) {
	if err := validateCall(call); err != nil {
		return nil, err
	}
	return lookupDescribeMutation(dir, address, verb, opts...)
}
func lookupDescribeMutation(dir, address, verb string, opts ...stackqldoc.Option) (Table, error) {
	switch verb {
	case "insert", "update", "delete", "replace":
		return describeTable(dir, address, verb, opts...)
	}
	return nil, fmt.Errorf("omnisdk: %q is not a mutating verb", verb)
}

func describeTable(dir, address, verb string, opts ...stackqldoc.Option) (Table, error) {
	c, err := openDocs(dir, address, opts...)
	if err != nil {
		return nil, err
	}
	ops, err := c.Operations(address, verb)
	if err != nil {
		return nil, err
	}
	methods := make([]MethodSignature, 0, len(ops))
	for _, ex := range ops {
		methods = append(methods, docSignature{ex: ex})
	}
	return table{address: address, methods: methods, catalog: c}, nil
}

type table struct {
	address string
	methods []MethodSignature
	catalog aot.Catalog
}

func (t table) Address() string            { return t.address }
func (t table) Methods() []MethodSignature { return t.methods }

// ServerEnvironmentBindings exposes explicitly declared environment sources.
// ServerInputResolver evaluates them using the lookup supplied by the host.
type ServerEnvironmentBindings interface{ ServerEnvironmentBindings() map[string]string }

type ServerVariableSpec = aot.ServerVariableSpec
type EnvVarSelector = aot.EnvVarSelector
type ServerVariableSpecs = aot.ServerVariableSpecs
type VariableResolver = aot.VariableResolver

func NewServerVariableResolver(spec ServerVariableSpec) VariableResolver {
	return aot.NewServerVariableResolver(spec)
}

// ServerTransportDefaults exposes declared HTTP(S) URL-scheme defaults.
// ServerInputResolver applies them after explicit and declared environment inputs;
// scope defaults are never inferred.
type ServerTransportDefaults interface{ ServerTransportDefaults() map[string]string }

// InlineCommand exposes the declared local argv template for host presentation.
type InlineCommand interface{ InlineCommand() []string }

func (s docSignature) InlineCommand() []string {
	if local, ok := s.ex.(aot.InlineCommand); ok {
		return local.InlineCommand()
	}
	return nil
}

// ServerBindings exposes declared server-variable names independently of path
// parameters. It supplies metadata only, never values or scope defaults.
type ServerBindings interface{ ServerVariables() []string }

type docSignature struct{ ex aot.AOTExchange }

func (s docSignature) ServerVariables() []string {
	if declared, ok := s.ex.Request().(aot.ServerBindings); ok {
		return declared.ServerVariables()
	}
	return nil
}

func (s docSignature) ServerVariableSpecs() map[string]ServerVariableSpec {
	if declared, ok := s.ex.Request().(aot.ServerVariableSpecs); ok {
		return declared.ServerVariableSpecs()
	}
	return nil
}

func (s docSignature) ServerEnvironmentBindings() map[string]string {
	if declared, ok := s.ex.Request().(aot.ServerEnvironmentBindings); ok {
		return declared.ServerEnvironmentBindings()
	}
	return nil
}

func (s docSignature) ServerTransportDefaults() map[string]string {
	if declared, ok := s.ex.Request().(aot.ServerTransportDefaults); ok {
		return declared.ServerTransportDefaults()
	}
	return nil
}

func (s docSignature) Method() string  { return s.ex.Name() }
func (s docSignature) TakesBody() bool { return s.ex.Request().BodyMediaType() != "" }

func (s docSignature) Params() []ParamSignature {
	var out []ParamSignature
	seen := map[string]bool{}
	requiredInputs := append(slices.Clone(s.ServerVariables()), s.ex.Inputs()...)
	for _, p := range s.ex.Request().Parameters() {
		if !p.Required() && slices.Contains(requiredInputs, p.Name()) {
			out = append(out, requiredParam{Parameter: p})
		} else {
			out = append(out, p)
		}
		seen[p.Name()] = true
	}
	for _, name := range requiredInputs {
		if !seen[name] {
			out = append(out, serverInput{name})
		}
	}
	return out
}

type serverInput struct{ name string }

func (p serverInput) Name() string   { return p.name }
func (p serverInput) Required() bool { return true }
func (p serverInput) In() string     { return aot.InPath }

// A path/server binding selects the request's scope. A same-named response
// property may contain a full URI, so comparing it to the short scope identifier
// would discard rows returned by the correctly scoped request. A body or header
// input is an argument to the call, not a filter the response must echo.
func scopeInput(t Table, name string) bool {
	for _, m := range t.Methods() {
		for _, p := range m.Params() {
			if p.Name() == name && (p.In() == aot.InPath || p.In() == aot.InBody || p.In() == aot.InHeader) {
				return true
			}
		}
	}
	return false
}

// Columns walks the response schema to the row: down the object key, then into an array's items.
func (s docSignature) Columns() []string {
	row := s.row()
	if row == nil {
		return nil
	}
	out := append([]string(nil), row.Properties()...)
	for i := range out {
		out[i] = s.responseName(out[i])
	}
	return out
}

func (s docSignature) surface(name string) string {
	if shape, ok := s.ex.Request().(aot.RequestShape); ok {
		return namespace.NewNaming(shape.NativeCasing(), shape.SnakeCaseAliases()).Surface(name)
	}
	return name
}

// A response's native spelling stays distinct when its presentation alias is
// already a request parameter, e.g. IAM Region versus the endpoint region.
func (s docSignature) responseName(name string) string {
	surface := s.surface(name)
	if name != surface {
		for _, parameter := range s.ex.Request().Parameters() {
			if parameter.Name() != name && s.surface(parameter.Name()) == surface {
				return name
			}
		}
	}
	return surface
}

func canonicalName(t Table, name string) string {
	if t == nil {
		return name
	}
	if bodyName, prefixed := strings.CutPrefix(name, "data__"); prefixed {
		for _, method := range t.Methods() {
			for _, p := range method.Params() {
				if p.In() == aot.InBody && p.Name() == bodyName {
					return bodyName
				}
			}
		}
	}
	// Exact parameter names, then parameter aliases, then response columns, each across every
	// method, so neither select nor declaration order picks the match.
	for pass := range 3 {
		for _, method := range t.Methods() {
			s, ok := method.(docSignature)
			if !ok {
				continue
			}
			shape, ok := s.ex.Request().(aot.RequestShape)
			if !ok {
				continue
			}
			if pass == 2 {
				if shape.SnakeCaseAliases() && s.row() != nil {
					if _, ok := s.row().Property(name); ok {
						return s.responseName(name)
					}
				}
				continue
			}
			naming := namespace.NewNaming(shape.NativeCasing(), true)
			for _, p := range s.ex.Request().Parameters() {
				wire := p.Name()
				if name == wire || (pass == 1 && shape.NativeCasing() != "" && name == naming.Surface(wire)) {
					return p.Name()
				}
			}
		}
	}
	return name
}

func (s docSignature) ColumnTypes() map[string]ColumnType {
	row := s.row()
	if row == nil {
		return nil
	}
	out := map[string]ColumnType{}
	for _, name := range row.Properties() {
		p, ok := row.Property(name)
		if !ok {
			continue
		}
		if ts, ok := p.(aot.TypedSchema); ok && (ts.Type() != "" || ts.Format() != "") {
			out[s.responseName(name)] = ColumnType{Type: ts.Type(), Format: ts.Format()}
		}
	}
	return out
}

// row is the schema of one row: the response schema, down the object key, into an array's items.
func (s docSignature) row() aot.Schema {
	if selected, ok := s.ex.Response().(aot.SelectedSchema); ok && selected.RowSchema() != nil {
		return selected.RowSchema()
	}
	resp := s.ex.Response()
	sch := resp.Schema()
	if sch == nil {
		return nil
	}
	if strings.HasPrefix(resp.ObjectKey(), "/") {
		for _, segment := range strings.Split(resp.ObjectKey(), "/") {
			if segment == "" {
				continue
			}
			if segment == "*" {
				// Some schemas model the protocol root; others start at its payload.
				if names := sch.Properties(); len(names) == 1 && (strings.HasSuffix(names[0], "Response") || strings.HasSuffix(names[0], "Result")) {
					sch, _ = sch.Property(names[0])
				}
				continue
			}
			if next, ok := sch.Property(segment); ok {
				sch = next
				continue
			}
			if segment == "item" || segment == "member" {
				if item, ok := sch.Items(); ok {
					sch = item
					continue
				}
			}
			// Query-protocol Result wrappers need not be repeated in OpenAPI.
			if strings.HasSuffix(segment, "Result") || strings.HasSuffix(segment, "Response") {
				continue
			}
			return nil
		}
		if item, ok := sch.Items(); ok {
			sch = item
		}
		return sch
	}
	for _, seg := range strings.Split(strings.TrimPrefix(strings.TrimPrefix(resp.ObjectKey(), "$"), "."), ".") {
		if seg == "" {
			continue
		}
		next, ok := sch.Property(seg)
		if !ok {
			break
		}
		sch = next
	}
	// No declared key: the conventional $.items, where the schema has a list there.
	if strings.TrimSpace(resp.ObjectKey()) == "" {
		if list, ok := sch.Property(docx.DefaultObjectKey); ok {
			if _, isList := list.Items(); isList {
				sch = list
			}
		}
	}
	if items, ok := sch.Items(); ok {
		sch = items
	}
	return sch
}

// Resolution is a query resolved against its tables: the graph to run and the query-wide params.
type Resolution interface {
	Graph() Graph
	// Params are constant bindings no single table owns: request inputs for every node taking them.
	Params() map[string]string
}

// SelectedMethods exposes the operation selected while resolving document stars.
// Entries are absent when operation selection requires later runtime bindings.
type SelectedMethods interface {
	SelectedMethods() map[string]MethodSignature
}

type resolution struct {
	selected map[string]MethodSignature
	graph    Graph
	params   map[string]string
}

func (r resolution) SelectedMethods() map[string]MethodSignature {
	out := make(map[string]MethodSignature, len(r.selected))
	for alias, method := range r.selected {
		out[alias] = method
	}
	return out
}

func (r resolution) Graph() Graph              { return r.graph }
func (r resolution) Params() map[string]string { return r.params }

// Resolve places every part of a query, given each alias's table. A binding becomes a request
// parameter, a fan-out or an edge according to what the tables' methods take and require; the
// direction of an edge is the side that cannot run without it. Every other condition, and every
// binding the row can also be checked against, is a filter on the returned rows. Anything that
// cannot be placed is an error naming it, never a guess.
func Resolve(call ClientContext, q query.Unresolved, tables map[string]Table) (Resolution, error) {
	return ResolveIn(call, q, tables, sqlfn.SQLite)
}

// ResolveIn is Resolve for a query written in dialect d, which decides the columns of a table
// function in its FROM clause.
func ResolveIn(call ClientContext, q query.Unresolved, tables map[string]Table, d sqlfn.Dialect) (Resolution, error) {
	res, _, err := ResolveWithBudget(call, q, tables, d, PlanningBudget{})
	return res, err
}

func resolveAlternative(q query.Unresolved, tables map[string]Table, d sqlfn.Dialect, choice *alternative) (Resolution, error) {
	r := resolver{choice: choice, dialect: d, tables: map[string]Table{}, params: map[string]string{}, nodeParams: map[string]map[string]string{},
		fanout: map[string]map[string][]string{}, wide: map[string][]string{}, arrivals: map[string][]arrival{}, retain: map[string][]string{},
		computed: map[string][]SelectColumn{}, body: map[string]any{}, readBodies: map[string]map[string]any{},
		outer: map[string][]query.Predicate{}, on: map[string][]query.Predicate{}, funcs: map[string]query.Call{}}
	var conjuncts, listed []query.Predicate
	for _, j := range q.From() {
		alias := j.Resource().Alias()
		t, ok := tables[alias]
		if tf, isFn := j.Resource().(query.TableFunction); isFn {
			ft, err := functionTable(tf.Call().Func(), d)
			if err != nil {
				return nil, fmt.Errorf("omnisdk: %s: %w", alias, err)
			}
			t, ok = ft, true
			r.funcs[alias] = tf.Call()
		}
		if !ok {
			return nil, fmt.Errorf("omnisdk: no table described for %q", alias)
		}
		r.tables[alias] = t
		r.order = append(r.order, alias)
		switch j.Form() {
		case query.Left:
			// A left join's ON decides what matches, not what survives: it is placed against the
			// joined node, after the rest.
			r.outer[alias] = j.On()
			continue
		case query.Cross:
			continue
		case query.Listed:
			// Matched on the rows, never sent: placed once every edge is known.
			listed = append(listed, j.On()...)
			continue
		}
		// Under an inner join ON and WHERE are the same filter.
		conjuncts = append(conjuncts, j.On()...)
	}
	if t := q.Target(); t != nil {
		if err := r.target(t, tables); err != nil {
			return nil, err
		}
	}
	for _, predicate := range q.Where() {
		if q.Target() == nil && (d == "" || d == sqlfn.SQLite) {
			predicate = r.whereAliases(predicate, q.Select())
		}
		conjuncts = append(conjuncts, predicate)
	}

	// Constant bindings first: they decide what each table can run without the others.
	var rest []query.Predicate
	for _, p := range conjuncts {
		constant := false
		switch predicate := p.(type) {
		case query.Compare:
			_, left := predicate.Left().(query.Literal)
			_, right := predicate.Right().(query.Literal)
			constant = left && right
		case query.Test:
			_, constant = predicate.Cond().(query.Literal)
		}
		if constant {
			functions, err := fn.Builtins(d)
			if err != nil {
				return nil, err
			}
			truth, err := (filterTransform{fns: functions}).eval(p, nil)
			if err != nil {
				return nil, err
			}
			r.empty = r.empty || truth != isTrue
			continue
		}
		placed, err := r.bindConstant(p)
		if err != nil {
			return nil, err
		}
		if !placed {
			rest = append(rest, p)
		}
	}
	// An OR goes after every constant, so it never takes an input one of them supplies.
	var unbranched []query.Predicate
	for _, p := range rest {
		placed, err := r.bindBranches(p)
		if err != nil {
			return nil, err
		}
		if !placed {
			unbranched = append(unbranched, p)
		}
	}
	rest = unbranched
	var unbound []query.Predicate
	for _, p := range rest {
		placed, err := r.bindJoin(p)
		if err != nil {
			return nil, err
		}
		if !placed {
			unbound = append(unbound, p)
		}
	}
	// Equi-joins go after every edge is known, so the one each adds cannot close a cycle. A listed
	// join's ON is among them, whatever its methods take.
	unbound = append(unbound, listed...)
	r.joinOrder = r.costedJoinOrder(unbound)
	for _, p := range unbound {
		placed, err := r.hashJoin(p)
		if err != nil {
			return nil, err
		}
		if !placed {
			if err := r.filter(p); err != nil {
				return nil, err
			}
		}
	}
	for _, alias := range r.order {
		if on, left := r.outer[alias]; left {
			if err := r.leftJoin(alias, on); err != nil {
				return nil, err
			}
		}
	}
	if r.mutating != "" && len(q.From()) > 0 {
		if _, fed := r.arrivals[r.mutating]; !fed {
			return nil, fmt.Errorf("omnisdk: nothing from the sources reaches %s; the effect would repeat once per source row", r.mutating)
		}
	}
	// A table function's arguments read the rows before it: each column they name is delivered to
	// it, as a match condition's is, and never sent anywhere.
	for _, alias := range r.order {
		call, isFn := r.funcs[alias]
		if !isFn {
			continue
		}
		rewritten, err := r.rewriteExpr(call)
		if err != nil {
			return nil, fmt.Errorf("omnisdk: %s: %w", alias, err)
		}
		r.funcs[alias] = rewritten.(query.Call)
		for _, c := range exprColumns(rewritten) {
			as := hidden(c.Qualifier(), c.Name())
			if !r.arriving(alias, as) {
				r.arrive(alias, arrival{from: c.Qualifier(), src: c.Name(), as: as})
			}
		}
	}
	sel, err := r.expand(q.Select())
	if err != nil {
		return nil, err
	}
	return r.build(sel)
}

// exprColumns are the columns an expression reads.
func exprColumns(e query.Expr) []query.Column {
	switch e := e.(type) {
	case query.Column:
		return []query.Column{e}
	case query.Call:
		var out []query.Column
		for _, a := range e.Args() {
			out = append(out, exprColumns(a)...)
		}
		return out
	case query.Collection:
		var out []query.Column
		for _, a := range e.Items() {
			out = append(out, exprColumns(a)...)
		}
		return out
	}
	return nil
}

// functionTable is a table function as a table: the columns its rows carry, and nothing it takes —
// its inputs are its arguments.
func functionTable(name string, d sqlfn.Dialect) (Table, error) {
	fns, err := fn.Builtins(d)
	if err != nil {
		return nil, err
	}
	f, ok := fns.Fn(name)
	if !ok {
		return nil, fmt.Errorf("no function %q", name)
	}
	var cols, hidden []string
	for _, sig := range f.Signatures() {
		for _, c := range sig.Columns() {
			if !slices.Contains(cols, c.Name()) {
				cols = append(cols, c.Name())
				if c.Hidden() {
					hidden = append(hidden, c.Name())
				}
			}
		}
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s returns a value, not rows; it cannot stand in FROM", name)
	}
	return table{address: functionAddress + name, methods: []MethodSignature{functionSignature{name: name, cols: cols, hidden: hidden}}}, nil
}

// functionAddress prefixes a table function's address, which names no document.
const functionAddress = "fn:"

type functionSignature struct {
	name   string
	cols   []string
	hidden []string
}

// hidingSignature is a method some of whose columns SELECT * leaves out.
type hidingSignature interface{ hiddenColumns() []string }

func (s functionSignature) hiddenColumns() []string { return s.hidden }

func (s functionSignature) Method() string                     { return s.name }
func (s functionSignature) Params() []ParamSignature           { return nil }
func (s functionSignature) Columns() []string                  { return s.cols }
func (s functionSignature) ColumnTypes() map[string]ColumnType { return nil }
func (s functionSignature) TakesBody() bool                    { return false }

// target places a mutation's resource as the last node, running its verb's methods, and binds
// what it sets: a literal is a parameter, a source's column or a function of one is an edge.
func (r *resolver) target(t query.Target, tables map[string]Table) error {
	alias := t.Resource().Alias()
	tbl, ok := tables[alias]
	if !ok {
		return fmt.Errorf("omnisdk: no table described for %q", alias)
	}
	r.tables[alias] = tbl
	r.order = append(r.order, alias)
	r.mutating, r.verb = alias, t.Verb().String()
	ns, err := requestNamespace(tbl)
	if err != nil {
		return fmt.Errorf("omnisdk: %s %s: %w", r.verb, alias, err)
	}
	if rows := t.Rows(); len(rows) > 1 {
		return r.valuesRows(alias, tbl, ns, rows)
	}
	for _, a := range t.Set() {
		value, err := r.constant(a.Value())
		if err != nil {
			return fmt.Errorf("omnisdk: %s = %s: %w", a.Column(), describeExpr(a.Value()), err)
		}
		a = query.NewAssignment(a.Column(), value)
		name, inBody, err := placeAssignment(ns, tbl, a.Column())
		if err != nil {
			return fmt.Errorf("omnisdk: %s %s: %w", r.verb, alias, err)
		}
		a = query.NewAssignment(name, a.Value())
		if inBody {
			// A body constant keeps its type; any other value arrives and is bound by name.
			var constant any
			if lit, ok := a.Value().(query.Literal); ok {
				constant = lit.Value()
			}
			r.body[name] = constant
			if constant != nil {
				continue
			}
		}
		switch v := a.Value().(type) {
		case query.Literal:
			if r.nodeParams[alias] == nil {
				r.nodeParams[alias] = map[string]string{}
			}
			r.nodeParams[alias][a.Column()] = fmt.Sprint(v.Value())
		case query.Column:
			c, err := r.qualify(v)
			if err != nil {
				return fmt.Errorf("omnisdk: %s = …: %w", a.Column(), err)
			}
			if c.Qualifier() == alias {
				return fmt.Errorf("omnisdk: %s = %s reads the row being written", a.Column(), describeExpr(v))
			}
			r.arrive(alias, arrival{from: c.Qualifier(), src: kept(c.Name()), as: a.Column()})
			r.keep(c.Qualifier(), c.Name())
		case query.Call:
			from, x, err := r.projected(v)
			if err != nil || from == alias {
				return fmt.Errorf("omnisdk: %s = %s: a value must read exactly one source", a.Column(), describeExpr(v))
			}
			name := computed(len(r.computed[from]))
			r.computed[from] = append(r.computed[from], NewSelectColumn(name, x))
			r.arrive(alias, arrival{from: from, src: name, as: a.Column()})
		default:
			return fmt.Errorf("omnisdk: %s = %s cannot be set", a.Column(), describeExpr(a.Value()))
		}
	}
	return nil
}

// requestNamespace is the vocabulary a mutation writes into: every parameter its methods declare,
// in the space the document puts it. A name two spaces claim is ambiguous and must be qualified.
func requestNamespace(t Table) (namespace.Namespace, error) {
	seen := map[string]bool{}
	var attrs []namespace.Attribute
	for _, m := range t.Methods() {
		for _, p := range m.Params() {
			name := p.Name()
			if p.In() == aot.InBody {
				name = "data__" + name
			}
			a := namespace.New(namespace.Space(p.In()), name)
			if !seen[a.Qualified()] {
				seen[a.Qualified()] = true
				attrs = append(attrs, a)
			}
		}
	}
	return namespace.Build(attrs)
}

// placeAssignment resolves the column an assignment writes: a declared parameter, or a field of the
// request body. The namespace is built ambiguity-free, so a name it cannot resolve is one no
// parameter declares; that is a body field where the method takes a body, and has nowhere to go
// where it does not. It returns the name as the wire knows it.
func placeAssignment(ns namespace.Namespace, t Table, column string) (string, bool, error) {
	column = canonicalName(t, column)
	if a, err := ns.Resolve(column); err == nil {
		if a.Space() == namespace.Body {
			return strings.TrimPrefix(a.Name(), "data__"), true, nil
		}
		return a.Name(), false, nil
	}
	name := strings.TrimPrefix(strings.TrimPrefix(column, string(namespace.Body)+"."), "data__")
	for _, m := range t.Methods() {
		if m.TakesBody() {
			if s, ok := m.(docSignature); ok {
				if shape, ok := s.ex.Request().(aot.RequestShape); ok && shape.BodySchema() != nil {
					wire, err := namespace.NewNaming(shape.NativeCasing(), shape.SnakeCaseAliases()).Native(name, shape.BodySchema().Properties())
					if err != nil {
						return "", false, err
					}
					name = wire
				}
			}
			return name, true, nil
		}
	}
	return "", false, fmt.Errorf("%q is not a parameter, and the method takes no request body", column)
}

// valuesRows places a multi-row INSERT … VALUES: one tuple per row, each value a literal, so the
// target runs once per row with that row's values together.
func (r *resolver) valuesRows(alias string, tbl Table, ns namespace.Namespace, rows [][]query.Assignment) error {
	for i, row := range rows {
		tuple := make(map[string]any, len(row))
		for _, a := range row {
			value, err := r.constant(a.Value())
			if err != nil {
				return err
			}
			lit, ok := value.(query.Literal)
			if !ok {
				return fmt.Errorf("omnisdk: %s %s: VALUES row %d: %s = %s is not a literal; read values from a table with INSERT … SELECT",
					r.verb, alias, i+1, a.Column(), describeExpr(a.Value()))
			}
			name, inBody, err := placeAssignment(ns, tbl, a.Column())
			if err != nil {
				return fmt.Errorf("omnisdk: %s %s: %w", r.verb, alias, err)
			}
			if inBody {
				r.body[name] = nil
			}
			tuple[name] = lit.Value()
		}
		r.tuples = append(r.tuples, tuple)
	}
	return nil
}

// arrive records a value wired into a node.
func (r *resolver) arrive(to string, a arrival) {
	if _, seen := r.arrivals[to]; !seen {
		r.consumers = append(r.consumers, to)
	}
	r.arrivals[to] = append(r.arrivals[to], a)
}

// expand replaces each star with the columns its tables' documents declare, named by column. A
// table with no declared schema cannot be expanded, and two expanded columns with one name are
// ambiguous: each is an error rather than a guess at what the query meant.
func (r *resolver) expand(sel []query.Output) ([]query.Output, error) {
	var out []query.Output
	names := map[string]string{}
	add := func(o query.Output, from string) error {
		if prev, clash := names[o.Name()]; clash {
			return fmt.Errorf("omnisdk: output %q comes from %s and %s; alias one of them", o.Name(), prev, from)
		}
		names[o.Name()] = from
		out = append(out, o)
		return nil
	}
	for _, o := range sel {
		st, ok := o.Expr().(query.Star)
		if !ok {
			if err := add(o, "the select list"); err != nil {
				return nil, err
			}
			continue
		}
		aliases := r.order
		if r.mutating != "" {
			aliases = []string{r.mutating}
		}
		if st.Qualifier() != "" {
			aliases = []string{st.Qualifier()}
		}
		for _, alias := range aliases {
			cols, err := r.starColumns(alias)
			if err != nil {
				return nil, err
			}
			if len(cols) == 0 {
				return nil, fmt.Errorf("omnisdk: %s.*: the document declares no columns for %s", alias, r.tables[alias].Address())
			}
			for _, c := range cols {
				if err := add(query.NewOutput(c, query.NewColumn(alias, c)), alias+".*"); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// starColumnsOf are the columns SELECT * yields: columnsOf, less any a method hides.
func starColumnsOf(t Table) []string {
	hidden := map[string]bool{}
	for _, m := range t.Methods() {
		if h, ok := m.(hidingSignature); ok {
			for _, c := range h.hiddenColumns() {
				hidden[c] = true
			}
		}
	}
	var out []string
	for _, c := range columnsOf(t) {
		if !hidden[c] {
			out = append(out, c)
		}
	}
	return out
}

// columnsOf are the columns any of a table's methods declares, in first-seen order.
func columnsOf(t Table) []string {
	var out []string
	for _, m := range t.Methods() {
		for _, c := range m.Columns() {
			if !contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

type resolver struct {
	choice     *alternative
	selected   map[string]MethodSignature
	empty      bool
	dialect    sqlfn.Dialect
	tables     map[string]Table
	order      []string
	joinOrder  []string
	params     map[string]string
	readBodies map[string]map[string]any
	nodeParams map[string]map[string]string
	fanout     map[string]map[string][]string
	wide       map[string][]string
	arrivals   map[string][]arrival
	consumers  []string
	retain     map[string][]string
	computed   map[string][]SelectColumn
	filters    []query.Predicate
	finals     []query.Output
	// mutating is the target's alias in a mutation, and verb what it does; empty for a read.
	mutating, verb string
	// body is the target's request-body fields, see Node.Body.
	body map[string]any
	// outer is each left-joined node's ON; on is the match conditions placed against it, and
	// onTarget the node whose ON is being placed.
	outer    map[string][]query.Predicate
	on       map[string][]query.Predicate
	onTarget string
	// tuples are a multi-row INSERT's rows.
	tuples []map[string]any
	// branches are the values a placed OR sends each table: one request per tuple.
	branches map[string][]map[string]any
	// funcs are the table functions in FROM, by alias: each runs once per row before it.
	funcs map[string]query.Call
}

type arrival struct{ from, src, as string }

// bindConstant places column = literal and column IN (literals). A qualified column binds its
// table's parameter. An unqualified one binds the one table that has it; where none or several do,
// it is query-wide, as a scope value such as region is. A column the table does not take is not
// placed here, and becomes a filter. A placed query parameter on a column the row also carries is
// checked again on the rows, since a request parameter is not always applied exactly.
func (r *resolver) bindConstant(p query.Predicate) (bool, error) {
	var col query.Column
	var values []string
	var literalValue any
	switch p := p.(type) {
	case query.Compare:
		left, err := r.constant(p.Left())
		if err != nil {
			return false, err
		}
		right, err := r.constant(p.Right())
		if err != nil {
			return false, err
		}
		p = query.NewCompare(p.Op(), left, right)
		c, lit, ok := columnAndLiteral(p)
		if !ok || p.Op() != query.Eq {
			return false, nil
		}
		col, values = c, []string{fmt.Sprint(lit.Value())}
		literalValue = lit.Value()
	case query.In:
		c, ok := p.Expr().(query.Column)
		set, isSet := p.Set().(query.Collection)
		if !ok || !isSet {
			return false, nil
		}
		for _, x := range set.Items() {
			lit, ok := x.(query.Literal)
			if !ok {
				return false, nil
			}
			values = append(values, fmt.Sprint(lit.Value()))
		}
		col = c
	default:
		return false, nil
	}
	alias := col.Qualifier()
	if alias == "" {
		owners := r.owners(col.Name())
		shared := false
		for _, table := range r.tables {
			provider, _, _ := strings.Cut(table.Address(), ".")
			if col.Name() == "region" && strings.TrimPrefix(provider, aot.DefaultProviderPrefix) == "aws" {
				shared = true
			}
			for _, method := range table.Methods() {
				if signature, ok := method.(docSignature); ok {
					if contains(signature.ex.Inputs(), col.Name()) || (col.Name() == "region" && signature.ex.Security().Scheme() == aot.SchemeAWSSigV4) {
						shared = true
					}
				}
			}
		}
		if len(owners) == 0 && !shared {
			return false, fmt.Errorf("could not locate symbol: %s", col.Name())
		}
		if len(owners) != 1 || shared {
			if len(values) == 1 {
				r.params[col.Name()] = values[0]
			} else {
				r.wide[col.Name()] = values
			}
			return true, nil
		}
		alias = owners[0]
	}
	explicitBody := strings.HasPrefix(col.Name(), "data__") && r.mutating == "" && literalValue != nil
	col = query.NewColumn(alias, canonicalName(r.tables[alias], col.Name()))
	if !accepts(r.tables[alias], col.Name()) {
		return false, nil
	}
	if explicitBody {
		if r.readBodies[alias] == nil {
			r.readBodies[alias] = map[string]any{}
		}
		r.readBodies[alias][col.Name()] = literalValue
	} else if len(values) == 1 {
		if r.nodeParams[alias] == nil {
			r.nodeParams[alias] = map[string]string{}
		}
		r.nodeParams[alias][col.Name()] = values[0]
	} else {
		if r.fanout[alias] == nil {
			r.fanout[alias] = map[string][]string{}
		}
		r.fanout[alias][col.Name()] = values
	}
	if r.mutating == "" && hasColumn(r.tables[alias], col.Name()) && !scopeInput(r.tables[alias], col.Name()) {
		if err := r.filter(p); err != nil {
			return false, err
		}
	}
	return true, nil
}

// bindBranches places an OR whose every branch fixes the same parameters of one table by equality:
// the table runs once per distinct set of values, never their cross product. Each branch is checked
// on the rows against the values their request was sent with, so a row two branches match appears
// once. An OR that does not fit stays a filter.
func (r *resolver) bindBranches(p query.Predicate) (bool, error) {
	or, isOr := p.(query.Or)
	if !isOr || r.mutating != "" {
		return false, nil
	}
	type branch struct {
		tuple  map[string]any
		checks []query.Predicate
	}
	var branches []branch
	var alias string
	var keys []string
	body := map[string]bool{}
	for _, b := range branchesOf(or) {
		next := branch{tuple: map[string]any{}}
		for _, c := range conjunctsOf(b) {
			col, lit, err := r.equality(c)
			if err != nil {
				return false, err
			}
			at, name := r.branchInput(col)
			if name == "" {
				next.checks = append(next.checks, c)
				continue
			}
			if (alias != "" && at != alias) || lit.Value() == nil {
				return false, nil
			}
			alias = at
			if v, dup := next.tuple[name]; dup && fmt.Sprint(v) != fmt.Sprint(lit.Value()) {
				return false, nil
			}
			next.tuple[name] = lit.Value()
			body[name] = body[name] || strings.HasPrefix(col.Name(), "data__")
			// As with a single constant, a parameter the row also carries is checked on it too.
			if hasColumn(r.tables[at], name) && !scopeInput(r.tables[at], name) {
				next.checks = append(next.checks, c)
			}
		}
		names := slices.Sorted(maps.Keys(next.tuple))
		if len(names) == 0 || (keys != nil && !slices.Equal(names, keys)) {
			return false, nil
		}
		keys = names
		branches = append(branches, next)
	}
	_, left := r.outer[alias]
	if left || len(r.fanout[alias]) > 0 || len(r.branches[alias]) > 0 {
		return false, nil
	}
	known := r.known(alias)
	for _, k := range keys {
		if known[k] {
			return false, nil
		}
	}
	var tuples []map[string]any
	var either []query.Predicate
	sent := map[string]bool{}
	for _, b := range branches {
		var all []query.Predicate
		var id []string
		for _, k := range keys {
			// The values exchange leaves the request's own values on the row under these names.
			all = append(all, query.NewEq(query.NewColumn(alias, k), query.NewLiteral(b.tuple[k])))
			id = append(id, fmt.Sprint(b.tuple[k]))
		}
		for _, c := range b.checks {
			q, err := r.rewrite(c)
			if err != nil {
				return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
			}
			all = append(all, q)
		}
		either = append(either, allOf(all))
		if key, _ := json.Marshal(id); !sent[string(key)] {
			sent[string(key)] = true
			tuples = append(tuples, b.tuple)
		}
	}
	if r.branches == nil {
		r.branches = map[string][]map[string]any{}
	}
	r.branches[alias] = tuples
	for name, inBody := range body {
		if inBody {
			if r.readBodies[alias] == nil {
				r.readBodies[alias] = map[string]any{}
			}
			r.readBodies[alias][name] = nil
		}
	}
	r.filters = append(r.filters, query.NewOr(either...))
	return true, nil
}

// equality is the column and literal of column = literal, after evaluating constant calls.
func (r *resolver) equality(p query.Predicate) (query.Column, query.Literal, error) {
	c, ok := p.(query.Compare)
	if !ok || c.Op() != query.Eq {
		return nil, nil, nil
	}
	left, err := r.constant(c.Left())
	if err != nil {
		return nil, nil, err
	}
	right, err := r.constant(c.Right())
	if err != nil {
		return nil, nil, err
	}
	col, lit, _ := columnAndLiteral(query.NewCompare(query.Eq, left, right))
	return col, lit, nil
}

// branchInput is the table and parameter an equality on col fixes; empty where it fixes none.
func (r *resolver) branchInput(col query.Column) (string, string) {
	if col == nil {
		return "", ""
	}
	alias := col.Qualifier()
	if alias == "" {
		owners := r.owners(col.Name())
		if len(owners) != 1 {
			return "", ""
		}
		alias = owners[0]
	}
	t, ok := r.tables[alias]
	if !ok {
		return "", ""
	}
	name := canonicalName(t, col.Name())
	if !accepts(t, name) {
		return "", ""
	}
	return alias, name
}

// branchesOf flattens nested ORs into their branches.
func branchesOf(p query.Predicate) []query.Predicate {
	or, ok := p.(query.Or)
	if !ok {
		return []query.Predicate{p}
	}
	var out []query.Predicate
	for _, q := range or.Any() {
		out = append(out, branchesOf(q)...)
	}
	return out
}

// conjunctsOf undoes the AND a caller spells as NOT (NOT a OR NOT b).
func conjunctsOf(p query.Predicate) []query.Predicate {
	n, ok := p.(query.Not)
	if !ok {
		return []query.Predicate{p}
	}
	or, ok := n.Negated().(query.Or)
	if !ok {
		return []query.Predicate{p}
	}
	var out []query.Predicate
	for _, q := range or.Any() {
		inner, ok := q.(query.Not)
		if !ok {
			return []query.Predicate{p}
		}
		out = append(out, conjunctsOf(inner.Negated())...)
	}
	return out
}

// allOf is the AND of ps, spelled as NOT (NOT a OR NOT b).
func allOf(ps []query.Predicate) query.Predicate {
	if len(ps) == 1 {
		return ps[0]
	}
	negated := make([]query.Predicate, 0, len(ps))
	for _, p := range ps {
		negated = append(negated, query.NewNot(p))
	}
	return query.NewNot(query.NewOr(negated...))
}

// constant evaluates only expressions without row references. Expressions
// containing a column remain predicates or dataflow computations.
func (r *resolver) constant(e query.Expr) (query.Expr, error) {
	if _, call := e.(query.Call); !call || len(exprColumns(e)) != 0 {
		return e, nil
	}
	x, err := engineExpr(e, nil)
	if err != nil {
		return nil, err
	}
	registry, err := fn.Builtins(r.dialect)
	if err != nil {
		return nil, err
	}
	value, err := x.Eval(nil, registry)
	if err != nil {
		return nil, err
	}
	return query.NewLiteral(value), nil
}

// bindJoin places column = column across two tables as an edge onto the side that needs the value.
// Where neither needs it the tables run independently and the equality is a filter on their rows.
func (r *resolver) bindJoin(p query.Predicate) (bool, error) {
	c, ok := p.(query.Compare)
	if !ok || c.Op() != query.Eq {
		return false, nil
	}
	l, lok := c.Left().(query.Column)
	rc, rok := c.Right().(query.Column)
	switch {
	case lok && !rok:
		return r.bindComputed(c, l, c.Right())
	case rok && !lok:
		return r.bindComputed(c, rc, c.Left())
	case !lok && !rok:
		return false, nil
	}
	var err error
	if l, err = r.qualify(l); err != nil {
		return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
	}
	if rc, err = r.qualify(rc); err != nil {
		return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
	}
	if l.Qualifier() == rc.Qualifier() {
		return false, nil
	}
	lNeeds := needs(r.tables[l.Qualifier()], l.Name(), r.known(l.Qualifier()))
	rNeeds := needs(r.tables[rc.Qualifier()], rc.Name(), r.known(rc.Qualifier()))
	var to, from query.Column
	switch {
	case lNeeds && rNeeds:
		return false, fmt.Errorf("omnisdk: %s: %s and %s each need the other", describe(c), l.Qualifier(), rc.Qualifier())
	case lNeeds:
		to, from = l, rc
	case rNeeds:
		to, from = rc, l
	default:
		// Neither requires the value, but a side that takes it as a parameter must be sent it: its
		// methods answer differently without it (ListAccessKeys without UserName lists only the
		// caller's keys), so filtering what they return instead is silently wrong.
		var ok bool
		if to, from, ok = r.optionalEdge(l, rc); !ok {
			return false, nil
		}
		if source, ok := r.tables[to.Qualifier()].(EquivalentScanTable); ok && r.choice != nil &&
			r.mutating == "" && len(r.outer) == 0 && len(r.funcs) == 0 &&
			hasColumn(source, to.Name()) && source.EquivalentScan(to.Name()) {
			r.choice.canScan = true
			if r.choice.scan {
				return false, nil
			}
		}
	}
	if r.onTarget != "" && to.Qualifier() != r.onTarget {
		return false, fmt.Errorf("omnisdk: %s: in a left join the preserved side %s cannot need a value from %s", describe(c), to.Qualifier(), r.onTarget)
	}
	if from.Qualifier() == r.mutating {
		return false, fmt.Errorf("omnisdk: %s: %s would need a value the %s returns, after its effect", describe(c), to.Qualifier(), r.verb)
	}
	if _, seen := r.arrivals[to.Qualifier()]; !seen {
		r.consumers = append(r.consumers, to.Qualifier())
	}
	r.arrivals[to.Qualifier()] = append(r.arrivals[to.Qualifier()], arrival{from: from.Qualifier(), src: kept(from.Name()), as: to.Name()})
	r.keep(from.Qualifier(), from.Name())
	if r.mutating == "" && hasColumn(r.tables[to.Qualifier()], to.Name()) {
		if err := r.filter(c); err != nil {
			return false, err
		}
	}
	return true, nil
}

// hashJoin places an inner equality between two tables that neither needs as a match condition on
// the later one: the earlier side's value reaches it through the inbox and is never sent, and the
// later side, listed once, is probed by that value rather than scanned once per upstream row.
// Unplaced, the equality is a filter over every combination of the two.
func (r *resolver) hashJoin(p query.Predicate) (bool, error) {
	c, ok := p.(query.Compare)
	if !ok || c.Op() != query.Eq || r.mutating != "" {
		return false, nil
	}
	l, lok := c.Left().(query.Column)
	rc, rok := c.Right().(query.Column)
	if !lok || !rok {
		return false, nil
	}
	var err error
	if l, err = r.qualify(l); err != nil {
		return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
	}
	if rc, err = r.qualify(rc); err != nil {
		return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
	}
	a, b := l.Qualifier(), rc.Qualifier()
	if a == b {
		return false, nil
	}
	order := r.order
	if r.joinOrder != nil {
		order = r.joinOrder
	}
	if slices.Index(order, a) > slices.Index(order, b) {
		a, b = b, a
	}
	_, aOuter := r.outer[a]
	_, bOuter := r.outer[b]
	if aOuter || bOuter || r.reaches(b, a) {
		return false, nil
	}
	r.onTarget = b
	defer func() { r.onTarget = "" }()
	return true, r.filter(p)
}

// reaches reports whether a value from one table travels, directly or through others, to another.
func (r *resolver) reaches(from, to string) bool {
	seen := map[string]bool{}
	var walk func(at string) bool
	walk = func(at string) bool {
		if seen[at] {
			return false
		}
		seen[at] = true
		for _, a := range r.arrivals[at] {
			if a.from == from || walk(a.from) {
				return true
			}
		}
		return false
	}
	return walk(to)
}

// leftJoin places a left join's ON against its node. A constant its methods take is pushed down, an
// equality it needs is an edge into it, and anything else is a match condition on its rows: all of
// them narrow what matches, and none drops an upstream row. The preserved side needing a value from
// the joined one is refused — it would have no rows to preserve.
func (r *resolver) leftJoin(alias string, on []query.Predicate) error {
	r.onTarget = alias
	defer func() { r.onTarget = "" }()
	var rest []query.Predicate
	for _, p := range on {
		placed, err := r.bindConstant(p)
		if err != nil {
			return err
		}
		if !placed {
			rest = append(rest, p)
		}
	}
	for _, p := range rest {
		placed, err := r.bindJoin(p)
		if err != nil {
			return err
		}
		if !placed {
			if err := r.filter(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// bindComputed places column = f(other table's columns). Where the column's table needs the value,
// the producer computes it in its projection, before its rows travel the edge; otherwise it is a
// filter. A function on the needing side cannot be inverted, so it never binds.
func (r *resolver) bindComputed(c query.Compare, col query.Column, e query.Expr) (bool, error) {
	if _, isCall := e.(query.Call); !isCall {
		return false, nil
	}
	col, err := r.qualify(col)
	if err != nil {
		return false, fmt.Errorf("omnisdk: %s: %w", describe(c), err)
	}
	from, x, err := r.projected(e)
	if err != nil || from == col.Qualifier() {
		return false, nil
	}
	if !needs(r.tables[col.Qualifier()], col.Name(), r.known(col.Qualifier())) {
		return false, nil
	}
	if r.onTarget != "" && col.Qualifier() != r.onTarget {
		return false, fmt.Errorf("omnisdk: %s: in a left join the preserved side %s cannot need a value from %s", describe(c), col.Qualifier(), r.onTarget)
	}
	name := computed(len(r.computed[from]))
	r.computed[from] = append(r.computed[from], NewSelectColumn(name, x))
	if _, seen := r.arrivals[col.Qualifier()]; !seen {
		r.consumers = append(r.consumers, col.Qualifier())
	}
	r.arrivals[col.Qualifier()] = append(r.arrivals[col.Qualifier()], arrival{from: from, src: name, as: col.Name()})
	if r.mutating == "" && hasColumn(r.tables[col.Qualifier()], col.Name()) {
		if err := r.filter(c); err != nil {
			return false, err
		}
	}
	return true, nil
}

// optionalEdge directs an equality onto an optional parameter. Where one side takes it, the value
// flows there; where both do, it flows into the relation joined later — the one the ON belongs to —
// and, under a left join, into the joined side. Where neither takes it, it is not an edge.
func (r *resolver) optionalEdge(l, rc query.Column) (to, from query.Column, ok bool) {
	// A declared constant or fanout already supplies that input. The equality
	// constrains its rows; wiring another value would both overwrite explicit
	// scope and give the graph two producers for the same request input.
	lTakes := accepts(r.tables[l.Qualifier()], l.Name()) && !r.known(l.Qualifier())[l.Name()]
	rTakes := accepts(r.tables[rc.Qualifier()], rc.Name()) && !r.known(rc.Qualifier())[rc.Name()]
	if r.onTarget != "" {
		switch {
		case l.Qualifier() == r.onTarget && lTakes:
			return l, rc, true
		case rc.Qualifier() == r.onTarget && rTakes:
			return rc, l, true
		}
		return nil, nil, false
	}
	switch {
	case lTakes && rTakes:
		if slices.Index(r.order, l.Qualifier()) > slices.Index(r.order, rc.Qualifier()) {
			return l, rc, true
		}
		return rc, l, true
	case lTakes:
		return l, rc, true
	case rTakes:
		return rc, l, true
	}
	return nil, nil, false
}

// filter adds a condition on the returned rows, with its columns qualified and pointed at the
// names their nodes keep them under.
func (r *resolver) filter(p query.Predicate) error {
	if r.mutating != "" {
		return fmt.Errorf("omnisdk: %s: in a mutation this could only be checked on rows, after the effect; it must be a parameter the methods take", describe(p))
	}
	q, err := r.rewrite(p)
	if err != nil {
		return fmt.Errorf("omnisdk: %s: %w", describe(p), err)
	}
	if r.onTarget == "" {
		r.filters = append(r.filters, q)
		return nil
	}
	// A match condition runs on the joined node's rows. Another node's column reaches it through
	// the inbox, under that node's private key, and is never sent.
	for _, c := range predicateColumns(q) {
		if c.Qualifier() == r.onTarget {
			continue
		}
		as := hidden(c.Qualifier(), c.Name())
		if !r.arriving(r.onTarget, as) {
			r.arrive(r.onTarget, arrival{from: c.Qualifier(), src: c.Name(), as: as})
		}
	}
	r.on[r.onTarget] = append(r.on[r.onTarget], q)
	return nil
}

// arriving reports whether a value already arrives at a node under a name.
func (r *resolver) arriving(to, as string) bool {
	for _, a := range r.arrivals[to] {
		if a.as == as {
			return true
		}
	}
	return false
}

func (r *resolver) rewrite(p query.Predicate) (query.Predicate, error) {
	switch p := p.(type) {
	case query.Compare:
		l, err := r.rewriteExpr(p.Left())
		if err != nil {
			return nil, err
		}
		rt, err := r.rewriteExpr(p.Right())
		if err != nil {
			return nil, err
		}
		return query.NewCompare(p.Op(), l, rt), nil
	case query.In:
		e, err := r.rewriteExpr(p.Expr())
		if err != nil {
			return nil, err
		}
		set, err := r.rewriteExpr(p.Set())
		if err != nil {
			return nil, err
		}
		return query.NewIn(e, set), nil
	case query.Test:
		e, err := r.rewriteExpr(p.Cond())
		if err != nil {
			return nil, err
		}
		return query.NewTest(e), nil
	case query.Or:
		var any []query.Predicate
		for _, q := range p.Any() {
			x, err := r.rewrite(q)
			if err != nil {
				return nil, err
			}
			any = append(any, x)
		}
		return query.NewOr(any...), nil
	case query.Not:
		x, err := r.rewrite(p.Negated())
		if err != nil {
			return nil, err
		}
		return query.NewNot(x), nil
	}
	return nil, fmt.Errorf("unsupported condition %T", p)
}

func (r *resolver) rewriteExpr(e query.Expr) (query.Expr, error) {
	switch e := e.(type) {
	case query.Column:
		c, err := r.qualify(e)
		if err != nil {
			return nil, err
		}
		r.keep(c.Qualifier(), c.Name())
		return query.NewColumn(c.Qualifier(), kept(c.Name())), nil
	case query.Collection:
		var items []query.Expr
		for _, x := range e.Items() {
			y, err := r.rewriteExpr(x)
			if err != nil {
				return nil, err
			}
			items = append(items, y)
		}
		return query.NewCollection(items...), nil
	case query.Call:
		var args []query.Expr
		for _, x := range e.Args() {
			y, err := r.rewriteExpr(x)
			if err != nil {
				return nil, err
			}
			args = append(args, y)
		}
		return query.NewCall(e.Func(), args...), nil
	}
	return e, nil
}

// keep records a column a node must carry past its projection for an edge or a filter.
func (r *resolver) keep(alias, name string) {
	if !contains(r.retain[alias], name) {
		r.retain[alias] = append(r.retain[alias], name)
	}
}

// build assembles the graph: nodes with their bound params, one projection per table carrying its
// share of the select list plus what its edges read, and the wirings.
func (r *resolver) build(sel []query.Output) (Resolution, error) {
	byAlias := map[string][]SelectColumn{}
	for _, o := range sel {
		scalar, err := r.scalarOutput(o.Expr())
		if err != nil {
			return nil, err
		}
		if scalar || len(r.aliasesOf(o.Expr())) > 1 {
			// Scalar SELECT expressions run after WHERE, including single-source
			// expressions: a discarded row must not evaluate an erroring branch.
			e, err := r.rewriteExpr(o.Expr())
			if err != nil {
				return nil, fmt.Errorf("omnisdk: output %q: %w", o.Name(), err)
			}
			r.finals = append(r.finals, query.NewOutput(o.Name(), e))
			continue
		}
		alias, e, err := r.projected(o.Expr())
		if err != nil {
			return nil, fmt.Errorf("omnisdk: output %q: %w", o.Name(), err)
		}
		byAlias[alias] = append(byAlias[alias], NewSelectColumn(o.Name(), e))
	}
	var nodes []Node
	var projections []Projection
	order := r.order
	if r.joinOrder != nil {
		order = r.joinOrder
	}
	for _, alias := range order {
		verb := "select"
		if alias == r.mutating {
			verb = r.verb
		}
		body := r.readBodies[alias]
		if alias == r.mutating {
			body = r.body
		}
		if call, isFn := r.funcs[alias]; isFn {
			_, left := r.outer[alias]
			nodes = append(nodes, newFunctionNode(alias, call, left, r.on[alias]))
			cols := byAlias[alias]
			for _, name := range r.retain[alias] {
				cols = append(cols, NewSelectColumn(kept(name), NewField(name)))
			}
			if len(cols) == 0 {
				cols = []SelectColumn{NewSelectColumn(kept(""), NewLiteral(nil))}
			}
			p, err := NewProjection(alias, cols)
			if err != nil {
				return nil, err
			}
			projections = append(projections, p)
			continue
		}
		n := NewMutationNode(alias, r.tables[alias].Address(), verb, r.nodeParams[alias], r.fanout[alias], body)
		if _, left := r.outer[alias]; left {
			n = NewOuterNode(n, r.on[alias])
		} else if on := r.on[alias]; len(on) > 0 {
			n = innerOn(n, on)
		}
		if alias == r.mutating && len(r.tuples) > 0 {
			n = NewTupleNode(n, r.tuples)
		} else if tuples := r.branches[alias]; len(tuples) > 0 {
			n = NewTupleNode(n, tuples)
		}
		nodes = append(nodes, n)
		cols := byAlias[alias]
		// A column an edge or a filter reads is kept whether or not the query selected it: the
		// projection replaces the row, and they read it afterwards. Kept under a hidden name, so it
		// is dropped from the output the query asked for.
		for _, name := range r.retain[alias] {
			cols = append(cols, NewSelectColumn(kept(name), NewField(name)))
		}
		cols = append(cols, r.computed[alias]...)
		if len(cols) == 0 {
			// A node the query reads nothing from still has a select list — an empty one, spelled as
			// a hidden constant — so the result carries exactly what was asked for and none of the
			// inputs that seeded the row.
			cols = []SelectColumn{NewSelectColumn(kept(""), NewLiteral(nil))}
		}
		p, err := NewProjection(alias, cols)
		if err != nil {
			return nil, err
		}
		projections = append(projections, p)
	}
	var wirings []Wiring
	for _, to := range r.consumers {
		var in []Inbound
		for _, a := range r.arrivals[to] {
			in = append(in, NewInbound(a.from, a.src, a.as))
		}
		wirings = append(wirings, NewWiring(to, in, "", ""))
	}
	g, err := NewGraphWithFilters(nodes, wirings, projections, NewRowOps(r.filters, r.wide, r.finals))
	if err != nil {
		return nil, err
	}
	resolved := g.(graph)
	resolved.resolvedParams = maps.Clone(r.params)
	resolved.empty = r.empty
	resolved.costedJoins = r.joinOrder != nil
	g = resolved
	return resolution{graph: g, params: r.params, selected: r.selected}, nil
}

func (r *resolver) scalarOutput(expression query.Expr) (bool, error) {
	if _, literal := expression.(query.Literal); literal {
		return true, nil
	}
	call, isCall := expression.(query.Call)
	if !isCall {
		return false, nil
	}
	registry, err := fn.Builtins(r.dialect)
	if err != nil {
		return false, err
	}
	rows, err := fn.RowProducing(registry, call.Func())
	return !rows, err
}

// projected converts an output expression to the engine's, reporting the one table it reads.
func (r *resolver) projected(e query.Expr) (string, Expression, error) {
	var alias string
	var failed error
	x, err := engineExpr(e, func(c query.Column) fn.Expr {
		q, read, err := r.output(c)
		switch {
		case err != nil:
			failed = err
			return fn.Literal(nil)
		case alias != "" && alias != q.Qualifier():
			failed = fmt.Errorf("reads %s and %s; an expression across tables is not yet supported", alias, q.Qualifier())
		default:
			alias = q.Qualifier()
		}
		return read
	})
	switch {
	case err != nil:
		return "", nil, err
	case failed != nil:
		return "", nil, failed
	case alias == "":
		return "", nil, fmt.Errorf("reads no table")
	}
	return alias, expression{e: x}, nil
}

// qualify gives an unqualified column the one table whose rows have it.
func (r *resolver) qualify(c query.Column) (query.Column, error) {
	if c.Qualifier() != "" {
		return query.NewColumn(c.Qualifier(), canonicalName(r.tables[c.Qualifier()], c.Name())), nil
	}
	switch owners := r.owners(c.Name()); len(owners) {
	case 1:
		return query.NewColumn(owners[0], canonicalName(r.tables[owners[0]], c.Name())), nil
	case 0:
		return nil, fmt.Errorf("no such column: %s (no table has a column %q)", c.Name(), c.Name())
	default:
		return nil, fmt.Errorf("%q is ambiguous between %v; qualify it", c.Name(), owners)
	}
}

// output qualifies a column the select list reads and gives the field it reads. A mutation's
// response may declare a name only inside one top-level object (ARM's properties); it is read there.
func (r *resolver) output(c query.Column) (query.Column, fn.Expr, error) {
	q, err := r.qualify(c)
	if r.mutating != "" {
		target := r.tables[r.mutating]
		unowned := c.Qualifier() == "" && len(r.owners(c.Name())) == 0
		undeclared := err == nil && q.Qualifier() == r.mutating && !hasColumn(target, q.Name()) && !accepts(target, q.Name())
		if unowned || undeclared {
			switch paths := nestedPaths(target, c.Name()); {
			case len(paths) == 1:
				return query.NewColumn(r.mutating, paths[0][0]), nestedField(paths[0]), nil
			case len(paths) > 1:
				return nil, nil, fmt.Errorf("%q is ambiguous between %v in the response; name its parent", c.Name(), paths)
			}
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return q, fn.Field(q.Name()), nil
}

// nestedPaths are the [parent, field] paths at which t's response rows declare name one object down.
func nestedPaths(t Table, name string) [][2]string {
	var out [][2]string
	for _, m := range t.Methods() {
		s, ok := m.(docSignature)
		if !ok || s.row() == nil {
			continue
		}
		row := s.row()
		for _, parent := range row.Properties() {
			child, ok := row.Property(parent)
			if !ok {
				continue
			}
			for _, field := range child.Properties() {
				path := [2]string{s.responseName(parent), field}
				if (field == name || s.surface(field) == s.surface(name)) && !slices.Contains(out, path) {
					out = append(out, path)
				}
			}
		}
	}
	return out
}

// nestedField reads path[1] of the object at path[0]; anything absent is NULL, as fn.Field.
type nestedField [2]string

func (e nestedField) Eval(row map[string]any, _ facade.FnRegistry) (any, error) {
	parent, _ := row[e[0]].(map[string]any)
	return parent[e[1]], nil
}
func (e nestedField) Fn() string { return "" }

// owners are the aliases whose tables have name as a column or a parameter.
func (r *resolver) owners(name string) []string {
	var out []string
	for _, alias := range r.order {
		if hasColumn(r.tables[alias], name) || accepts(r.tables[alias], name) {
			out = append(out, alias)
		}
	}
	return out
}

// known is what a table has bound before any edge: query-wide params and its own.
func (r *resolver) known(alias string) map[string]bool {
	k := map[string]bool{}
	for name := range r.params {
		k[name] = true
	}
	for name := range r.wide {
		k[name] = true
	}
	for name := range r.readBodies[alias] {
		k[name] = true
	}
	for name := range r.nodeParams[alias] {
		k[name] = true
	}
	for name := range r.fanout[alias] {
		k[name] = true
	}
	if tuples := r.branches[alias]; len(tuples) > 0 {
		for name := range tuples[0] {
			k[name] = true
		}
	}
	return k
}

func hasColumn(t Table, name string) bool {
	name = canonicalName(t, name)
	for _, m := range t.Methods() {
		if contains(m.Columns(), name) {
			return true
		}
	}
	return false
}

// accepts reports whether any method takes the parameter.
func accepts(t Table, name string) bool {
	name = canonicalName(t, name)
	for _, m := range t.Methods() {
		for _, p := range m.Params() {
			if p.Name() == name {
				return true
			}
		}
	}
	return false
}

// needs reports whether the table cannot run on known alone and name would help: no method is
// satisfiable from known, and some method takes name.
func needs(t Table, name string, known map[string]bool) bool {
	if known[name] || !accepts(t, name) {
		return false
	}
	for _, m := range t.Methods() {
		ok := true
		for _, p := range m.Params() {
			if p.Required() && !known[p.Name()] {
				ok = false
				break
			}
		}
		if ok {
			return false
		}
	}
	return true
}

func columnAndLiteral(c query.Compare) (query.Column, query.Literal, bool) {
	if col, ok := c.Left().(query.Column); ok {
		if lit, ok := c.Right().(query.Literal); ok {
			return col, lit, true
		}
	}
	if col, ok := c.Right().(query.Column); ok {
		if lit, ok := c.Left().(query.Literal); ok {
			return col, lit, true
		}
	}
	return nil, nil, false
}

func describe(p query.Predicate) string {
	if c, ok := p.(query.Compare); ok {
		return describeExpr(c.Left()) + " " + string(c.Op()) + " " + describeExpr(c.Right())
	}
	return fmt.Sprintf("%T", p)
}

func describeExpr(e query.Expr) string {
	switch e := e.(type) {
	case query.Column:
		if e.Qualifier() == "" {
			return e.Name()
		}
		return e.Qualifier() + "." + e.Name()
	case query.Literal:
		return fmt.Sprintf("%q", fmt.Sprint(e.Value()))
	case query.Call:
		var args []string
		for _, a := range e.Args() {
			args = append(args, describeExpr(a))
		}
		return e.Func() + "(" + strings.Join(args, ", ") + ")"
	}
	return fmt.Sprintf("%T", e)
}

// kept names a column retained for an edge but not selected; egress drops it.
func kept(name string) string { return "\x00" + name }

// computed names the n'th value a node computes for an edge; egress drops it.
func computed(n int) string { return fmt.Sprintf("\x00=%d", n) }

// aliasesOf are the tables an expression reads, where each column can be placed.
func (r *resolver) aliasesOf(e query.Expr) []string {
	var out []string
	var walk func(query.Expr)
	walk = func(e query.Expr) {
		switch e := e.(type) {
		case query.Column:
			if c, err := r.qualify(e); err == nil && !contains(out, c.Qualifier()) {
				out = append(out, c.Qualifier())
			}
		case query.Collection:
			for _, x := range e.Items() {
				walk(x)
			}
		case query.Call:
			for _, x := range e.Args() {
				walk(x)
			}
		}
	}
	walk(e)
	return out
}

// NamedResponse preserves the declared row schema identity for host metadata.
type NamedResponse interface{ RowSchemaName() string }

func (s docSignature) RowSchemaName() string {
	if named, ok := s.row().(aot.NamedSchema); ok {
		return named.SchemaName()
	}
	return ""
}

// RequestMetadata exposes declared input names and body shape for host presentation.
type RequestMetadata interface {
	RequestBodySchema() aot.Schema
	InputName(string) string
}

func (s docSignature) RequestBodySchema() aot.Schema {
	if shape, ok := s.ex.Request().(aot.RequestShape); ok {
		return shape.BodySchema()
	}
	return nil
}

func (s docSignature) InputName(name string) string { return s.surface(name) }
func (p serverInput) Type() string                  { return "string" }

// requiredParam reconciles URL/server scope requirements with declared parameters.
type requiredParam struct{ aot.Parameter }

func (p requiredParam) Required() bool { return true }
func (p requiredParam) Type() string {
	if v, ok := p.Parameter.(interface{ Type() string }); ok {
		return v.Type()
	}
	return ""
}
func (p requiredParam) Format() string {
	if v, ok := p.Parameter.(interface{ Format() string }); ok {
		return v.Format()
	}
	return ""
}
func (p requiredParam) Description() string {
	if v, ok := p.Parameter.(aot.DescribedSchema); ok {
		return v.Description()
	}
	return ""
}
func (p requiredParam) Enum() []string {
	if v, ok := p.Parameter.(aot.DescribedSchema); ok {
		return v.Enum()
	}
	return nil
}
func (p requiredParam) Global() bool { return false }
