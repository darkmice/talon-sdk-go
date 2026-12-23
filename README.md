# talon-sdk-go

Go bindings for the Talon embedded database engine.

## Remote Server client without cgo

Server-only applications should import the dedicated pure-Go package. It does
not compile or link the embedded database or native Talon library, and is
verified in CI with `CGO_ENABLED=0`:

```go
import (
    "time"

    server "github.com/darkmice/talon-sdk-go/server"
)

client, err := server.NewServerClient(server.ServerClientConfig{
    BaseURL: "https://talon.internal.example",
    Token:   token,
    Timeout: 10 * time.Second,
})
if err != nil {
    return err
}
defer client.Close()

health, err := client.Health(ctx)
```

The package owns the typed HTTP contracts for health, KV set/get/delete/
exists/setnx, conditional transaction v2, exact receipt lookup, conditional
point-read v1, bounded same-snapshot read v1, and leased conditional prefix-scan
v1, plus the versioned SQL/query surface with exact DECIMAL. The root package
keeps the existing `talon.NewServerClient` API as a compatibility wrapper, but
importing the root package still includes the embedded DB/cgo surface.

Prefix scans use a stable request ID and an opaque, node-local continuation
cursor. Continue only through the sealed request; `cursor_unavailable` means
the caller must abandon that scan and begin a replacement scan with a new
request ID. The client never silently falls back to a fresh snapshot:

```go
scan, err := server.NewConditionalPrefixScanRequest(
    "outbox-worker-scan-1",
    "tenant-outbox",
    []byte("pending/"),
    128,
    &requiredRevision,
)
if err != nil {
    return err
}
page, err := client.ConditionalPrefixScan(ctx, scan)
if err != nil {
    return err
}
next, ok, err := page.Continuation(scan)
```

Revision-stream operations are not part of the Server HTTP client. They remain
embedded-DB APIs until Talon defines and releases a separately versioned HTTP
transport contract; the Server package does not emulate them with repeated
point or snapshot reads.

### Server SQL and exact DECIMAL

`ServerClient.Query` sends one versioned SQL statement over `POST /api/sql`.
The payload version (`ServerSQLVersion`, currently 1) travels as
`params.protocol_version` and must be echoed by the remote Server: a Server that
does not echo it is treated as not attesting the versioned surface and the
response is rejected. Because the statement may have mutated state, the primary
classification is `CodeResultIndeterminate`; `CodeProtocolViolation` remains a
wrapped cause available through `errors.Is`.

Core accepts both reads and writes through this endpoint and does not expose a
trustworthy read-only discriminator. Therefore any transport, truncation, or
malformed-response failure after a SQL request is sent is reported as
`CodeResultIndeterminate`; callers must not interpret it as proof that a
mutation did not happen.

`Decimal` is exact end to end — a `big.Int` coefficient plus a retained scale,
never a `float64`. Precision and scale are bounded by `MaxDecimalPrecision`
(38), matching Core's `DECIMAL_MAX_PRECISION` and the embedded path. The JSON
representation is the canonical decimal string fixed by talon-core issue #12:

```json
{"Decimal":"9999999999999999999999999999999999.9999"}
```

A 38-digit coefficient cannot be carried by a JSON number (i64/u64/f64 only),
so numeric payloads are rejected instead of being silently degraded. Out-of-
range literals, exponent notation, non-integer coefficients, and float
coefficients are refused before any request is sent.

```go
amount, err := server.ParseDecimal("9999999999999999999999999999999999.9999")
if err != nil {
    return err
}
value, err := server.DecimalValue(amount)
if err != nil {
    return err
}

request, err := server.NewQueryRequest(
    "SELECT SUM(amount) FROM ledger WHERE account = ?",
    value,
)
if err != nil {
    return err
}

result, err := client.Query(ctx, request)
if err != nil {
    return err
}
total, ok := result.Decimal(0, 0) // exact; never float64
```

### Server SQL capability gate

The SQL surface is **gated**. `server.ServerSQLCapability()` reports
`Status: "gated"` because the cgo-free client has no signed manifest to read,
and the SDK never infers availability from the endpoint, a release tag, or a
symbol name. `Query` therefore fails closed with `CodeCapabilityUnavailable` and
never contacts the network until the caller supplies an explicit, out-of-band
attestation that a released `talon-bin` artifact attests the surface:

