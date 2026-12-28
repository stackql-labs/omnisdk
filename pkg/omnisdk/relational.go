package omnisdk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stackql-labs/omnisdk/internal/semantics"
	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/exchange/docx"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/fn"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

// What a request cannot do, done on the rows: filters, IN lists and joins neither side needs.

// predicateColumns are the columns a predicate reads.
func predicateColumns(p query.Predicate) []query.Column {
	var out []query.Column
	var expr func(query.Expr)
	expr = func(e query.Expr) {
		switch e := e.(type) {
		case query.Column:
			out = append(out, e)
		case query.Collection:
			for _, x := range e.Items() {
				expr(x)
			}
		case query.Call:
			for _, x := range e.Args() {
				expr(x)
			}
		}
	}
	var pred func(query.Predicate)
	pred = func(p query.Predicate) {
		switch p := p.(type) {
		case query.Compare:
			expr(p.Left())
			expr(p.Right())
		case query.In:
			expr(p.Expr())
			expr(p.Set())
		case query.Test:
			expr(p.Cond())
		case query.Or:
			for _, q := range p.Any() {
				pred(q)
			}
		case query.Not:
			pred(p.Negated())
		}
	}
	pred(p)
	return out
}

// truth is SQL's three-valued logic: a comparison with a missing value is unknown, and only a true
// condition keeps a row.
type truth int

const (
	unknown truth = iota
	isFalse
	isTrue
)

func truthOf(b bool) truth {
	if b {
		return isTrue
	}
	return isFalse
}

// filterTransform keeps the rows every filter holds for. It reads each column from the key private
// to its node, so a filter over two references to one address compares the right two values.
type filterTransform struct {
	filters []query.Predicate
	fns     facade.FnRegistry
}

func (f filterTransform) Apply(in facade.Page) (facade.Record, error) {
	row, ok := bind.DocMap(in)
	if !ok {
		if rec, is := in.(facade.Record); is {
			return rec, nil
		}
		return nil, fmt.Errorf("omnisdk: filter received a %T, not a record", in)
	}
	for _, p := range f.filters {
		t, err := f.eval(p, row)
		if err != nil {
			return nil, err
		}
		if t != isTrue {
			return nil, nil
		}
	}
	return bind.NewDocRecord(row), nil
}

func (f filterTransform) eval(p query.Predicate, row map[string]any) (truth, error) {
	switch p := p.(type) {
	case query.Compare:
		l, err := f.value(p.Left(), row)
		if err != nil {
			return unknown, err
		}
		r, err := f.value(p.Right(), row)
		if err != nil {
			return unknown, err
		}
		c, ok := compareValues(sqliteBool(l, p.Right()), sqliteBool(r, p.Left()))
		if !ok {
			return unknown, nil
		}
		switch p.Op() {
		case query.Eq:
			return truthOf(c == 0), nil
		case query.Ne:
			return truthOf(c != 0), nil
		case query.Lt:
			return truthOf(c < 0), nil
		case query.Le:
			return truthOf(c <= 0), nil
		case query.Gt:
			return truthOf(c > 0), nil
		case query.Ge:
			return truthOf(c >= 0), nil
		}
		return unknown, fmt.Errorf("omnisdk: unknown comparison %q", p.Op())
	case query.In:
		v, err := f.value(p.Expr(), row)
		if err != nil {
			return unknown, err
		}
		set, ok := p.Set().(query.Collection)
		if !ok {
			return unknown, fmt.Errorf("omnisdk: IN needs a list")
		}
		result := isFalse
		for _, x := range set.Items() {
			w, err := f.value(x, row)
			if err != nil {
				return unknown, err
			}
			c, ok := compareValues(sqliteBool(v, x), w)
			switch {
			case !ok:
				result = unknown
			case c == 0:
				return isTrue, nil
			}
		}
		return result, nil
	case query.Test:
		v, err := f.value(p.Cond(), row)
		if err != nil {
			return unknown, err
		}
		// A condition is true, false or unknown; SQLite's 1 and 0 are true and false.
		switch b := v.(type) {
		case bool:
			return truthOf(b), nil
		case nil:
			return unknown, nil
		}
		n, err := strconv.ParseFloat(fmt.Sprint(v), 64)
		if err != nil {
			return unknown, nil
		}
		return truthOf(n != 0), nil
	case query.Or:
		result := isFalse
		for _, q := range p.Any() {
			t, err := f.eval(q, row)
			if err != nil {
				return unknown, err
			}
			switch t {
			case isTrue:
				return isTrue, nil
			case unknown:
				result = unknown
			}
		}
		return result, nil
	case query.Not:
		t, err := f.eval(p.Negated(), row)
		switch t {
		case isTrue:
			return isFalse, err
		case isFalse:
			return isTrue, err
		}
		return unknown, err
	}
	return unknown, fmt.Errorf("omnisdk: unsupported condition %T", p)
}

