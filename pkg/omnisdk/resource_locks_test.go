package omnisdk

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/lease"
	"github.com/stackql-labs/omnisdk/internal/ledger"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

func TestResourceLocksReleaseAtLastConsumer(t *testing.T) {
	ctx := context.Background()
	g, err := NewGraph([]Node{NewMutationNode("key", "widgets", "insert", nil, nil, nil), NewMutationNode("vm", "widgets", "insert", nil, nil, nil), NewNode("verify", "widgets", nil)}, []Wiring{
		NewWiring("vm", []Inbound{NewInbound("key", "id", "key")}, "", ""),
		NewWiring("verify", []Inbound{NewInbound("vm", "id", "id")}, "", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]Managed{"key": NewManaged("key", []string{"key"}, "id", "id"), "vm": NewManaged("vm", []string{"vm"}, "id", "id")}
	locks := graphLocks(g, owners, "demo")
	root := t.TempDir()
	h, err := hold(ctx, root, "demo", "run", lease.Of(locks.keys()...))
	if err != nil {
		t.Fatal(err)
	}
	defer h.release()
	locks.h = h
	log, err := ledger.NewFile(filepath.Join(root, "ledger"))
	if err != nil {
		t.Fatal(err)
	}
	challenger := lease.NewLeaser(log, nil)
	if err := locks.complete(ctx, "key"); err != nil {
		t.Fatal(err)
	}
	if _, err := challenger.Acquire(ctx, "demo", lease.Of("demo/key"), "other", time.Minute); !errors.Is(err, facade.ErrLeaseHeld) {
		t.Fatal("key released before consumer:", err)
	}
	if err := locks.complete(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	key, err := challenger.Acquire(ctx, "demo", lease.Of("demo/key"), "key-writer", time.Minute)
	if err != nil {
		t.Fatal("key retained after its last consumer:", err)
	}
	defer key.Release(ctx)
	if _, err := challenger.Acquire(ctx, "demo", lease.Of("demo/vm"), "other", time.Minute); !errors.Is(err, facade.ErrLeaseHeld) {
		t.Fatal("vm released before verification:", err)
	}
	if err := locks.complete(ctx, "verify"); err != nil {
		t.Fatal(err)
	}
	other, err := challenger.Acquire(ctx, "demo", lease.Of("demo/vm"), "other", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release(ctx)
}

func TestManagedWritersSerializeWithinRun(t *testing.T) {
	run := &managedRun{}
	release, err := run.lockWriter(context.Background(), "vm")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := run.lockWriter(ctx, "vm"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("overlapping writer admitted:", err)
	}
	independent, err := run.lockWriter(context.Background(), "key")
	if err != nil {
		t.Fatal(err)
	}
	independent()
	release()
	release() // Close after exhaustion is harmless.
	next, err := run.lockWriter(context.Background(), "vm")
	if err != nil {
		t.Fatal(err)
	}
	next()
}

func TestLeaseRenewalAndLossCancelsRun(t *testing.T) {
	ctx := context.Background()
	log := ledger.NewMemory()
	leaser := lease.NewLeaser(log, nil)
	claim, err := leaser.Acquire(ctx, "demo", lease.Of("vm"), "run", 90*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	h := &held{lease: claim}
	h.maintain(ctx, 90*time.Millisecond)
	defer h.release()
	// Several renewal periods must pass without allowing another writer.
	time.Sleep(180 * time.Millisecond)
	if _, err := leaser.Acquire(ctx, "demo", lease.Of("vm"), "other", time.Minute); !errors.Is(err, facade.ErrLeaseHeld) {
		t.Fatal("heartbeat failed:", err)
	}
	// Simulate store-level loss of the claim. The next renewal must cancel work.
	deadline := time.Now().Add(time.Second)
	for {
		_, v, found, err := log.Get(ctx, "demo/.lease")
		if err != nil || !found {
			t.Fatalf("read lease before removal: found=%v, err=%v", found, err)
		}
		err = log.Forget(ctx, "demo/.lease", v)
		if err == nil {
			break
		}
		if !errors.Is(err, facade.ErrLedgerConflict) || time.Now().After(deadline) {
			t.Fatalf("remove lease: %v", err)
		}
	}
	select {
	case <-h.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("lost lease did not cancel run")
	}
}

func TestSharedLatchAcrossProcesses(t *testing.T) {
	root := os.Getenv("OMNI_TEST_LATCH_ROOT")
	child := root != ""
	if !child {
		root = t.TempDir()
	}
	f := NewClientContextFactory(ClientOptions{TrustedLocal: true, LatchRoot: filepath.Join(root, "locks")})
	b, err := LocalBinding()
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.NewCall(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, err := executionCall(c)
	if err != nil {
		t.Fatal(err)
	}
	h, err := hold(ctx, t.TempDir(), "demo", "writer", lease.Of("demo/key"))
	if child {
		if err == nil {
			h.release()
			t.Fatal("conflicting writer entered")
		}
		if !strings.Contains(err.Error(), "busy") {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer h.release()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSharedLatchAcrossProcesses$")
	cmd.Env = append(os.Environ(), "OMNI_TEST_LATCH_ROOT="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
