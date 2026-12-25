---
title: "Guards, budgets, and kill switches"
description: "Enforce hard turn, token, tool-call, and wall-clock limits with kill switches and checker reserves."
order: 6
section: "Safety & verification"
---

# Guards, budgets, and kill switches

`RunLoop` and `RunVerified` enforce hard [budgets](../glossary.md#budget), a wall-clock deadline, and an external
[kill switch](../glossary.md#kill-switch) in Go code that the model cannot change. The limits in
[guard.go](../../guard.go) are checked before every turn, tool call, and verifier.

## Budget fields and defaults

`Budget` in [types.go](../../types.go) defines the limits. Zero means unlimited unless the table states a default.

| JSON field | Go field | Type | Default / behaviour |
| --- | --- | --- | --- |
| `max_turns` | `MaxTurns` | `int` | `0` (unlimited). Limits model calls; stops with `StopMaxTurns`. |
| `max_total_tokens` | `MaxTotalTokens` | `uint64` | `0` (unlimited). Limits cumulative `InputTokens + OutputTokens`; stops with `StopMaxTokens`. |
| `max_output_tokens` | `MaxOutputTokens` | `uint64` | `0` (unlimited). Limits cumulative `OutputTokens`; stops with `StopMaxTokens`. |
| `max_web_search_requests` | `MaxWebSearchRequests` | `uint64` | `0` (unlimited). Limits web searches run by the provider in Maker turns; stops with `StopMaxTokens`. |
| `max_wall_clock` | `MaxWallClock` | `Duration` | `0` (unlimited). Cancels the run with `ErrWallClock`; stops with `StopTimeout`. |
| `max_tool_calls` | `MaxToolCalls` | `int` | `0` (unlimited). Limits tool calls executed by the loop; stops with `StopMaxTurns`. |
| `max_tool_output_bytes` | `MaxToolOutputBytes` | `int` | 32,768 bytes (`DefaultMaxToolOutputBytes`). Longer text output keeps its head and its tail. |
| `max_tool_media_bytes` | `MaxToolMediaBytes` | `int` | 4 MiB (`DefaultMaxToolMediaBytes`) of encoded media per tool result. |
| `max_total_media_bytes` | `MaxTotalMediaBytes` | `int` | 16 MiB (`DefaultMaxTotalMediaBytes`) of encoded media per run. |
| `max_media_blocks_per_turn` | `MaxMediaBlocksPerTurn` | `int` | 8 blocks (`DefaultMaxMediaBlocksPerTurn`) per turn. |
| `tool_timeout` | `ToolTimeout` | `Duration` | `0` (no separate timeout). Limits each tool call. |
| `max_revisions` | `MaxRevisions` | `int` | `0` (no revisions). Maximum number of Maker revisions in `RunVerified`. |
| `checker_reserve` | `CheckerReserve` | `Reserve` | Empty. `tokens` and `turns` that Maker cannot use. |
| `kill_switch_poll` | `KillSwitchPoll` | `Duration` | `10s` (`DefaultKillSwitchPoll`). Interval of the background check. |

`Duration` wraps `time.Duration` and encodes as a non-negative Go duration string in JSON (such as `"30s"` or `"2m"`).

### Startup budget validation

`Budget.Validate()` checks the limits. `RunLoop` and `RunVerified` call it at startup and return `StopError` if:

- a field is negative
- `MaxTurns > 0` and `CheckerReserve.Turns` is not less than `MaxTurns`
- `MaxTotalTokens > 0` and `CheckerReserve.Tokens` is not less than `MaxTotalTokens`

### Usage accounting

Token and web search counts come from the usage that the provider reports. A response without usage counts as a turn and
adds no tokens. Turn, token, and web search limits are checked before each turn. A response can therefore exceed
`MaxWebSearchRequests`; set `WebSearchTool.MaxUses` to limit one request. `RunResult.Usage` holds the totals of the run.

`MaxToolCalls` counts every call that the loop handles, including calls to unknown tools. Tools executed by the provider
are not counted.

## Pre-dispatch token clamping

Before every model call, `RunLoop` reduces the requested `MaxTokens` to the remaining token budget. It estimates the
input size as the total tokens of the previous turn, plus one token per 4 bytes of newly appended messages in JSON:

```text
Budget: MaxTotalTokens = 10,000 | Spent so far = 7,500 | Est. next input = 2,000
Remaining headroom for output = 10,000 - 7,500 - 2,000 = 500 tokens
Requested MaxTokens = 1,024 ──▶ clamped to 500 before Dispatch
```

The remaining `MaxOutputTokens` also limits the value. If the result is below the provider's minimum
(`MinOutputTokens()`, at least `1`), `RunLoop` stops with `StopMaxTokens` and sends no request. The input size is an
estimate, so the final total can exceed `MaxTotalTokens`.

## Media limits

Images and documents are limited by encoded size: the length of the base64 text, or the length of the URL.

- **Tool results:** `ToolOutput.Media` is accepted or rejected as a whole. Media is never truncated. On a violation of
  the per-turn block limit, the per-result byte limit, or the run byte limit, the model receives an error result instead
  of the output. If `ToolOutput.IsError` is `true`, the media is dropped and the text is kept. `tool_end` records the
  number of blocks and bytes.
- **Prompt context:** Media in `Prompt.Context` counts against `MaxMediaBlocksPerTurn` and `MaxTotalMediaBytes`. A
  violation stops the run with `StopError` before the first model call. In `RunVerified`, each revision sends and counts
  this media again.

## Checker reserve and shared runs

In `RunVerified`, Maker, every [revision](../glossary.md#revision), and every LLM
[verifier](../glossary.md#verifier) share one `BudgetTracker` and one guard for the wall clock and the kill switch.
Usage is cumulative across all of them.

`CheckerReserve` is part of `MaxTurns` and `MaxTotalTokens`. Maker cannot use the reserve:

```text
MaxTotalTokens = 64,000 (MaxTurns = 16)
├───────────────────────── Maker + Revisions (56,000 / 12) ─────────────────────────┤├─ CheckerReserve (8,000 / 4) ─┤
└───────────────────────────────────── Checker can draw up to full 64,000 / 16 ─────────────────────────────────────┘
```

- A Maker turn starts only if cumulative usage is below `MaxTurns - CheckerReserve.Turns` and
  `MaxTotalTokens - CheckerReserve.Tokens`.
- A Checker turn is limited by the full `MaxTurns` and `MaxTotalTokens`.
- The reserve covers turns and total tokens only. `MaxOutputTokens`, `MaxToolCalls`, and `MaxWallClock` are shared
  without a reserve. `MaxWebSearchRequests` does not limit Checker turns.
- If an LLM `Checker` runs out of budget, `RunVerified` stops with `StopVerificationFailed` and
  `Unverified: true`; see [Maker-checker verification](./maker-checker.md#verifier-contract-and-error-handling).

```go
budget := agentloops.Budget{
    MaxTurns:       16,
    MaxTotalTokens: 64000,
    MaxWallClock:   agentloops.Duration(2 * time.Minute),
    MaxRevisions:   1,
    CheckerReserve: agentloops.Reserve{Tokens: 8000, Turns: 4},
}
```

Set the budget of a verified run in `VerifiedConfig.Maker.Budget`. From `CheckerConfig.Budget`, only `ToolTimeout` and
`MaxToolOutputBytes` apply inside `RunVerified`.

A custom verifier that calls `RunLoop` with the context it receives uses the shared tracker, guard, kill switch, and
trace sink automatically. `SharedRunFromContext` returns the shared run for direct access.

## Wall-clock guard and cancellation causes

`StartGuard(ctx, budget, ks)` creates the guarded context of `RunLoop` and `RunVerified`:

- Applies `Budget.MaxWallClock` (when `> 0`) as a timeout with the cause `ErrWallClock`.
- When `ks != nil`, checks `ks` in a background goroutine every `budget.EffectiveKillSwitchPoll()` and cancels the
  context with the cause `ErrKilled` on halt or check error.
- Returns `(guardCtx, cancelCause, stop)`. `stop()` ends the goroutine and releases the timer. `RunLoop` and
  `RunVerified` call it at the end of the run.

`StopReasonFromContext(ctx)` maps the cancellation cause to a stop reason:

| Context cause | `StopReason` |
| --- | --- |
| `ErrKilled` | `StopKillSwitched` |
| `ErrWallClock` | `StopTimeout` |
| Any other cause, such as a caller's `cancel()`, a caller's deadline, or `ErrInterrupted` | `StopInterrupted` |

To stop a run on `SIGINT` or `SIGTERM`, pass a context that the signal cancels, for example from `signal.NotifyContext`
or `awslambda.WithSignalInterrupt` in [runtime/awslambda](../../runtime/awslambda/runtime.go). The latter sets the cause
`ErrInterrupted`.

For all stop reasons and exit codes, see
[Stop reasons and exit codes](./loops.md#stop-reasons-and-exit-codes).

## Fail-closed kill switches

`KillSwitch` is an interface with one method in [ports.go](../../ports.go):

```go
type KillSwitch interface {
    Check(ctx context.Context) (KillStatus, error)
}
```

`CheckKillSwitch(ctx, ks)` fails closed:

- If `ks` is `nil`, the run continues.
- If `ks.Check(ctx)` returns `KillStatus{Halted: true, Reason: ...}`, the run stops.
- If `ks.Check(ctx)` returns an error, the run stops with the reason `"kill switch check failed: " + err.Error()`.

The kill switch is checked:

1. Before every turn in `RunLoop`.
2. Before every tool call.
3. Before every Maker pass and every verifier in `RunVerified`.
4. Every `KillSwitchPoll` in the background. A halt cancels the context of model calls and tools in progress.

The run stops with `StopKillSwitched` and an `Err` that wraps `ErrKilled` and contains the reason. A check of type 1 to
3 also emits a `kill_switch` event. A halt from the background check emits no such event; the stop reason in `run_end`
records it.

### Built-in kill switches

| Implementation | Halted when |
| --- | --- |
| `store.NewFileKillSwitch(path)` in [store/file_killswitch.go](../../store/file_killswitch.go) | The file exists. Its trimmed content is the reason (default: `kill switch active`). |
| `store.NewMemoryKillSwitch()` in [store/memory.go](../../store/memory.go) | `Set(true, reason)` was called. `SetError(err)` simulates a failed check in tests. |
| `(*sqlite.Store).KillSwitch()` in [adapters/sqlite](../../adapters/sqlite/store.go) | `SetKillSwitch(ctx, true, reason)` was called. |
| `s3.NewKillSwitch(...)` in [adapters/s3](../../adapters/s3/s3.go) | The sentinel object exists (default key: `control/KILLSWITCH`). |
| `gcs.NewKillSwitch(...)` in [adapters/gcs](../../adapters/gcs/gcs.go) | The sentinel object exists (default key: `control/KILLSWITCH`). |

For the file and object kill switches, only a missing file or object means that the run may continue. Any other read
error, such as a permission failure, halts the run.

## Tool timeouts and trace flushing

`EffectiveToolTimeout(ctx, budget)` returns the smaller of `budget.ToolTimeout` and the remaining time until
`ctx.Deadline()`. When a tool exceeds its timeout while the run is still active, the model receives the error result
`tool timed out` and the run continues. When the wall-clock limit or the kill switch cancels the tool, the run stops.
`RunLoop` waits for `Tool.Execute` to return, so a tool must observe its context.

At the end of a run, `RunLoop` and `RunVerified` emit `run_end` and call `FlushTrace(ctx, sink)`, which closes the
[trace sink](../glossary.md#trace-sink). Both steps ignore the cancellation of the run, and each has a timeout of
5 seconds. Allow up to 10 seconds between the interruption of a run and the end of the process. Create a new sink for
each run. For `TraceRequired`, see [State stores and traces](./stores.md#trace-events-and-flush-guarantees).

## Next steps

- Return structured results with [Running a loop](./loops.md).
- Prevent duplicate runs with [Claims and approval checkpoints](./claims-and-checkpoints.md).