// sqliteBool reads a boolean as 1 or 0 against a numeric literal; compareValues can't, as joinKey must agree with it.
func sqliteBool(v any, other query.Expr) any {
	b, isBool := v.(bool)
	lit, isLit := other.(query.Literal)
	if !isBool || !isLit {
		return v
	}
	switch lit.Value().(type) {
	case nil, bool, string:
		return v
	}
	if _, numeric := number(fmt.Sprint(lit.Value())); !numeric {
		return v
	}
	if b {
		return int64(1)
	}
	return int64(0)
}

func (f filterTransform) value(e query.Expr, row map[string]any) (any, error) {
	x, err := engineExpr(e, func(c query.Column) fn.Expr { return fn.Field(hidden(c.Qualifier(), c.Name())) })
	if err != nil {
		return nil, err
	}
	return x.Eval(row, f.fns)
}

// engineExpr converts a query expression to the engine's, with column resolved by the caller.
func engineExpr(e query.Expr, column func(query.Column) fn.Expr) (fn.Expr, error) {
	switch e := e.(type) {
	case query.Literal:
		return fn.Literal(e.Value()), nil
	case query.Column:
		return column(e), nil
	case query.Call:
		args := make([]fn.Expr, 0, len(e.Args()))
		for _, a := range e.Args() {
			x, err := engineExpr(a, column)
			if err != nil {
				return nil, err
			}
			args = append(args, x)
		}
		return fn.Call(e.Func(), args...), nil
	}
	return nil, fmt.Errorf("%T is not a value", e)
}

// compareValues orders two values: numerically where both read as numbers, otherwise as text.
// A missing value compares with nothing. NaN is not a number here: it orders against nothing, so
// read as one it would equal every number.
func compareValues(a, b any) (int, bool) {
	if a == nil || b == nil {
		return 0, false
	}
	as, bs := fmt.Sprint(a), fmt.Sprint(b)
	if as == bs {
		return 0, true
	}
	if ai, err := strconv.ParseInt(as, 10, 64); err == nil {
		if bi, err := strconv.ParseInt(bs, 10, 64); err == nil {
			if ai < bi {
				return -1, true
			}
			if ai > bi {
				return 1, true
			}
			return 0, true
		}
	}
	if af, ok := number(as); ok {
		if bf, ok := number(bs); ok {
			// Compare finite numeric lexemes exactly. Float conversion collapses
			// adjacent 64-bit provider identifiers into the same join key.
			ar, aok := exactNumber(as)
			br, bok := exactNumber(bs)
			if aok && bok {
				return ar.Cmp(br), true
			}
			if (aok || math.IsInf(af, 0)) && (bok || math.IsInf(bf, 0)) {
				switch {
				case af < bf:
					return -1, true
				case af > bf:
					return 1, true
				}
				return 0, true
			}
		}
	}
	switch {
	case as < bs:
		return -1, true
	case as > bs:
		return 1, true
	}
	return 0, true
}

// Bound exact parsing so a short provider value such as 1e-1000000000
// cannot expand into an enormous denominator. Ordinary identifiers use the
// integer fast path; bounded decimals retain exact comparison.
func exactNumber(s string) (*big.Rat, bool) {
	const limit = 4096
	if integer, err := strconv.ParseInt(s, 10, 64); err == nil {
		return big.NewRat(integer, 1), true
	}
	if len(s) > limit {
		return nil, false
	}
	if position := strings.IndexAny(s, "eEpP"); position >= 0 {
		exponent, err := strconv.ParseInt(s[position+1:], 10, 32)
		if err != nil || exponent < -limit || exponent > limit {
			return nil, false
		}
	}
	return new(big.Rat).SetString(s)
}

