package omnisdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/recursive"
)

// RecursiveOptions bounds one evaluation. MaxRows counts candidate rows,
// including duplicates. MaxIterations counts evaluations of the recursive term.
type RecursiveOptions struct {
	MaxIterations int `json:"max_iterations" yaml:"max_iterations"`
	MaxRows       int `json:"max_rows" yaml:"max_rows"`
	// PerRow lets Omni partition each frontier into independent single-row
	// inputs. Enable only when the term distributes over UNION ALL partitions.
	PerRow      bool `json:"per_row,omitempty" yaml:"per_row,omitempty"`
	Parallelism int  `json:"parallelism,omitempty" yaml:"parallelism,omitempty"`
}

// RecursiveQueryOptions describe how the main query consumes the recursion.
type RecursiveQueryOptions struct {
	Address string                `json:"address" yaml:"address"`
	Columns map[string]ColumnType `json:"columns" yaml:"columns"`
	// AllowIndependentWork permits the main plan to start during recursion.
	// The host must establish that it is safe for the two plans to overlap.
	AllowIndependentWork bool `json:"allow_independent_work,omitempty" yaml:"allow_independent_work,omitempty"`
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
	if seed == nil || step == nil || options.MaxIterations <= 0 || options.MaxRows <= 0 || options.Parallelism < 0 {
		return nil, errors.New("omnisdk: recursive plan requires a seed, a step, positive iteration and row limits, and nonnegative parallelism")
	}
	if options.Parallelism == 0 {
		options.Parallelism = 16
	}
	return &recursivePlan{seed: seed, step: step, options: recursive.Options{
		MaxIterations: options.MaxIterations, MaxRows: options.MaxRows,
		PerRow: options.PerRow, Parallelism: options.Parallelism, DistinctKey: distinctKey,
	}}, nil
}

type recursivePlan struct {
	seed    Plan
	step    func(context.Context, []Row) (Plan, error)
	options recursive.Options
}

func (p *recursivePlan) Seed(ctx context.Context) (facade.RecursiveRows, error) {
	return p.seed.Open(ctx)
}

func (p *recursivePlan) Step(ctx context.Context, input []Row) (facade.RecursiveRows, error) {
	plan, err := p.step(ctx, input)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, errors.New("omnisdk: recursive step returned a nil plan")
	}
	return plan.Open(ctx)
}

func (p *recursivePlan) Open(ctx context.Context) (Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := p.start(ctx)
	return &recursiveOutput{Rows: run.cursor(ctx), run: run}, nil
}

type recursiveQuery struct {
	source  *recursivePlan
	main    Plan
	overlap bool
}

func (p *recursivePlan) WithQuery(options RecursiveQueryOptions, build func(Relation) (Plan, error)) (Plan, error) {
	if build == nil {
		return nil, errors.New("omnisdk: recursive query requires a main plan builder")
	}
	query := &recursiveQuery{source: p, overlap: options.AllowIndependentWork}
	relation, err := NewRelation(options.Address, nil, options.Columns, func(ctx context.Context, _ map[string]any) (Rows, error) {
		run, _ := ctx.Value(query).(*recursiveRun)
		if run == nil {
			return nil, fmt.Errorf("omnisdk: recursive relation %s is outside its execution", options.Address)
		}
		return run.cursor(ctx), nil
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

func (q *recursiveQuery) Open(ctx context.Context) (Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := q.source.start(ctx)
	if !q.overlap {
		<-run.done
		if run.err != nil {
			run.cancel(nil)
			return nil, run.err
		}
	}
	rows, err := q.main.Open(context.WithValue(run.ctx, q, run))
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
	ctx     context.Context
	cancel  context.CancelCauseFunc
	done    chan struct{}
	ready   *sync.Cond
	rows    []Row
	stopped bool
	err     error
}

func (p *recursivePlan) start(ctx context.Context) *recursiveRun {
	ctx, cancel := context.WithCancelCause(ctx)
	run := &recursiveRun{ctx: ctx, cancel: cancel, done: make(chan struct{}), ready: sync.NewCond(&sync.Mutex{})}
	go func() {
		defer close(run.done)
		err := recursive.Run(ctx, p, p.options, func(row Row) {
			run.ready.L.Lock()
			run.rows = append(run.rows, row)
			run.ready.Broadcast()
			run.ready.L.Unlock()
		})
		run.ready.L.Lock()
		run.stopped, run.err = true, err
		run.ready.Broadcast()
		run.ready.L.Unlock()
		if err != nil {
			cancel(err)
		}
	}()
	return run
}

func (r *recursiveRun) cursor(ctx context.Context) Rows {
	cursor := &recursiveCursor{run: r, ctx: ctx}
	cursor.stop = context.AfterFunc(ctx, func() {
		r.ready.L.Lock()
		r.ready.Broadcast()
		r.ready.L.Unlock()
	})
	return cursor
}

type recursiveCursor struct {
	run     *recursiveRun
	ctx     context.Context
	stop    func() bool
	index   int
	current Row
	err     error
	closed  bool
}

func (c *recursiveCursor) Next() bool {
	if c.closed {
		return false
	}
	r := c.run
	r.ready.L.Lock()
	defer r.ready.L.Unlock()
	for c.index == len(r.rows) && !r.stopped && c.ctx.Err() == nil {
		r.ready.Wait()
	}
	if c.ctx.Err() != nil {
		c.err = context.Cause(c.ctx)
		return false
	}
	if c.index == len(r.rows) {
		c.err = r.err
		return false
	}
	c.current = maps.Clone(r.rows[c.index])
	c.index++
	return true
}

func (c *recursiveCursor) Row() Row   { return c.current }
func (c *recursiveCursor) Err() error { return c.err }
func (c *recursiveCursor) Close() error {
	c.closed = true
	c.stop()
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
