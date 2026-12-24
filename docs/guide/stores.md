---
title: "State stores and traces"
description: "Configure state stores, fact stores, kill switches and trace sinks: memory, files, SQLite, S3 and GCS."
order: 10
section: "Stores, tools & plugins"
---

# State stores and traces

`agent-loops` defines four storage interfaces in [ports.go](../../ports.go): `StateStore` for claims and drafts,
`FactStore` for cited facts, `KillSwitch` for external halts, and `TraceSink` for structured run events. Each backend
below implements all four. Loop code does not depend on the backend.

## Backends

| Backend | Module | Persistence | Use |
| --- | --- | --- | --- |
| `store` in-memory | Root | Process memory | Unit tests and cassette replays. |
| `store` filesystem and JSONL | Root | Local files | CLIs, cron jobs and single-host workers. |
| `adapters/sqlite` | Separate | One SQLite file | Single-host workers with indexed fact and trace queries. |
| `adapters/s3` | Separate | S3 or Cloudflare R2 bucket | Lambda, Fargate and workers on several hosts. |
| `adapters/gcs` | Separate | Google Cloud Storage bucket | Cloud Run Jobs and workers on several hosts. |

Each adapter has its own `go.mod`, so the root module does not depend on SQLite or a cloud SDK. All adapters build with
`CGO_ENABLED=0`. The backends can be combined, for example SQLite state with `store.NewFileKillSwitch`.

## Core port contracts

| Interface | Methods | Semantics |
| --- | --- | --- |
| `StateReader` | `Load(ctx, key) (Document, error)` | Returns the document, or `ErrNotFound`. |
| `StateStore` | `StateReader`, `Save(ctx, doc) (string, error)` | Compare-and-swap write. Returns the new version, or `ErrVersionConflict`. |
| `FactReader` | `Query(ctx, q) ([]Fact, error)` | Filters by `IDs`, `Subject`, `Predicate`, `Source` and `Limit`. |
| `FactStore` | `FactReader`, `Append(ctx, facts...) error` | Appends immutable `Fact` records. |
| `KillSwitch` | `Check(ctx) (KillStatus, error)` | Returns `KillStatus{Halted, Reason}`. The run treats an error as halted. |
| `TraceSink` | `Emit(ctx, event) error`, `Close(ctx) error` | Records `TraceEvent` values. `Close` flushes them. |

`Save` has two modes:

- **Empty `doc.Version`:** creates the key. Returns `ErrVersionConflict` if the key exists.
- **Non-empty `doc.Version`:** replaces the document only if the stored version matches. Returns `ErrVersionConflict` if
  it differs or the key does not exist.

`Document.Version` is opaque. Pass the value from `Load` or `Save` back unchanged:

| Backend | `Document.Version` | Version after reverting content (A, B, A) |
| --- | --- | --- |
| `store`, `adapters/sqlite` | SHA-256 hex digest of the content | The original version |
| `adapters/s3` | ETag from the server | Depends on the ETag; do not rely on it |
| `adapters/gcs` | Object generation | A new version |

## Zero-dependency store package

Package `github.com/descoped/agent-loops/store` is part of the root module.

### In-memory stores

[store/memory.go](../../store/memory.go) provides concurrency-safe implementations that copy values on every read and
write:

- `NewMemoryStateStore()`: `StateStore` with compare-and-swap.
- `NewMemoryFactStore()`: append-only `FactStore`.
- `NewMemoryKillSwitch()`: `Set(halted, reason)` sets the state. `SetError(err)` makes `Check` return an error, to test
  fail-closed behaviour.
- `NewMemoryTraceSink()`: `Events()` returns the recorded events and `Closed()` reports whether the sink is closed.
  `Emit` after `Close` returns `store.ErrSinkClosed`.

### Local filesystem CAS state store

`FSStateStore` ([store/fs.go](../../store/fs.go)) is safe for concurrent processes that share one directory. `Save`
acquires a lockfile for the key, writes and syncs a temporary file, and commits it with an atomic rename.

```go
stateStore, err := store.NewFSStateStore(
    "./state",
    store.WithLockTimeout(5*time.Second),
    store.WithStaleLockTTL(30*time.Second),
)
```

- **`WithLockTimeout`** (default `5s`): maximum wait for the lock. `Save` then returns an error.
- **`WithStaleLockTTL`** (default `30s`): age after which a lockfile of a crashed process is reclaimed. A held lock is
  not refreshed, so the TTL must exceed the longest `Save`.
