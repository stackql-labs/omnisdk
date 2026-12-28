package omnisdk

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

var ErrClientLimit = errors.New("omnisdk: client resource limit exceeded")

type bucket struct {
	worker                     bool
	kind, tenant, issuer, name string
}
type waiter struct {
	c     *clientCall
	ctx   context.Context
	d     Demand
	keys  map[bucket]int
	ready chan struct{}
	err   error

	once sync.Once
}

func (w *waiter) Release() {
	w.once.Do(func() {
		f := w.c.f
		f.mu.Lock()
		for k := range w.keys {
			f.active[k]--
			if f.active[k] == 0 {
				delete(f.active, k)
			}
		}
		f.bytes -= w.d.Bytes
		f.schedule()
		f.mu.Unlock()
		w.c.held.Done()
	})
}

// schedule admits the oldest eligible waiter, skipping saturated domains.
// No partial allocation is held while a request waits.
func (f *factory) schedule() {
	l := f.options.Limits
	pending := f.waiting[:0]
	for _, w := range f.waiting {
		w.err = w.c.Err()
		if w.err == nil {
			w.err = w.ctx.Err()
		}
		if w.err == nil && w.d.Attempt && l.Requests > 0 && w.c.requests >= l.Requests {
			w.err = ErrClientLimit
		}
		if w.err == nil {
			blocked := w.d.Bytes > ^uint64(0)-f.bytes || l.Bytes > 0 && w.d.Bytes > l.Bytes-f.bytes
			if blocked && w.d.Retained {
				w.err = ErrClientLimit
				close(w.ready)
				continue
			}
			for k, n := range w.keys {
				if n > 0 && f.active[k] >= n {
					blocked = true
					break
				}
			}
			if blocked {
				pending = append(pending, w)
				continue
			}
			for k := range w.keys {
				f.active[k]++
			}
			f.bytes += w.d.Bytes
			if w.d.Attempt {
				w.c.requests++
			}
			w.c.held.Add(1)

		}
		close(w.ready)
	}
	clear(f.waiting[len(pending):])
	f.waiting = pending
}
func (c *clientCall) Acquire(ctx context.Context, d Demand) (Reservation, error) {
	if err := c.Check(ctx, c.s); err != nil {
		return nil, err
	}
	f, s := c.f, c.s
	l := f.options.Limits
	if l.Bytes > 0 && d.Bytes > l.Bytes {
		return nil, ErrClientLimit
	}
	w := &waiter{c: c, ctx: ctx, d: d, ready: make(chan struct{}), keys: map[bucket]int{
		{worker: d.Worker, kind: "host"}:                                                           l.Host,
		{worker: d.Worker, kind: "tenant", tenant: s.tenant}:                                       l.Tenant,
		{worker: d.Worker, kind: "principal", tenant: s.tenant, issuer: s.issuer, name: s.subject}: l.Principal,
	}}
	if d.Retained {
		if d.Worker || d.Attempt || d.Provider != "" || d.Bytes == 0 {
			return nil, ErrClientLimit
		}
		w.keys = nil
	}
	if d.Provider != "" {
		w.keys[bucket{worker: d.Worker, kind: "provider", name: d.Provider}] = l.Provider
	}
	f.mu.Lock()
	f.waiting = append(f.waiting, w)
	f.schedule()
	if l.Queue > 0 && len(f.waiting) > l.Queue {
		f.waiting[len(f.waiting)-1] = nil
		f.waiting = f.waiting[:len(f.waiting)-1]
		f.mu.Unlock()
		return nil, ErrClientLimit
	}
	f.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-c.Done():
	case <-w.ready:
	}
	select {
	case <-w.ready:
	default:
		f.mu.Lock()
		f.schedule()
		f.mu.Unlock()
		<-w.ready
	}
	if w.err != nil {
		return nil, w.err
	}
	if err := c.Check(ctx, s); err != nil {
		w.Release()
		return nil, err
	}
	return w, nil
}

type callKey struct{}
type scopedChild struct {
	ClientContext
	child context.Context
}

func (c scopedChild) Deadline() (time.Time, bool) { return c.child.Deadline() }
func (c scopedChild) Done() <-chan struct{}       { return c.child.Done() }
func (c scopedChild) Err() error                  { return c.child.Err() }
func (c scopedChild) Value(k any) any             { return c.child.Value(k) }
func clientOf(ctx context.Context) ClientContext {
	if c, ok := ctx.(ClientContext); ok {
		return c
	}
	if c, ok := ctx.Value(callKey{}).(ClientContext); ok {
		return scopedChild{c, ctx}
	}
	return nil
}

type callGate struct{ c ClientContext }

func (g callGate) Attempt(ctx context.Context, domain string) (facade.Token, error) {
	if err := validateCall(g.c); err != nil {
		return nil, err
	}
	return g.c.Acquire(ctx, Demand{Provider: domain, Attempt: true})
}
func executionCall(c ClientContext) (context.Context, error) {
	if err := validateCall(c); err != nil {
		return nil, err
	}
	ctx := context.WithValue(c, callKey{}, c)
	if a := c.Policies().IAM().Caller(); a != nil {
		if !facade.AccessEnabled(ctx) {
			ctx = a.Context(ctx)
		}
		if principal := facade.AccessPrincipal(ctx); principal == nil || principal.ID() != c.Scope().EffectivePrincipal() {
			return nil, facade.ErrAccessDenied
		}
	}
	ctx = requestpolicy.RequireDestinations(ctx, c.Policies().Disclosure().Destinations())
	return facade.WithAttemptGate(ctx, callGate{c}), nil
}

type workerLimiter struct {
	local facade.Limiter
	c     ClientContext
	limit int
}

func (w workerLimiter) Capacity() int { return w.limit }
func (w workerLimiter) Acquire(ctx context.Context) (facade.Token, error) {
	t, err := w.local.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	shared, err := w.c.Acquire(ctx, Demand{Worker: true})
	if err != nil {
		t.Release()
		return nil, err
	}
	return joinedToken{t, shared}, nil
}
func limitWorkers(ctx context.Context, local facade.Limiter, n int) facade.Limiter {
	if c := clientOf(ctx); c != nil {
		return workerLimiter{local, c, n}
	}
	return local
}