// number reads s as a number compareValues orders by.
func number(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil && !math.IsNaN(f)
}

// valuesSpec is an exchange that makes no request: it emits one row per combination of
// multi-valued inputs, so whatever binds them runs once for each. With an alias the values sit
// under that node's private keys; without one they are query-wide and sit under their own names.
func valuesSpec(name, alias string, fanout map[string][]string) plan.ExchangeSpec {
	key := func(k string) string { return k }
	if alias != "" {
		key = func(k string) string { return hidden(alias, k) }
	}
	var rows []map[string]any
	rows = append(rows, map[string]any{})
	var out []string
	for k, vs := range fanout {
		out = append(out, key(k))
		next := make([]map[string]any, 0, len(rows)*len(vs))
		for _, r := range rows {
			for _, v := range vs {
				c := make(map[string]any, len(r)+1)
				for rk, rv := range r {
					c[rk] = rv
				}
				c[key(k)] = v
				next = append(next, c)
			}
		}
		rows = next
	}
	return plan.NewExchangeSpec(name, nil, out, func(map[string]any) facade.Operator {
		return staticOp{rows: rows}
	}, nil)
}

type staticOp struct{ rows []map[string]any }

func (s staticOp) Open(ctx context.Context) facade.Records {
	buf := buffer.NewBuffer(1, len(s.rows)+1, 0)
	go func() {
		var err error
		defer func() { buf.Complete(err) }()
		for _, r := range s.rows {
			if err = buf.Append(ctx, bind.NewDocRecord(r)); err != nil {
				return
			}
		}
	}()
	return buf.Reader()
}

// replayed runs a node once per distinct input and replays its rows to every later caller in the
// same run. A node nothing is wired into binds the same inputs for every upstream row, so without
// this a join neither side needs would re-list it once per row of the other.
//
// With a probe, a caller reads only the rows whose column equals the value it was bound with — a
// hash join, built as the rows arrive, so the listing still streams.
//
// A node that runs first, solo, is never asked twice for the same rows, and streams unrecorded.
type replayed struct {
	plan.ExchangeSpec
	probe *probe
	solo  *bool
}

func (r replayed) Make(bound map[string]any) facade.Operator {
	if r.solo != nil && *r.solo {
		return r.ExchangeSpec.Make(bound)
	}
	return replayOp{spec: r.ExchangeSpec, bound: bound, probe: r.probe}
}

// probe is an equality a node's rows are looked up by: its own column, and the inbox key carrying
// the upstream value.
type probe struct{ column, by string }

// probeOf finds an equality between a column of alias and a column of another node among on.
func probeOf(alias string, on []query.Predicate) *probe {
	for _, p := range on {
		c, ok := p.(query.Compare)
		if !ok || c.Op() != query.Eq {
			continue
		}
		l, lok := c.Left().(query.Column)
		r, rok := c.Right().(query.Column)
		switch {
		case !lok || !rok:
		case l.Qualifier() == alias && r.Qualifier() != alias:
			return &probe{column: l.Name(), by: hidden(r.Qualifier(), r.Name())}
		case r.Qualifier() == alias && l.Qualifier() != alias:
			return &probe{column: r.Name(), by: hidden(l.Qualifier(), l.Name())}
		}
	}
	return nil
}

// joinKey is a value's identity under compareValues' equality: numbers by value, anything else by
// its text. Two values are equal there exactly when their keys are; a missing value has none.
func joinKey(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	s := fmt.Sprint(v)
	if integer, err := strconv.ParseInt(s, 10, 64); err == nil {
		return "n" + strconv.FormatInt(integer, 10), true
	}
	if f, ok := number(s); ok {
		if rational, finite := exactNumber(s); finite {
			return "n" + rational.RatString(), true
		}
		if math.IsInf(f, 0) {
			return "n" + strconv.FormatFloat(f, 'g', -1, 64), true
		}
	}
	return "s" + s, true
}

type replayOp struct {
	spec  plan.ExchangeSpec
	bound map[string]any
	probe *probe
}