- **Keys:** clean relative slash paths. Leading or trailing `/`, empty, `.` and `..` segments, backslashes, NUL bytes,
  segments with the suffix `.lock` and segments with the prefix `.tmp-` are rejected. Symlinks inside the root directory
  are rejected.

### Append-only JSONL fact store and trace sink

[store/jsonl.go](../../store/jsonl.go) writes one JSON object per line:

- `NewJSONLFactStore(path)`: `Append` writes with `O_APPEND` and `fsync`. Maximum line size: 1 MiB, including the
  newline. `Query` returns no facts and a `nil` error if the file does not exist. The mutex is per instance: use one
  instance per file in a process.
- `NewJSONLTraceSink(path)`: buffers events in memory. `Close` flushes the buffer and syncs the file. Events still in
  the buffer are lost if the process is killed before `Close`. `Emit` after `Close` returns `store.ErrSinkClosed`.

### FileKillSwitch

`NewFileKillSwitch(path)` ([store/file_killswitch.go](../../store/file_killswitch.go)) reads a sentinel file:

- **Absent file:** the run continues.
- **Present file:** the run halts. The reason is the trimmed file content, or `"kill switch active"` if the file is
  empty.
- **Any other read error** (permission denied, `path` is a directory or empty): `Check` returns the error, and the run
  halts.

## Pure-Go SQLite adapter

Module `github.com/descoped/agent-loops/adapters/sqlite` ([adapters/sqlite/store.go](../../adapters/sqlite/store.go))
uses `modernc.org/sqlite`. One `*sqlite.Store` implements all four ports.

### Quick setup

```go
db, err := sqlite.Open(
    ctx,
    "./agent.db",
    sqlite.WithBusyTimeout(5*time.Second),
    sqlite.WithMaxOpenConns(4),
)
if err != nil {
    return err
}
defer func() { _ = db.Close() }()

stateStore := db.StateStore()
factStore := db.FactStore()
killSwitch := db.KillSwitch()
traceSink := db.NewTraceSink() // one handle per run; Close leaves db open
```

The option values above are the defaults.

Create a trace sink with `db.NewTraceSink()` (or `db.TraceSink()`) for each `RunLoop` or `RunVerified` call. The run
closes its sink at the end. This closes only the handle, and `Emit` then returns `sqlite.ErrSinkClosed`. The database
stays open for state saves, `QueryTraces` and later runs. After `db.Close()`, every operation returns
`sqlite.ErrStoreClosed`.

Halt and resume runs from any process with write access to the database file:

```go
err = db.SetKillSwitch(ctx, true, "maintenance") // halt
err = db.SetKillSwitch(ctx, false, "")           // resume
```

### Operational details

- **DSN:** a filesystem path, `":memory:"` or a `file:` URI. Query parameters such as `mode=ro` and `mode=memory`
  require the URI form. In-memory databases always use one connection.
- **PRAGMAs:** `busy_timeout`, `foreign_keys = ON` and `synchronous = NORMAL` on every connection, and
  `journal_mode = WAL` for file databases opened read-write.
- **Schema:** `Open` creates the tables `state_docs`, `kill_switch`, `facts` (indexed on `id`, `subject`, `predicate`
  and `source`) and `traces` (indexed on `run_id, seq`) if they do not exist. A read-only database is not migrated.
- **Concurrency:** writes hold a process-wide mutex. `Save`, `Append` and `SetKillSwitch` use `BEGIN IMMEDIATE`
  transactions, which are atomic across processes. A writer waits up to the busy timeout for another process.
- **Kill switch:** an absent row means that the run continues. A read error or a closed store halts the run.
- **Trace queries:** `db.QueryTraces(ctx, runID)` returns the events of a run in emission order. Each `Emit` is written
  immediately.

## S3 and GCS adapters

Modules `github.com/descoped/agent-loops/adapters/s3` ([s3.go](../../adapters/s3/s3.go)) and
`github.com/descoped/agent-loops/adapters/gcs` ([gcs.go](../../adapters/gcs/gcs.go)) keep all state in one bucket. They
use the conditional writes of the storage service, so workers on different hosts need no lock server. Both have the same
constructors, options and object layout.

### Bucket setup

