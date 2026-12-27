package plan

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	encoder "github.com/stackql-labs/omnisdk/internal/system_g/endec"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// Compose realises a plan as a staged pipeline in topological order: root, then a
// bind-join + flatten + output-tap stage per downstream exchange, then the sink. The row
// accumulates, so any node binds from any upstream (a κ input or auth token fans to all). Every
// exchange taps the output (the bowtie). Rejects an invalid plan instantly, before any run.
func Compose(id int64, p Plan, w io.Writer) facade.Operator {
	op, err := composePipeline(id, p)
	if err != nil {
		return errorOp{err: err}
	}
	enc := p.Encoder()
	if enc == nil {
		enc = encoder.NewJSONLEncoder()
	}
	return NewOutputExchange(id, op, p.Egress(), enc, w)
}

// ComposeRows realises a plan as a ROW CURSOR: the same staged pipeline as Compose, but the terminal
// applies egress and EMITS the shaped records for a library consumer to iterate (Open → Records),
// rather than encoding them to a writer. This is the seam the pkg/omnisdk facade builds on.
func ComposeRows(id int64, p Plan) facade.Operator {
	op, err := composePipeline(id, p)
	if err != nil {
		return errorOp{err: err}
	}
	return newRowsOutput(op, p.Egress())
}

// composePipeline builds the staged bind-join pipeline (root → stages, egress-unshaped), shared by
// Compose (byte terminal) and ComposeRows (row terminal). It stops before the terminal.
func composePipeline(id int64, p Plan) (facade.Operator, error) {
	layout, err := buildPipeline(p)
	if err != nil {
		return nil, err
	}
	return layout.instantiate(id)
}

// pipeline fixes dependency levels, root choice, checkpoints and cycle policies
// before constructing operators. Each instantiation owns fresh row slots.
type pipeline struct {
	source       Plan
	callbacks    map[string]func(context.Context) error
	nodes        map[string]ExchangeSpec
	components   []component
	terminations []facade.TerminationSpec
	seed         bool
	levels       [][]component
}

func buildPipeline(p Plan) (*pipeline, error) {
	var callbacks map[string]func(context.Context) error
	for _, spec := range p.Exchanges() {
		if c, ok := spec.(interface{ checkpoint(context.Context) error }); ok {
			if callbacks == nil {
				callbacks = map[string]func(context.Context) error{}
			}
			callbacks[spec.Name()] = c.checkpoint
		}
	}
	p = controlled(p)
	hasAdmission, err := validateWithAdmission(p)
	if err != nil {
		return nil, err
	}
	_, prioritized := p.(exchangePriority)
	if hasAdmission {
		p, err = collapseAdmissions(p)
		if err != nil {
			return nil, err
		}
		if err := Validate(p); err != nil {
			return nil, err
		}
	}

	byName := make(map[string]ExchangeSpec, len(p.Exchanges()))
	for _, x := range p.Exchanges() {
		byName[x.Name()] = x
	}
	comps := condense(p.Exchanges(), p.Betas(), p.Alphas(), prioritized)
	// Every cycle is proved to stop before anything runs: a cycle whose termination is not
	// well-founded, or that nothing outside it can start, is refused here rather than discovered
	// mid-run.
	specs := make([]facade.TerminationSpec, len(comps))
	for i, c := range comps {
		if !c.cyclic {
			continue
		}
		spec, err := cycleSpec(p, c)
		if err != nil {
			return nil, err
		}
		specs[i] = spec
	}

	stages := comps
	// A root with a flatten transform needs an input row even with no parameters.
	seed := len(p.Inputs()) > 0 || comps[0].cyclic || byName[comps[0].members[0]].Flatten() != nil
	if !seed {
		stages = comps[1:]
	}
	return &pipeline{source: p, callbacks: callbacks, nodes: byName, components: comps, terminations: specs, seed: seed, levels: levels(p, comps, stages, prioritized)}, nil
}

