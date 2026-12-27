package omnisdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stackql-labs/omnisdk/internal/journal"
	"github.com/stackql-labs/omnisdk/internal/lease"
	"github.com/stackql-labs/omnisdk/internal/ledger"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// Exit without any deferred cleanup, in a child running against its own files.
const abruptExit = 73

type exitLedger struct {
	facade.Ledger
	stage string
}

func (l exitLedger) Begin(ctx context.Context, k facade.LedgerKey, plan []byte, v facade.LedgerVersion) error {
	err := l.Ledger.Begin(ctx, k, plan, v)
	if err == nil && l.stage == "intent" {
		os.Exit(abruptExit)
	}
	return err
}
func (l exitLedger) Resolve(ctx context.Context, k facade.LedgerKey, id, about []byte, v facade.LedgerVersion) error {
	if l.stage == "mutation" {
		os.Exit(abruptExit)
	}
	err := l.Ledger.Resolve(ctx, k, id, about, v)
	if err == nil && l.stage == "commit" {
		os.Exit(abruptExit)
	}
	return err
}

type exitJournal struct{ facade.Journal }

func (j exitJournal) AppendAbout(ctx context.Context, key facade.LedgerKey, exchange string, form facade.FormClass, prior, about []byte) (int, error) {
	n, err := j.Journal.AppendAbout(ctx, key, exchange, form, prior, about)
	if err == nil {
		os.Exit(abruptExit)
	}
	return n, err
}

func TestProcessCrashDurability(t *testing.T) {
	if root := os.Getenv("OMNI_CRASH_TEST_DIRECTORY"); root != "" {
		crashDuringWrite(t, root, os.Getenv("OMNI_CRASH_TEST_PHASE"))
		t.Fatal("child missed crash boundary")
	}
	for _, stage := range []string{"intent", "journal", "mutation", "commit", "compensation"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcessCrashDurability$")
			child.Env = append(os.Environ(), "OMNI_CRASH_TEST_DIRECTORY="+root, "OMNI_CRASH_TEST_PHASE="+stage)
			out, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != abruptExit {
				t.Fatalf("unexpected exit: %v %s", err, out)
			}
			disk, err := ledger.NewFile(filepath.Join(root, "ledger"))
			if err != nil {
				t.Fatal(err)
			}
			entry, _, ok, err := disk.Get(t.Context(), "iac/vm")
			if err != nil || !ok {
				t.Fatal("missing intent", err)
			}
			if stage == "commit" {
				if entry.Phase() != facade.LedgerLive || string(entry.Identity()) != "remote-1" {
					t.Fatal("lost commit")
				}
			} else if entry.Phase() != facade.LedgerPending {
				t.Fatal("expected unresolved intent", entry.Phase())
			}
			js, err := journal.NewFiles(filepath.Join(root, "journal"))
			if err != nil {
				t.Fatal(err)
			}
			j, err := js.Create(t.Context(), "restart")
			if err != nil {
				t.Fatal(err)
			}
			run := &managedRun{name: "iac", ledger: disk, journal: j}
			calls := runCrashMutation(t.Context(), run)
			if calls != 0 {
				t.Fatal("blind replay after restart")
			}
		})
	}
}
func runCrashMutation(ctx context.Context, run *managedRun) int {
	calls := 0
	d := durable{run: run, resource: NewManaged("vm", []string{"create"}, "id", "id")}
	rows := d.open(ctx, effectOp{inner: countedEffect{calls: &calls}, bound: map[string]any{"name": "demo"}, e: effect{verb: "insert", alias: "create", exchange: "widgets.insert"}})
	for rows.Next(ctx) {
	}
	rows.Close()
	return calls
}
func crashDuringWrite(t *testing.T, root, stage string) {
	ctx, setupErr := executionCall(testClient(t.Context()))
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	h, err := hold(ctx, root, "iac", "forward", lease.Of("iac/vm"))
	if err != nil {
		t.Fatal(err)
	}
	run := &managedRun{name: "iac", ledger: exitLedger{h.log, stage}, journal: h.journal, held: h}
	if stage == "journal" {
		run.journal = exitJournal{h.journal}
	}
	if stage != "compensation" {
		runCrashMutation(ctx, run)
		return
	}
	if err = h.log.Begin(ctx, "iac/vm", []byte("{}"), facade.LedgerVersionNone); err != nil {
		t.Fatal(err)
	}
	_, v, _, err := h.log.Get(ctx, "iac/vm")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.log.Resolve(ctx, "iac/vm", []byte("w-1"), nil, v); err != nil {
		t.Fatal(err)
	}
	_, v, _, err = h.log.Get(ctx, "iac/vm")
	if err != nil {
		t.Fatal(err)
	}
	run.applied = []appliedEffect{{key: "iac/vm", resource: NewManaged("vm", []string{"create"}, "id", "id"), address: "stackql_unstable_widgets.things.widgets", verb: "insert", identity: "w-1", version: v}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			os.Exit(abruptExit)
		}
		w.WriteHeader(400)
	}))
	defer server.Close()
	plan := &convergeGraphPlan{registry: "testdata/authreg", args: Args{Endpoint: server.URL}}
	_, left := plan.compensate(h.ctx, run)
	t.Fatalf("compensation did not reach server %v", left)
}