```go
// s3adapter "github.com/descoped/agent-loops/adapters/s3"
// awsconfig "github.com/aws/aws-sdk-go-v2/config"
// awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
cfg, err := awsconfig.LoadDefaultConfig(ctx)
if err != nil {
    return err
}
client := awss3.NewFromConfig(cfg)
prefix := s3adapter.WithPrefix("digest-bot")

stateStore, err := s3adapter.NewStateStore(client, bucket, prefix)
if err != nil {
    return err
}
factStore, err := s3adapter.NewFactStore(client, bucket, prefix)
if err != nil {
    return err
}
killSwitch, err := s3adapter.NewKillSwitch(client, bucket, "", prefix) // "" selects control/KILLSWITCH
if err != nil {
    return err
}
traceSink, err := s3adapter.NewTraceSink(client, bucket, runID, prefix) // one sink per run
if err != nil {
    return err
}
```

For GCS, create the client with `storage.NewClient(ctx)` from `cloud.google.com/go/storage` and call the constructors of
the same names in package `gcs`. For Cloudflare R2 and other S3-compatible servers, set `BaseEndpoint` and
`UsePathStyle` on the S3 client.

### Adapter options

Every constructor accepts every option. An option has no effect on a component that does not use it.

| Option | Default | Used by | Effect |
| --- | --- | --- | --- |
| `WithPrefix(prefix)` | None | All | Key prefix for all objects, including the kill switch. |
| `WithMaxDocumentBytes(n)` | 5 MiB | `StateStore` | Maximum document size in `Load` and `Save`. Upper limit: 32 MiB. |
| `WithSegmentBytes(n)` | 1 MiB | `TraceSink` | Buffered bytes that trigger a segment write. |
| `WithSegmentEvents(n)` | 256 | `TraceSink` | Buffered events that trigger a segment write. |
| `WithCheckTimeout(d)` | `5s` | `KillSwitch` | Timeout of each `Check`. |
| `WithClock(now)` | `time.Now` | `FactStore`, `TraceSink` | Clock for object names, for tests. |

### Object layout

| Object | Key after the prefix |
| --- | --- |
| State document | `state/<key>` |
| Run claim | `state/runs/<key>` |
| Fact shard, one per `Append` | `facts/<UTC timestamp>-<nonce>.jsonl` |
| Trace segment | `traces/<yyyy>/<mm>/<dd>/<runID>/<nonce>-part-<000001>.jsonl` |
| Kill switch | `control/KILLSWITCH`, or the `key` argument of `NewKillSwitch` |

State keys, run IDs, prefixes and kill switch keys must be relative paths without leading or trailing `/`, empty, `.` or
`..` segments, backslashes, NUL bytes, or surrounding whitespace.

- **Facts:** `Query` lists the shards in key order and reads them one request at a time. The order follows the clocks of
  the writers. `Append` refuses a fact of 4 MiB or more.
- **Traces:** each sink has its own nonce, so a second run with the same run ID does not overwrite earlier segments. The
  date is the UTC date on which the sink was created. Events since the last segment are lost if the process is killed.

### Compare-and-swap semantics

| Operation | S3 and R2 | GCS |
| --- | --- | --- |
| Create (empty `Version`) | `If-None-Match: *` | `ifGenerationMatch=0` |
| Replace (non-empty `Version`) | `If-Match: <ETag>` | `ifGenerationMatch=<generation>` |
| Mapped to `ErrVersionConflict` | `PreconditionFailed` (412), `ConditionalRequestConflict` (409), and `NoSuchKey` on replace | 412, 404 on replace, and a `Version` that is not a generation |

Other errors, such as access denied, are returned unchanged and wrapped.

### Retry behaviour

A conditional write must not be retried blindly: if the first attempt succeeded and its response was lost, a retry
reports a conflict for a successful write.

| Operation | Retries |
| --- | --- |
| `StateStore.Save`, `FactStore.Append` | None. The S3 adapter disables SDK retries for the request; the GCS adapter uploads without a retry buffer. |
| `StateStore.Load`, `FactStore.Query`, `KillSwitch.Check` | The defaults of the client. Keep them enabled: a failed `Check` halts the run. |
| `TraceSink` segment write | S3: the defaults of the client. GCS: none. After an error the buffer is kept, and the next `Emit` that reaches a threshold, or `Close`, writes it again. |

