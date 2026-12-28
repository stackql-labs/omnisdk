package omnisdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/recursive"
)

// RecursiveOptions bounds one evaluation. MaxRows counts candidate rows,
// including duplicates. MaxIterations counts evaluations of the recursive term.
// MaxRequests counts the anchor's and steps' request attempts, retries and
// pages included, but not the main query's. MaxDuration bounds the recursion's
// wall time. Zero means no request or duration limit.
type RecursiveOptions struct {
	MaxIterations int           `json:"max_iterations" yaml:"max_iterations"`
	MaxRows       int           `json:"max_rows" yaml:"max_rows"`
	MaxRequests   int           `json:"max_requests,omitempty" yaml:"max_requests,omitempty"`
	MaxDuration   time.Duration `json:"max_duration,omitempty" yaml:"max_duration,omitempty"`
	// PerRow lets Omni partition each frontier into independent single-row
	// inputs. Enable only when the term distributes over UNION ALL partitions.
	PerRow      bool `json:"per_row,omitempty" yaml:"per_row,omitempty"`
	Parallelism int  `json:"parallelism,omitempty" yaml:"parallelism,omitempty"`
}

// RecursiveQueryOptions describe how the main query consumes the recursion.
type RecursiveQueryOptions struct {
	Address string                `json:"address" yaml:"address"`
	Columns map[string]ColumnType `json:"columns" yaml:"columns"`
	// Materialize waits for successful recursion before opening the main plan
	// and allows repeated scans. By default the main plan overlaps recursion
	// and may open the relation once per execution.
	Materialize bool `json:"materialize,omitempty" yaml:"materialize,omitempty"`
	// RowsAhead sets the default read-ahead for each streaming query stage.
	// Zero uses one row. Negative allows unbounded read-ahead.
	RowsAhead int `json:"rows_ahead,omitempty" yaml:"rows_ahead,omitempty"`
}

// RecursivePlan emits seed rows and successive recursive frontiers. It can
// also supply a relation to the main plan built by a host query compiler.
// The main plan builder must only plan work and must preserve the execution context.
type RecursivePlan interface {
	Plan
	WithQuery(RecursiveQueryOptions, func(Relation) (Plan, error)) (Plan, error)
}

// NewRecursivePlan binds an anchor plan to the host's recursive term. Step
// builds a plan for a frozen frontier and may be called concurrently in PerRow
// mode. Supply immutable column values. The returned plans own authorization,
// effect admission and journaling just as when run independently.
// distinctKey supplies the host's equality semantics for UNION across all
// projected columns. Pass nil for UNION ALL.
func NewRecursivePlan(seed Plan, step func(context.Context, []Row) (Plan, error), options RecursiveOptions,
	distinctKey func(Row) (string, error)) (RecursivePlan, error) {
	if seed == nil || step == nil || options.MaxIterations <= 0 || options.MaxRows <= 0 || options.Parallelism < 0 ||
		options.MaxRequests < 0 || options.MaxDuration < 0 {
		return nil, errors.New("omnisdk: recursive plan requires a seed, a step, positive iteration and row limits, " +
			"and nonnegative parallelism, request and duration limits")
	}
	if options.Parallelism == 0 {
		options.Parallelism = 16
	}
	return &recursivePlan{seed: seed, step: step, options: recursive.Options{
		MaxIterations: options.MaxIterations, MaxRows: options.MaxRows,
		MaxRequests: options.MaxRequests, MaxDuration: options.MaxDuration,
		PerRow: options.PerRow, Parallelism: options.Parallelism, DistinctKey: distinctKey,
	}}, nil
}

type recursivePlan struct {
	seed    Plan
	step    func(context.Context, []Row) (Plan, error)
	options recursive.Options
}

func (p *recursivePlan) Seed(ctx context.Context) (facade.RecursiveRows, error) {
	return p.seed.Open(clientOf(ctx))
}

func (p *recursivePlan) Step(ctx context.Context, input []Row) (facade.RecursiveRows, error) {
	plan, err := p.step(ctx, input)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, errors.New("omnisdk: recursive step returned a nil plan")
	}
	return plan.Open(clientOf(ctx))
}

