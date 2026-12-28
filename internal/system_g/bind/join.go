package bind

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/schedule"
)

var (
	_ facade.Exchange = &bindJoinExchange{}
)

// InnerFactory produces the dependent inner operator for one outer row, given the bound
// slots copied across the β edges (paper §β: β is identity value-transfer into A^raw).
type InnerFactory func(bound map[string]any) facade.Operator

// Tuple slot keys for a bind-join output record: the outer driver row (Input) paired with one
// inner row (Output, nil under left-outer). The join does NOT merge them — β carries no
// transform (paper §β), so flattening/merging is a downstream T (see NewTupleFlatten).
const (
	KeyInput  = "input"
	KeyOutput = "output"
)

// Presentation tags (paper §A: attribute role/context). A slot may carry KeyTag telling the
// output node how to present it; TagRaw means "log/emit the slot's Raw field verbatim".
const (
	KeyTag = "_tag"
	KeyRaw = "raw"
	TagRaw = "raw"
)

// bindJoinExchange realises the β dataflow of Figure GN-1 as the dependent nested-loop (bind)
// join of paper §W: it drives the outer operator, and per outer row copies the bound slots
// (named by its Bindings' Src→Tgt) into the inner's input, invokes the inner, and emits one
// (input, output) TUPLE per inner row — pairing, not merging. It is a LEFT-OUTER join: an
// outer row whose inner yields nothing still emits (input, null) (paper §W: S(a)=∅ → (a,
// null)). The Bindings are load-bearing — the join reads Src/Tgt to move the values — not
// decoration; there is no planner walking edges, the join is the driver (impl notes:
// "BindJoin lives in the DRIVER").
type bindJoinExchange struct {
	id       int64
	emits    []facade.Beta
	receives []facade.Beta
	readers  int

	outer       facade.Operator
	bindings    []Binding
	inner       InnerFactory
	alpha       facade.Alpha // behavioural (E_α) annotation on the outer→inner edge; nil = none
	inbound     facade.Transform
	coordinator bool
}

// ApplyInbound runs T_in over an assembled inbox, for an executor other than the join that binds an
// exchange's inputs — a condensed cycle binds each round's inputs itself.
func ApplyInbound(t facade.Transform, bound map[string]any) (map[string]any, error) {
	return applyInbound(t, bound)
}

// applyInbound runs T_in over the assembled inbox and returns the consumer's inputs. The transform
// sees the whole inbox, so it can build one input from several — an identifier from one producer
// wrapped into a filter expression the consumer's API actually accepts.
func applyInbound(t facade.Transform, bound map[string]any) (map[string]any, error) {
	rec, err := t.Apply(NewDocRecord(bound))
	if err != nil {
		return nil, err
	}
	shaped, ok := DocMap(rec)
	if !ok {
		return nil, fmt.Errorf("bind: inbound transform did not yield a document")
	}
	// The transform OVERRIDES the inbox rather than replacing it. A program states the inputs it
	// builds, not every input the exchange needs: a scope value such as a region arrives in the same
	// inbox and is nothing the program has an opinion about. Replacing wholesale would drop it, and
	// the request would go somewhere else entirely.
	out := make(map[string]any, len(bound)+len(shaped))
	for k, v := range bound {
		out[k] = v
	}
	for k, v := range shaped {
		out[k] = v
	}
	return out, nil
}

// NewBindJoin wires outer ⋈ inner over the given β bindings. alpha is the behavioural (E_α)
// annotation on the outer→inner edge (e.g. a traversal delay); nil for none.
// NewBindJoinIn is NewBindJoin with T_in attached: the assembled inbox is reshaped into the
// consumer's inputs before the inner is built.
func NewBindJoinIn(id int64, outer facade.Operator, bindings []Binding, inner InnerFactory, alpha facade.Alpha, readers int, inbound facade.Transform) facade.Exchange {
	e := NewBindJoin(id, outer, bindings, inner, alpha, readers).(*bindJoinExchange)
	e.inbound = inbound
	return e
}