```go
client, err := server.NewServerClient(server.ServerClientConfig{
    BaseURL: "https://talon.internal.example",
    Token:   token,
    Timeout: 10 * time.Second,
    ServerSQLAttestation: &server.ServerSQLAttestation{
        Capability:     server.ServerSQLDecimalCapability, // "server_sql_decimal_v1"
        Version:        server.ServerSQLVersion,
        ReleaseTag:     verifiedReleaseTag,
        TalonBinCommit: verifiedTalonBinCommit,
        CoreCommit:     verifiedCoreCommit,
        ArtifactSHA256: verifiedServerArtifactSHA256,
    },
})
```

`ServerSQLAttestation` is validated exactly and must bind an immutable `vX.Y.Z`
release, full lowercase talon-bin/Core commits, and the deployed artifact's
SHA-256. A partial, development, mismatched, or malformed identity is rejected
at construction. The caller must verify that exact artifact and endpoint out of
band before supplying it. Until such an artifact exists, the correct state is
`gated`: this SDK does not mark the surface available on the Server's behalf.

## Security boundary

Production native code is not selected from a tag, `latest` URL, linker search
path, or the historical headers/libraries under `include/` and `lib/`. Those
files are retained only for source compatibility and are not trust roots or
runtime fallbacks. The default release mode of `Open` requires an out-of-band trust policy and a
`talon-native-manifest-v1` offline bundle. It verifies, in order:

- strict manifest JSON (duplicate and unknown fields are rejected);
- release channel/tag and full `talon-bin` commit;
- Ed25519 signature, pinned key ID, and SHA-256 of the DER public key;
- full Core repository/tag/commit/Cargo semver;
- ABI profile/version/header SHA-256 and the exact SDK symbol set;
- platform, target triple, runner, archive/member names, sizes, and SHA-256;
- SBOM, license inventory, Core license, NOTICE, and signed feature gates.
- the loaded Core's bounded self-manifest, clean source identity, build binding,
  features, capabilities, and every required runtime symbol.

Only after all checks pass is the verified dynamic library copied to a private
directory and loaded with `dlopen`. Missing policy or missing artifacts fail
closed. The public key shipped beside an artifact is not a trust root.

The native bundle contract covers `darwin/amd64`, `darwin/arm64`,
`linux/amd64`, and `linux/arm64`. Each maps to one fixed manifest platform,
target triple, runner label, archive shape, and dynamic-library name; other
platforms fail closed before bundle access.

## Open

Applications may pass a `NativePolicy` directly with `OpenWithOptions`.
Except for the explicit local development mode below, `Open` checks whether any
release `TALON_NATIVE_*` environment variable is set;
if so, it reads the complete explicit policy below and fails on a partial one.
Otherwise it selects the version-pinned `talon-bin/go-runtime` module. That
module is pinned to the signed `v0.1.57` release and embeds the native runtime
for `darwin/amd64`, `darwin/arm64`, `linux/amd64`, and `linux/arm64`. `go get`
resolves that fixed module version; `Open` verifies and loads its signed runtime
without downloading a release at application startup. Unsupported platforms
and failed verification return an error. The SDK never resolves a mutable
`talon-bin/latest` release.

For an explicit native policy, set:

```text
TALON_NATIVE_BUNDLE_DIR
TALON_NATIVE_PUBLIC_KEY_FILE
TALON_NATIVE_EXPECTED_KEY_ID
TALON_NATIVE_EXPECTED_KEY_SHA256
TALON_NATIVE_EXPECTED_RELEASE_TAG
TALON_NATIVE_EXPECTED_TALON_BIN_COMMIT
TALON_NATIVE_EXPECTED_CORE_REPOSITORY
TALON_NATIVE_EXPECTED_CORE_TAG
TALON_NATIVE_EXPECTED_CORE_COMMIT
TALON_NATIVE_EXPECTED_CORE_VERSION
TALON_NATIVE_EXPECTED_ABI_PROFILE
TALON_NATIVE_EXPECTED_ABI_VERSION
TALON_NATIVE_EXPECTED_HEADER_SHA256
```

`TALON_NATIVE_ARTIFACT_PROFILE=runtime` selects the separately signed
dynamic-library-only archive. Omit it (or set `full`) for the original signed
archive containing both static and dynamic libraries. A future released Go
runtime module will embed only the current platform's signed runtime archive
and trusted release identity; `Open` will still verify its manifest, members,
signature, and loaded Core self-manifest before use.