func (p *recursivePlan) Open(call ClientContext) (Rows, error) {
	ctx, callErr := executionCall(call)
	if callErr != nil {
		return nil, callErr
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := p.start(ctx, false)
	return &recursiveOutput{Rows: &recursiveCursor{run: run, ctx: ctx}, run: run}, nil
}

type recursiveQuery struct {
	source      *recursivePlan
	main        Plan
	materialize bool
	rowsAhead   int
}

func (p *recursivePlan) WithQuery(options RecursiveQueryOptions, build func(Relation) (Plan, error)) (Plan, error) {
	if build == nil {
		return nil, errors.New("omnisdk: recursive query requires a main plan builder")
	}
	if options.RowsAhead == 0 {
		options.RowsAhead = 1
	}
	query := &recursiveQuery{source: p, materialize: options.Materialize, rowsAhead: options.RowsAhead}
	relation, err := NewRelation(options.Address, nil, options.Columns, func(ctx context.Context, _ map[string]any) (Rows, error) {
		run, _ := ctx.Value(query).(*recursiveRun)
		if run == nil {
			return nil, fmt.Errorf("omnisdk: recursive relation %s is outside its execution", options.Address)
		}
		if !query.materialize && !run.opened.CompareAndSwap(false, true) {
			return nil, fmt.Errorf("omnisdk: repeated scan of recursive relation %s requires materialization", options.Address)
		}
		return &recursiveCursor{run: run, ctx: ctx}, nil
	})
	if err != nil {
		return nil, err
	}
	query.main, err = build(relation)
	if err == nil && query.main == nil {
		err = errors.New("omnisdk: recursive query builder returned a nil plan")
	}
	return query, err
}

func (q *recursiveQuery) Open(call ClientContext) (Rows, error) {
	ctx, callErr := executionCall(call)
	if callErr != nil {
		return nil, callErr
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !q.materialize {
		ctx = buffer.WithAhead(ctx, q.rowsAhead, 0)
	}
	run := q.source.start(ctx, q.materialize)
	if q.materialize {
		<-run.done
		if run.err != nil {
			run.cancel(nil)
			return nil, run.err
		}
	}
	rows, err := q.main.Open(clientOf(context.WithValue(run.ctx, q, run)))
	if err != nil || rows == nil {
		if err == nil {
			err = errors.New("omnisdk: recursive main plan returned a nil cursor")
		}
		run.cancel(err)
		<-run.done
		return nil, errors.Join(err, run.err)
	}
	return &recursiveOutput{Rows: rows, run: run}, nil
}

type recursiveRun struct {
	ctx         context.Context
	cancel      context.CancelCauseFunc
	done        chan struct{}
	stream      chan Row
	discard     chan struct{}
	discardOnce sync.Once
	opened      atomic.Bool
	rows        []Row
	err         error
}

func (r *recursiveRun) discardOutput() {
	r.discardOnce.Do(func() { close(r.discard) })
}

func (p *recursivePlan) start(ctx context.Context, materialize bool) *recursiveRun {
	ctx, cancel := context.WithCancelCause(ctx)
	run := &recursiveRun{ctx: ctx, cancel: cancel, done: make(chan struct{}), discard: make(chan struct{})}
	if !materialize {
		run.stream = make(chan Row)
	}
	go func() {
		defer close(run.done)
		if run.stream != nil {
			defer close(run.stream)
		}
		run.err = recursive.Run(ctx, p, p.options, func(row Row) {
			if materialize {
				run.rows = append(run.rows, row)
				return
			}
			select {
			case run.stream <- row:
			case <-run.discard:
			case <-ctx.Done():
			}
		})
		if run.err != nil {
			cancel(run.err)
		}
	}()
	return run
}

type recursiveCursor struct {
	run     *recursiveRun
	ctx     context.Context
	index   int
	current Row
	err     error
	closed  bool
}

func (c *recursiveCursor) Next() bool {
	c.current = nil
	if c.closed {
		return false
	}
	if c.ctx.Err() != nil {
		c.err = context.Cause(c.ctx)
		return false
	}
	r := c.run
	if r.stream == nil {
		if c.index == len(r.rows) {
			return false
		}
		c.current = maps.Clone(r.rows[c.index])
		c.index++
		return true
	}
	select {
	case row, ok := <-r.stream:
		if ok {
			c.current = maps.Clone(row)
			return true
		}
		<-r.done
		c.err = r.err
	case <-c.ctx.Done():
		c.err = context.Cause(c.ctx)
	}
	return false
}

func (c *recursiveCursor) Row() Row   { return c.current }
func (c *recursiveCursor) Err() error { return c.err }
func (c *recursiveCursor) Close() error {
	c.closed = true
	c.current = nil
	if c.run.stream != nil {
		c.run.discardOutput()
	}
	return nil
}

type recursiveOutput struct {
	Rows
	run    *recursiveRun
	err    error
	closed bool
}

func (r *recursiveOutput) Next() bool {
	if r.closed {
		return false
	}
	if r.Rows.Next() {
		return true
	}
	r.run.discardOutput()
	if err := r.Rows.Err(); err != nil {
		r.run.cancel(err)
	}
	<-r.run.done
	r.err = errors.Join(r.Rows.Err(), r.run.err)
	return false
}
func (r *recursiveOutput) Err() error { return r.err }
func (r *recursiveOutput) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.run.cancel(nil)
	err := r.Rows.Close()
	<-r.run.done
	return err
}
