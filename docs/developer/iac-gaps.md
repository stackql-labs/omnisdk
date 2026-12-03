# IaC gaps

`ConvergeGraph` runs IaC as a graph — recall, read, diff, branch, then any gated mutation — with
the ledger, collection hold and compensation below. Its own gaps are in section 6.

What converging desired state does not do, what happens instead, and what closing each gap takes. The run model
these build on — intent before effect, compensation, correlation stamps — is in
[invariants.md](invariants.md) and the package docs of `internal/apply`, `internal/lease` and
`internal/unwind`.

## 1. Drift converges only where an update operation accepts the change

**Now.** Desired state is lowered to a graph ([desired.go](../../pkg/omnisdk/desired.go)) with one
update arm per `update` operation the resource's fields could reach. The diff chooses the arm: the
operation the analyzer ([analyze.go](../../internal/analyze/analyze.go)) finds accepts the object's
identity and every field being sent. An operation with a body is sent the whole desired document;
one without is sent only the changed fields. Where no operation qualifies, the diff fails with
`<key> has drifted and no update path converges it: …` and the run unwinds.

**Needs.**
- Per-field declarations that override the document. The rule takes any `update` operation that
  accepts a field, so EC2 `CidrBlock` drift routes to `AssociateVpcCidrBlock`, which adds a CIDR block
  rather than changing it. A declaration marking a field immutable, or naming the operation for it, is
  what stops that.
- A replace path for immutable fields: a delete and a create, in a declared order, on one key. Until
  then an immutable field with no declaration is either refused or misrouted as above.
- Removing a field through an operation without a body is refused: such an operation cannot express
  it.

### Shrinking a collection

Set `Args.IACPrune` on a complete, nonempty desired state to remove resources
that the collection tracks but the desired state omits. Preview includes a
`delete` change for each candidate. Applying that change set rechecks the
deletion set and its ledger versions under a collection-wide lease. The
run requires both converge and destroy permission.

Omni converges the retained resources before removing the omitted resources
through the existing destroy path. A failed convergence prevents deletion.
If a delete fails, the report identifies outstanding resources and the ledger
retains them for recovery or retry. Omission in an ordinary convergence leaves
existing resources alone. To remove the whole collection, use `Destroy()`.

## 2. Destroy works from what the ledger records

**Now.** `Destroy()` under `NewLedger` deletes every live key of the collection
([destroy.go](../../pkg/omnisdk/destroy.go)), dependents first, each delete journalled before it is
sent and the key forgotten after. What each key is — its address, how it is addressed, what it
depends on — is recorded in the ledger whenever a run resolves it, from desired state or a graph. A refused delete is retried
while other deletes make progress; what still refuses is reported outstanding with the provider's
reason.

**Needs.**
- Legacy keys with neither ledger metadata nor a metadata-bearing mutation journal still require
  explicit backfill. New mutations journal addressing metadata before sending; destroy recovers
  missing ledger metadata from that journal, refusing conflicting records. Recovery does not
  promote pending entries or infer an unconfirmed identity.
- Protections that refuse a delete for a reason other than a dependent — see
  [known_issues.md](known_issues.md).

## 3. Create observation has a v1 default; richer state derivation remains open

**Now.** Hierarchical config is resolved per member, broad to fine: provider, service, resource,
method. Embedded YAML defaults apply at matching exact path prefixes; document config wins at equal
depth. Unmatched paths, including renamed resources, are ignored. Nested objects inherit omitted
members; explicit null clears an inherited object.

Google defaults `lifecycle.state_derivation` to `self_read_returns_data`: after create, poll the
resource's get/select detail method until it returns nonempty data. The default is 150 attempts at
2-second intervals. A declared `x-stackQL-beta` takes precedence and awaits its operation instead.
Both paths persist observation handles in the IaC journal before polling; checkpoints are separate
from compensation steps and do not record authentication inputs. This records handles for recovery;
automatically resuming an interrupted wait is not yet implemented.

Supplying `Args.MutationCompletion` gives the host ownership of completion and suppresses the
config-based wait. This prevents a self-read before the host polls an operation. Explicit document
beta edges still apply; managed IaC leaves lifecycle waits enabled.