// NewCoordinatorBindJoinIn stages a coordinator whose child operations acquire
// their own fan-out slots. Holding another slot here would deadlock at limit one.
func NewCoordinatorBindJoinIn(id int64, outer facade.Operator, bindings []Binding, inner InnerFactory, alpha facade.Alpha, readers int, inbound facade.Transform) facade.Exchange {
	join := NewBindJoinIn(id, outer, bindings, inner, alpha, readers, inbound).(*bindJoinExchange)
	join.coordinator = true
	return join
}

func NewBindJoin(id int64, outer facade.Operator, bindings []Binding, inner InnerFactory, alpha facade.Alpha, readers int) facade.Exchange {
	recv := make([]facade.Beta, len(bindings))
	for i, b := range bindings {
		recv[i] = b // the β edges this join consumes (inspectable topology)
	}
	return &bindJoinExchange{
		id:       id,
		outer:    outer,
		bindings: bindings,
		inner:    inner,
		alpha:    alpha,
		readers:  readers,
		emits:    []facade.Beta{},
		receives: recv,
	}
}

func (e *bindJoinExchange) AddEmit(b facade.Beta)    { e.emits = append(e.emits, b) }
func (e *bindJoinExchange) AddReceive(b facade.Beta) { e.receives = append(e.receives, b) }
func (e *bindJoinExchange) Emits() []facade.Beta     { return e.emits }
func (e *bindJoinExchange) Receives() []facade.Beta  { return e.receives }

func (e *bindJoinExchange) getReaderCount() int {
	if e.readers < 1 {
		return 1
	}
	return e.readers
}

func (e *bindJoinExchange) WriteTo(w io.Writer) (int64, error) {
	var total int64
	n, err := fmt.Fprintf(w, "BindJoin Exchange id = %d ", e.id)
	total += int64(n)
	if err != nil {
		return total, err
	}
	for _, b := range e.bindings {
		m, err := b.WriteTo(w)
		total += m
		if err != nil {
			return total, err
		}
	}
	if e.alpha != nil {
		m, err := e.alpha.WriteTo(w)
		total += m
		if err != nil {
			return total, err
		}
	}
	_, _ = w.Write([]byte("\n"))
	return total + 1, nil
}