func (o replayOp) Open(ctx context.Context) facade.Records {
	// Cached rows must pass the same inherited gate as a fresh provider request.
	if facade.AccessEnabled(ctx) || ctx.Err() != nil {
		authorized, err := plan.Authorize(ctx, o.spec.Access())
		if err != nil {
			return failed(err)
		}
		ctx = authorized
	}

	store, _ := ctx.Value(replayKey{}).(*replayStore)
	// Values under private keys are for match conditions, not the request, so they do not make
	// the request different.
	requested := make(map[string]any, len(o.bound))
	for k, v := range o.bound {
		if !strings.HasPrefix(k, "\x00") {
			requested[k] = v
		}
	}
	key, err := json.Marshal(requested)
	if store == nil || err != nil {
		return o.spec.Make(o.bound).Open(ctx)
	}
	e := store.entry(o.spec.Name()+"\x00"+string(key), func() facade.Records {
		return o.spec.Make(o.bound).Open(ctx)
	})
	if o.probe == nil {
		return e.reader()
	}
	k, ok := joinKey(o.bound[o.probe.by])
	if !ok {
		// NULL equals nothing.
		return staticOp{}.Open(ctx)
	}
	return &probeReader{e: e, column: o.probe.column, key: k}
}

type replayKey struct{}

// withReplay gives a run its own replay store: rows are shared within one run, never across runs.
func withReplay(ctx context.Context) context.Context {
	return withReplayLimit(ctx, 0)
}

// ErrReplayLimit reports that a local join could not retain another row.
var ErrReplayLimit = errors.New("omnisdk: replay row budget exhausted")

func withReplayLimit(ctx context.Context, limit uint64) context.Context {
	s := &replayStore{run: ctx, limit: limit, entries: map[string]*replayEntry{}}
	if c := clientOf(ctx); c != nil && c.Policies().Resources().Budget().MaxPeakBytes > 0 {
		s.call = c
		context.AfterFunc(ctx, s.release)
	}
	return context.WithValue(ctx, replayKey{}, s)
}

type replayStore struct {
	call      ClientContext
	chargesMu sync.Mutex
	charges   []Reservation
	closed    bool
	run       context.Context
	limit     uint64
	rows      atomic.Uint64
	mu        sync.Mutex
	entries   map[string]*replayEntry
}

// entry returns the recording for key, starting it on first use.
func (s *replayStore) entry(key string, open func() facade.Records) *replayEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok {
		return e
	}
	e := &replayEntry{store: s}
	e.cond = sync.NewCond(&e.mu)
	s.entries[key] = e
	go e.record(s, open)
	return e
}

// replayEntry records one run of a node as its rows arrive, so a reader streams them as they come
// rather than waiting for the whole listing.
type replayEntry struct {
	store    *replayStore
	indexErr error
	mu       sync.Mutex
	cond     *sync.Cond
	recs     []facade.Record
	done     bool
	err      error
	// index maps a column to the positions of the rows holding each key, built up to indexed[column]
	// on demand. unkeyed are rows that are not documents, which a match condition passes through.
	index      map[string]map[string][]int
	indexed    map[string]int
	unkeyed    []int
	unkeyedTil int
}

// catchUp extends column's index over the rows recorded since it last ran. Callers hold mu.
func (e *replayEntry) catchUp(column string) map[string][]int {
	if e.index == nil {
		e.index, e.indexed = map[string]map[string][]int{}, map[string]int{}
	}
	idx, ok := e.index[column]
	if !ok {
		idx = map[string][]int{}
		e.index[column] = idx
	}
	for ; e.unkeyedTil < len(e.recs); e.unkeyedTil++ {
		if _, ok := bind.DocMap(e.recs[e.unkeyedTil]); !ok {
			e.unkeyed = append(e.unkeyed, e.unkeyedTil)
		}
	}
	for i := e.indexed[column]; i < len(e.recs); i++ {
		row, ok := bind.DocMap(e.recs[i])
		if !ok {
			continue
		}
		if k, ok := joinKey(row[column]); ok {
			if e.store != nil {
				if err := e.store.retain(uint64(len(k)) + 8); err != nil {
					e.indexErr = err
					return nil
				}
			}
			idx[k] = append(idx[k], i)
		}
	}
	e.indexed[column] = len(e.recs)
	return idx
}