After an error other than `ErrVersionConflict`, the result of `Save` is unknown. Call `Load` and compare the content
before a retry. `lifecycle.ClaimRun`, `CompleteRun` and `ReleaseRun` do this. A retried `Append` can store the same
facts twice. A trace segment whose response was lost can be followed by a segment with the same events.

### Bucket kill switch

`Check` reads the sentinel object. An absent object means that the run continues. A present object halts the run, with
the first 4 KiB of its content as the reason. Every other result halts the run: access denied, a missing bucket, a
server error or a timeout.

Each `Check` is one request on S3. On GCS, an absent object costs a second request, which confirms that the bucket
exists. A run checks the switch before each turn, tool call and verifier, and at every `Budget.KillSwitchPoll`; see
[Guards, budgets, and kill switches](./guards-and-budgets.md).

### Required permissions

| Operation | S3 | GCS |
| --- | --- | --- |
| Load and save state | `s3:GetObject`, `s3:PutObject` on `state/*` | `storage.objects.get`, `create`, `delete` (to overwrite) |
| Append facts, write traces | `s3:PutObject` on `facts/*`, `traces/*` | `storage.objects.create` |
| Query facts | `s3:GetObject` on `facts/*`, `s3:ListBucket` | `storage.objects.get`, `storage.objects.list` |
| Check the kill switch | `s3:GetObject` on the sentinel, `s3:ListBucket` | `storage.objects.get` on the sentinel, `storage.buckets.get` |

- Do not grant the agent write or delete access to the sentinel object. Otherwise a run can clear its own kill switch.
- On S3, scope `s3:ListBucket` with an `s3:prefix` condition that includes `state/`, `facts/` and the sentinel key.
  Without it, S3 returns `403` for an absent object: `Load` fails, and the kill switch halts every run.
- On GCS, `storage.objects.list` applies to the whole bucket. An IAM condition on object names cannot restrict it.

IAM policies, operator roles, lifecycle rules and client settings are in
[deploy/aws/README.md](../../deploy/aws/README.md) and [deploy/gcp/README.md](../../deploy/gcp/README.md).

## Trace events and flush guarantees

`RunLoop`, `RunVerified` and `Router` emit `TraceEvent` records with these `TraceEventKind` values:

| Event kind | Emitted when |
| --- | --- |
| `run_start`, `run_end` | A top-level `RunLoop` or `RunVerified` starts and ends. `run_end` has `StopReason` and `Usage`. |
| `turn_start`, `turn_end` | An LLM turn starts, and its response arrives. `turn_end` has the cumulative `Usage`, and `SettledCostUSD` if the provider reports it. |
| `tool_start`, `tool_end` | A tool call starts and ends. `tool_end` has the media block and byte counts if the tool returned media. |
| `verify_start`, `verify_end` | A verifier starts, and returns a verdict or an error. |
| `route_fallback` | `Router` fails over to another candidate after a retryable provider error. |
| `llm_attempt`, `llm_call` | An HTTP attempt or an LLM call of `llm-client` ends. |
| `compaction` | The `ContextCompactor` replaces the conversation history. |
| `kill_switch` | A check before a turn, tool call, revision or verifier finds the switch halted. |
| `state_saved` | Reserved for host code. The library does not emit it. |

A halt found by the background poll emits no `kill_switch` event. It is recorded as `kill_switched` in the `StopReason`
of `run_end`.

**Router events.** During a run with a `TraceSink`, the router writes `llm_attempt` and `llm_call` events synchronously
to that sink, with a 5-second timeout per event. Without a run sink, for example in a direct `Router` dispatch, they go
to the sink passed to `NewRouter` through a queue of 256 events. Events that do not fit are dropped.
`RunResult.TraceDropped` and `Router.TraceDropped()` return the number of dropped events. `Router.Close` drains the
queue.

**Flush.** At the end of a top-level run, `agent-loops` emits `run_end` and closes the sink with
`FlushTrace(ctx, sink)`, which has a 5-second timeout and also works after `ctx` is cancelled. Use a new sink for each
run. `Emit` errors do not stop a run.

**`LoopConfig.TraceRequired`.** If it is `true` and closing the sink fails, a `StopCompleted` or `StopNeedsApproval`
result becomes `StopError`. It detects a failed flush, but not events that `Emit` rejected or the router dropped.

## Next steps

- Use a `StateStore` for [Claims and approval checkpoints](./claims-and-checkpoints.md).
- Add file, git and HTTP tools with [Built-in tools](./tools.md).
