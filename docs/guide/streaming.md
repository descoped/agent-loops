---
title: "Streaming output"
description: "Enable opt-in streaming on roles or turns, handle StreamingChunk deltas, and control streaming failover."
order: 5
section: "Basics"
---

# Streaming output

`RunLoop` streams model output to a callback while a turn runs, for example to an interactive CLI or a web UI. Streaming
is opt-in. Every streamed turn is aggregated into a standard response, so token budgets, tool execution, finalize turns,
and traces work as in non-streaming calls.

## Enable streaming

Enable streaming on a [role](../glossary.md#role), on individual turns, or both. Inside `RunLoop`, a turn streams when
`TurnTarget.Stream || RoleConfig.Stream` is `true`.

### On a router role

Set `"stream": true` on a role in `RouterConfig` (or set `RoleConfig.Stream = true` in Go):

```json
{
  "roles": {
    "maker": {
      "target": "maker-model",
      "max_tokens": 1024,
      "require_tool_use": true,
      "stream": true
    }
  }
}
```

When `RoleConfig.Stream` is `true`, `NewRouter` and `NewRouterFromProviders` return an error if the primary target or a
fallback target of the role lacks `llmclient.CapabilityStreaming`.

### On individual turns

Return `Stream: true` from a `TurnSelector` to stream only selected turns. This selector streams every turn except the
structured finalize turn:

```go
selector := agentloops.TurnSelectorFunc(
    func(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
        return agentloops.TurnTarget{
            ModelOrAlias: "maker",
            MaxTokens:    1024,
            Stream:       tc.Phase != agentloops.TurnPhaseFinalize,
        }, nil
    },
)
```

`TurnTarget.Stream: false` does not disable streaming on a role with `Stream: true`.

Before a streamed turn, `RunLoop` checks `CapabilityStreaming` on the target and its active fallbacks. If one of them
lacks it, `RunLoop` returns `StopError` and sends no request.

Replay providers do not support streaming: `DispatchStream` returns a `capability_unsupported` error. Disable streaming
when a run replays a [cassette](../glossary.md#cassette).

## Receive chunks with OnChunk

Attach `LoopConfig.OnChunk` to handle `llmclient.StreamingChunk` values as they arrive:

```go
func printStreamChunk(
    w io.Writer,
) func(context.Context, string, int, llmclient.StreamingChunk) {
    return func(_ context.Context, _ string, _ int, chunk llmclient.StreamingChunk) {
        switch c := chunk.(type) {
        case llmclient.TextDeltaChunk:
            _, _ = fmt.Fprint(w, c.Text)
        case llmclient.ToolUseStartChunk:
            _, _ = fmt.Fprintf(w, "\n[tool:%s]\n", c.Name)
        }
    }
}
```

Pass the callback in `LoopConfig`:

```go
res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
    Name:         "local-code-maintenance",
    Router:       router,
    TurnSelector: agentloops.StaticTurn("maker", 1024),
    Tools:        makerTools,
    Budget:       budget,
    OnChunk:      printStreamChunk(os.Stdout),
}, req)
```

The arguments are the turn context, the run ID, the turn index, and the chunk. `OnChunk` runs synchronously, so a slow
callback delays the turn. The time spent in the callback does not count against `stream_idle`, but it counts against
`Budget.MaxWallClock`.

`OnChunk` in `VerifiedConfig.Maker` receives the chunks of Maker and its revisions. An LLM `Checker` has no chunk
callback.

### Common StreamingChunk types

`llmclient.StreamingChunk` is a sum type from `github.com/descoped/llm-client/go`. Select the required types in a type
switch and ignore the others:

| Chunk type | Key fields | Meaning |
| --- | --- | --- |
| `TextDeltaChunk` | `Text string` | Incremental assistant text output. |
| `ThinkingDeltaChunk` | `Text string` | Incremental visible reasoning text (when supported). |
| `ToolUseStartChunk` | `ID`, `Name` | Start of a model tool invocation. |
| `ToolUseDeltaChunk` | `PartialArgs string` | Partial JSON arguments for the current tool call. |
| `ToolUseStopChunk` | (none) | End of the current tool invocation. |
| `CitationChunk` | `Citation` | Source of the current text block. |
| `ProviderToolChunk` | `Provider`, `Data` | Complete block of a tool executed by the provider. |
| `MessageDeltaChunk` | `FinishReason`, `Usage` | Finish reason and usage update. |
| `ModelIDChunk` | `Model string` | Model ID reported by the provider. |
| `UpstreamRouteChunk` | `Route` | Gateway route and settled cost, when present. |

## Stream directly through Router

Outside `RunLoop`, call `Router.DispatchRoleStream` in [router.go](../../router.go). A direct call has no budget, guard,
or kill switch:

```go
resp, kind, err := router.DispatchRoleStream(
    ctx,
    "maker",
    llmReq,
    turnIndex,
    func(chunk llmclient.StreamingChunk) {
        if d, ok := chunk.(llmclient.TextDeltaChunk); ok {
            fmt.Print(d.Text)
        }
    },
)
```

## Pre-first-chunk failover

When a role defines `fallback` targets, `Router` fails over only before the first chunk. A response therefore never
combines the output of two models:

```text
Error BEFORE first chunk (retryable) ──▶ emit TraceRouteFallback ──▶ retry next fallback candidate
Error AFTER  first chunk emitted     ──▶ return error immediately
```

The first chunk of any type ends failover, also without an `OnChunk` callback. Only retryable provider errors trigger a
fallback. After turn 0, fallback stays within the active provider family. For the retryable error kinds and the pinning
rules, see [Router and profiles](./router.md#bounded-failover-and-provider-pinning).

## Streaming timeouts and telemetry

Configure `awaiting_response` and `stream_idle` deadlines per profile in `RouterConfig.ProfileOptions`, and inspect
`ttft_ms` and `duration_ms` on `TraceLlmCall` events when a [trace sink](../glossary.md#trace-sink) is attached. See
[Router and profiles](./router.md#profile-timeout-options) and
[Observer telemetry and cleanup](./router.md#observer-telemetry-and-cleanup) for the full schema.

## Live streaming example

[examples/local_code_maintenance/main.go](../../examples/local_code_maintenance/main.go) selects streaming at runtime.
In offline cassette mode, streaming is disabled on the `maker` role and `OnChunk` is `nil`. `--live` enables streaming
on the role and prints the chunks to standard output. It calls the Anthropic and OpenAI APIs:

```console
$ ANTHROPIC_API_KEY=... OPENAI_API_KEY=... \
  go run ./examples/local_code_maintenance --live
```
