# Caller access management

Caller authentication is separate from provider authentication. A provider credential does not grant
its holder permission to execute operations. The SDK requires an explicit `ClientContext` for each call.

The public packages are `public/authentication`, `public/principal`, and `public/authorization`.
Authentication returns an issuer-qualified identity. A directory resolves it to an immutable principal
snapshot. A Casbin authorizer evaluates that principal and its directory-owned groups; policy does
not maintain a second membership graph.

## Library use

At host startup, share one factory across requests.

```go
factory := omnisdk.NewClientContextFactory(omnisdk.ClientOptions{
    Limits: omnisdk.ClientLimits{Host: 32, Queue: 4096},
})
```

For each protected query, authenticate and resolve the caller before constructing the call.

```go
identity, err := authenticator.Authenticate(ctx, evidence)
if err != nil { return err }
caller, err := authorization.NewSession(ctx, identity, directory, authorizer)
if err != nil { return err }
call, err := factory.NewCall(ctx, omnisdk.CallBinding{
    Subject: caller.Principal().ID(), Tenant: tenant, Issuer: identity.Issuer(),
    Method: method, Caller: caller, Providers: providerArgs, Expires: expiry,
})
if err != nil { return err }
defer call.Close()
plan, err := omnisdk.NewGraphQuery(call, registry, graph, omnisdk.Args{RequireCaller: true})
if err != nil { return err }
rows, err := plan.Open(call)
if err != nil { return err }
defer rows.Close()
// Consume rows here.
```

Create the factory once per host. Supply verified tenant, authentication method, expiry and
provider configuration from the host. Close rows before closing their call. If you return a
cursor, transfer both cleanup obligations to its owner. A plain Go context cannot open a plan.

Authentication implementations:

- Static bearer credentials: `NewBearer` accepts SHA-256 digests of independently generated,
  high-entropy tokens. This is not a password-storage scheme. Comparison uses constant-time digest
  comparison, and errors never contain the submitted token.
- JWT: `NewJWT` requires an issuer, audience, algorithm allowlist, and key resolver. Signature,
  expiration (required), not-before, and issued-at validity are checked using golang-jwt. Key loading
  and rotation belong to the application; no discovery or token issuance is performed.
- mTLS: `NewMTLS` validates client certificates against explicit roots with client-auth usage before
  invoking the application's identity mapper. Supply the real, completed connection's TLS state;
  never construct it from client headers. Certificate revocation is an application/transport concern.
- Local OS: `NewLocalOS` resolves this process's effective UID (current user SID on Windows). It accepts no username or remote
  evidence. The issuer should distinguish machines/authentication domains. Group membership comes
  from the configured directory, rather than being silently imported from the OS.

Directories and policies are snapshots for each established session. A subsequent session resolves
current membership; an existing session does not change underneath concurrent operations. Establish
new sessions at the application's chosen request/session boundary. JWT validity is checked when the
session is established; applications control session lifetime.

## Policy vocabulary

`authorization.NewCasbin` takes JSON-compatible `Rule` values. Subjects are `user:<principal ID>` or
`group:<directory group>`. Resources use Casbin glob matching: `*` matches one path segment and `**`
can span segments. Actions match exactly, or use `*`. Rules grant access; absent permission denies.

| Resource | Action | Boundary |
| --- | --- | --- |
| `command/omnicli/<command>` | `execute` | CLI entry point, including discovery commands |
| `operation/<provider>/<exchange name>/<operation ID>` | `execute` | Each compiled document operation, including generated dependencies and completion polls |
| `credential/<provider>` | `use` | Use of that provider's configured credentials |
| `tenancy/<provider>/<tenancy>` | `use` | Explicit provider-alias binding, in addition to provider and operation permissions |
| `credentials` | `reveal` | CLI `--show-credentials`, separate from credential use |
| `native/<provider>/<exchange name>` | `execute` | Hand-authored catalog exchange |
| `transport/http/<host[:port]>` | HTTP method | Native/unclassified HTTP request |
| `transport/grpc/<target>` | RPC method | Native/unclassified gRPC request |
| `relation/<address>` | `read` | Application-supplied relation handle |
| `collection/<name>` | `read`, `converge`, `destroy`, `recover` | Ledger inspection and durable collection operations |
| `function/<name>` | `execute` | Application-supplied table-function execution |
| `intrinsic/sleep` | `execute` | Published cancellable delay |

Exchange names and operation IDs are the document's identifiers, not necessarily SQL resource names.
Direct document queries supply their explicit provider to compilation. Protected document compilation without an explicit provider or operation identifier is
unclassified and fails closed; no `unscoped` permission is inferred. A document operation's authorization covers its own transport requests; its separately
compiled dependencies require their own authorization. Native transports also require explicit
transport permissions. Provider token exchanges require provider credential permission.