`TALON_NATIVE_REQUIRED_CAPABILITIES` is an optional comma-separated list. A
required signed feature that is gated, or not implemented by this SDK version,
prevents startup. Recognized values are `storage_conditional_batch_v1`,
`storage_conditional_point_read`, `storage_conditional_snapshot_read`,
`storage_conditional_snapshot_read_v2`, and `revision_stream`. The point-read
requires Core's `storage_conditional_point_read_v1`; same-snapshot multi-key
reads require the version-matched `storage_conditional_snapshot_read_v1` or
`storage_conditional_snapshot_read_v2`; revision streams require both
`revision_stream_v1` and `revision_stream_v2_mmr_proof` from the artifact-bound
runtime self-manifest.

```go
db, err := talon.Open("path/to/db")
if err != nil {
    return err
}
defer db.Close()
```

### Explicit local development native admission

Already-built dirty/debug Core libraries can be used without a Core/SDK release:

```sh
CGO_ENABLED=1 GOWORK=off go run ./cmd/talon-native-dev prepare \
  --library /absolute/path/libtalon.dylib \
  --header /absolute/path/talon.h \
  --build-profile debug --out /absolute/path/new-config
source /absolute/path/new-config/env.sh
```

`prepare` executes the selected local native code, extracts its actual
`talon_build_manifest` ABI output, and creates a new exclusive directory. It does
not sign an artifact or invent release identity. The CLI defaults to requiring
`native_sql_result@2,native_sql_session@1,native_shared_core@1`; `--require` accepts
comma-separated `name@version` capabilities with available status and matching
features. SDK operation gates and the release-only conditional-batch gate remain
enforced. The default release path still rejects dirty source and unsigned bundles.

`env.sh` contains exactly `TALON_NATIVE_MODE=local-development`,
`TALON_NATIVE_DEV_POLICY_FILE` (absolute path), and
`TALON_NATIVE_DEV_POLICY_SHA256`. The pinned policy fixes canonical absolute
library, header, self-manifest paths and SHA256 values. Loading verifies the
selected bytes, copies the library into a private directory, checks the exact
runtime self-manifest SHA256, ABI/symbols, target, build binding and capabilities.
Mixed development/release environment fields fail closed. Unknown modes or
partial development policies never silently select another runtime.

Alternatively pass `OpenOptions{LocalDevelopment: &policy}` directly. It cannot
be combined with `Native`. `NativeInfo().Admission` is `local-development`,
`CoreGitDirty` comes from the real self-manifest, and release tag/signing-key
fields are empty. `BuildProfile` is **caller-declared**, explicitly labeled by
`BuildProfileSource`: the current Core ABI does not attest debug/release profile.
One process admits one policy; rebuild, prepare a new config and restart to change
the loaded runtime. Production callers should keep release mode and release policy.

See [the local development handoff](LOCAL_DEVELOPMENT_HANDOFF.zh-CN.md) for the
verified artifact, source path, temporary consumer modfile and test commands.

## Parameterized SQL and exact values

`Query` and `Exec` use Core's binary parameter ABI. SQL is never assembled by
interpolation and callers must construct an exact Talon `Value`:

```go
name, err := talon.TextValue(userInput)
if err != nil {
    return err
}

if err := db.Exec(
    "INSERT INTO users (id, name) VALUES (?, ?)",
    talon.IntegerValue(42),
    name,
); err != nil {
    return err
}

rows, err := db.Query("SELECT id, name FROM users WHERE id = ?", talon.IntegerValue(42))
```

Rows retain their wire kinds. Integer and float accessors do not coerce each
other. Unknown tags, non-canonical booleans, invalid UTF-8/JSON, non-finite
numbers, oversized vectors, truncated payloads, impossible shapes, and trailing
bytes are rejected as protocol violations.

Decimal values use an exact signed i128 coefficient plus retained scale. Both
precision and scale are limited to 38:

```go
price, err := talon.DecimalValue(big.NewInt(12345), 2) // 123.45
```

## Capability and error gates

SDK-originated errors have a stable `ErrorCode`, available through
`ErrorCodeOf`. A released bundle must self-attest `native_error_codes_v1` before
the SDK will load it. Known Core codes are mapped to stable SDK codes; unknown
but well-formed codes remain `native_unclassified` and are available through
`NativeCodeOf`. Diagnostic text is never parsed to infer conflict, missing data,
or retryability.

