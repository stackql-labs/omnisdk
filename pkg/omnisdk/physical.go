package omnisdk

import (
	"errors"
	"math"

	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/pkg/sqlfn"
)

// EquivalentScanTable explicitly permits substituting a local equality over
// a full listing for a parameter lookup. The declaration must cover visibility,
// output schema, duplicate rows, missing keys and all other supplied inputs.
type EquivalentScanTable interface {
	Table
	EquivalentScan(parameter string) bool
}

// ReadEstimate describes one source invocation, including pages. WorkingBytes
// covers transient allocations. RetainedBytes includes replay and index data.
type ReadEstimate struct {
	Rows, Requests, TransferBytes, WorkingBytes, RetainedBytes uint64
}

// ReadCostTable optionally distinguishes point lookups from independent reads.
type ReadCostTable interface {
	Table
	ReadCost(bound bool) ReadEstimate
}

// PlanningBudget has optional admission thresholds and integer objective
// weights. Zero thresholds are disabled. Default scoring counts requests.
type PlanningBudget struct {
	MaxRequests, MaxPeakBytes uint64
	RequestWeight, ByteWeight uint64
}

// SiteEstimate records the read and join strategy chosen for one alias.
// OutputRows estimates the running cardinality before local filtering.
type SiteEstimate struct {
	Alias, Method                                                    string
	Requests, TransferBytes, WorkingBytes, RetainedBytes, OutputRows uint64
}

// CandidateEstimate describes a physical alternative in pipeline order.
type CandidateEstimate struct {
	Sites                              []SiteEstimate
	Requests, TransferBytes, PeakBytes uint64
	Selected, Overflow                 bool
}

// ErrNoCandidate indicates that no generated alternative met the estimates.
var ErrNoCandidate = errors.New("omnisdk: no physical candidate meets the planning budget")

type candidate struct {
	Resolution
	estimate CandidateEstimate
}

func (c candidate) EstimatedRequests() uint64      { return c.estimate.Requests }
func (c candidate) EstimatedPeakBytes() uint64     { return c.estimate.PeakBytes }
func (c candidate) EstimatedTransferBytes() uint64 { return c.estimate.TransferBytes }

// Each search branch resolves from fresh binding state. Estimates are shared
// only within a single resolution, keyed by alias and access pattern.
type alternative struct {
	scan    bool
	canScan bool
	first   string
	roots   []string
	costs   map[readKey]ReadEstimate
}
type readKey struct {
	alias string
	bound bool
}

func (a *alternative) read(alias string, t Table, bound bool) ReadEstimate {
	k := readKey{alias, bound}
	if v, ok := a.costs[k]; ok {
		return v
	}
	var v ReadEstimate
	if src, ok := t.(ReadCostTable); ok {
		v = src.ReadCost(bound)
	} else if src, ok := t.(JoinCostTable); ok {
		v.Rows, v.TransferBytes = src.JoinCost()
	}
	v.Rows = max(v.Rows, 1)
	v.Requests = max(v.Requests, 1)
	v.TransferBytes = max(v.TransferBytes, 1)
	if v.WorkingBytes == 0 {
		v.WorkingBytes = v.TransferBytes
	}
	if v.RetainedBytes == 0 {
		v.RetainedBytes = v.TransferBytes
	}
	a.costs[k] = v
	return v
}

func estimateGraph(g Graph, tables map[string]Table, choice *alternative) CandidateEstimate {
	var out CandidateEstimate
	if empty, ok := g.(interface{ Empty() bool }); ok && empty.Empty() {
		return out
	}
	add := func(a, b uint64) uint64 {
		if a > math.MaxUint64-b {
			out.Overflow = true
			return math.MaxUint64
		}
		return a + b
	}
	mul := func(a, b uint64) uint64 {
		if b > 0 && a > math.MaxUint64/b {
			out.Overflow = true
			return math.MaxUint64
		}
		return a * b
	}
	wide := uint64(1)
	for _, v := range g.Fanout() {
		wide = mul(wide, uint64(max(1, len(v))))
	}
	rows := uint64(1)
	for i, n := range g.Nodes() {
		alias := n.Alias()
		bound := requestWired(g, alias)
		est := choice.read(alias, tables[alias], bound)
		reads := uint64(max(1, len(n.Tuples())))
		for _, values := range n.Fanout() {
			reads = mul(reads, uint64(max(1, len(values))))
		}
		site := SiteEstimate{Alias: alias, Method: "scan", WorkingBytes: est.WorkingBytes}
		site.OutputRows = mul(rows, mul(reads, est.Rows))
		switch {
		case n.Verb() != "select":
			site.Method = n.Verb()
			if bound {
				reads = mul(reads, rows)
			}
		case bound:
			site.Method = "bind"
			reads = mul(reads, rows)
		case i > 0:
			site.Method = "replay"
			if probeOf(alias, n.On()) != nil {
				site.Method = "hash"
			}
			site.RetainedBytes = mul(wide, mul(reads, est.RetainedBytes))
		}
		rows = site.OutputRows
		site.Requests = mul(wide, mul(reads, est.Requests))
		site.TransferBytes = mul(wide, mul(reads, est.TransferBytes))
		out.Requests = add(out.Requests, site.Requests)
		out.TransferBytes = add(out.TransferBytes, site.TransferBytes)
		out.PeakBytes = add(out.PeakBytes, add(site.WorkingBytes, site.RetainedBytes))
		out.Sites = append(out.Sites, site)
	}
	return out
}

// ResolveWithBudget generates executable read graphs without opening any
// sources. The returned resolution is consumed by NewGraphQuery as usual.
// Reports include rejected candidates. These estimates cannot cap runtime use.
func ResolveWithBudget(call ClientContext, q query.Unresolved, tables map[string]Table, d sqlfn.Dialect, b PlanningBudget) (Resolution, []CandidateEstimate, error) {
	if err := validateCall(call); err != nil {
		return nil, nil, err
	}
	b = budget(call, b)

	costs := make(map[readKey]ReadEstimate)
	var candidates []candidate
	var reports []CandidateEstimate
	var reportIndex []int
	// Keep search bounded: try the dependency-first order, then alternative
	// driving inputs. Try a scan variant only on explicit source permission.
	todo := []alternative{{}}
	for len(todo) > 0 {
		a := todo[0]
		todo = todo[1:]
		a.costs = costs
		res, err := resolveAlternative(q, tables, d, &a)
		if err != nil {
			if len(reports) == 0 {
				return nil, nil, err
			}
			continue
		}
		if a.first == "" {
			if !a.scan && a.canScan {
				todo = append(todo, alternative{scan: true})
			}
			for _, alias := range a.roots {
				todo = append(todo, alternative{scan: a.scan, first: alias})
			}
		}
		estimate := estimateGraph(res.Graph(), tables, &a)
		reports = append(reports, estimate)
		if estimate.Overflow && (b.MaxRequests != 0 || b.MaxPeakBytes != 0) {
			continue
		}
		reportIndex = append(reportIndex, len(reports)-1)
		candidates = append(candidates, candidate{res, estimate})
	}
	i := plan.Choose(candidates, b.MaxRequests, b.MaxPeakBytes, b.RequestWeight, b.ByteWeight)
	if i < 0 {
		return nil, reports, ErrNoCandidate
	}
	reports[reportIndex[i]].Selected = true
	return candidates[i].Resolution, reports, nil
}