The shared executor checks permission before invoking an operation factory or writing mutation
intent. A denied mutation remains classified as not attempted. Nested execution inherits only exact
successful resource/action grants, avoiding repeated policy evaluation; different dependencies still
require their own grants. Changing the caller clears inherited grants and transport approval.
Policy errors and missing/incomplete declarations fail closed, even under a wildcard policy.
Read caches do not bypass document authorization. A host must separately authorize operations that
it performs itself, including database administration and SQL inside opaque relation handles.

Provider documents, endpoint overrides, and custom relation implementations are trusted application
configuration. Do not let an untrusted caller replace an allowed document with arbitrary executable
content or redirect an allowed operation to an arbitrary endpoint.

## Shared execution gate

All exchange wrappers inherit `Access()` from `plan.ExchangeSpec`; the executor applies it to roots,
bound stages, cycles and admission alternatives. An undeclared exchange cannot run in a protected
context. Only explicitly marked internal planner scaffolding is exempt from separate permissions;
its published children remain independently protected. New commands declare permissions rather
than implementing authorization loops.

Direct SDK ledger and relation reads use the same gate. A host-provided queryable plan can inherit
it too:

```go
protected := omnisdk.WithPermissions(plan, args, authorization.Permission{
    Resource: "relation/local.inventory", Action: "read",
})
rows, err := protected.Open(call)
```

`authorization.Authorize(ctx, permissions...)` exposes the same gate for host execution boundaries
and returns the inherited context. It requires an established caller session. `authorization.Check`
is its single-permission convenience form. Constructors and document/schema inspection helpers are
not execution endpoints; applications publishing them as queries must apply their host query gate.

The default factory requires a resolved caller. Standalone hosts can explicitly select
TrustedLocal and use omnisdk.LocalBinding() for the process owner. Never retry a denied
request using the local identity.

## Omni CLI

All commands accept `--access-config <file>` and, for bearer or JWT authentication,
`--caller-token-env <environment-variable-name>`. The token is read from that named variable, not a
command-line argument. The CLI reads the file; constructors perform no filesystem access.

Inspect the authenticated directory identity and memberships with:

```bash
omnicli whoami --access-config access.json --caller-token-env OMNI_CALLER_TOKEN
omnicli groups --access-config access.json --caller-token-env OMNI_CALLER_TOKEN
```

Outputs are JSONL: `{"principal":"alice"}` and `{"groups":["readers"]}`. An empty
membership list is `{"groups":[]}`. Both require a configured authenticated session and their
respective `command/omnicli/whoami` or `command/omnicli/groups` `execute` permission. They never
infer an OS or provider identity when access management is disabled. The same commands work
with an OS-authentication configuration without `--caller-token-env`.

### Verify locally with OS authentication

From the repository root on macOS or Linux, paste the following. It builds the CLI and creates a
temporary configuration bound to your effective OS user. `demo` is a directory group declared by
this example, not a discovered OS or cloud-provider group. No provider credentials are needed.

```bash
omni_check_dir=$(mktemp -d)
go build -o "$omni_check_dir/omnicli" ./cmd/omnicli

python3 - "$omni_check_dir/access.json" <<'PYCONFIG'
import json, os, pwd, sys

name = pwd.getpwuid(os.geteuid()).pw_name
config = {
    "issuer": "local-terminal",
    "mechanism": "os",
    "directory": {
        "groups": ["demo"],
        "principals": [{
            "id": name,
            "identities": [{
                "issuer": "local-terminal",
                "subject": str(os.geteuid())
            }],
            "groups": ["demo"]
        }]
    },
    "rules": [
        {"subject": f"user:{name}", "resource": f"command/omnicli/{cmd}",
         "action": "execute"}
        for cmd in ["whoami", "groups"]
    ]
}
with open(sys.argv[1], "w") as f:
    json.dump(config, f)
PYCONFIG

"$omni_check_dir/omnicli" whoami --access-config "$omni_check_dir/access.json"
"$omni_check_dir/omnicli" groups --access-config "$omni_check_dir/access.json"
```

Expect `{"principal":"<your username>"}` and `{"groups":["demo"]}`. Ordinary CLI commands
remain unchanged when `--access-config` is absent; these introspection commands require an
authenticated session. Remove the temporary files afterwards with `rm -r "$omni_check_dir"`.

### Bearer configuration

Configuration format:

```json
{
  "issuer": "example-local",
  "mechanism": "bearer",
  "tokens": [{"subject": "alice", "sha256": "<64 hexadecimal digest characters>"}],
  "directory": {
    "groups": ["readers"],
    "principals": [{
      "id": "alice",
      "identities": [{"issuer": "example-local", "subject": "alice"}],
      "groups": ["readers"],
      "attributes": {"team": "operations"}
    }]
  },
  "rules": [
    {"subject": "group:readers", "resource": "command/omnicli/whoami", "action": "execute"},
    {"subject": "group:readers", "resource": "command/omnicli/groups", "action": "execute"},
    {"subject": "group:readers", "resource": "command/omnicli/doc-select", "action": "execute"},
    {"subject": "group:readers", "resource": "operation/demo/list/listItems", "action": "execute"},
    {"subject": "group:readers", "resource": "credential/demo", "action": "use"}
  ]
}
```

