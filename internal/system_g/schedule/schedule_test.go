package schedule

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stackql-labs/omnisdk/internal/system_g/admit"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type node struct {
	name string
	deps []string
	run  func(ctx context.Context) error
}

func (n node) Name() string                { return n.name }
func (n node) DependsOn() []string         { return n.deps }
func (n node) Run(c context.Context) error { return n.run(c) }

func rec(order *[]string, mu *sync.Mutex, name string) func(context.Context) error {
	return func(context.Context) error {
		mu.Lock()
		*order = append(*order, name)
		mu.Unlock()
		return nil
	}
}

// start runs the nodes in the background; the channel delivers Run's result.
func start(ctx context.Context, nodes []Node, lim facade.Limiter) <-chan error {
	done := make(chan error, 1)
	go func() { done <- Run(ctx, nodes, lim) }()
	return done
}

// gate is a node's work: it records its start and holds until released or cancelled.
type gate struct {
	started         atomic.Bool
	release         chan struct{}
	holdAfterCancel chan struct{} // if set, a cancelled node keeps running until it is closed
}

func (g *gate) run(ctx context.Context) error {
	g.started.Store(true)
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		if g.holdAfterCancel != nil {
			<-g.holdAfterCancel
		}
		return ctx.Err()
	}
}

// gates are one gate per single-letter node name.
type gates struct {
	names string
	gate  map[string]*gate
}

func newGates(names string) gates {
	g := gates{names: names, gate: map[string]*gate{}}
	for _, r := range names {
		g.gate[string(r)] = &gate{release: make(chan struct{})}
	}
	return g
}

func (g gates) nodes(deps map[string][]string) []Node {
	var nodes []Node
	for _, r := range g.names {
		nodes = append(nodes, node{name: string(r), deps: deps[string(r)], run: g.gate[string(r)].run})
	}
	return nodes
}

func (g gates) startedNames() string {
	var names []string
	for name, gt := range g.gate {
		if gt.started.Load() {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, "")
}

func (g gates) started() int { return len(g.startedNames()) }

// releaseStarted lets the nodes running now finish, not those that start as slots free up.
func (g gates) releaseStarted() {
	var running []*gate
	for _, gt := range g.gate {
		if gt.started.Load() {
			running = append(running, gt)
		}
	}
	for _, gt := range running {
		closeOnce(gt.release)
	}
}

func (g gates) releaseAll() {
	for _, gt := range g.gate {
		closeOnce(gt.release)
	}
}

func closeOnce(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

// countingLimiter is a semaphore that counts the slots held, the most ever held, and the nodes queued.
type countingLimiter struct {
	lim               facade.Limiter
	held, max, queued atomic.Int32
}

func newCountingLimiter(n int) *countingLimiter { return &countingLimiter{lim: admit.NewSemaphore(n)} }

func (l *countingLimiter) Acquire(ctx context.Context) (facade.Token, error) {
	l.queued.Add(1)
	tok, err := l.lim.Acquire(ctx)
	l.queued.Add(-1)
	if err != nil {
		return nil, err
	}
	n := l.held.Add(1)
	for m := l.max.Load(); n > m && !l.max.CompareAndSwap(m, n); m = l.max.Load() {
	}
	return &countedToken{tok: tok, l: l}, nil
}

type countedToken struct {
	tok  facade.Token
	l    *countingLimiter
	once sync.Once
}

func (t *countedToken) Release() {
	t.once.Do(func() {
		t.l.held.Add(-1)
		t.tok.Release()
	})
}

// Dependencies are honoured: a node never runs before the nodes it depends on.
func TestRunRespectsDependencies(t *testing.T) {
	var mu sync.Mutex
	var order []string
	nodes := []Node{
		node{name: "A", run: rec(&order, &mu, "A")},
		node{name: "B", deps: []string{"A"}, run: rec(&order, &mu, "B")},
		node{name: "C", deps: []string{"B"}, run: rec(&order, &mu, "C")},
		node{name: "D", deps: []string{"A"}, run: rec(&order, &mu, "D")}, // diamond-ish: D also needs A
	}
	if err := Run(context.Background(), nodes, nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	pos := map[string]int{}
	for i, n := range order {
		pos[n] = i
	}
	if !(pos["A"] < pos["B"] && pos["B"] < pos["C"] && pos["A"] < pos["D"]) {
		t.Errorf("order %v violates dependencies", order)
	}
}

// Independent nodes run concurrently (optimistic).
func TestRunParallelIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates("abcdefghij")
		defer g.releaseAll()
		done := start(context.Background(), g.nodes(nil), nil)
		synctest.Wait()
		if got := g.started(); got != 10 {
			t.Fatalf("%d of 10 independent nodes running, want all", got)
		}
		g.releaseAll()
		if err := <-done; err != nil {
			t.Fatalf("run: %v", err)
		}
	})
}

