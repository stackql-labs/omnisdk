# Join planning

Use `ResolveWithBudget` to obtain a resolution and per-candidate estimates before execution. Pass the selected graph and its parameters to the same execution path as `Resolve`. For SQL submitted via `Prepare`, use `Args.SQLPlanning`. An already resolved graph is executed as supplied.

The planner starts with the dependency-aware greedy order. For inner and listed equalities it may try up to seven other independent driving sources per access strategy. Each alternative has its own bindings, projections and join placement. Left joins, table functions and writes retain their existing ordering. A cycle still goes through normal graph validation.

A parameter accepted by a provider can change the scope of a listing even when optional. By default parameter joins remain directed. A table may implement `EquivalentScanTable` to allow a second strategy using local equality for eligible optional inputs. Only return true if the caller may read the full listing and filtering it preserves schema, missing values and row multiplicity for the same inputs. Required parameters remain bound. A listed join already specifies local matching.

## Reading estimates

- `ReadCostTable.ReadCost` provides per-read estimates for independent and bound access. The fallback uses `JoinCostTable.JoinCost` for rows and bytes. Missing row, request and transfer estimates use one unit. Missing working or retained sizes use the transfer estimate. Supply realistic values before relying on comparisons.
- Estimates include explicit input combinations and use products of input row estimates before filtering. This can overestimate fan-out after selective joins. Later independent inputs incur replay storage, including indexes for equality probes. Peak estimates sum the supplied working sizes and retained payloads. They exclude unreported runtime overhead, allocator slack and unrelated work.
- Nonzero request and memory thresholds filter estimates. Weight requests and transferred bytes with integer weights. By default fewer requests wins, then smaller estimated memory, then generation order. If none qualify, resolution returns `ErrNoCandidate`. The estimates cover SQL sources. Include pagination and expected retries in source estimates where appropriate.
- Planning thresholds do not enforce wire or heap limits. `Args.MaxReplayRows` separately limits rows retained across replay entries per pipeline run. Exceeding it can fail a stream after partial results. Check the cursor error. Zero disables this limit. Row width and other buffers still matter.
- `Args.SiteObserver` receives concurrent deltas by compiled stage label. HTTP attempts count dispatches through the exchange sender, including retries. Bytes count successfully read response bodies. Row counts cover stage output, including intermediate rows. These counters exclude hidden work inside custom sources. Use separate observers when runs must be distinguished.
