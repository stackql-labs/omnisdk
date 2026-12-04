package facade

import "context"

// RecursiveRows transfers a forward cursor to the recursive executor. Cursor
// operations must honor the context supplied when opening it.
type RecursiveRows interface {
	Next() bool
	Row() map[string]any
	Err() error
	Close() error
}

// RecursiveSource evaluates the seed and successive frozen frontiers. A step
// receives either the whole frontier or one row when partitioning is enabled.
type RecursiveSource interface {
	Seed(context.Context) (RecursiveRows, error)
	Step(context.Context, []map[string]any) (RecursiveRows, error)
}