// Admission gates concurrency: a semaphore of 2 caps parallel nodes at 2, and the rest wait for a slot.
func TestRunAdmissionGates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates("abcdefghijkl")
		defer g.releaseAll()
		lim := newCountingLimiter(2)
		done := start(context.Background(), g.nodes(nil), lim)
		synctest.Wait()
		if g.started() != 2 || lim.held.Load() != 2 || lim.queued.Load() != 10 {
			t.Fatalf("started=%d held=%d queued=%d, want 2 2 10", g.started(), lim.held.Load(), lim.queued.Load())
		}
		g.releaseStarted()
		synctest.Wait()
		if g.started() != 4 || lim.held.Load() != 2 || lim.queued.Load() != 8 {
			t.Fatalf("after two finish: started=%d held=%d queued=%d, want 4 2 8", g.started(), lim.held.Load(), lim.queued.Load())
		}
		g.releaseAll()
		if err := <-done; err != nil {
			t.Fatalf("run: %v", err)
		}
		if lim.max.Load() != 2 || lim.held.Load() != 0 {
			t.Errorf("max held=%d, held after run=%d, want 2 and 0", lim.max.Load(), lim.held.Load())
		}
	})
}

// A node starts only once every node it depends on has finished.
func TestRunPrerequisitesFinishBeforeANodeStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates("ABCD")
		defer g.releaseAll()
		done := start(context.Background(), g.nodes(map[string][]string{"B": {"A"}, "C": {"A"}, "D": {"B", "C"}}), nil)
		for _, step := range []struct {
			release, want string
		}{{"", "A"}, {"A", "ABC"}, {"B", "ABC"}, {"C", "ABCD"}} {
			if step.release != "" {
				closeOnce(g.gate[step.release].release)
			}
			synctest.Wait()
			if got := g.startedNames(); got != step.want {
				t.Fatalf("after releasing %q started %q, want %q", step.release, got, step.want)
			}
		}
		g.releaseAll()
		if err := <-done; err != nil {
			t.Fatalf("run: %v", err)
		}
	})
}

// Every node runs and finishes exactly once, and Run returns only after the last has finished.
func TestRunFinishesEachNodeOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deps := map[string][]string{"d": {"a", "b"}, "e": {"b", "c"}, "f": {"c", "a"}, "g": {"d", "e"}, "h": {"e", "f"}, "i": {"f", "d"}}
		var runs [9]atomic.Int32
		var finished atomic.Int32
		var nodes []Node
		for i := range runs {
			name := string(rune('a' + i))
			nodes = append(nodes, node{name: name, deps: deps[name], run: func(context.Context) error {
				runs[i].Add(1)
				finished.Add(1)
				return nil
			}})
		}
		if err := Run(context.Background(), nodes, newCountingLimiter(2)); err != nil {
			t.Fatalf("run: %v", err)
		}
		for i := range runs {
			if n := runs[i].Load(); n != 1 {
				t.Errorf("node %c ran %d times, want 1", 'a'+i, n)
			}
		}
		if finished.Load() != int32(len(runs)) {
			t.Errorf("run returned with %d of %d nodes finished", finished.Load(), len(runs))
		}
	})
}

// After the first error nothing new starts, and running nodes are cancelled and waited for.
func TestRunStopsAfterTheFirstErrorAndWaitsForRunningNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		fail := make(chan struct{})
		letGo := make(chan struct{})
		defer closeOnce(fail)
		defer closeOnce(letGo)
		var slowCancelled, dependentRan atomic.Bool
		nodes := []Node{
			node{name: "fail", run: func(context.Context) error { <-fail; return boom }},
			node{name: "slow", run: func(ctx context.Context) error {
				<-ctx.Done()
				slowCancelled.Store(true)
				<-letGo
				return ctx.Err()
			}},
			node{name: "late", run: func(ctx context.Context) error { <-ctx.Done(); return nil }}, // succeeds after the error
			node{name: "afterFail", deps: []string{"fail"}, run: func(context.Context) error { dependentRan.Store(true); return nil }},
			node{name: "afterSlow", deps: []string{"slow"}, run: func(context.Context) error { dependentRan.Store(true); return nil }},
			node{name: "afterLate", deps: []string{"late"}, run: func(context.Context) error { dependentRan.Store(true); return nil }},
		}
		done := start(context.Background(), nodes, nil)
		synctest.Wait()
		close(fail)
		synctest.Wait()
		if !slowCancelled.Load() {
			t.Fatal("the running node was not cancelled by the first error")
		}
		select {
		case err := <-done:
			t.Fatalf("run returned %v while a cancelled node was still running", err)
		default:
		}
		close(letGo)
		if err := <-done; !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		if dependentRan.Load() {
			t.Error("a node started after the first error")
		}
	})
}