The SDK exposes a strong `ConditionalTransaction` v2 API with typed conditions,
closed put/delete/increment mutations, durable replay receipts, and
`ConditionalTransactionReceipt` recovery after an indeterminate
acknowledgement. Request-ID rebinding is a `CodeNativeConflict`; a failed
predicate/counter operation is a non-error result with `Rejected == true`; and
a possibly-applied acknowledgement is `CodeResultIndeterminate`. Revisions,
quorum index/term, and i64 observations are accepted only as canonical decimal
strings and parsed losslessly—never through `float64` or `map[string]any`.
The loaded Core must also attest `conditional_transaction_command_digest_v1`;
transaction-v2 alone is not treated as proof of digest compatibility.

```go
request, err := talon.NewConditionalTransactionRequest(
    "billing",
    "quota-charge:account-42:attempt-1", // stable for this exact payload
    []talon.ConditionalTransactionCondition{{
        Key:      []byte("account-42/status"),
        Expected: []byte("active"),
        Operator: talon.CompareEqual,
    }},
    []talon.ConditionalTransactionMutation{
        talon.ConditionalIncrement([]byte("account-42/usage"), 1),
    },
)
if err != nil {
    return err
}
result, err := db.ExecuteConditionalTransaction(request)
var receipt *talon.ConditionalTransactionReceipt
if err != nil && talon.ErrorCodeOf(err) == talon.CodeResultIndeterminate {
    // Recovery requires the same sealed namespace, conditions, and mutations;
    // a request ID by itself is not accepted as transaction identity.
    lookup, lookupErr := db.ConditionalTransactionReceiptFor(request)
    if lookupErr != nil {
        return lookupErr
    }
    if lookup.Status == talon.ConditionalReceiptIndeterminate {
        return fmt.Errorf("transaction outcome is still indeterminate")
    }
    receipt = lookup.Receipt
} else if err != nil {
    return err
} else {
    if result.Rejected {
        // A false condition or invalid/overflowing counter is a durable result.
        return fmt.Errorf("transaction rejected: %s", result.Receipt.Conflict.Kind)
    }
    receipt = &result.Receipt
}
if receipt.Outcome == talon.ConditionalOutcomeConflict {
    // The receipt lookup recovered the same durable rejection.
    return fmt.Errorf("transaction rejected: %s", receipt.Conflict.Kind)
}
```

Receipt lookup returns the durable receipt rather than reconstructing every
outer convenience field; applications should branch on `Receipt.Outcome` after
recovery. A found receipt is accepted only when its command hash, namespace,
ordered conditions/operators/expected values, ordered mutation kinds/keys/
values/deltas, observations, and quorum result all match the sealed request.
Reusing the request ID with the identical payload is safe and returns
`Duplicate == true`. Reusing it with different conditions or mutations is a
conflict and is never an automatic retry strategy.

`CodeNativeNotFound` from receipt lookup is not proof that the transaction was
never executed, so it does not authorize rebinding the request ID or retrying a
different payload. `ConditionalIncrement` is an exact signed i64 counter
operation; monetary values that require decimal precision must remain canonical
bytes and must not be converted to i64 or `float64` for this API.

### Conditional point reads

`ConditionalGet` is the typed read surface for conditional namespaces.
It verifies the echoed namespace, key, nullable required revision, observed
revision, local snapshot revision, exact absent/empty/value state, and Core's
response digest. A required revision is a lower bound: Core returns
`CodeSnapshotNotAvailable` if the local snapshot has not applied it. It is not
an exact historical read, and `SnapshotRevision` is not a portable fencing
token. Passing no required revision may return stale follower state.

```go
requiredRevision := receipt.Revision
readRequest, err := talon.NewConditionalPointReadRequest(
    "billing",
    []byte("account-42/usage"),
    &requiredRevision,
)
if err != nil {
    return err
}
point, err := db.ConditionalGet(readRequest)
if err != nil {
    return err
}
if !point.Found {
    return fmt.Errorf("counter is absent at revision %d", point.ObservedRevision)
}
// point.Found with len(point.Value) == 0 is an existing empty value.
```

The capability is versioned as `storage_conditional_point_read` v1 and also
requires the `storage_conditional_point_read_v1` feature. A gated or incomplete
Core identity fails before native execution; the SDK never falls back to legacy
`storage/get`.