// A replay cannot wait for its own storage to drain. Refuse the next
// retained item before appending it when the shared budget is full.
func (s *replayStore) retain(n uint64) error {
	if s.call == nil {
		return nil
	}
	r, err := s.call.Acquire(s.run, Demand{Bytes: n, Retained: true})
	if err != nil {
		return err
	}
	s.chargesMu.Lock()
	defer s.chargesMu.Unlock()
	if s.closed {
		r.Release()
		return context.Canceled
	}
	s.charges = append(s.charges, r)
	return nil
}
func (s *replayStore) release() {
	s.chargesMu.Lock()
	s.closed = true
	grants := s.charges
	s.charges = nil
	s.chargesMu.Unlock()
	for _, r := range grants {
		r.Release()
	}
}
func (e *replayEntry) record(store *replayStore, open func() facade.Records) {
	ctx := store.run
	if ctx == nil {
		ctx = context.Background()
	}
	var err error
	in := open()
	defer in.Close()
	for ctx.Err() == nil && in.Next(ctx) {
		if store.limit > 0 && store.rows.Add(1) > store.limit {
			err = ErrReplayLimit
			break
		}
		rec := in.Record()
		if store.call != nil {
			row, ok := bind.DocMap(rec)
			if !ok {
				err = ErrClientLimit
				break
			}
			data, encodeErr := json.Marshal(row)
			if encodeErr != nil {
				err = ErrClientLimit
				break
			}
			if err = store.retain(uint64(len(data))); err != nil {
				break
			}
		}
		e.mu.Lock()
		e.recs = append(e.recs, rec)
		e.mu.Unlock()
		e.cond.Broadcast()
	}
	e.mu.Lock()
	if err == nil {
		err = in.Err()
	}
	if err == nil {
		err = ctx.Err()
	}
	e.done, e.err = true, err
	e.mu.Unlock()
	e.cond.Broadcast()
}

func (e *replayEntry) reader() facade.Records { return &replayReader{e: e} }

type replayReader struct {
	e   *replayEntry
	i   int
	cur facade.Record
}

func (r *replayReader) Next(ctx context.Context) bool {
	e := r.e
	// A waiting reader must still notice its own cancellation.
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	for r.i >= len(e.recs) && !e.done && ctx.Err() == nil {
		e.cond.Wait()
	}
	if r.i < len(e.recs) {
		r.cur = e.recs[r.i]
		r.i++
		return true
	}
	return false
}

func (r *replayReader) Record() facade.Record { return r.cur }

func (r *replayReader) Err() error {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	return r.e.err
}

func (r *replayReader) Close() error { return nil }

// probeReader streams the recorded rows whose column has key, in arrival order, waiting for more
// until the recording is done.
type probeReader struct {
	e      *replayEntry
	column string
	key    string
	i, j   int // next position in the key's rows, and in the unkeyed rows
	cur    facade.Record
}

func (r *probeReader) Next(ctx context.Context) bool {
	e := r.e
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	for ctx.Err() == nil {
		hits := e.catchUp(r.column)[r.key]
		if e.indexErr != nil {
			return false
		}
		next := -1
		if r.i < len(hits) {
			next = hits[r.i]
		}
		if r.j < len(e.unkeyed) && (next < 0 || e.unkeyed[r.j] < next) {
			r.cur = e.recs[e.unkeyed[r.j]]
			r.j++
			return true
		}
		if next >= 0 {
			r.cur = e.recs[next]
			r.i++
			return true
		}
		if e.done {
			return false
		}
		e.cond.Wait()
	}
	return false
}

func (r *probeReader) Record() facade.Record { return r.cur }

func (r *probeReader) Err() error {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	if r.e.indexErr != nil {
		return r.e.indexErr
	}
	return r.e.err
}

func (r *probeReader) Close() error { return nil }

// outputTransform computes the columns that read several nodes, on the finished row.
type outputTransform struct {
	outputs []query.Output
	fns     facade.FnRegistry
}

