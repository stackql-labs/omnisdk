# Developer guide

The Go examples use a [client context](access_management.md#library-use) named `call`.

Repository invariants — the rules that hold across the codebase — are in
[invariants.md](invariants.md). Read those before changing code.

# Manual testing

You will need a file `cicd/vol/vendor-secrets/secrets.sh` of the form

```bash

export AWS_ACCESS_KEY_ID='*****'
export AWS_SECRET_ACCESS_KEY='****'
export AZURE_TENANT_ID='****'
export AZURE_CLIENT_ID='***'
export AZURE_CLIENT_SECRET='****'
export STACKQL_GITHUB_TOKEN='****'
export STACKQL_GITHUB_USERNAME='****'
export GOOGLE_CREDENTIALS='*****'
export GOOGLE_APPLICATION_CREDENTIALS='/path/to/your/key.json' # key file must be present at this path

## Not used in auth (scope — passed via explicit flags, never read from env)
export _GOOGLE_ORG_ID='<your numerical org id>'
export _GOOGLE_PROJECT_ID='<your project short name>'
export _AWS_REGION='us-east-1'

```

For testing (registry) doc based resources, populate `test/corpus/registry` with:

```bash
./test/corpus/fetch.sh
```

It is pinned: the script fixes the registry commit ([`3434e05`](https://github.com/stackql/stackql-provider-registry/tree/3434e05dfee821baeaf952b9f8cf690d7c2a9a29/providers/src)) and the providers taken from it, verifies the checkout is that commit, and replaces the directory. Two machines running it get byte-identical documents. Re-run it to refresh; edit the commit in the script to repin.

```bash
go build -o build/omnicli ./cmd/omnicli

source cicd/vol/vendor-secrets/secrets.sh # populate accordingly

# Discover the facade catalog (dot-path grammar, e.g. google.storage.buckets.list):
./build/omnicli resources -q                       # JUST the names, one per line (pipeable)
./build/omnicli resources                          # list resources (things)
./build/omnicli resources --filter storage         # regex-filter by path
./build/omnicli resources omni.storage.buckets   # a resource's canonical schema
./build/omnicli methods omni.storage.buckets -q    # just this resource's method names
./build/omnicli methods omni.storage.buckets       # a resource's methods + signatures
./build/omnicli method google.storage.buckets.list   # one method's signature

_now="$(date +%s)" && ./build/omnicli encryption --aws-region "${_AWS_REGION}" --out "./cicd/out/bucket-encryption-${_now}.jsonl" --log "./cicd/out/bucket-encryption-${_now}.log"

# provision: --vpc-cidr and --subnet-cidr are required (the plan rejects instantly if either is absent)
_now="$(date +%s)" && ./build/omnicli provision --aws-region "${_AWS_REGION}" --vpc-cidr 10.0.0.0/16 --subnet-cidr 10.0.1.0/24 --out "./cicd/out/provision-${_now}.jsonl" --log "./cicd/out/provision-${_now}.log"

# GCP: service-account key needs roles/compute.networkAdmin; --project is required
_now="$(date +%s)" &&
  ./build/omnicli gcp-provision --project "${_GOOGLE_PROJECT_ID}" --region us-central1 \
    --out "./cicd/out/gcp-${_now}.jsonl" --log "./cicd/out/gcp-${_now}.log"

# Access review: principals across AWS IAM + Entra ID + GCP IAM bindings (see use_cases.md)
_now="$(date +%s)" && ./build/omnicli run omni.iam.principals.list \
  '{"params":{"region":"'"${_AWS_REGION}"'","google_project":"'"${_GOOGLE_PROJECT_ID}"'"}}' \
  --out "./cicd/out/principals-${_now}.jsonl"

_now="$(date +%s)" && ./build/omnicli azure-vnets --out "./cicd/out/azure-${_now}.jsonl" --log "./cicd/out/azure-${_now}.log"

# Blob-store encryption audit across all three (AWS_*/AZURE_*/GOOGLE_CREDENTIALS from the secrets file).
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow --aws-region "${_AWS_REGION}" --project "${_GOOGLE_PROJECT_ID}" --out "./cicd/out/blob-${_now}.jsonl" --log "./cicd/out/blob-${_now}.log"

_now="$(date +%s)" && time ./build/omnicli blob-audit-shallow-org --aws-region "${_AWS_REGION}" --gcp-org "${_GOOGLE_ORG_ID}" --out "./cicd/out/blob-org-${_now}.jsonl" --log "./cicd/out/blob-org-${_now}.log"

# ...or one provider at a time:
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-aws    --aws-region "${_AWS_REGION}"    --out "./cicd/out/blob-aws-${_now}.jsonl"
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-azure  --out "./cicd/out/blob-azure-${_now}.jsonl"

# Config-driven auth (switch method by JSON): client-credentials (Azure/Entra) or a pre-obtained OIDC bearer.
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-azure-auth --out "./cicd/out/blob-azure-cc-${_now}.jsonl" \
  --auth '{"type":"client_credentials","token_url":"https://login.microsoftonline.com/'"${AZURE_TENANT_ID}"'/oauth2/v2.0/token","client_id_env_var":"AZURE_CLIENT_ID","client_secret_env_var":"AZURE_CLIENT_SECRET","scopes":["https://management.azure.com/.default"]}'

_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-azure-auth --out "./cicd/out/blob-azure-oidc-${_now}.jsonl" \
  --auth '{"type":"bearer","credentialsenvvar":"AZURE_OIDC_TOKEN"}'
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-gcp --project "${_GOOGLE_PROJECT_ID}" --out "./cicd/out/blob-gcp-${_now}.jsonl"

_now="$(date +%s)" && ./build/omnicli blob-audit-shallow-gcp-org --gcp-org "${_GOOGLE_ORG_ID}" --out "./cicd/out/blob-gcp-org-${_now}.jsonl" --log "./cicd/out/blob-gcp-org-${_now}.log"

# Combined, one shot: AWS + Azure + GCP merged into ONE cursor (three disjoint DAGs under a single
# output node — the consumer opens one Plan). --limit caps the union globally.
_now="$(date +%s)" && ./build/omnicli blob-audit-shallow --aws-region us-east-1 --project "${_GOOGLE_PROJECT_ID}" --out "./cicd/out/blob-all-${_now}.jsonl"
```

> The same cross-cloud audit is also a **single catalog method** — `omni.storage.buckets.list` on the
> `omni.storage.buckets` resource — so a consumer selects one path instead of assembling the member
> list itself (`./build/omnicli methods omni.storage.buckets`). It is a *composite*: its plan is the
> forest of `aws.s3.buckets.list` + `azure.storage.containers.list` + `google.storage.buckets.list`
> merged into one cursor, defined by reference to those legs so it cannot drift from them. Rows,
> schema, and the global `--limit` are identical to `blob-audit-shallow`. Run it with the generic
> `run` command (case 6 below) — the CLI deliberately gains no new verb.

> gRPC transport (dynamic, proto-only serde over an embedded minimal `google.storage.v2` proto) is NOT
> a separate verb — it is a transport choice behind `google.storage.buckets.list`, selected by the
> optional `grpc_target` param (see the Generic DTO command section). The row shape is identical to
> REST; the protocol shows only in the traffic log. There is no bespoke grpc CLI command — the CLI is a
> pure `pkg/omnisdk` consumer.

Scope is single-account by default: AWS = the creds' account, GCP = the required `--project`, Azure = every subscription the SP can read. `blob-audit-shallow-gcp-org` audits a specific org (`--gcp-org`, required) — its direct-child projects for now; folder-nested projects await the recursive folder descent.

**Grain.** Every row in the blob audit is one *bucket*. Azure's bucket analogue is a blob
**container**, not a storage account — the hierarchy is subscription → account → blob service →
container — so `azure.storage.containers.list` descends to containers and inherits the account's
encryption, HTTPS and diagnostic-logging settings. Container names are unique only within an account,
so `name` is qualified `<account>/<container>`; `public` is the container's own `publicAccess` where
it sets one, otherwise the account's `allowBlobPublicAccess`. An account with no containers still
yields a row, with `name` null.

**Access logging** is in the uniform blob schema as `access_logging` (boolean) + `access_log_target`
(where the logs land, null when off). All three clouds express it as a destination, so presence of a
target is the answer — but they surface it very differently:

| cloud | source | cost |
|---|---|---|
| AWS S3 | `GET /<bucket>?logging` → `BucketLoggingStatus.LoggingEnabled.TargetBucket`; 200 with an empty body means off | one extra call per bucket |
| GCS | `logging.logBucket` on the bucket resource, already in `buckets.list` | free |
| Azure | no such field on the storage account — the analogue is Azure Monitor **diagnostic settings** on the blob service, same ARM host and bearer | one extra call per account |

A method's **response schema carries its own input params as columns**, so signature and result contract read as one: a required input is a plain-typed column, an optional one is nullable and `null` when not supplied, and each is marked `"x-omnisdk-input": true` to separate it from provider data. Rows carry those values, so every row states the scope that produced it — for the cross-cloud composite that is the only way to attribute a row, since the legs are merged into one cursor. The columns are derived from `Params` at read time, so they cannot drift from the signature; a provider column of the same name always wins. A method that declares no params (e.g. `azure.storage.containers.list`) is untouched.

Tuning (any subcommand): `--parallelism` (fan-out concurrency), `--max-per-host`, `--retry-tries`, `--retry-rate`, `--limit` (stop cleanly after N output records, 0 = unlimited; a GLOBAL cap even across the multi-provider audit's disjoint DAGs).

Request settings resolve from `Args.TuningByProvider` to global `Args.Tuning`,
then library defaults. Provider keys accept `google` or `stackql_unstable_google`;
the namespaced entry wins if both are present. Provider overrides cover
`RequestTimeout`, `RetryTries`, `RetryRate`, `MaxPerHost`, and `PageLimit`. Zero fields inherit.
Whole-query deadlines, row limits, buffering, and total parallelism remain global.

`PageLimit` caps pages per resource read, including cursor, page-number, next-link,
and GraphQL pagination. Reaching the cap ends the read cleanly. Global zero or
negative values mean unlimited; a negative provider override removes a global cap.
Retries and asynchronous polling attempts do not consume this page budget.

`RequestTimeout` defaults to **30 seconds**, including HTTP response body reads
and gRPC response consumption. A negative duration explicitly disables it.
Each pagination request gets a fresh deadline. Deadline and cancellation errors
are terminal under the default retry policy, so a stalled request finishes before
the 120-second process guard. Parent/query deadlines and explicit HTTP client
timeouts still apply. An explicitly longer timeout can exceed the process guard.

```go
args := omnisdk.Args{
    Tuning: omnisdk.Tuning{RequestTimeout: 30 * time.Second},
    TuningByProvider: map[string]omnisdk.ProviderTuning{
        "google": {RequestTimeout: 60 * time.Second, RetryTries: 2},
        "aws":    {MaxPerHost: 4}, // inherits the global timeout
    },
}
```

> `--limit` is a budget, **not a sample**: it has no fairness across legs, so any value below the full result set biases toward whichever provider emits first. On a real org-wide run, `"tuning":{"Limit":25}` returned 24 GCP + 1 Azure rows and **zero** AWS — the AWS leg fans out three detail calls per bucket before its first row, and the budget was gone. To bound a multi-cloud look, run the legs separately with their own limits.
For explicit upstream read-error tolerance, pass `Args.HTTPReadErrors` with an
`IsIgnored(statusCode int) bool` implementation. Ignored responses end the resource read without
emitting a row; mutations and authentication stay strict. Implement `IgnoredStatus(int, string)`
on the same policy to receive diagnostics in the host. Retries run first; tolerance applies only when recovery ends.
`Args.StrictResponseSelection` reports absent declared JSON row keys; its default is an empty read.
A declared empty array is successful in either mode. A host may set
`Args.ResponseSelectionErrors` to report a missing collection key and return zero rows
without cancelling sibling reads. Failed selections never become cached empty results.

`Args.HTTPObserver` enables request, raw-response, and selected-page diagnostics for
document requests. It excludes credential exchanges and must be safe for concurrent
callbacks. With no observer there are no additional diagnostic stages.

Compatibility hosts can explicitly opt into `LegacyXMLValues` for complete XML child
text and transformed integer booleans, and `LegacyResponseTransforms` for the old
unknown-program decoder fallback. Standalone SDK defaults retain structured XML values
and reject unsupported response programs.

Credentials resolve direct flag → env var → file; env vars are never required. Scope (e.g. `--project`) is **required and never inferred** — no env or key-embedded fallback.


## Provider-document corpus

Several tests and every `doc-graph`/`iac-apply` example resolve against a registry of provider
documents at `test/corpus/registry`. It is a vendored copy of an external registry, excluded from
git, so a clean clone does not have it — and the tests that need it **skip**, naming what is absent,
rather than failing and reporting a missing fixture as a broken build.

```
test/corpus/registry/<provider>/<version>/provider.yaml
                                         /services/*.yaml
```

Populate it with `./test/corpus/fetch.sh`, which pins the upstream commit — the directory names
(`v00.00.00000`) are placeholders and state nothing, so the pin lives in the script.

CI runs the same script and then sets `OMNISDK_REQUIRE_CORPUS`, which turns a missing corpus from a
skip into a failure. Locally the skip stands, so a clean clone still builds and tests without
fetching anything.

## Smoke test

A short pass that exercises each shape the engine supports: a single exchange, a β bowtie, a
multi-provider merge, and a converging IaC run. Everything writes to `cicd/out/` (gitignored) so a
failed run leaves its evidence behind.

```bash
go build -o build/omnicli ./cmd/omnicli
source cicd/vol/vendor-secrets/secrets.sh
_s="$(date +%s)"
```

**1. Catalog — no network.** Fails instantly if the facade cannot plan.

```bash
./build/omnicli resources -q | head
./build/omnicli method google.storage.buckets.list
```

**2. Single exchange.** One call, one extraction — the simplest thing that can be wrong.

```bash
./build/omnicli list --aws-region "${_AWS_REGION}" --limit 5 --out "cicd/out/smoke-list-${_s}.jsonl"
```

**3. β bowtie.** A second exchange bound to the first's output, per bucket.

```bash
./build/omnicli encryption --aws-region "${_AWS_REGION}" --limit 5 \
  --out "cicd/out/smoke-encryption-${_s}.jsonl" --log "cicd/out/smoke-encryption-${_s}.log"
```

**4. Merged cursor.** Three disjoint DAGs under one output node; `--limit` caps the union.

```bash
./build/omnicli blob-audit-shallow --aws-region "${_AWS_REGION}" --project "${_GOOGLE_PROJECT_ID}" \
  --limit 20 --out "cicd/out/smoke-blob-${_s}.jsonl"
```

Expect rows from more than one provider. If one provider is missing entirely that is the `--limit`
budget, not a failure — see the note above.

**5. Access review.** Cross-provider identity, run through the generic `run` verb.

```bash
./build/omnicli run omni.iam.principals.list \
  '{"params":{"region":"'"${_AWS_REGION}"'","google_project":"'"${_GOOGLE_PROJECT_ID}"'"}}' \
  --limit 20 --out "cicd/out/smoke-principals-${_s}.jsonl"
```

**6. IaC — creates real resources.** Converges a VPC and a subnet, then proves the second run is a
no-op. Use a state directory you can throw away. `$R` is the registry root, since every effect is
compiled from the document that declares it.

```bash
_st=cicd/work/smoke-${_s}
R=test/corpus/registry

# First run: two rows, each with an identity.
./build/omnicli iac --registry $R --handle aws-vpc-subnet \
  --aws-region "${_AWS_REGION}" --state "${_st}" --name smoke \
  --input '{"vpc_cidr":"10.99.0.0/16","subnet_cidr":"10.99.1.0/24","vpc_tags":{"Name":"smoke"}}'

# Second run, identical: same identities, and no CreateVpc/CreateSubnet on the wire.
./build/omnicli iac --registry $R --handle aws-vpc-subnet \
  --aws-region "${_AWS_REGION}" --state "${_st}" --name smoke \
  --input '{"vpc_cidr":"10.99.0.0/16","subnet_cidr":"10.99.1.0/24","vpc_tags":{"Name":"smoke"}}' \
  --log "cicd/out/smoke-iac-rerun-${_s}.log"
```

A converged run writes **no journal file** — that is what the no-op looks like on disk:

```bash
ls "${_st}/journal"        # one file from the first run only
```

**7. Keep the ledger.** Debug labels cannot restore state or authorize adoption. Do not delete
an active deployment's ledger. Missing identity is reported as unknown, never inferred from tags.

**8. Compensation.** A subnet CIDR outside the VPC range fails the second step, and the VPC it
already created is removed.

```bash
./build/omnicli iac --registry $R --handle aws-vpc-subnet \
  --aws-region "${_AWS_REGION}" --state "cicd/work/smoke-fail-${_s}" --name smokefail \
  --input '{"vpc_cidr":"10.98.0.0/16","subnet_cidr":"192.168.1.0/24"}' 
```

Expect `"status":"applied, then compensated"` on the VPC and `"outstanding":[]` on the failure row. A
non-empty `outstanding` means something was left behind and needs removing by hand.

**Cleanup.** There is no destroy command:

```bash
aws ec2 delete-subnet --region "${_AWS_REGION}" --subnet-id subnet-…
aws ec2 delete-vpc    --region "${_AWS_REGION}" --vpc-id vpc-…
rm -rf "${_st}" "cicd/work/smoke-fail-${_s}"
```

Leaving a VPC behind matters: the default limit is 5 per region, and a failed smoke run that did not
compensate will eventually exhaust it.


## Endpoints (mocking)

Every provider host is registered once, at exchange init, with `{vars}` expanded per request — so
retargeting a run is config, not a code path. The eight services:

```
aws.s3  aws.ec2  azure.login  azure.mgmt  gcp.oauth  gcp.storage  gcp.crm  gcp.compute
```

`endpoint` takes a URL string or a per-service object. Omitted services stay REAL, so you can mock one
provider and genuinely call another. Examples use the composite, which reaches every service at once;
`$M` is the mock `test/robot/run.sh` starts.

```bash
source cicd/vol/vendor-secrets/secrets.sh
M=http://127.0.0.1:8085

# whole run at the mock: scheme/host/port replaced, each service KEEPS its registered path
# (gcp.storage → $M/storage/v1, gcp.crm → $M/v3)
./build/omnicli run omni.storage.buckets.list \
  '{"params":{"region":"us-east-1","google_org":"'"${_GOOGLE_ORG_ID}"'"}}' --endpoint "$M"

# FRAGMENT override, per service — only the named parts change. Naming ONE service mocks only that
# one; anything you leave out really does call the cloud, so scope the method to match.
./build/omnicli run aws.s3.buckets.list \
  '{"params":{"region":"us-east-1"},
    "endpoint":{"aws.s3":{"scheme":"http","host":"127.0.0.1","port":"8085"}}}'

# WHOLE-url override — the full URL outright, for a mock whose layout differs from the provider's
./build/omnicli run google.storage.buckets.list \
  '{"params":{"google_org":"123456789"},
    "endpoint":{"gcp.storage":"'"$M"'/storage/v1","gcp.oauth":"'"$M"'/token","gcp.crm":"'"$M"'/v3"}}'

# one fragment at a time
#   {"gcp.crm":{"port":"7000"}}  → https://cloudresourcemanager.googleapis.com:7000/v3
#   {"gcp.crm":{"path":"/v4"}}   → https://cloudresourcemanager.googleapis.com/v4
```

Mocks serving a self-signed certificate need `--tls-skip-verify` (`Args.InsecureSkipTLSVerify`).
Applies to every exchange in the run, hand-authored or document-compiled:

```bash
./build/omnicli run omni.iam.principals.access '{...}' --endpoint https://127.0.0.1:8443 --tls-skip-verify
```

A typo fails up front rather than silently leaving the run on the real cloud:

```
omnisdk: endpoint: unknown service "aws.s4" (known: aws.ec2, aws.s3, azure.login, ...)
```

Auth exchanges are services too — `azure.login` and `gcp.oauth` are in the list — so a mocked run
performs a real token exchange against the mock and carries the resulting bearer downstream. Nothing
is stubbed out; the mock rejects an unauthenticated call exactly as the provider does.

**For a consumer (e.g. stackql), this is a field, not a flag.** The CLI only passes it through:

```go
omnisdk.New(call, "omni.storage.buckets.list", omnisdk.Args{
    Params:   map[string]string{"region": "us-east-1", "google_org": orgID},
    Endpoint: mockBaseURL, // or the per-service JSON object, as a string
})
```

So a consumer's own integration tests can point the whole cross-cloud audit at their mock without the
facade, the catalog, or the plan knowing a test is running.

`Endpoint Overrides Retarget Every Service` runs the composite through all three forms and asserts
each against captured collateral (`test/mock/expected/omni-blob-org.jsonl`) — the release gate for
mockability.

## Document-driven: browsing and running a provider bundle

A **bundle** is a directory holding `provider.yaml` and its `services/`. Nothing is hand-authored —
the services, resources, methods, the call itself and its auth all come out of the documents.

### Browse

`doc-catalog` takes either a single bundle or a REGISTRY ROOT of many providers — whichever the
directory is. It drills down by how many arguments you give it; `-q` prints bare names, one per line.

```bash
R=~/.stackql/src                              # a registry root: <provider>/<version>/provider.yaml

./build/omnicli doc-catalog $R                             # providers + the version resolved for each
./build/omnicli doc-catalog $R stackql_unstable_github     # that provider's services + addresses
./build/omnicli doc-catalog $R stackql_unstable_github -q  # just the addresses, pipeable
./build/omnicli doc-catalog $R stackql_unstable_github repos           # that service's resources
./build/omnicli doc-catalog $R stackql_unstable_github repos releases  # its methods + SQL verbs
```

```json
{"stackql_unstable_github": "v26.05.00393", "stackql_unstable_vercel": "v23.12.00183"}
```

Providers and versions are discovered, not configured: the newest version directory holding a
`provider.yaml` wins. A single bundle works the same way, minus the provider argument:

```bash
D=pkg/docparse/stackqldoc/testdata

./build/omnicli doc-catalog $D                # services present + every addressable exchange
./build/omnicli doc-catalog $D ec2            # that service's resources
./build/omnicli doc-catalog $D ec2 instances  # that resource's methods + the SQL verb each is bound to
```

```json
[
  {"name": "describe",  "sql_verb": "select", "operation_id": "GET_DescribeInstances"},
  {"name": "run",       "sql_verb": "insert", "operation_id": "GET_RunInstances"},
  {"name": "terminate", "sql_verb": "delete", "operation_id": "GET_TerminateInstances"},
  {"name": "stop",      "sql_verb": "exec",   "operation_id": "GET_StopInstances"}
]
```

An address is `<prefix><provider>.<service>.<resource>`. Document-derived providers are namespaced
`stackql_unstable_` by default, so they cannot collide with hand-authored catalog entries — the
curated `aws.iam.principals` and the document-derived `stackql_unstable_aws.iam_native.users` are
different things with different guarantees. Configurable via `stackqldoc.WithProviderPrefix`.

The AWS bundle has 232 services and 400 addressable
exchanges — a resource is addressable only if its SELECT is backed by an **operation**. Many
`cloud_control` resources define SELECT as a SQL **view** instead, and those say so rather than
appearing and then failing:

```
stackqldoc: resource "buckets" declares no select verb
```

### Run

`doc-run <dir> <address> [args-json]`. The args JSON is the same `omnisdk.Args` the `run` command
takes; `--aws-region` fills in `region` when the JSON omits it.

```bash
source cicd/vol/vendor-secrets/secrets.sh
R=test/corpus/registry            # or ~/.stackql/src

# AWS — signed with SigV4, per the provider document
_now="$(date +%s)" && ./build/omnicli doc-run $R stackql_unstable_aws.ec2.instances \
  --aws-region "${_AWS_REGION}" \
  --out "./cicd/out/doc-instances-${_now}.jsonl" --log "./cicd/out/doc-instances-${_now}.log"

# Google — service-account key exchanged for an access token, per the provider document
_now="$(date +%s)" && ./build/omnicli doc-run $R stackql_unstable_google.storage.buckets \
  '{"params":{"project":"'"${_GOOGLE_PROJECT_ID}"'"}}' \
  --out "./cicd/out/doc-buckets-${_now}.jsonl" --log "./cicd/out/doc-buckets-${_now}.log"
```

Auth is whatever the provider document declares — `aws_signing_v4` signs the request,
`service_account` adds a token exchange to the plan and binds its bearer into the call. Credentials
are never optional: a document that declares a scheme and finds no credentials fails at plan time.

Implemented so far: `aws_signing_v4`, `service_account`. Not yet: `oauth2` (entra_id),
`azure_default`, `custom` (api key).

Signing is **implicit**: `provider.yaml` declares `config.auth.type: aws_signing_v4`, so SigV4 is
applied to every call in the bundle — region from `--aws-region`, service from the document's own
host. Credentials are never optional, and an unsigned request is not a fallback:

```
omnicli: docx: exchange "instances" declares aws.sigv4 ("hmac") but no credentials were supplied
```

`--endpoint` retargets the document's server (keeping each operation's path), so a bundle runs against
a mock unedited.

### Caller-declared edges (`doc-graph`)

A document describes one provider and cannot state a relationship spanning two — or one its author
simply left out. `doc-graph` runs several document exchanges in one plan and lets the query supply
what the documents do not:

- **`nodes`** — the table references, each an `alias` and the `address` it runs, with optional
  per-reference `params`. Everything else names the alias, so one address may appear twice — a
  self-join, or one table read in two regions — as two nodes. Aliases are unique; an omitted one is
  the address, so the same address twice needs aliases.
- **`wirings`** — β edges stated from the consuming side: `inbound` names what arrives, `via` is
  `T_in`, the transform turning the inbox into that consumer's inputs. It belongs to the consumer
  rather than to an edge because one input may be built from several producers' values.
- **`provides`** — the inputs `via` builds. Required whenever `via` is set: placement happens when
  the plan is built and the program does not run until a row arrives, so an optional parameter
  nobody supplied would be dropped before the program could fill it.
- **`overrides`** — corrections to what a document says about its response. These name an
  `address`, not an alias: they correct the document, and so apply to every reference to it. A document can be wrong
  *for this engine* rather than wrong in itself, and editing the bundle is not the remedy.

```bash
R=test/corpus/registry
```

**1. AWS — VPCs joined to their subnets.** `DescribeSubnets` declares no `VpcId` at all; its
parameters are `Filter`, `SubnetId`, `NextToken`, `MaxResults`, `DryRun`. So the id has to become a
filter on the way in, which is what `via` is for — and the wire wants the Query API's indexed form,
`Filter.1.Name` / `Filter.1.Value.1`, which the document models as a single `Filter` of a list type
it never says how to serialise. A `provides` name the document does not declare is sent anyway: the
caller is asserting the wire shape, as an override asserts the response shape. No overrides: the document's
`$.line_items` row path works because the engine implements the `schema_driven_xml_v0.1.0` transform
that produces it. Row fields carry the schema's names (`VpcId`), not the wire's (`vpcId`).

```bash
./build/omnicli doc-graph $R '{
  "nodes": [{"alias": "v", "address": "stackql_unstable_aws.ec2.vpcs"}, {"alias": "s", "address": "stackql_unstable_aws.ec2.subnets"}],
  "wirings": [{
    "to": "s",
    "inbound": [{"from": "v", "src": "VpcId", "as": "vpc_id"}],
    "via_type": "golang_template_json_v0.1.0",
    "via": "{\"Filter.1.Name\":\"vpc-id\",\"Filter.1.Value.1\":\"{{ .vpc_id }}\"}",
    "provides": ["Filter.1.Name", "Filter.1.Value.1"]
  }]
}' --aws-region "${_AWS_REGION}"
```

**2. Google — networks and their subnetworks.** `compute.networks.list` and
`compute.subnetworks.list` declare **no** `objectKey`, so both need one supplied or they return the
whole response envelope as a single row. Subnetworks are listed per region, and the network is
matched by its `selfLink`.

```bash
./build/omnicli doc-graph $R '{
  "nodes": [{"alias": "n", "address": "stackql_unstable_google.compute.networks"}, {"alias": "s", "address": "stackql_unstable_google.compute.subnetworks"}],
  "overrides": [
    {"address": "stackql_unstable_google.compute.networks", "object_key": "$.items"},
    {"address": "stackql_unstable_google.compute.subnetworks", "object_key": "$.items"}
  ],
  "wirings": [{
    "to": "s",
    "inbound": [{"from": "n", "src": "selfLink", "as": "network"}],
    "via_type": "golang_template_json_v0.1.0",
    "via": "{\"filter\":\"network=\\\"{{ .network }}\\\"\"}",
    "provides": ["filter"]
  }],
  "args": {"params": {"project": "stackql-demo", "region": "us-central1"}}
}'
```

**3. Azure — virtual networks and their subnets.** `VirtualNetworks_list_all` needs only the
subscription and declares `$.value`, so no override. `Subnets_list` needs the resource group and
VNet name, and the resource group appears only inside the ARM resource id — so `T_in` parses it out.

```bash

# you will need to set AZURE_SUBSCRIPTION_ID
## eg: source ./cicd/vol/vendor-secrets/secrets.sh
## or export AZURE_SUBSCRIPTION_ID='<your subscription id>'

./build/omnicli doc-graph $R '{
  "nodes": [{"alias": "v", "address": "stackql_unstable_azure.network.virtual_networks"}, {"alias": "s", "address": "stackql_unstable_azure.network.subnets"}],
  "wirings": [{
    "to": "s",
    "inbound": [
      {"from": "v", "src": "name", "as": "vnet"},
      {"from": "v", "src": "id", "as": "arm_id"}
    ],
    "via_type": "golang_template_json_v0.1.0",
    "via": "{\"virtual_network_name\":\"{{ .vnet }}\",\"resource_group_name\":\"{{ index (split \"/\" .arm_id) 4 }}\"}",
    "provides": ["virtual_network_name", "resource_group_name"]
  }],
  "args": {"params": {"subscription_id": "'${AZURE_SUBSCRIPTION_ID}'"}}
}'
```

That third one is the clearest case for `T_in` living on the consumer: `Subnets_list` needs two
inputs, one of which is derived from a different field of the same producer. A per-edge transform
could not express it.

`TestGuideGraphsCompose` builds each graph published here.

### Cycles

A node wired to itself, or nodes wired to each other, form a cycle. The plan condenses it and runs it
to a fixpoint: the members a value from outside can start run first, then each round sends every new
row along the cycle's own edges, until a round finds nothing new or the cycle's termination stops it.

Every cycle needs a termination, and it must be well-founded — a bound on rounds, rows or time. "Stop
when nothing new arrives" alone is not: a cycle that finds something new every round never stops.
Both are checked when the query is planned, before any request.

A crawl of a folder tree, the first parent a constant and each child the parent of the next request:

```bash
./build/omnicli doc-graph $R '{
  "nodes": [{"alias": "f", "address": "<provider>.<service>.folders",
             "params": {"parent": "root"}, "terminate": {"rounds": 10}}],
  "wirings": [{"to": "f", "inbound": [{"from": "f", "src": "id", "as": "parent"}]}]
}'
```

`terminate` takes `rounds`, `records` and `within` (a duration); the first reached stops the cycle.
From Go, `omnisdk.WithTermination(g, alias, omnisdk.Rounds(10))`, with `Records`, `Within`, `AnyOf`
and `AllOf` alongside.

### Branches

A branch chooses, once per row, the first arm whose condition holds — if, else if, else — and makes
no request. Gates say which nodes run on which arm; a node gated from several arms runs when any of
them is chosen. A node whose gates did not fire makes no request, and the row passes through it
untouched. Gates are control, not data: an empty value never decides which way a row goes.

List a folder's children only where the folder is `a`:

```bash
./build/omnicli doc-graph $R '{
  "nodes": [{"alias": "top", "address": "<provider>.<service>.folders", "params": {"parent": "root"}},
            {"alias": "sub", "address": "<provider>.<service>.folders"}],
  "wirings": [{"to": "sub", "inbound": [{"from": "top", "src": "id", "as": "parent"}]}],
  "branches": [{"alias": "pick",
                "arms": [{"label": "deep", "when": {"left": "top.id", "op": "=", "right": "a"}},
                         {"label": "shallow"}],
                "gates": [{"arm": "deep", "to": "sub"}]}]
}'
```

An arm with no `when` takes every row left and must be last. Inside a cycle a gate fires only on the
run its branch caused, so a poll loop exits through a branch: gate the poll on the pending arm and the
detail read on the done arm. From Go: `NewBranch`, `NewArm`, `Otherwise`, `NewGate`, `WithBranch`.

### UNION ALL (`doc-union`)

Several `doc-graph` specs as one stream: each leg runs concurrently, legs line up by column name, and
one `--limit` covers the whole union. Each leg authenticates with its own provider's credentials. From
Go: `omnisdk.UnionAll(plans...)`.

Network name and region across all three clouds — one AWS region, one Google project, one Azure
subscription:

```bash
source cicd/vol/vendor-secrets/secrets.sh
./build/omnicli doc-union test/corpus/registry \
 '{"nodes":[{"alias":"n","address":"stackql_unstable_aws.ec2.vpcs"}],
   "projections":[{"alias":"n","select":[{"out":"name","field":"VpcId"},{"out":"region","literal":"'"${_AWS_REGION}"'"}]}],
   "args":{"params":{"region":"'"${_AWS_REGION}"'"}}}' \
 '{"nodes":[{"alias":"n","address":"stackql_unstable_google.compute.networks"}],
   "projections":[{"alias":"n","select":[{"out":"name","field":"name"},{"out":"region","literal":"global"}]}],
   "args":{"params":{"project":"'"${_GOOGLE_PROJECT_ID}"'"}}}' \
 '{"nodes":[{"alias":"n","address":"stackql_unstable_azure.network.virtual_networks"}],
   "projections":[{"alias":"n","select":[{"out":"name","field":"name"},{"out":"region","field":"location"}]}],
   "args":{"params":{"subscription_id":"'"${AZURE_SUBSCRIPTION_ID}"'"}}}'
```

A VPC's name lives in its tags, so the AWS leg reports its id; Google networks are global.

### LEFT JOIN across clouds

A node marked `outer` keeps every upstream row it matches nothing for, its columns absent; `on` says
what a match is — this node's column against a literal (`right`) or another node's column
(`right_col`). The other node's column reaches the joined one without a wiring.

AWS VPCs, each with the Google network and Azure virtual network of the same name, where one exists:

```bash
source cicd/vol/vendor-secrets/secrets.sh
./build/omnicli doc-graph test/corpus/registry '{
 "nodes":[
  {"alias":"a","address":"stackql_unstable_aws.ec2.vpcs"},
  {"alias":"g","address":"stackql_unstable_google.compute.networks","outer":true,
   "on":[{"left":"g.g_name","op":"=","right_col":"a.name"}]},
  {"alias":"z","address":"stackql_unstable_azure.network.virtual_networks","outer":true,
   "on":[{"left":"z.z_name","op":"=","right_col":"a.name"}]}],
 "projections":[
  {"alias":"a","select":[{"out":"name","field":"VpcId"},{"out":"aws_region","literal":"'"${_AWS_REGION}"'"}]},
  {"alias":"g","select":[{"out":"g_name","field":"name"}]},
  {"alias":"z","select":[{"out":"z_name","field":"name"},{"out":"z_region","field":"location"}]}],
 "args":{"params":{"region":"'"${_AWS_REGION}"'","project":"'"${_GOOGLE_PROJECT_ID}"'",
                   "subscription_id":"'"${AZURE_SUBSCRIPTION_ID}"'"}}
}'
```

```bash
source cicd/vol/vendor-secrets/secrets.sh
./build/omnicli doc-graph test/corpus/registry '{
 "nodes":[
  {"alias":"a","address":"stackql_unstable_aws.ec2.vpcs"},
  {"alias":"g","address":"stackql_unstable_google.compute.networks","outer":true,
   "on":[{"left":"g.g_name","op":"=","right_col":"a.aws_name"}]},
  {"alias":"z","address":"stackql_unstable_azure.network.virtual_networks","outer":true,
   "on":[{"left":"z.z_name","op":"=","right_col":"a.aws_name"}]}],
 "projections":[
  {"alias":"a","select":[{"out":"aws_name","field":"VpcId"},{"out":"aws_region","literal":"'"${_AWS_REGION}"'"}]},
  {"alias":"g","select":[{"out":"g_name","field":"name"}]},
  {"alias":"z","select":[{"out":"z_name","field":"name"},{"out":"z_region","field":"location"}]}],
 "args":{"params":{"region":"'"${_AWS_REGION}"'","project":"'"${_GOOGLE_PROJECT_ID}"'",
                   "subscription_id":"'"${AZURE_SUBSCRIPTION_ID}"'"}}
}'
```

The Google and Azure listings are each fetched once, not once per VPC: nothing they are asked for
depends on the VPC, so the join runs over their rows.

### Cross and listed joins

Two more ways to combine listings, each listing every table once:

- **Cross** — every row paired with every row: nodes with no wiring and no `on`. One empty listing
  empties the product; mark it `outer` to keep the rest. In SQL, `query.Cross`.
- **Listed** — an inner join matched on the rows: `on` without `outer`. A row survives only with a
  match, and nothing in `on` is sent as a parameter, even where the joined table's methods take it —
  so a listing is used where an inner join would ask once per row. In SQL, `query.Listed`; from Go,
  `omnisdk.NewMatchedNode`.

Every combination of VPC, Google network and Azure virtual network:

```bash
source cicd/vol/vendor-secrets/secrets.sh
./build/omnicli doc-graph test/corpus/registry '{
 "nodes":[
  {"alias":"a","address":"stackql_unstable_aws.ec2.vpcs"},
  {"alias":"g","address":"stackql_unstable_google.compute.networks"},
  {"alias":"z","address":"stackql_unstable_azure.network.virtual_networks"}],
 "projections":[
  {"alias":"a","select":[{"out":"aws_name","field":"VpcId"},{"out":"aws_region","literal":"'"${_AWS_REGION}"'"}]},
  {"alias":"g","select":[{"out":"g_name","field":"name"}]},
  {"alias":"z","select":[{"out":"z_name","field":"name"},{"out":"z_region","field":"location"}]}],
 "args":{"params":{"region":"'"${_AWS_REGION}"'","project":"'"${_GOOGLE_PROJECT_ID}"'",
                   "subscription_id":"'"${AZURE_SUBSCRIPTION_ID}"'"}}
}'
```

Only the networks named alike in all three clouds:

```bash
./build/omnicli doc-graph test/corpus/registry '{
 "nodes":[
  {"alias":"a","address":"stackql_unstable_aws.ec2.vpcs"},
  {"alias":"g","address":"stackql_unstable_google.compute.networks",
   "on":[{"left":"g.g_name","op":"=","right_col":"a.aws_name"}]},
  {"alias":"z","address":"stackql_unstable_azure.network.virtual_networks",
   "on":[{"left":"z.z_name","op":"=","right_col":"a.aws_name"}]}],
 "projections":[
  {"alias":"a","select":[{"out":"aws_name","field":"VpcId"},{"out":"aws_region","literal":"'"${_AWS_REGION}"'"}]},
  {"alias":"g","select":[{"out":"g_name","field":"name"}]},
  {"alias":"z","select":[{"out":"z_name","field":"name"},{"out":"z_region","field":"location"}]}],
 "args":{"params":{"region":"'"${_AWS_REGION}"'","project":"'"${_GOOGLE_PROJECT_ID}"'",
                   "subscription_id":"'"${AZURE_SUBSCRIPTION_ID}"'"}}
}'
```


### Memory

Documents never outlive planning. A document is parsed, its exchange resolved, and the document
dropped; a resolved exchange is self-contained (~7 KB of templates and programs). So a query spanning
several services and providers costs one exchange each, not one document each — 20 methods ≈ 140 KB,
whatever the documents weighed. Execution holds no documents at all.

### Known gaps

- **Rows only where `objectKey` is declared** (244 of the methods). Where it is absent the row path
  lives in the response schema at `openAPIDocKey`, which is not walked yet — those return one row of
  the whole response envelope.
- **One page only.** The document reads its next-page token from the *transformed* body
  (`$.next_page_token`) while the HTTP layer's continuation reads the decoded wire response.
- **Listing parses documents.** Browsing is correct but re-parses to enumerate; the metadata is a few
  hundred KB and wants an index.

## Generic DTO command

`run <method-path> '<args-json>'` — the JSON deserializes straight into `omnisdk.Args` via Go's intrinsic `encoding/json` (`{"params":{…},"auth_by_provider":{"<provider>":{…}},"endpoint":"…","tuning":{…}}`, field names case-insensitive). `--out`/`--log` and any tuning flags still apply; the JSON may also carry `endpoint`/`tuning`. Discover a method's params first with `./build/omnicli method <path>`.

**Auth** flows entirely from the `auth` object and defaults to the canonical env vars, so it's optional. Each credential resolves **inline value → named env var → file**, and each env-var/file name defaults to the provider's canonical variable — so omit `auth` to use the standard environment, or inject secrets per-request inline: AWS `{"access_key_id":"…","secret_access_key":"…","session_token":"…"}`, GCP `{"credentials":"<SA JSON>"}` or `{"credentialsfilepath":"/path/key.json"}`, Azure `{"tenant":"…","client_id":"…","client_secret":"…"}` (or `{"type":"bearer","credentials":"<token>"}`). To point at a non-canonical env var instead of a value, use the `*_env_var` fields (e.g. `"access_key_id_env_var":"MY_AWS_KEY"`).

```bash
# 1) All buckets across the WHOLE GCP org (every project under the org) — REST.
_now="$(date +%s)" && ./build/omnicli run google.storage.buckets.list \
  '{"params":{"google_org":"'"${_GOOGLE_ORG_ID}"'"}}' \
  --out "./cicd/out/dto-buckets-org-${_now}.jsonl" --log "./cicd/out/dto-buckets-org-${_now}.log"

# 2) Same whole-org audit over the gRPC Storage API (proto-only serde). Transport is chosen by config
#    (grpc_target); rows are IDENTICAL to (1). Same SA key (GOOGLE_APPLICATION_CREDENTIALS) → in-process OAuth.
_now="$(date +%s)" && ./build/omnicli run google.storage.buckets.list \
  '{"params":{"google_org":"'"${_GOOGLE_ORG_ID}"'","grpc_target":"storage.googleapis.com:443"}}' \
  --out "./cicd/out/dto-buckets-org-grpc-${_now}.jsonl" --log "./cicd/out/dto-buckets-org-grpc-${_now}.log"

# 3) A single project — REST, then the same project over gRPC.
_now="$(date +%s)" && ./build/omnicli run google.storage.buckets.list \
  '{"params":{"google_project":"'"${_GOOGLE_PROJECT_ID}"'"}}' --out "./cicd/out/dto-buckets-proj-${_now}.jsonl"

_now="$(date +%s)" && ./build/omnicli run google.storage.buckets.list \
  '{"params":{"google_project":"'"${_GOOGLE_PROJECT_ID}"'","grpc_target":"storage.googleapis.com:443"}}' \
  --out "./cicd/out/dto-buckets-proj-grpc-${_now}.jsonl"

# 4) AWS S3 buckets, with run tuning (--limit) supplied IN the same JSON object.
_now="$(date +%s)" && ./build/omnicli run aws.s3.buckets.list \
  '{"params":{"region":"'"${_AWS_REGION}"'"},"tuning":{"Limit":25}}' --out "./cicd/out/dto-aws-${_now}.jsonl" \
  --log "./cicd/out/dto-aws-${_now}.log"

# 5) Azure storage accounts with config-driven auth carried IN the DTO (no --auth flag).
_now="$(date +%s)" && ./build/omnicli run azure.storage.containers.list \
  '{"auth_by_provider":{"azure":{"type":"client_credentials","token_url":"https://login.microsoftonline.com/'"${AZURE_TENANT_ID}"'/oauth2/v2.0/token","client_id_env_var":"AZURE_CLIENT_ID","client_secret_env_var":"AZURE_CLIENT_SECRET","scopes":["https://management.azure.com/.default"]}}}' \
  --out "./cicd/out/dto-azure-cc-${_now}.jsonl"

# 6) The CROSS-CLOUD COMPOSITE as one method: AWS + Azure + GCP in a single select. Params are the
#    union of the legs' scope inputs (region required; exactly one of google_project/google_org for
#    the GCP leg; Azure needs none — its scope is the SP's reach). Same rows as blob-audit-shallow.
_now="$(date +%s)" && ./build/omnicli run omni.storage.buckets.list \
  '{"params":{"region":"'"${_AWS_REGION}"'","google_project":"'"${_GOOGLE_PROJECT_ID}"'"}}' \
  --out "./cicd/out/dto-omni-${_now}.jsonl" --log "./cicd/out/dto-omni-${_now}.log"

# ...or org-wide for the GCP leg.
_now="$(date +%s)" && ./build/omnicli run omni.storage.buckets.list \
  '{"params":{"region":"'"${_AWS_REGION}"'","google_org":"'"${_GOOGLE_ORG_ID}"'"}}' \
  --out "./cicd/out/dto-omni-org-${_now}.jsonl"

# 
_now="$(date +%s)" && ./build/omnicli run omni.storage.buckets.list \
  '{"params":{"region":"'"${_AWS_REGION}"'","org":"'"${_GOOGLE_ORG_ID}"'"}}' \
  --out "./cicd/out/dto-omni-org-${_now}.jsonl"
```

### Document naming and JSON request bodies

A provider's `config.snake_case_aliases` controls response column presentation, including `SELECT *`.
Native response names remain usable in explicit projections and graph bindings. A method's
`request.nativeCasing` enables resolving snake parameter and body keys against declared wire names;
headers, query parameters, and JSON properties retain those wire names on the request.

JSON request bodies use the operation's declared schema for scalar coercion before sending. Invalid
numbers, fractional integer values, and invalid boolean values return an error before the resource
request. Unknown body properties are preserved. A method's JSON `request.base` supplies missing
structured body fields; explicit fields override those defaults, and raw bodies remain complete
payloads. Replacement mutations use `query.NewReplace` and the resource's `replace`
method mapping; updates use its `update` mapping.

When equally applicable UPDATE methods include a declared partial update, that operation is selected.
Other tied mutation methods remain an error; an explicit method pin resolves the choice.

### Split registry documents

Open a provider bundle through the document catalog when it contains external references. The
catalog follows provider `resources` references and method operation pointers into the declared
OpenAPI files, including `services-split` layouts. Each operation uses its own document's schemas
and path-level parameters. References stay within the provider bundle; remote references are not
fetched. External document cache entries include file metadata so rewritten documents are reloaded.

Legacy resources without an explicit SQL verb mapping use the registry's conventional method names.
An explicit empty mapping stays disabled. Server variables remain explicit inputs, including when
they are bound through a qualified table name.

Request translation and query-parameter transposition use the nearest declaration: method,
resource, then document. This includes AWS Query GET-to-POST translation before signing.
Declared JSON request-body fields are addressable as inputs; SQL `data__` names identify body
fields. Strings containing JSON arrays or objects are decoded when the schema requires that shape.
Constant function expressions can supply mutation values and equality-bound request parameters.

### OCI and GraphQL documents

OCI documents declaring `oci_signing_v1` use RSA request signing through the shared HTTP transport.
An `auth_by_provider` entry can supply `type: "oci_signing_v1"`, `tenancy_ocid`, `user_ocid`,
`fingerprint`, and `private_key_path` (or inline `private_key`). Credential fields also accept named
environment variables. Alternatively, supply `config_file_path` and `profile`. Partial explicit
raw credentials return an error rather than switching to a configuration profile.

GraphQL operations declaring `x-stackQL-graphQL` support cursor-after, keyset, offset and page-info
continuation. Their HTTP requests share provider authentication, retries and request deadlines.
JSON selection supports nested properties, wildcards, array indices and slices. A repeated cursor
or a missing cursor while `hasNextPage` is true returns an error.

### SQL adapter read hints

`Args.ReadHintsByAlias` preserves SQL projection order, ORDER BY, LIMIT, OFFSET and count intent
across an adapter's staging boundary. The SDK sends only controls the document declares and avoids
remote OFFSET before local filtering, joins, aggregation or unsupported ordering. An adapter must
check the optional `ReadEffects` interface on its returned rows and subtract `AppliedOffset()`
from the offset it applies locally. Omitting hints retains the existing local behavior.

`DocServices` returns declared provider service metadata, including services whose operation files
are absent. `DocCatalog` continues to enumerate locally addressable services and exchanges.

The StackQL host sets `Args.LegacyPagination` to match any-sdk: native `x-ms-pageable` hints alone
do not enable next-link traversal. Explicit `x-stackQL-config.pagination` remains authoritative.
Other SDK callers retain native inference by default. An explicit URL continuation is followed
as declared; the SDK does not rewrite its destination.

MXJ programs receive numeric and boolean XML scalars using the legacy number-before-boolean
conversion rules. Large integral identifiers remain exact strings. This conversion belongs to
the program's input transformation; bindings themselves continue transferring values unchanged.

### Analyzer-resolved relations

A front end can resolve a subquery, database table or another read source before handing a graph
to Omni. Declare its output columns and explicit inputs with `NewRelation`, supplying an opener
with signature `func(context.Context, map[string]any) (Rows, error)`. Use the returned relation as
a `Table` during `ResolveIn`, and register it under its exact address in `Args.Relations` when
calling `NewGraphQuery`. That address does not require a provider bundle.

The opener runs only during execution and receives declared inputs, including values bound from
upstream exchanges. Internal join keys and unrelated query inputs are not passed to it. The caller
must honor cancellation, support independent concurrent opens, and return a cursor whose `Close`
releases its resources. Omni owns that cursor after a successful open. Errors remain query errors;
registered read handles cannot be mutation targets.

A thin subquery relation can open another Omni plan. A relation containing aggregation, DISTINCT,
window functions, or ORDER BY/LIMIT must implement those operations inside its own boundary before
returning rows. Registering a handle does not authorize flattening that boundary or executing a
recursive CTE through an acyclic graph. SQL parsing, name resolution and database metadata remain
the front end's responsibility.

The StackQL adapter uses this seam for stored views, materialized views, user tables and
nonrecursive CTEs. It resolves storage metadata and executes backend SQL in the host repository.
CTE definitions retain lexical scope and their own aggregation/order/limit boundaries; stored view
definitions do not inherit a caller's CTE names. No database connection or driver enters Omni.


The StackQL adapter also places an `INSERT … SELECT` source behind a read handle. Its WHERE,
joins and relational operations run before source rows reach the mutation exchange. Planning
remains lazy. An empty source sends no mutation requests. The adapter rejects asynchronous
DELETE with RETURNING before dispatch.

Optional `ServerEnvironmentBindings` metadata exposes only explicit `x-stackQL-envVar`
annotations. A host may resolve those names and add ordinary query bindings before calling
`ResolveIn`; SQL bindings take precedence. `DocMethod.ServerEnvironment` supports the same host
policy for SHOW METHODS. Omni does not read the environment or apply server scope defaults.


A host can supply `Args.MutationCompletion` to follow accepted graph mutations before their
RETURNING projection. It receives private input/response maps and must support concurrent calls
and cancellation. Returning nil emits no resource row. Failure retains an unknown outcome and
never retries the original mutation.

The StackQL adapter uses this for explicit `/*+ AWAIT */` Google Compute mutations. It matches
operation and target links against declared GET paths in the original provider/service, preserves
explicit scope, polls at ten-second intervals with a ten-minute overall deadline, and reads the
finished resource before RETURNING. Awaited DELETE reports progress without reading a deleted
resource. Other providers require their own completion implementation. Storage and database
handles remain host-owned.

StackQL's read policy maps HTTP 404 to an empty resource read while retaining its diagnostic.
Sibling reads continue, and an unmatched LEFT JOIN can feed INSERT SELECT. This is host policy:
Omni remains strict by default, and mutation/authentication failures are never suppressed by it.

The StackQL adapter also resolves explicitly configured external SQL connections into read
relations, including their information-schema objects. It discovers columns with a bounded
metadata query and opens data rows only during execution. Connection lookup, quoted SQL,
database drivers and cursor handling stay in the host; Omni receives the same `Relation`
interface used for other sources.

Bindings transfer values into transformation inboxes; input transformations own their conversion
into request fields. A slot already supplied by an explicit constant or fan-out does not acquire
another producer merely because a different required slot is missing. Join conditions still
constrain which rows match. The host selects declared document-view variants from the SQL dialect
and explicitly supplied required inputs. Literal view inputs can be replaced by caller bindings;
column-to-column dependencies and business predicates remain intact.

## Opt-in endpoint selectors

A server variable can declare an environment selector and its own applied fallback. This does not
apply ordinary OpenAPI server defaults, change existing required inputs, or read scope from the
process environment inside the document parser:

```yaml
servers:
  - url: https://{account_host}
    variables:
      account_host:
        default: accounts.cloud.example.com # documentation only
        x-stackQL-envVar: EXAMPLE_ACCOUNT_HOST
        x-stackQL-envVarSelector:
          envVar: EXAMPLE_CLOUD
          default: aws
          values:
            aws: accounts.cloud.example.com
            azure: accounts.azure.example.com
```

The host leaves an explicit SQL input intact, then supplies an alias parameter default if available.
For any remaining server variable it calls `NewServerVariableResolver(spec).Resolve(name, lookup)`.
The resolver checks the declared direct environment override, then the selector environment value,
then the selector's declared default key. Missing configuration remains unresolved. An unlisted
selector value or an invalid default key is an error, with deterministic diagnostics listing the
accepted keys. Keys are case-sensitive; environment values are whitespace-trimmed and resolved
values lose trailing slashes. An empty direct override does not hide a selector fallback.

`ServerVariableSpec` and `EnvVarSelector` are data-only DTOs. `NewServerVariableResolver` returns the
`VariableResolver` interface with `Declared()` and `Resolve()` methods; DTOs do not carry behavior.
`ServerVariableSpecs` is optional metadata on requests, described method signatures and method
information. `DocMethod.ServerVariables` exposes it for discovery. Each accessor copies nested
selector maps. `ServerEnvironmentBindings` and `ServerTransportDefaults` remain unchanged.

```go
specs := signature.(omnisdk.ServerVariableSpecs).ServerVariableSpecs()
resolver := omnisdk.NewServerVariableResolver(specs["account_host"])
value, resolved, err := resolver.Resolve("account_host", os.LookupEnv)
// The host handles err, and supplies value as an ordinary input only when resolved.
```

A selector is resolved by the host for SELECT, mutations, EXEC and SHOW METHODS. The host must
apply the same precedence on every path, including required-input reporting: SQL, alias params,
direct environment override, selector environment choice, selector default, otherwise required.
Resolved SQL-wide inputs and IN fan-out remain authoritative over alias defaults in the SDK graph.
A provider document alone does not bind server inputs in `NewGraphQuery` or `NewSelectFromCatalog`.
The StackQL companion must consume this SDK API and perform those host bindings before `ResolveIn`
or graph compilation. Old hosts continue to see only the previous metadata.

OAuth token endpoints can declare the same variables under `config.auth.variables`:

```yaml
config:
  auth:
    type: oauth2
    grant_type: client_credentials
    token_url: https://{account_host}/oidc/accounts/{{ .__env__EXAMPLE_ACCOUNT_ID }}/v1/token
    variables:
      account_host:
        x-stackQL-envVar: EXAMPLE_ACCOUNT_HOST
        x-stackQL-envVarSelector:
          envVar: EXAMPLE_CLOUD
          default: aws
          values:
            aws: accounts.cloud.example.com
            azure: accounts.azure.example.com
```

Only annotated auth variables enter `AuthDefaults.TokenURLVariables`; an OpenAPI default alone does
not opt in. For the document's client-credentials token URL, Omni resolves referenced declared
variables through `os.LookupEnv`, then expands the existing `{{ .__env__NAME }}` references.
Unresolved declared placeholders fail before any token request. A runtime `Auth.TokenURL` overrides
the document endpoint and bypasses its variable declarations, so aliases can choose independent
OAuth endpoints. Server alias params are not implicitly spliced into token URLs: supply the alias's
explicit auth token URL when that endpoint differs per tenant.

Optional `ServerTransportDefaults` metadata exposes only a declared HTTP or HTTPS URL-scheme
default. The host can bind that value before resolution; an explicit SQL value wins. This does
not apply host, cluster, account, region or other scope defaults, and the SDK itself never
substitutes the transport default. `DocMethod.TransportDefaults` exposes the same discovery
metadata.

## Optional API row cache

`Args.ReadCache` opts document-driven reads into `pkg/rowcache`. It caches transformed
API rows before input echoing, SQL projection, filters and joins. It is not a query-result
cache. Mutations, local commands, polls and reads with a positive page/row cap bypass it.
SQL pushdown is disabled for cacheable graph reads so a projection or filter cannot poison
an entry used by another query. Authentication exchanges remain outside this cache.

```go
cache, err := rowcache.NewMemory(appContext,
    rowcache.Config{TTL: 5 * time.Minute, GCInterval: 30 * time.Second},
    rowcache.MemoryConfig{MaxBytes: 64 << 20, MaxEntryBytes: 4 << 20, MaxEntries: 1024})
if err != nil {
    return err
}
defer cache.Close()
args.ReadCache = cache
args.ReadCachePartition = "tenant-a/principal-a" // explicitly chosen by the host
```

The partition is required and must separate authorization contexts that cannot share rows.
Keys also include the resource, selected method, source-document fingerprint, resolved
request/response metadata, endpoint and bound request inputs. Changing the document,
request or partition prevents reuse. The memory store retains key digests, not raw request
credentials. Response data belongs only to this disposable cache, never to an intent
journal or ledger. Cached values remain snapshots until TTL expiry; writes do not imply
invalidation or read-your-writes behavior. Hosts needing immediate freshness must bypass
or change their partition after mutations.

Rows stream to the caller as they arrive. A private cache transaction receives copies and
publishes atomically only after successful API completion. Failed pages, ignored HTTP
errors, cancellation and incomplete producer cursors do not publish partial entries.
Closing an outer query may leave a valid cache entry if its API producer already completed.
Successful empty results are cacheable. Lookup/write failures fall back to live execution;
a failure while reading an existing hit is returned rather than silently truncating rows
or replaying already emitted rows. An optional `rowcache.Observer` receives cache errors.

The standard-library-only package has no SQL, HTTP or System G dependency. `rowcache.Store`
and `Transaction` allow host-owned storage. `rowcache.New` owns a collector but not an
external store; the host owns that store's lifecycle. The memory implementation uses an
expiry heap and LRU eviction, with one shared budget for committed data and pending writes.
Its costs include estimated container overhead; they are not exact process RSS. Oversized
entries stop caching while their live reads continue. Defaults are five minutes TTL,
thirty seconds between collections, 64 MiB total, 4 MiB per entry and 1024 entries/pending
writers. No collector or cache wrapper is created when the opt-in is absent.

A host adapting an existing complete snapshot cache may set `ReadCacheLookupOnly`.
Snapshot hits are reused even when live requests have a page cap; misses obey that
cap and never write an entry. The host retains snapshot storage and expiry ownership.
Normal cache mode continues to bypass capped reads entirely.

Each managed cache owns one GC worker, independent of queries. Closing it or cancelling
its application context stops and joins that worker; closing a query does neither. Existing
hit readers retain their snapshots through eviction. The existing StackQL analytics SQL
namespace cache requires a separate host adapter; enabling this API does not implicitly
connect or change those tables.

## Caller access management

Caller authentication, principal directories and authorization are separate from provider
credentials. For opt-in CLI configuration, library sessions, policy resource/action names and
the current StackQL integration boundary, see [access management](access_management.md).

## Resource bindings

IaC self references, explicit user inputs and environment/context values are documented in
[resource bindings](resource_bindings.md).

For host integration, see the [StackQL IaC and opt-in access briefing](stackql_iac_access_integration.md),
including the SQL principal directory, caller-context wiring and reader-policy Robot acceptance matrix.

[Provider sessions and secrets](provider_sessions_and_secrets.md) covers explicit multi-account
bindings, shared tenancy concurrency, session auth mutation and injected secret storage.