Each call verifies one key from one snapshot. Neither `ObservedRevision` nor
`SnapshotRevision` can be fed into later calls to claim a multi-key exact
snapshot. Consumers must not loop over latest point reads and present the
combined values as atomic. This API also does not prove range absence. Exact
historical multi-key reads, range-absence predicates, or transactionally
discovered read-sets require separate versioned Core wire contracts; the SDK
does not simulate them with read-before-write, process locks, or repeated
`setnx` calls.

### Conditional same-snapshot multi-key reads

`ConditionalSnapshotGet` reads a sealed, versioned key set from one local MVCC
snapshot. The immutable v1 constructor accepts 1–128 unique keys; the explicit
v2 constructor accepts 1–1024 on Core revisions that implement the expanded v2
bound. Older Core revisions can reject requests above 256 keys. Both preserve
request order, distinguish absent
keys from existing empty values, verify every echoed key and observation index,
and authenticate the complete response with `response_sha256`. V2 is still one
bounded call, not pagination or a historical snapshot handle.

```go
snapshotRequest, err := talon.NewConditionalSnapshotReadRequest(
    "billing",
    [][]byte{[]byte("receipt"), []byte("association"), []byte("outbox")},
    &requiredRevision,
)
if err != nil {
    return err
}
snapshot, err := db.ConditionalSnapshotGet(snapshotRequest)
```

For 129–1024 keys, select v2 explicitly:

```go
snapshotRequest, err := talon.NewConditionalSnapshotReadRequestV2(
    "billing",
    orderedKeys,
    &requiredRevision,
)
```

`request.Version()` reports the sealed wire version. V1 uses the digest domain
`TALON_CONDITIONAL_SNAPSHOT_READ_RESULT_V1`; v2 uses
`TALON_CONDITIONAL_SNAPSHOT_READ_RESULT_V2`. The embedded client requires the
exact same-version `storage_conditional_snapshot_read` capability and feature,
while the Server client verifies the echoed response version and complete
digest. A v1 gate can therefore remain closed while v2 is available without
either version being inferred from the other.

The contract does not provide arbitrary historical reads, range absence, or a
transactional dynamic read set; callers must derive any later key set and
validate the returned receipt identity inside the verified snapshot.

### Authenticated immutable revision stream v2

The SDK also exposes Core's immutable revision-stream contract as closed,
typed requests. `NewRevisionStreamAppendRequest` derives the next revision from
the caller-supplied expected head; it never reads state, sorts events locally,
or emulates CAS. An append and its side facts share one Core conditional
transaction and one durable receipt.

Every v2 head carries a canonical MMR checkpoint. The SDK deterministically
rebuilds the content, leaf, peak, proof-root, head-root, and every internal
Merkle-node mutation before it accepts the transaction receipt. A proofless v1
head cannot be extended through the typed API.

```go
appendRequest, err := talon.NewRevisionStreamAppendRequest(
    "event:tenant-42:1", // stable for this exact append
    "tenant-facts",
    []byte("tenant-42/project-7"),
    previousHead, // nil only for revision 1
    occurredAtUnixNanos,
    eventPayload,
    []talon.ConditionalTransactionCondition{{
        Key:      []byte("project-7/status"),
        Expected: []byte("active"),
        Operator: talon.CompareEqual,
    }},
    []talon.ConditionalTransactionMutation{
        talon.ConditionalIncrement([]byte("project-7/event-count"), 1),
    },
)
if err != nil {
    return err
}

appendResult, err := db.RevisionStreamAppend(appendRequest)
if err != nil && talon.ErrorCodeOf(err) == talon.CodeResultIndeterminate {
    lookup, lookupErr := db.RevisionStreamAppendReceipt(appendRequest)
    if lookupErr != nil {
        return lookupErr
    }
    if lookup.Status == talon.ConditionalReceiptIndeterminate {
        return fmt.Errorf("append outcome is still indeterminate")
    }
    if lookup.TransactionReceipt.Outcome == talon.ConditionalOutcomeConflict {
        return fmt.Errorf("append was rejected")
    }
    if lookup.StreamReceipt == nil {
        return fmt.Errorf("applied append omitted its authenticated stream receipt")
    }
} else if err != nil {
    return err
} else if appendResult.Rejected {
    return fmt.Errorf("append rejected: %s", appendResult.TransactionReceipt.Conflict.Kind)
}
```