// A node that panics fails the run like any other error: the rest are cancelled and the slot freed.
func TestRunTurnsANodePanicIntoItsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates("AB")
		defer g.releaseAll()
		var dependentRan atomic.Bool
		nodes := append(g.nodes(nil),
			node{name: "bad", run: func(context.Context) error { panic("oops") }},
			node{name: "after", deps: []string{"bad"}, run: func(context.Context) error { dependentRan.Store(true); return nil }})
		lim := newCountingLimiter(3)
		err := Run(context.Background(), nodes, lim)
		if err == nil || !strings.Contains(err.Error(), `node "bad" panicked: oops`) {
			t.Fatalf("err = %v, want the panic as the error", err)
		}
		if dependentRan.Load() || lim.held.Load() != 0 {
			t.Errorf("dependent ran=%v, slots held=%d, want false and 0", dependentRan.Load(), lim.held.Load())
		}
	})
}

// Cancelling the run while a node waits for a slot, runs, or waits on a prerequisite stops it,
// and every slot is released.
func TestRunCancellationReleasesEverySlot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deps    map[string][]string
		slots   int
		started int // the nodes running when the run is cancelled
	}{
		{name: "queued on the limiter", slots: 1, started: 1},
		{name: "running", slots: 2, started: 2},
		{name: "blocked on a prerequisite", deps: map[string][]string{"B": {"A"}}, slots: 2, started: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				g := newGates("AB")
				defer g.releaseAll()
				hold := make(chan struct{})
				defer closeOnce(hold)
				for _, gt := range g.gate {
					gt.holdAfterCancel = hold
				}
				lim := newCountingLimiter(tc.slots)
				done := start(ctx, g.nodes(tc.deps), lim)
				synctest.Wait()
				if g.started() != tc.started {
					t.Fatalf("%d nodes started before the cancel, want %d", g.started(), tc.started)
				}
				cancel()
				synctest.Wait()
				if lim.queued.Load() != 0 {
					t.Fatalf("%d nodes still queued on the limiter after the cancel", lim.queued.Load())
				}
				select {
				case err := <-done:
					t.Fatalf("run returned %v while a cancelled node was still running", err)
				default:
				}
				close(hold)
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
				if g.started() != tc.started {
					t.Errorf("%d nodes started, want only the %d running at the cancel", g.started(), tc.started)
				}
				if lim.held.Load() != 0 {
					t.Errorf("%d slots still held after the run", lim.held.Load())
				}
			})
		})
	}
}

// A node error propagates, and dependents of the failed node do not run.
func TestRunPropagatesError(t *testing.T) {
	boom := errors.New("boom")
	var ranC int32
	nodes := []Node{
		node{name: "A", run: func(context.Context) error { return boom }},
		node{name: "C", deps: []string{"A"}, run: func(context.Context) error { atomic.AddInt32(&ranC, 1); return nil }},
	}
	if err := Run(context.Background(), nodes, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if atomic.LoadInt32(&ranC) != 0 {
		t.Error("dependent of a failed node must not run")
	}
}

func TestRunRejectsCycle(t *testing.T) {
	nodes := []Node{
		node{name: "A", deps: []string{"B"}, run: func(context.Context) error { return nil }},
		node{name: "B", deps: []string{"A"}, run: func(context.Context) error { return nil }},
	}
	if err := Run(context.Background(), nodes, nil); err == nil {
		t.Error("a dependency cycle must be rejected")
	}
}

func TestRunRejectsUnknownDep(t *testing.T) {
	nodes := []Node{node{name: "A", deps: []string{"ghost"}, run: func(context.Context) error { return nil }}}
	if err := Run(context.Background(), nodes, nil); err == nil {
		t.Error("an unknown dependency must be rejected")
	}
}

// sub is an operator NewMulti drives: it counts opens and closes, keeps the admissions it was
// opened under, and holds until released (ending with err) or cancelled.
type sub struct {
	opened, closed  atomic.Int32
	cancelled       atomic.Bool
	release         chan struct{}
	holdAfterCancel chan struct{} // if set, a cancelled sub keeps running until it is closed
	err             error
	panics          bool
	mu              sync.Mutex
	admissions      facade.Admissions
}

func newSub(err error) *sub { return &sub{release: make(chan struct{}), err: err} }

func (s *sub) Open(ctx context.Context) facade.Records {
	s.opened.Add(1)
	s.mu.Lock()
	s.admissions = admit.From(ctx)
	s.mu.Unlock()
	return &subRecords{s: s}
}

type subRecords struct {
	s   *sub
	err error
}

func (r *subRecords) Next(ctx context.Context) bool {
	if r.s.panics {
		panic("sub boom")
	}
	select {
	case <-r.s.release:
		r.err = r.s.err
	case <-ctx.Done():
		r.s.cancelled.Store(true)
		if r.s.holdAfterCancel != nil {
			<-r.s.holdAfterCancel
		}
		r.err = ctx.Err()
	}
	return false
}

func (r *subRecords) Record() facade.Record { return nil }
func (r *subRecords) Err() error            { return r.err }
func (r *subRecords) Close() error          { r.s.closed.Add(1); return nil }

// drain reads rs to its end in the background; the channel delivers its terminal error.
func drain(rs facade.Records) <-chan error {
	done := make(chan error, 1)
	go func() {
		for rs.Next(context.Background()) {
		}
		done <- rs.Err()
	}()
	return done
}

func assertPending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("finished with %v while a sub was still running", err)
	default:
	}
}