func (layout *pipeline) instantiate(id int64) (facade.Operator, error) {
	callbacks := layout.callbacks
	p, byName, comps, specs := layout.source, layout.nodes, layout.components, layout.terminations
	checkpoint := func(op facade.Operator, components []component) facade.Operator {
		var done []func(context.Context) error
		for _, c := range components {
			for _, name := range c.members {
				if f := callbacks[name]; f != nil {
					done = append(done, f)
				}
			}
		}
		if len(done) == 0 {
			return op
		}
		return checkpointOp{Operator: op, callbacks: done}
	}
	nid := id
	var op facade.Operator
	var err error
	if layout.seed {
		inputs := p.Inputs()
		if len(inputs) == 0 {
			inputs = map[string]any{}
		}
		op = tap(&nid, seedOp{rec: bind.NewDocRecord(inputs)}, "inputs")
	} else {
		name := comps[0].members[0]
		op = checkpoint(tap(&nid, Make(byName[name], nil), name), comps[:1])
	}
	for _, level := range layout.levels {
		if len(level) == 1 {
			if op, err = stage(p, byName, comps, specs, level[0], op, &nid); err != nil {
				return nil, err
			}
			op = checkpoint(op, level)
			continue
		}
		sec := &section{up: op}
		for _, c := range level {
			slot := &rowSlot{}
			member, err := stage(p, byName, comps, specs, c, slot, &nid)
			if err != nil {
				return nil, err
			}
			sec.slots, sec.members = append(sec.slots, slot), append(sec.members, member)
		}
		op = checkpoint(sec, level)
	}
	return op, nil
}

// stage is component c's stage over upstream: a cycle run to its fixpoint, or a bind join of the
// exchange's inputs followed by the flatten that merges its output into the running row.
func stage(p Plan, byName map[string]ExchangeSpec, comps []component, specs []facade.TerminationSpec, c component,
	op facade.Operator, nid *int64) (facade.Operator, error) {
	if c.cyclic {
		spec := specs[slices.IndexFunc(comps, func(x component) bool { return x.members[0] == c.members[0] })]
		stage, err := newCycleStage(p, byName, c, op, spec)
		if err != nil {
			return nil, err
		}
		return tap(nid, stage, strings.Join(c.members, "+")), nil
	}
	name := c.members[0]
	node := byName[name]
	var bindings []bind.Binding
	for _, attr := range node.In() {
		// An input may have several sources; any one satisfies it, the first with a value
		// winning (see the join).
		found := false
		for _, e := range p.Betas() {
			if e.To() == name && e.Tgt() == attr {
				bindings = append(bindings, bind.NewBinding(e.Src(), attr))
				found = true
			}
		}
		if !found {
			bindings = append(bindings, bind.NewBinding(attr, attr)) // κ/env by name
		}
	}
	*nid++
	if coordinator, ok := node.(interface{ Coordinator() bool }); ok && coordinator.Coordinator() {
		op = bind.NewCoordinatorBindJoinIn(*nid, op, bindings, bind.InnerFactory(func(bound map[string]any) facade.Operator { return Make(node, bound) }), alphaInto(p.Alphas(), name), 1, node.Inbound())
	} else {
		op = bind.NewBindJoinIn(*nid, op, bindings, bind.InnerFactory(func(bound map[string]any) facade.Operator { return Make(node, bound) }), alphaInto(p.Alphas(), name), 1, node.Inbound())
	}

	flat := node.Flatten()
	if flat == nil {
		flat = bind.NewTupleFlatten()
	}
	*nid++
	op = exchange.NewTransformExchange(*nid, op, flat, 1)
	return tap(nid, op, name), nil // bowtie: every exchange → output
}

// levels groups stages by depth in the condensation: a component's level is one past the deepest
// component it depends on, so the members of a level depend on nothing else in it. Dependencies on a
// component outside stages — the root, which already ran — are met. Within a level the order is the
// condensation's.
func levels(p Plan, comps, stages []component, prioritized bool) [][]component {
	if prioritized {
		out := make([][]component, 0, len(stages))
		for i := range stages {
			out = append(out, stages[i:i+1])
		}
		return out
	}
	of := map[string]int{}
	for i, c := range comps {
		for _, m := range c.members {
			of[m] = i
		}
	}
	staged := map[int]bool{}
	for _, c := range stages {
		staged[of[c.members[0]]] = true
	}
	deps := map[int][]int{}
	edge := func(from, to string) {
		a, okA := of[from]
		b, okB := of[to]
		if okA && okB && a != b && staged[a] && !slices.Contains(deps[b], a) {
			deps[b] = append(deps[b], a)
		}
	}
	for _, e := range p.Betas() {
		edge(e.From(), e.To())
	}
	for _, a := range p.Alphas() {
		edge(a.From(), a.To())
	}
	level := map[int]int{}
	var out [][]component
	for _, c := range stages {
		i := of[c.members[0]]
		l := 0
		for _, d := range deps[i] {
			l = max(l, level[d]+1)
		}
		level[i] = l
		for len(out) <= l {
			out = append(out, nil)
		}
		out[l] = append(out[l], c)
	}
	return out
}