Time-range queries return both the immutable pinned head and the currently
observed live head. Continue only with the opaque continuation emitted by the
verified page; it preserves the original stream, time window, pinned head,
cursor, previous root, and the minimum observed live head across pages.

The pinned proof authenticates revision-stream entries only. It does not add
fixed-snapshot observations of side namespaces; consumers must wait for a Core
wire contract that explicitly returns and authenticates those observations.

```go
request, err := talon.NewRevisionStreamQueryRequest(
    []byte("tenant-42/project-7"), fromUnixNanos, untilUnixNanos, 100,
)
if err != nil {
    return err
}
for {
    page, err := db.RevisionStreamQuery(request)
    if err != nil {
        return err
    }
    consume(page.Entries)
    if page.Continuation == nil {
        break
    }
    request, err = page.Continuation.NextRequest(100)
    if err != nil {
        return err
    }
}
```

All 64-bit wire integers are canonical decimal strings. The SDK rejects
unknown/duplicate/trailing JSON, invalid UTF-8, scope/order/count drift,
non-contiguous pages, moving continuations, live-head rollback, non-canonical
MMR peaks/inclusion paths, window/page/head substitution, and inconsistent
command, receipt, quorum-result, payload, content, proof-root, or head-root
digests. `snapshot_not_available` and
`corrupt_stream` map to `CodeSnapshotNotAvailable` and `CodeCorruptStream`.

The API is intentionally present before production admission so consumers can
compile against the contract. It still calls `RequireCapability("revision_stream")`
first. The current Core self-manifest reports that capability as `gated`, so
both append and query return `CodeCapabilityUnavailable` and do not execute
native operations until Core reports version 2 as `available` and attests both
revision-stream features. The external signed manifest deliberately retains its
v1 `gates` shape; proof admission comes from the artifact-bound Core
self-manifest rather than an invented external gate.

The signed `talon-bin` `v0.1.57` release includes Core binary
self-attestation and four-platform SDK acceptance. Native startup still fails
closed if its signature, pinned identity, archive members, or loaded Core
self-manifest do not match. The SDK does not emulate conditional transactions
with process locks, read-then-write, multiple `setnx` calls, or SQL
interpolation.

## SQL constraint release baseline

SDK `v0.7.8` pins signed runtime `v0.1.57`, built from Core `v0.1.5`.
Core `v0.1.5` splits SQL constraint violations into stable machine codes
propagated across embedded binary SQL, GoFrame context JSON SQL, and the HTTP
Server:

- `unique_violation` -> `CodeNativeUniqueViolation`
- `foreign_key_violation` -> `CodeNativeForeignKeyViolation`
- `not_null_violation` -> `CodeNativeNotNullViolation`
- `check_violation` -> `CodeNativeCheckViolation`

Consumers should classify constraint errors via `ErrorCodeOf(err)` or
`NativeCodeOf(err)` rather than matching diagnostic text or generic
`sql_exec_error`. The release regressions cover embedded binary SQL, GoFrame
context JSON SQL, and the real HTTP Server across all four constraint kinds,
including rejected duplicates, atomic failed statements, and restart readback.
Upgrading does not restore columns or constraint declarations omitted by a
historical parser; compare the persisted schema with the application's versioned
source and apply an explicit migration where required.

## License

See `LICENSE`.

## GoFrame v2 native database adapter

Import `github.com/darkmice/talon-sdk-go/goframe` to register the `talon`
driver with GoFrame `gdb`. This adapter opens an **embedded Talon database**
through `talon.Open` and the signed native library. It does not use PgWire,
HTTP, or a Talon Server process. Supply the same `TALON_NATIVE_*` trust policy
used by this SDK's `Open` function.

```go
import (
    "context"

    _ "github.com/darkmice/talon-sdk-go/goframe"
    "github.com/gogf/gf/v2/database/gdb"
)

db, err := gdb.New(gdb.ConfigNode{
    Type: "talon",
    Name: "/absolute/path/to/talon-data",
})
if err != nil { /* handle error */ }
rows, err := db.Query(context.Background(),
    "SELECT id, name FROM items WHERE id = ?", 1)
_ = rows
_ = err
```