// Every sub runs at once, once, under its own admissions or else the run's, and is closed.
func TestMultiDrivesEverySubOnceUnderItsOwnAdmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run, own0, own2 := admit.PerScope(4), admit.PerScope(1), admit.PerScope(2)
		subs := []*sub{newSub(nil), newSub(nil), newSub(nil)}
		defer func() {
			for _, s := range subs {
				closeOnce(s.release)
			}
		}()
		done := drain(NewMulti([]Sub{{Op: subs[0], Admissions: own0}, {Op: subs[1]}, {Op: subs[2], Admissions: own2}}).
			Open(admit.WithAdmissions(context.Background(), run)))
		synctest.Wait()
		for i, want := range []facade.Admissions{own0, run, own2} {
			if subs[i].opened.Load() != 1 || subs[i].admissions != want {
				t.Fatalf("sub %d opened %d times under %v, want once under %v", i, subs[i].opened.Load(), subs[i].admissions, want)
			}
		}
		assertPending(t, done)
		for _, s := range subs {
			close(s.release)
		}
		if err := <-done; err != nil {
			t.Fatalf("multi: %v", err)
		}
		for i, s := range subs {
			if s.opened.Load() != 1 || s.closed.Load() != 1 {
				t.Errorf("sub %d opened %d and closed %d times, want once each", i, s.opened.Load(), s.closed.Load())
			}
		}
	})
}

// The first sub error is the result: the other subs are cancelled and waited for.
func TestMultiCancelsTheOtherSubsOnTheFirstError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		first, second := newSub(boom), newSub(nil)
		second.holdAfterCancel = make(chan struct{})
		defer closeOnce(first.release)
		defer closeOnce(second.holdAfterCancel)
		done := drain(NewMulti([]Sub{{Op: first}, {Op: second}}).Open(context.Background()))
		synctest.Wait()
		close(first.release)
		synctest.Wait()
		if !second.cancelled.Load() {
			t.Fatal("the other sub was not cancelled by the first error")
		}
		assertPending(t, done)
		close(second.holdAfterCancel)
		if err := <-done; !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the first error", err)
		}
		if first.closed.Load() != 1 || second.closed.Load() != 1 {
			t.Errorf("closed %d and %d times, want once each", first.closed.Load(), second.closed.Load())
		}
	})
}

// A sub that panics fails the run like any other error, and is closed.
func TestMultiTurnsASubPanicIntoItsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bad, other := newSub(nil), newSub(nil)
		bad.panics = true
		defer closeOnce(other.release)
		err := <-drain(NewMulti([]Sub{{Op: bad}, {Op: other}}).Open(context.Background()))
		if err == nil || !strings.Contains(err.Error(), "sub panicked: sub boom") {
			t.Fatalf("err = %v, want the panic as the error", err)
		}
		if !other.cancelled.Load() || bad.closed.Load() != 1 || other.closed.Load() != 1 {
			t.Errorf("other cancelled=%v, closed %d and %d times, want cancelled and once each", other.cancelled.Load(), bad.closed.Load(), other.closed.Load())
		}
	})
}

// Cancelling the run stops every sub, closes it, and ends the result with the cancellation.
func TestMultiCancellationStopsEverySub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		subs := []*sub{newSub(nil), newSub(nil)}
		defer func() {
			for _, s := range subs {
				closeOnce(s.release)
			}
		}()
		done := drain(NewMulti([]Sub{{Op: subs[0]}, {Op: subs[1]}}).Open(ctx))
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		for i, s := range subs {
			if s.closed.Load() != 1 {
				t.Errorf("sub %d closed %d times, want once", i, s.closed.Load())
			}
		}
	})
}