A 404 or empty read is retried. Other read errors, exhausted waits, or missing addressing inputs
report the effect as unknown, without repeating create. A caller-chosen request `name` can supply the
last detail-path parameter; otherwise matching response fields, existing scope inputs, or explicit
`lifecycle.bind` mappings supply the read inputs. An operation response's name is not assumed to be
its resource's identity.

For example, at any config level (`config`, or service `x-stackQL-config`):

```yaml
lifecycle:
  state_derivation: self_read_returns_data
  interval: 2s
  max_attempts: 150
  bind: {id: id} # optional: read input -> dotted create-response field
```

Use `lifecycle: null` or `state_derivation: none` to disable an inherited default. Embedded defaults
live in `pkg/docparse/stackqldoc/defaults`; their `path` lists provider, service, resource, and method
segments as needed. The same resolver handles all config members, not only lifecycle.

**Needs.**
- Richer semantic predicates over transformed observations, including provider-specific maturity
  and failure conditions. V1 derives only observable existence.
- Registry-owned operation declarations where a self read cannot be addressed or operation completion
  is the stronger contract. Google operation polling still requires `x-stackQL-beta`.
- Automatic recovery that resumes a persisted observation handle after interruption.

## 4. Resource lock scope and renewal

**Now.** Managed graphs acquire an atomic footprint: exclusive mutation targets and shared guards
for referenced resources. Stage checkpoints release completed inputs after their last consumer;
leases renew during execution, and ownership is checked before dispatch and commit. Independent
VM attachments can share a subnet guard; subnet writes remain excluded until attachments finish.
Same-key invocations within a run are serialized. Rollback-enabled runs retain exclusive mutation
locks from before the first effect through completion/undo; non-rollback graphs release earlier.
Desired-state lowering retains a bounded target/dependency footprint; full destruction still uses
a collection-wide lease for its deletion scan.

**Remaining.** Branch/global-expression/admission cases conservatively retain footprints. Automatic
recovery of unresolved outcomes is still needed. Cloud APIs do not enforce these local fencing
claims. Attachment and later VM readiness must be separate stages to have separate release points.
See [resource locking and ledger recovery](resource-locking.md) for concrete rules and test coverage.

## 5. Dependencies carry only an identity

**Now.** `Converge` takes a flat list of resources. A dependency (`Arrival{From, As}`) delivers the
source key's recorded identity and nothing else, reshaped by an optional `T_in`. A query graph's edge
can carry any column, fan out, and poll; an IaC dependency cannot.

**Needs.**
- A facade entry point that accepts a `Graph` of mutation nodes and lowers it onto `Converge`, rather
  than a second engine.
- A ledger entry that records the attributes an edge reads, not only identity — still resolved
  values, never a stored API response.
- A place on a mutation node for what a document cannot say: `identity`, `addressed_by` and
  `debug_correlation_param`.
- A decision on fan-out: one node producing N objects needs a key per object, derived from its
  inputs, so a re-run addresses the same N.

## 6. ConvergeGraph

**Now.** `ConvergeGraph` runs any gated mutation durably, but:

- **Two undo paths.** Desired state is lowered to a graph and undone through the journal, which
  restores an update's prior intent. A hand-written graph's failed run deletes what it created,
  addressed by `AddressedBy`; an update or delete it made stays done, and is reported as completed.
- **One object per managed key.** A mutation node that runs for several rows writes every row to the
  same ledger key.
- **Ledger required.** Remote labels do not recover ownership or deployment state.
- **No CLI.** It is reachable from Go only.

**Needs.**
- Journal-driven undo for a hand-written graph's managed nodes, as desired state has.
- A key per row for fan-out, derived from the node's inputs.
- Optional debug-label reconciliation; never tag-based adoption.
- A `doc-graph`-style CLI command taking `managed`.

## 7. Smaller limits

- **Tags given as create parameters are not converged.** The read returns them, but
  `TagSpecification.*` params are not desired state, so a tag edited elsewhere is not compared or
  put back.
- **Local disk only.** The ledger relies on `O_EXCL` and `link`, which are unreliable on NFSv3.