// Order returns the dependency order, with each cycle grouped in declaration order.
// Prioritized plans choose the earliest declared exchange each time a stage becomes ready.
func Order(exchanges []ExchangeSpec, betas []BetaEdge, prioritized bool) []string {
	var out []string
	for _, c := range condense(exchanges, betas, nil, prioritized) {
		out = append(out, c.members...)
	}
	return out
}

// Validate is the AOT correctness check: every declared input (In) of every exchange must be
// satisfiable — by a β edge that feeds it, or by a κ input present (and non-empty) in Inputs.
// An input with neither is unsatisfiable and the plan is rejected before execution.
func Validate(p Plan) error { _, err := validateWithAdmission(p); return err }
func validateWithAdmission(p Plan) (bool, error) {
	hasAdmission := false
	var missing []string
	for _, x := range p.Exchanges() {
		inbound := x.Inbound()
		if contextual, ok := inbound.(facade.InboxTransform); ok && contextual.Admission() != nil {
			hasAdmission = true
		}
		if validator, ok := inbound.(interface{ Validate() error }); ok {
			if err := validator.Validate(); err != nil {
				return false, fmt.Errorf("%s inbound transform: %w", x.Name(), err)
			}
		}
		for _, attr := range x.In() {
			if _, ok := betaSrc(p.Betas(), x.Name(), attr); ok {
				continue // produced by an upstream exchange at runtime
			}
			if v, ok := p.Inputs()[attr]; ok && !emptyValue(v) {
				continue // supplied as a κ input
			}
			missing = append(missing, x.Name()+"."+attr)
		}
	}
	if len(missing) > 0 {
		return false, fmt.Errorf("plan: unsatisfied required inputs (no β source or κ input): %s", strings.Join(missing, ", "))
	}
	return hasAdmission, nil
}

func emptyValue(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && s == ""
}

// errorOp is an operator that rejects immediately on Open — no exchange runs. Used to surface a
// plan validation failure through the normal pull path (rs.Err()).
type errorOp struct {
	err error
}

func (e errorOp) Open(context.Context) facade.Records {
	buf := buffer.NewBuffer(1, 1, 0)
	buf.Complete(e.err)
	return buf.Reader()
}

// seedOp emits a single row — the κ inputs — to seed a pipeline whose nodes bind from it.
type seedOp struct {
	rec facade.Record
}

func (s seedOp) Open(ctx context.Context) facade.Records {
	buf := buffer.NewBuffer(1, 1, 0)
	go func() {
		defer buf.Complete(nil)
		_ = buf.Append(ctx, s.rec)
	}()
	return buf.Reader()
}

// tap inserts a log tap (an exchange's β edge into the output) that logs the record under label
// and passes it through. Advances nid.
func tap(nid *int64, op facade.Operator, label string) facade.Operator {
	*nid++
	return NewLogTap(*nid, op, label, 1)
}

// betaSrc returns the source attribute of the β edge feeding attr into the exchange to, if any.
func betaSrc(betas []BetaEdge, to, attr string) (string, bool) {
	for _, e := range betas {
		if e.To() == to && e.Tgt() == attr {
			return e.Src(), true
		}
	}
	return "", false
}

// alphaInto is the timing annotation on the edges into to: the first α with a delay. Gates carry no
// timing; they are applied by controlled.
func alphaInto(alphas []AlphaEdge, to string) facade.Alpha {
	for _, a := range alphas {
		if a.To() == to && a.Alpha() != nil && a.Alpha().Delay() > 0 {
			return a.Alpha()
		}
	}
	return nil
}