func (o outputTransform) Apply(in facade.Page) (facade.Record, error) {
	row, ok := bind.DocMap(in)
	if !ok {
		if rec, is := in.(facade.Record); is {
			return rec, nil
		}
		return nil, fmt.Errorf("omnisdk: output received a %T, not a record", in)
	}
	f := filterTransform{fns: o.fns}
	out := make(map[string]any, len(row)+len(o.outputs))
	for k, v := range row {
		out[k] = v
	}
	for _, c := range o.outputs {
		v, err := f.value(c.Expr(), row)
		if err != nil {
			return nil, fmt.Errorf("omnisdk: output %q: %w", c.Name(), err)
		}
		out[c.Name()] = v
	}
	return bind.NewDocRecord(out), nil
}

// effect is a mutation node. Its requests are never retried, whatever the run's policy: a retry
// after a request that reached the provider repeats the effect. A failure is reported as possibly
// applied, since a transport error says nothing about whether the provider acted. With a journal,
// each effect's intent is appended — and synced — before its request is opened; a failed append
// means the request is never made.
type effect struct {
	plan.ExchangeSpec
	alias, verb, exchange string
	journal               facade.Journal
	// durable, in a converging run, records the effect in the ledger as well.
	durable *durable
}

func (e effect) Access() plan.AccessPolicy {
	return plan.WithDenial(e.ExchangeSpec.Access(), func(err error) error {
		return &EffectError{Outcome: ErrNotAttempted, Verb: e.verb, Alias: e.alias, Cause: err}
	})
}

func (e effect) Make(bound map[string]any) facade.Operator {
	return effectOp{inner: e.ExchangeSpec.Make(bound), bound: bound, e: e}
}

type effectOp struct {
	inner facade.Operator
	bound map[string]any
	e     effect
}

func (o effectOp) Open(ctx context.Context) facade.Records {
	if o.e.durable != nil {
		return o.e.durable.open(ctx, o)
	}
	if j := o.e.journal; j != nil {
		key, err := effectKey(o.e.alias, o.bound)
		if err == nil {
			_, err = j.Append(ctx, key, o.e.exchange, semantics.FormOf(o.e.verb), nil)
		}
		if err != nil {
			return failed(&EffectError{Outcome: ErrNotAttempted, Verb: o.e.verb, Alias: o.e.alias,
				Cause: fmt.Errorf("recording its intent failed: %w", err)})
		}
	}
	return effectRecords{Records: o.inner.Open(retryNever(ctx)), op: o}
}

type effectRecords struct {
	facade.Records
	op effectOp
}

// Err says what is known about the effect. A 4xx is the provider refusing the request, so it did not
// take effect. Anything else — no response, a 5xx — says nothing either way, and is reported so.
func (r effectRecords) Err() error {
	err := r.Records.Err()
	if err == nil {
		return nil
	}
	outcome := ErrOutcomeUnknown
	var status *httpx.StatusError
	if errors.As(err, &status) && status.Status >= 400 && status.Status < 500 {
		outcome = ErrRejected
	}
	return &EffectError{Outcome: outcome, Verb: r.op.e.verb, Alias: r.op.e.alias, Cause: err}
}

// What is known about a mutation that failed. Test with errors.Is; the EffectError carrying one says
// which node and what caused it.
var (
	// ErrRejected: the provider answered and refused the request (a 4xx). The effect did not happen.
	ErrRejected = errors.New("rejected")
	// ErrOutcomeUnknown: no answer, or a 5xx. The effect may or may not have happened; read the
	// target before retrying.
	ErrOutcomeUnknown = errors.New("may or may not have taken effect")
	// ErrNotAttempted: the request was never sent — its intent could not be recorded.
	ErrNotAttempted = errors.New("was not attempted")
)

// EffectError is a failed mutation: which node, what is known about the outcome, and the cause.
type EffectError struct {
	Outcome     error // ErrRejected, ErrOutcomeUnknown or ErrNotAttempted
	Verb, Alias string
	Cause       error
}

func (e *EffectError) Error() string {
	phrase := e.Outcome.Error()
	if e.Outcome == ErrRejected {
		phrase = "was rejected"
	}
	return fmt.Sprintf("omnisdk: %s %s %s: %v", e.Verb, e.Alias, phrase, e.Cause)
}

func (e *EffectError) Unwrap() []error { return []error{e.Outcome, e.Cause} }