The example grants only the trusted `listItems` method; use the actual safe method IDs from your documents. `mechanism: "os"` uses the effective UID as the
subject and requires no tokens or token-env flag. JWT is also supported by the CLI as shown below; mTLS remains a library/transport integration.

### JWT configuration

Use `mechanism: "jwt"`, the same `directory` and `rules` structure, and this verification configuration
instead of `tokens`:

```json
{
  "issuer": "https://your-trusted-issuer.example",
  "mechanism": "jwt",
  "jwt": {
    "audience": "stackql",
    "algorithms": ["RS256"],
    "keys": [{
      "kid": "key-2026-01",
      "algorithm": "RS256",
      "public_key_pem": "-----BEGIN PUBLIC KEY-----\n<PKIX public key base64>\n-----END PUBLIC KEY-----\n"
    }]
  },
  "directory": {
    "groups": ["readers"],
    "principals": [{
      "id": "alice",
      "identities": [{"issuer":"https://your-trusted-issuer.example", "subject":"alice-subject"}],
      "groups": ["readers"]
    }]
  },
  "rules": [
    {"subject":"group:readers", "resource":"command/omnicli/whoami", "action":"execute"},
    {"subject":"group:readers", "resource":"command/omnicli/groups", "action":"execute"},
    {"subject":"group:readers", "resource":"command/omnicli/doc-run", "action":"execute"},
    {"subject":"group:readers", "resource":"operation/demo/list/listItems", "action":"execute"},
    {"subject":"group:readers", "resource":"credential/demo", "action":"use"}
  ]
}
```

The PEM placeholder must be replaced by a real public verification key. RSA keys require at least
2048 bits and `RS256`; Ed25519 keys use `EdDSA`. Each `kid` is required and unique and each key's
algorithm must be explicitly allowed. The CLI accepts PKIX `PUBLIC KEY` PEM blocks, not private keys,
shared-secret HMAC keys or token-supplied key URLs. Configure key rotation through trusted deployment
configuration. `issuer`, `audience` and expiry are verified before directory lookup; token groups
never supply membership. There is no built-in privileged interpretation of a group named `readers`:
the explicit policy gives it only the trusted read operations listed above.

Pass a JWT from a securely populated environment variable:

```sh
build/omnicli whoami --access-config access-jwt.json --caller-token-env STACKQL_CALLER_JWT
build/omnicli groups --access-config access-jwt.json --caller-token-env STACKQL_CALLER_JWT
```

Do not put tokens in command-line arguments, logs or test artifacts. Enabled access never falls back
to an unprotected caller when verification fails. The CLI creates a fresh session per invocation;
long-running hosts must enforce their own session lifetime and reauthentication boundaries.

Unknown configuration fields, duplicate identities/principals/groups, undeclared memberships,
missing credentials, and failed directory lookups are initialization errors. Configuration and policy
are read anew on each CLI invocation. There is no directory/policy cache or background reload.

## StackQL adapter

The companion StackQL change adds `internal/stackql/accessmanagement.NewDirectory`, returning the
same `principal.Directory` against its configured SQL engine, and an explicit `InitializeSchema`
administration function. It stores issuer-qualified identity bindings, principals, attributes,
groups and membership in host-owned tables. Resolution uses one parameterized query and returns a
fresh immutable snapshot. Omni imports no database driver or SQL implementation for this feature.

This adapter does not by itself enable StackQL authentication. StackQL's transport-specific caller
configuration, session propagation, policy administration and authorization of its non-Omni
operations still need wiring before advertising protected StackQL entry points. Enabling the SDK
session on only one execution path would not protect the application as a whole.

## Black-box verification

`test/robot/access.robot` runs `whoami` and `groups` through the compiled CLI with bearer and
local OS authentication, and checks empty memberships and fail-closed authentication, directory
and policy decisions. It is included in the standard `test/robot/run.sh` suite. See
[Robot instructions](../../test/robot/robot.md#caller-access-management) for the focused command.

`test/robot/jwt_access.robot` adds signed Ed25519/RSA caller authentication and reader-only policy
checks through real CLI processes. It verifies allowed reads, denied INSERT/UPDATE/DELETE/EXEC and
IaC, invalid JWTs, directory-owned groups and permission changes, observing provider calls externally.
The test uses the SDK memory directory. The host RDBMS/transport acceptance matrix is in the
[StackQL agent integration briefing](stackql_iac_access_integration.md).

[Provider sessions and secrets](provider_sessions_and_secrets.md) describes mutable provider auth
snapshots and per-tenancy request controls. Hosts must authorize binding/auth edits and secret-store
operations explicitly; the low-level Store and ClientSession interfaces do not grant those privileges.