The driver requires a Core artifact attesting `native_sql_result` v2. Core
returns column labels, typed rows, affected rows, and generated insert ID from
one SQL execution. Empty results retain their column labels; DECIMAL values
remain exact strings. The adapter does not parse SQL to guess columns or add
`RETURNING` to writes. `INSERT IGNORE` and `REPLACE` map to Talon's native
`INSERT OR IGNORE` and `INSERT OR REPLACE`. GoFrame `Save` generates Talon's
`ON CONFLICT` clause using the primary key or an explicit conflict target.
`db.Begin` also requires `native_sql_session` v1.
A GoFrame transaction uses one native handle for `BEGIN`, statements, and
`COMMIT` or `ROLLBACK`; closing that handle rolls back a pending transaction.
Older artifacts fail the capability check before SQL execution.
When a signed Core attests `native_shared_core` v1, the adapter allows up to
four physical `database/sql` connections to the same directory. Each has its
own stable SQL session and shares one process-local Core owner. The driver
keeps the pool at one connection for older signed artifacts. An explicit
transaction still occupies Core's single transaction slot: other sessions
receive `busy` until the owner commits, rolls back, or closes. Separate
application processes must connect to one Talon service process; they cannot
each load a native library and open the same fjall directory.
The tested GoFrame SQL workload and remaining coverage gaps are recorded in
[goframe/SQL_COMPATIBILITY.md](goframe/SQL_COMPATIBILITY.md).

GoFrame `gredis` integration is not complete. Talon's current native KV engine
supports Redis-like string and generic key operations, while GoFrame's
`gredis.Adapter` additionally requires native hash, list, set, sorted set,
PubSub, and script semantics. Those capabilities must be implemented and
versioned in Core before this package can claim complete `gredis` coverage.

The SDK exposes a separate binary KV subset through `KVSetBytes`,
`KVGetBytes`, `KVMGetBytes`, `KVExistsBytes`, `KVTypeBytes`, and `KVTTLBytes`.
`KVBytes.Present` distinguishes a missing key from an empty value; values and
keys retain arbitrary bytes. The read methods require an attested
`native_kv_read` v1 capability and `native_kv_read_v1` feature. The Core
worktree implementing `talon_kv_read_v1` marks the standalone read capability
available and the full `native_goframe_gredis` capability gated. These reads
still fail closed against older or unsigned artifacts. `KVTTLBytes` reports
whole seconds and does not provide Redis
millisecond expiry semantics. These methods are not a `gredis.Adapter`.

The opt-in `TestLocalSignedCoreKVInterop` signs a clean local Core release
library with an ephemeral test key and exercises SDK verification, public KV
results, binary values, native SQL result metadata, transaction rollback, and
restart. Supply the library, matching `talon.h`,
and its `talon_build_manifest` JSON through
`TALON_TEST_LOCAL_CORE_LIBRARY`, `TALON_TEST_LOCAL_CORE_HEADER`, and
`TALON_TEST_LOCAL_CORE_BUILD_MANIFEST`. The fixture includes a test-only
static-library placeholder and synthetic release metadata; passing it is
local interoperability evidence, not a Talon release or production admission.
It also opens two native handles on one directory and runs GoFrame with four
physical connections, checking transaction ownership, Busy, rollback, and
commit through the signed Core library.

## Parameterized SQL

Use `ExecParams` and `QueryParams` for positional `?` parameters. Values are
encoded through the native typed SQL ABI; SQL text is never
constructed by interpolation. `Query` and `QueryParams` reject unknown or
malformed Talon Value tags, while the original `SQL` method remains available
for callers that need the legacy raw result shape.

The exact bundled native artifacts, platforms, ABI header hash and provenance
boundary are recorded in [native-manifest.json](native-manifest.json).

General conditional KV transactions are intentionally not emulated in this
SDK. `KvSetNX` retains its existing single-key semantics; it is not a substitute
for multi-key compare-and-swap. Consumers that need conditional transactions
must wait for a clean pinned Core revision and complete native matrix.

### Native SQL context

`QueryResultContext`, `ExecContext` and `SQLRollbackContext` use the request-scoped
`native_sql_context@1` ABI when available. Cancellable contexts fail closed on
older Core artifacts; contexts with no `Done` channel retain the existing SQL
path. Cancellation is cooperative: the SDK waits for native completion and
cleanup, keeps commit uncertainty and its cause, and never detaches a query.
Native open, filesystem I/O, fsync and intervals without checkpoints have no
hard wall-clock bound. See [the context handoff](NATIVE_SQL_CONTEXT_HANDOFF.zh-CN.md)
for capability migration, exact local artifacts and native validation evidence.
