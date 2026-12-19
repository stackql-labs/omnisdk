// Package recursive evaluates bounded recursive frontiers.
package recursive

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type Options struct {
	MaxIterations, MaxRows, Parallelism, MaxRequests int
	MaxDuration                                      time.Duration
	PerRow                                           bool
	DistinctKey                                      func(map[string]any) (string, error)
}

// Run publishes admitted rows as they arrive. A new iteration starts after all
// partitions of the preceding frontier have terminated successfully.
func Run(parent context.Context, source facade.RecursiveSource, options Options, publish func(map[string]any)) (err error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	if options.MaxDuration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, options.MaxDuration,
			fmt.Errorf("omnisdk: recursive duration limit %s exceeded", options.MaxDuration))
		defer stop()
	}
	if options.MaxRequests > 0 {
		var requests atomic.Int64
		ctx = facade.WithRequestCount(ctx, func() error {
			if requests.Add(1) <= int64(options.MaxRequests) {
				return nil
			}
			limit := fmt.Errorf("omnisdk: recursive request limit %d exceeded", options.MaxRequests)
			cancel(limit)
			return limit
		})
	}
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() != nil {
			err = context.Cause(ctx) // a budget, not the caller, ended the run
		}
	}()
	seen := map[string]struct{}{}
	examined := 0
	var frontier []map[string]any
	accept := func(row map[string]any) error {
		if examined == options.MaxRows {
			return fmt.Errorf("omnisdk: recursive row limit %d exceeded", options.MaxRows)
		}
		examined++
		if options.DistinctKey != nil {
			key, err := options.DistinctKey(maps.Clone(row))
			if err != nil {
				return err
			}
			if _, duplicate := seen[key]; duplicate {
				return nil
			}
			seen[key] = struct{}{}
		}
		frontier = append(frontier, row)
		publish(row)
		return nil
	}
	seed, err := source.Seed(ctx)
	if err != nil {
		return err
	}
	if err := drain(ctx, seed, accept); err != nil {
		return err
	}
	for iteration := 0; len(frontier) > 0; iteration++ {
		if iteration == options.MaxIterations {
			return fmt.Errorf("omnisdk: recursive iteration limit %d exceeded", options.MaxIterations)
		}
		prior := frontier
		frontier = nil
		if err := step(ctx, source, options, prior, accept); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func drain(ctx context.Context, rows facade.RecursiveRows, accept func(map[string]any) error) (err error) {
	if rows == nil {
		return errors.New("omnisdk: recursive term returned a nil cursor")
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for ctx.Err() == nil && rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := accept(maps.Clone(rows.Row())); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), ctx.Err())
}

func step(ctx context.Context, source facade.RecursiveSource, options Options,
	frontier []map[string]any, accept func(map[string]any) error) error {
	if !options.PerRow {
		input := make([]map[string]any, len(frontier))
		for i, row := range frontier {
			input[i] = maps.Clone(row)
		}
		rows, err := source.Step(ctx, input)
		if err != nil {
			return err
		}
		return drain(ctx, rows, accept)
	}

	workers, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	data := make(chan map[string]any)
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(options.Parallelism, len(frontier)) {
		group.Go(func() {
			for workers.Err() == nil {
				index := int(next.Add(1) - 1)
				if index >= len(frontier) {
					return
				}
				rows, err := source.Step(workers, []map[string]any{maps.Clone(frontier[index])})
				if err == nil {
					err = drain(workers, rows, func(row map[string]any) error {
						select {
						case data <- row:
							return nil
						case <-workers.Done():
							return workers.Err()
						}
					})
				}
				if err != nil {
					stop(err)
				}
			}
		})
	}
	go func() {
		group.Wait()
		close(data)
	}()
	for row := range data {
		if workers.Err() == nil {
			if err := accept(row); err != nil {
				stop(err)
			}
		}
	}
	return context.Cause(workers)
}