// effectKey identifies one effect in the journal: the node and the inputs it was bound with, so the
// same statement over the same row keys the same way on a rerun. The bearer token is a credential,
// not part of what was asked for, and is left out.
func effectKey(alias string, bound map[string]any) (facade.LedgerKey, error) {
	in := make(map[string]any, len(bound))
	for k, v := range bound {
		if k != docx.TokenAttr {
			in[k] = v
		}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return facade.LedgerKey(alias + "/" + hex.EncodeToString(sum[:8])), nil
}

// failed is a cursor that yields nothing and err.
func failed(err error) facade.Records {
	buf := buffer.NewBuffer(1, 1, 0)
	buf.Complete(err)
	return buf.Reader()
}

// never is a retry policy that never retries.
type never struct{}

func (never) Recover(context.Context, facade.Attempt) (time.Duration, bool) { return 0, false }

// leftOuter keeps an upstream row a node matched nothing for, with the node's columns absent. The
// join already emits such a row; a node's own merge otherwise drops it.
type leftOuter struct{ plan.ExchangeSpec }

func (leftOuter) Flatten() facade.Transform { return bind.NewTupleFlatten() }

// matched keeps the node rows that meet its match conditions. It runs on the node's side of the
// join, before the join decides whether an upstream row matched anything.
type matched struct {
	plan.ExchangeSpec
	alias string
	on    []query.Predicate
	fns   facade.FnRegistry
}

func (m matched) Make(bound map[string]any) facade.Operator {
	return matchOp{inner: m.ExchangeSpec.Make(bound), bound: bound, m: m}
}

type matchOp struct {
	inner facade.Operator
	bound map[string]any
	m     matched
}

func (o matchOp) Open(ctx context.Context) facade.Records {
	return &matchRecords{Records: o.inner.Open(ctx), op: o}
}

type matchRecords struct {
	facade.Records
	op  matchOp
	err error
}

func (r *matchRecords) Next(ctx context.Context) bool {
	f := filterTransform{fns: r.op.m.fns}
	for r.Records.Next(ctx) {
		row, ok := bind.DocMap(r.Records.Record())
		if !ok {
			return true
		}
		// A condition reads this node's columns and, for another node's, what the inbox delivered —
		// both under the private keys filters read.
		env := make(map[string]any, len(row)+len(r.op.bound))
		for k, v := range row {
			env[hidden(r.op.m.alias, k)] = v
		}
		for k, v := range r.op.bound {
			if strings.HasPrefix(k, "\x00") {
				env[k] = v
			}
		}
		keep := true
		for _, p := range r.op.m.on {
			t, err := f.eval(p, env)
			if err != nil {
				r.err = err
				return false
			}
			if t != isTrue {
				keep = false
				break
			}
		}
		if keep {
			return true
		}
	}
	return false
}

func (r *matchRecords) Err() error {
	if r.err != nil {
		return r.err
	}
	return r.Records.Err()
}

// tupleSpec is a values exchange emitting the given rows as they are, under a node's private keys.
func tupleSpec(name, alias string, tuples []map[string]any) plan.ExchangeSpec {
	rows := make([]map[string]any, 0, len(tuples))
	var out []string
	for i, t := range tuples {
		r := make(map[string]any, len(t))
		for k, v := range t {
			r[hidden(alias, k)] = v
			if i == 0 {
				out = append(out, hidden(alias, k))
			}
		}
		rows = append(rows, r)
	}
	return plan.NewExchangeSpec(name, nil, out, func(map[string]any) facade.Operator {
		return staticOp{rows: rows}
	}, nil)
}

// guarded skips a node's request for a row whose wired inputs are missing. The join sees no rows for
// it: an inner join drops the row, a left join keeps it unmatched.
type guarded struct {
	plan.ExchangeSpec
	names []string
}

// Missing inputs are internal control flow. A runnable child passes through the common gate.
func (g guarded) Access() plan.AccessPolicy { return plan.WithInternal(g.ExchangeSpec).Access() }

func (g guarded) Make(bound map[string]any) facade.Operator {
	for _, n := range g.names {
		if v, ok := bound[n]; !ok || v == nil || v == "" {
			return staticOp{}
		}
	}
	return plan.Make(g.ExchangeSpec, bound)
}