// Open bounds rows retained by this stage separately from the shared
// execution limit. A stalled downstream stage must be able to acquire a
// permit even when the upstream stage has filled its output queue.
func (e *bindJoinExchange) Open(parent context.Context) facade.Records {
	ctx, cancel := context.WithCancel(parent)
	buf := buffer.NewBuffer(e.getReaderCount(), 1024, buffer.Ahead(e.getReaderCount(), buffer.RowsAhead(ctx)))
	outer := e.outer.Open(ctx)
	go func() {
		var cerr error
		defer func() { buf.Complete(cerr) }()
		defer cancel()
		defer outer.Close()
		lim := schedule.LimiterFrom(ctx)
		width := 16
		if fixed, ok := lim.(interface{ Capacity() int }); ok {
			width = max(1, fixed.Capacity())
		}
		window := make(chan struct{}, width)
		if e.coordinator {
			lim = nil
		}
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var firstErr error
		fail := func(err error) {
			if err == nil {
				return
			}
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
				cancel() // stop in-flight rows; they observe ctx.Done
			}
			errMu.Unlock()
		}

	drive:
		for ctx.Err() == nil {
			select {
			case window <- struct{}{}:
			case <-ctx.Done():
				break drive
			}
			if !outer.Next(ctx) {
				break
			}

			row, ok := DocMap(outer.Record())
			if !ok {
				<-window
				continue
			}
			// An input with several sources is satisfied by any one of them: the first carrying a
			// value wins, and a later source never blanks it.
			bound := make(map[string]any, len(e.bindings))
			for _, b := range e.bindings {
				if cur, set := bound[b.Tgt()]; set && !emptyValue(cur) {
					continue
				}
				bound[b.Tgt()] = row[b.Src()]
			}
			// T_in (§T): the assembled inbox becomes the consumer's inputs. It runs once every
			// binding has landed, because an input may be built from values several producers
			// supplied — which is why it belongs to the consumer rather than to any one edge.
			if e.inbound != nil {
				var edgeStates map[string]facade.EdgeState
				if needs, ok := e.inbound.(interface{ UsesEdgeSnapshots() bool }); ok && needs.UsesEdgeSnapshots() {
					edgeStates = map[string]facade.EdgeState{}
					for _, binding := range e.bindings {
						if _, exists := edgeStates[binding.Tgt()]; !exists {
							_, present := row[binding.Src()]
							edgeStates[binding.Tgt()] = facade.EdgeState{Present: present, Value: bound[binding.Tgt()], Done: true}
						}
					}
				}
				shaped, err := ApplyInboundContext(ctx, e.inbound, bound, edgeStates)
				if err != nil {
					fail(err)
					break
				}
				bound = shaped
			}
			var token facade.Token
			if lim != nil {
				var err error
				token, err = lim.Acquire(ctx)
				if err != nil {
					fail(err)
					break
				}
			}
			n := &rowNode{omap: row, bound: bound, e: e}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-window }()
				defer func() {
					if token != nil {
						token.Release()
					}
				}()
				n.emit = func(rec facade.Record) error {
					if token == nil {
						return buf.Append(ctx, rec)
					}
					if ok, err := buffer.TryAppend(ctx, buf, rec); ok || err != nil {
						return err
					}
					token.Release()
					token = nil
					if err := buf.Append(ctx, rec); err != nil {
						return err
					}
					var err error
					token, err = lim.Acquire(ctx)
					return err
				}
				if ctx.Err() == nil {
					fail(n.Run(ctx))
				}
			}()
		}
		if err := outer.Err(); err != nil {
			fail(err)
		}
		wg.Wait()
		cerr = firstErr
		if errors.Is(cerr, buffer.ErrAllReadersClosed) {
			cerr = nil
		}
	}()
	return &joinCursor{Records: buf.Reader(), cancel: cancel}
}

type joinCursor struct {
	facade.Records
	cancel context.CancelFunc
}

func (c *joinCursor) Close() error {
	c.cancel()
	return c.Records.Close()
}

// rowNode drives the inner for one outer row and emits its (input, output) tuples (left-outer if
// the inner is empty). It first honours the edge's E_α annotation (a traversal delay).
type rowNode struct {
	omap, bound map[string]any
	e           *bindJoinExchange
	emit        func(facade.Record) error
}

func (n *rowNode) Run(ctx context.Context) error {
	if err := n.e.traverseDelay(ctx); err != nil {
		return err
	}
	in := n.e.inner(n.bound).Open(ctx)
	defer in.Close()
	matched := false
	for in.Next(ctx) {
		imap, ok := DocMap(in.Record())
		if !ok {
			continue
		}
		if err := n.emit(NewDocRecord(tuple(n.omap, imap))); err != nil {
			return err
		}
		matched = true
	}
	if err := in.Err(); err != nil {
		return err
	}
	if !matched {
		return n.emit(NewDocRecord(tuple(n.omap, nil)))
	}
	return nil
}

// traverseDelay honours the edge's E_α timing annotation with a ctx-aware wait (0 = no-op).
func (e *bindJoinExchange) traverseDelay(ctx context.Context) error {
	if e.alpha == nil || e.alpha.Delay() <= 0 {
		return nil
	}
	t := time.NewTimer(e.alpha.Delay())
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tuple pairs an outer (input) row with one inner (output) row without merging — the β
// outflow of the join. output is any (not map[string]any) so a left-outer nil stays a true
// nil interface, not a typed-nil map.
func tuple(input map[string]any, output any) map[string]any {
	return map[string]any{KeyInput: input, KeyOutput: output}
}

// mergeMaps returns a ∪ b; b wins on key conflict. Used by NewTupleFlatten, not the join.
func mergeMaps(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// emptyValue is a value that satisfies nothing: absent, null or the empty string.
func emptyValue(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && s == ""
}
