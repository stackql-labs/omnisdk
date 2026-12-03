package omnisdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

func (p *desiredPlan) authorize(ctx context.Context) (context.Context, error) {
	resource := "collection/" + p.name
	permissions := []facade.Permission{{Resource: resource, Action: "converge"}}
	if p.args.IACPrune {
		permissions = append(permissions, facade.Permission{Resource: resource, Action: "destroy"})
	}
	return authorizeExecution(ctx, p.args, permissions...)
}

// pruneChanges selects only confirmed resources in this collection's ledger.
func (p *desiredPlan) pruneChanges(ctx context.Context, log facade.Ledger) ([]ResourceChange, error) {
	if !p.args.IACPrune {
		return nil, nil
	}
	entries, err := log.List(ctx, p.name+"/")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var changes []ResourceChange
	omitted := make(map[string]bool)
	destroy := destroyPlan{state: p.state}
	for _, entry := range entries {
		key := strings.TrimPrefix(string(entry.Key()), p.name+"/")
		if strings.HasPrefix(key, ".") || p.targets[key] != nil {
			continue
		}
		current, version, err := previewLedgerEntry(ctx, log, entry.Key())
		if err != nil {
			return nil, err
		}
		if current == nil || current.Phase() != facade.LedgerLive || len(current.Identity()) == 0 {
			return nil, fmt.Errorf("omnisdk: cannot prune %s without a confirmed identity", entry.Key())
		}
		metadata, err := destroy.aboutOf(ctx, current)
		if err != nil {
			return nil, err
		}
		var about aboutRecord
		if json.Unmarshal(metadata, &about) != nil || about.Address == "" {
			return nil, fmt.Errorf("omnisdk: cannot prune %s without addressing metadata", entry.Key())
		}
		change := ResourceChange{Key: key, Action: "delete", Reason: "Omitted from desired state", Precondition: version}
		for _, dependency := range about.DependsOn {
			change.DependsOn = append(change.DependsOn, strings.TrimPrefix(dependency, p.name+"/"))
		}
		slices.Sort(change.DependsOn)
		change.DependsOn = slices.Compact(change.DependsOn)
		omitted[key] = true
		changes = append(changes, change)
	}
	for _, resource := range p.resources {
		for _, dependency := range resource.Inbound() {
			if omitted[dependency.From] {
				return nil, fmt.Errorf("omnisdk: cannot prune %s: retained resource %s depends on it", dependency.From, resource.Key())
			}
		}
	}
	slices.SortFunc(changes, func(a, b ResourceChange) int { return strings.Compare(a.Key, b.Key) })
	return changes, nil
}

func (p *desiredPlan) applyPrune(ctx context.Context, h *held, deletions []ResourceChange, report Rows) (Rows, error) {
	defer report.Close()
	var output []Row
	for report.Next() {
		output = append(output, report.Row())
	}
	if err := report.Err(); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(deletions))
	for _, change := range deletions {
		keys = append(keys, change.Key)
	}
	destroy := destroyPlan{registry: p.registry, name: p.name, state: p.state, runID: p.runID, args: p.args, keys: keys}
	removed, err := destroy.destroyHeld(ctx, h)
	if err != nil {
		for _, key := range keys {
			output = append(output, Row{"key": p.name + "/" + key, "status": "outstanding", "reason": err.Error()})
		}
		return &sliceRows{rows: output, i: -1}, nil
	}
	defer removed.Close()
	for removed.Next() {
		output = append(output, removed.Row())
	}
	return &sliceRows{rows: output, i: -1}, removed.Err()
}
