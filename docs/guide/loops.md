---
title: "Running a loop"
description: "Run bounded append-only loops with turn scheduling, finalize turns, compaction, and stop reasons."
order: 4
section: "Basics"
---

# Running a loop

`RunLoop` in [loop.go](../../loop.go) runs one conversation: it calls the model, executes the requested tools, and
repeats until the model finishes or a limit stops the run. The conversation is append-only, every limit is enforced in
Go code, and an optional [finalize turn](../glossary.md#finalize-turn) returns a structured artifact.

## Configuration

A loop needs a router or a provider, a turn selector, and a prompt. Always set a budget: a zero `Budget` has no turn,
token, or time limit.

```go
res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
    Name:         "quick-lookup",
    Router:       router,
    TurnSelector: agentloops.StaticTurn("maker", 1024),
    Tools:        ws.Tools(),
    Budget:       agentloops.Budget{MaxTurns: 6, MaxTotalTokens: 16000},
}, agentloops.RunRequest{
    RunID:  "run-1",
    Prompt: agentloops.Prompt{Instructions: instructions, Task: "Summarize notes.md."},
})
```

For production runs, add a wall-clock limit, a structured `ArtifactSchema`, a [kill switch](../glossary.md#kill-switch),
and a required [trace sink](../glossary.md#trace-sink):

```go
res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
    Name:           "summarize-notes",
    Router:         router,
    TurnSelector:   agentloops.StaticTurn("maker", 1024),
    Tools:          ws.Tools(),
    ArtifactSchema: schema,
    Budget: agentloops.Budget{
        MaxTurns:       8,
        MaxTotalTokens: 32000,
        MaxWallClock:   agentloops.Duration(45 * time.Second),
    },
    KillSwitch:    ks,
    TraceSink:     sink,
    TraceRequired: true,
}, agentloops.RunRequest{
    RunID:    "run-42",
    ThreadID: "thread-7",
    Prompt: agentloops.Prompt{
        Instructions: instructions,
        Task:         "Summarize notes.md.",
    },
})
```

### LoopConfig fields

| Field | Purpose |
| --- | --- |
| `Name` | Loop name in the `run_start` event and in spans. |
| `Router` | Model routing with roles and fallback; see [Router and profiles](./router.md). |
| `SingleProvider` | One `llmclient.Provider` instead of a router. `ModelOrAlias` is then sent as the model ID. |
| `TurnSelector` | Model and options for each turn; see [Per-turn routing](#per-turn-routing-with-turnselector). |
| `Tools` | Tools executed by the loop; see [Built-in tools](./tools.md). |
| `ProviderTools` | Tools executed by the provider; see [Provider tools](#provider-tools). |
| `ArtifactSchema` | Enables the [finalize turn](#structured-outputs-and-the-finalize-turn). |
| `Budget` | Limits of the run; see [Guards, budgets, and kill switches](./guards-and-budgets.md). |
| `KillSwitch` | External halt signal; see [Fail-closed kill switches](./guards-and-budgets.md#fail-closed-kill-switches). |
| `TraceSink`, `TraceRequired` | Destination of trace events, and whether a failed flush fails the run. |
| `SpanStarter` | Optional tracing hook that opens nested spans for runs, revisions, turns, tools, and verifiers. |
| `Compactor` | Optional [context compaction](#context-compaction). |
| `AcceptUntrustedExec` | Permits a tool set that startup otherwise rejects; see [Prompts and tool access](./prompts-and-access.md). |
| `OnChunk` | Callback for streamed chunks; see [Streaming output](./streaming.md). |

### RunRequest fields

| Field | Purpose |
| --- | --- |
| `RunID` | Required identifier, recorded on every trace event. |
| `ThreadID` | Optional identifier that groups several runs, recorded on trace events. |
| `IdempotencyKey` | Optional work-item key for the host. `RunLoop` and `RunVerified` do not read it. |
| `Prompt` | `Instructions`, `Task`, and untrusted `Context`; see [Prompts and tool access](./prompts-and-access.md). |
| `Messages` | Optional earlier conversation. `Prompt.Task` and `Prompt.Context` are appended to it. |
| `MessagesProviderKind`, `MessagesProfileID` | Provider family that produced `Messages`. |

### Startup requirements

Before turn 0, `RunLoop` validates the configuration and returns `StopError` if a requirement is violated:

- `RunRequest.RunID` must be non-empty.
- `LoopConfig.TurnSelector` must be non-nil.
- Exactly one of `LoopConfig.Router` or `LoopConfig.SingleProvider` must be set.
- `LoopConfig.Budget` must pass [validation](./guards-and-budgets.md#startup-budget-validation).
- If `ArtifactSchema` is set, `Name` must be non-empty and `Schema` non-nil.
- Every tool in `LoopConfig.Tools` must be non-nil with a unique non-empty name. `ProviderTools` must not contain nil.
- The combined access flags of `Tools` and `ProviderTools` must pass the untrusted-execution check (see
  [Prompts and tool access](./prompts-and-access.md)).
- The initial conversation must include at least one non-system message. A system message may appear only at index 0.

If one of these checks fails, `RunLoop` emits no trace events and does not close the trace sink. Media in
`Prompt.Context` is checked against the [media limits](./guards-and-budgets.md#media-limits) after `run_start`.

## Append-only conversation rule

`RunLoop` fixes the system prompt and the tool definitions on turn 0. Later turns only append messages, until a
[compaction](../glossary.md#compaction) replaces the history:

```text
[System + Tools (fixed at turn 0)]
  ──▶ User ──▶ Assistant(tool_use) ──▶ ToolResults ──▶ Assistant
                                                            │
                                          Compactor returns new history
                                                            ▼
[System + Tools (unchanged)] ──▶ Compacted history (thinking stripped) ──▶ next turn
```

- **Stable prompt prefix:** The system prompt and tool definitions are identical on every turn, which preserves
  provider prompt caching.
- **Provider family lock:** Turn 0 records the active provider family (`ProviderKind`, plus `ProfileID` for
  `openai_compatible`). Later turns can switch models within the family. A turn target without a candidate in the
  family fails with `StopError`.
- **Paired tool results:** Every assistant message is appended verbatim. All tool results of a turn are appended
  together in one message.

### Resuming a conversation

Pass the messages and the provider family of an earlier `RunResult`:

```go
next := agentloops.RunRequest{
    RunID:                "run-43",
    ThreadID:             "thread-7",
    Messages:             res.Messages,
    MessagesProviderKind: res.ProviderKind,
    MessagesProfileID:    res.ProfileID,
    Prompt:               agentloops.Prompt{Task: "List the open questions."},
}
```

- If `Messages` starts with a system message, that message is used and `Prompt.Instructions` is ignored.
- `MessagesProviderKind` is required when the messages contain provider-specific content: reasoning blocks,
  provider tool blocks, signatures, or tool result `Data`.
- When `MessagesProviderKind` is set, it must match the turn-0 route, also for messages without such content.
  `MessagesProfileID` must match for `openai_compatible`. A mismatch fails with `StopError`.
- `RunLoop` does not check that every tool call in `Messages` has a result. A run that stopped during tool execution, or
  that completed through the [synthetic finalize tool](#schema-mode-artifactschema--nil), ends with a tool call
  without a result.

## Per-turn routing with TurnSelector

Before every model call, `RunLoop` builds a `TurnContext` and calls `TurnSelector.SelectTurn(ctx, tc)` to obtain a
`TurnTarget`. An error from `SelectTurn` stops the run.

### TurnContext fields

| Field | Type | Meaning |
| --- | --- | --- |
| `TurnIndex` | `int` | Zero-based turn counter within this `RunLoop` call. |
| `Revision` | `int` | Current Maker-checker [revision](../glossary.md#revision) count (`0` in standalone `RunLoop`). |
| `Phase` | `TurnPhase` | Current phase; see the table below. |
| `ProviderKind` | `llmclient.ProviderKind` | Active provider family locked on turn 0 (empty on turn 0). |
| `ContextWindow` | `uint64` | Context window of the previous turn's model from the router catalog (0 when unknown). |
| `Usage` | `Usage` | Cumulative usage of the run, including Maker, revisions, and Checker in `RunVerified`. |
| `LastFinishReason` | `llmclient.FinishReason` | Finish reason from the previous turn. |
| `ConsecutiveToolErrors` | `int` | Number of tool errors since the last error-free tool turn. |
| `LastModel` | `string` | Model ID returned by the previous turn. |

| Phase | JSON value | Turns |
| --- | --- | --- |
| `TurnPhaseInitial` | `initial` | From turn 0 until the first tool results. |
| `TurnPhaseRevision` | `revision` | Replaces `initial` in a Maker revision. |
| `TurnPhaseChecker` | `checker` | Replaces `initial` in the loop of an LLM verifier. |
| `TurnPhaseToolFollowup` | `tool_followup` | After the first tool results. |
| `TurnPhaseFinalize` | `finalize` | The finalize turn. |

### TurnTarget fields

`TurnTarget` sets options for one turn. It cannot change the system prompt or the tool list.

- `ModelOrAlias`: role name (with `Router`) or model ID/alias (with `Router` or `SingleProvider`).
- `MaxTokens`: requested maximum output tokens for this turn. Must be greater than zero after merging `RoleConfig`
  defaults.
- `ReasoningEffort`: optional `llmclient.ReasoningEffort` override.
- `Sampling`: optional `llmclient.Sampling` parameters.
- `ToolChoice`: optional `llmclient.ToolChoice` (overridden by `RunLoop` during the finalize turn).
- `ResponseFormat`: optional `llmclient.ResponseFormat` (overridden by `RunLoop` during the finalize turn).
- `ProviderOptions`: optional provider-specific request fields. They are rejected on Checker turns and removed when
  turn 0 fails over to another provider family.
- `PromptCaching`: enables provider prompt caching when `true`.
- `Stream`: enables streaming for this turn when `true`.

When `ModelOrAlias` matches a configured router role, zero `MaxTokens` and empty `ReasoningEffort` inherit from
`RoleConfig`, and `Stream` becomes `target.Stream || roleConfig.Stream`.

### Built-in turn selectors

- `StaticTurn(modelOrAlias, maxTokens)` returns the same target on every turn.
- `TurnSelectorFunc` adapts a Go function `func(context.Context, TurnContext) (TurnTarget, error)`.
- `schedule.TurnSchedule` selects targets from declarative rules.

### Turn schedules

Package [schedule](../../schedule/schedule.go) decodes a loop name, a budget, and a turn schedule from JSON:

```json
{
  "name": "research-loop",
  "budget": {
    "max_turns": 10,
    "max_total_tokens": 40000,
    "max_wall_clock": "60s"
  },
  "turn_schedule": {
    "default_role": "maker",
    "default_max_tokens": 1024,
    "prompt_caching": true,
    "rules": [
      {
        "phase": "finalize",
        "max_tokens": 2048
      }
    ]
  }
}
```

```go
data, err := schedule.ParseLoopData(raw)
if err != nil {
    return err
}
cfg := agentloops.LoopConfig{
    Name:         data.Name,
    Router:       router,
    TurnSelector: data.TurnSchedule,
    Budget:       data.Budget,
}
```

| `turn_schedule` field | Meaning |
| --- | --- |
| `default_role` | Required role, model ID, or alias. |
| `default_max_tokens` | Default maximum output tokens. `0` uses `max_tokens` of the role. |
| `default_reasoning` | Default reasoning effort. |
| `prompt_caching` | Default for prompt caching. |
| `rules` | Ordered list of overrides. |

A rule matches when all of its conditions match: `min_turn`, `max_turn` (both inclusive), `min_revision`, and `phase`.
A matching rule overrides the fields that it sets: `model_or_alias`, `max_tokens`, `reasoning_effort`, and
`prompt_caching`. All matching rules apply in order, so a later rule overrides an earlier one.

`ParseLoopData` and `DecodeLoopData` reject unknown fields, trailing data, an invalid budget, an empty `default_role`,
an invalid reasoning effort, an unknown phase, and a rule with `min_turn` greater than `max_turn`. The optional
`state_keys` list is decoded into `LoopData.StateKeys` for the host; the library does not use it. A schedule has no
streaming field; set `stream` on the router role.

## Finish reasons

The finish reason of the model response determines the next step:

| Finish reason | Effect |
| --- | --- |
| `FinishReasonEndTurn`, `FinishReasonStopSequence` | Completes the run, or starts the finalize turn when `ArtifactSchema` is set. |
| `FinishReasonToolUse` | Executes the requested tools and continues, or completes the run after a [final tool result](#final-tool-results). |
| `FinishReasonPaused` | Continues the conversation in a new turn with the same phase. The provider paused during its own tool calls. |
| `FinishReasonMaxTokens` with a tool call, before the finalize turn | Returns the error result `tool call truncated by max_tokens; retry concisely` and continues, once per loop. |
| `FinishReasonMaxTokens` otherwise | Stops with `StopMaxTokens`. |
| `FinishReasonFiltered`, `FinishReasonMalformedOutput` | Stops with `StopError`. No tool calls are executed. |

## Tool execution inside a turn

When a turn finishes with `FinishReasonToolUse`, `RunLoop` executes the requested tools sequentially. For each call it:

1. Checks the guard context and the [kill switch](../glossary.md#kill-switch).
2. Enforces `Budget.MaxToolCalls`. A call above the limit stops the run with `StopMaxTurns`.
3. Looks up the tool by name. An unknown name becomes an error result for the model.
4. Emits `tool_start` and runs `Tool.Execute` under the
   [effective tool timeout](./guards-and-budgets.md#tool-timeouts-and-trace-flushing).
5. Checks returned media against the [media limits](./guards-and-budgets.md#media-limits) and emits `tool_end`.
6. Truncates text output to `Budget.MaxToolOutputBytes` (default 32,768 bytes). The head and the tail are kept, cut on
   UTF-8 rune boundaries, with `...[truncated: N bytes in total]...` on a line between them.

A tool timeout returns the error result `tool timed out` to the model. Any other non-nil error from `Tool.Execute` stops
the run with `StopError`. Return expected errors as `ToolOutput{IsError: true}`, or with `DomainError` from a typed
tool; see [Custom typed tools and middleware](./tools.md#custom-typed-tools-and-middleware).

### Final tool results

A tool ends the run by returning `ToolOutput{Final: true}`, for example when it accepts the result that the model hands
in. `RunLoop` executes the other tool calls of the turn, then stops with `StopCompleted` and makes no further model
call.

- `Content` becomes the artifact, without truncation. `Media` and `Data` are in `RunResult.Messages`, not in the
  artifact. If several results of a turn are final, the last one is used.
- With `ArtifactSchema`, `Content` must be JSON and is decoded as in [schema mode](#schema-mode-artifactschema--nil).
  There is no finalize turn. Other content ends the run with `StopError`.
- `Final` is ignored when `IsError` is `true`: the model receives the error and can correct its call.
- `Final` does not depend on the other results of the turn: an error result of another tool does not keep the run going.
  A fatal error, the kill switch or `Budget.MaxToolCalls` still stops the run with its own stop reason.
- Checker runs ignore `Final`, because a verdict comes from the checker model.

`RunVerified` verifies the artifact as usual. For a typed tool, see
[Custom typed tools and middleware](./tools.md#custom-typed-tools-and-middleware).

## Provider tools

`LoopConfig.ProviderTools` lists tools that the provider executes during a model call, such as web search or code
execution:

```go
maxUses := uint32(5)
cfg := agentloops.LoopConfig{
    Name:         "research",
    Router:       router,
    TurnSelector: agentloops.StaticTurn("maker", 2048),
    ProviderTools: []llmclient.ProviderTool{
        llmclient.WebSearchTool{MaxUses: &maxUses},
        llmclient.FileSearchTool{Stores: []string{storeID}},
    },
    Budget: agentloops.Budget{MaxTurns: 8, MaxWebSearchRequests: 20},
}
```

`ProviderToolAccess(tool)` returns the [access flags](../glossary.md#access-flags) of a provider tool. For the flags of
each type, see [Provider tools](./prompts-and-access.md#provider-tools). The startup check combines them with the flags
of `Tools`: `WebSearchTool` together with `CodeExecutionTool` requires `AcceptUntrustedExec: true`. A loop that runs as
a verifier in `RunVerified` rejects provider tools that are not read-only.

Provider tool calls are not executed by `RunLoop`. `MaxToolCalls`, `ToolTimeout`, and `MaxToolOutputBytes` do not apply
to them, and they emit no `tool_start` or `tool_end` events. Limit web searches with `Budget.MaxWebSearchRequests` and
`WebSearchTool.MaxUses`.

### Deferred tool loading

`ToolSearchTool` lets the model find deferred tools and load their definitions on demand. Add
`llmclient.ToolSearchTool{}` to `ProviderTools`, and create the deferred tools with the `WithDeferLoading(true)` option
of `NewTypedTool`; see [Custom typed tools and middleware](./tools.md#custom-typed-tools-and-middleware).

### Container continuity

On Anthropic and OpenAI, `CodeExecutionTool` runs code in a provider-side container. `RunLoop` reads the container ID
from each response and sets it on `CodeExecutionTool` for the next turn, so files persist between turns. The ID is sent
only to the profile that returned it.

`RunResult.ContainerID` holds the last container ID. It is not carried into a revision, a Checker, or a new run. To
reuse the container in a new run, set the ID explicitly:

```go
tool := llmclient.CodeExecutionTool{}
if res.ContainerID != "" {
    tool.Container = &res.ContainerID
}
```

## Structured outputs and the finalize turn

Without `ArtifactSchema`, the final text of the model is the artifact. With `ArtifactSchema`, `RunLoop` adds one
finalize turn that returns JSON:

```text
Model finishes working turn (end_turn)
  ├── ArtifactSchema == nil ──▶ StopCompleted with plain text Artifact
  └── ArtifactSchema != nil ──▶ append "Return the final artifact."
        ├── Provider supports structured_outputs ──▶ ResponseFormatJSONSchema + ToolChoiceNone
        └── Provider lacks structured_outputs    ──▶ forced synthetic finalize tool (CoerceViaToolUse)
```

```go
schema := &agentloops.ArtifactSchema{
    Name:        "summary",
    Description: "Return the summary and its sources.",
    Schema: map[string]any{
        "type":                 "object",
        "additionalProperties": false,
        "required":             []string{"content", "citations"},
        "properties": map[string]any{
            "content":   map[string]any{"type": "string"},
            "citations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
        },
    },
}
```

### Plain text mode (`ArtifactSchema == nil`)

When the model returns `FinishReasonEndTurn` or `FinishReasonStopSequence`, `RunLoop` stops with `StopCompleted` and
`Artifact{Format: "text", Content: resp.Text()}`.

### Schema mode (`ArtifactSchema != nil`)

After the model ends its working turn, `RunLoop` enters `TurnPhaseFinalize` and appends the user message
`"Return the final artifact."`. The finalize turn counts against `MaxTurns` and the token limits.

- **Native structured outputs:** If the route has `CapabilityStructuredOutputs`, `RunLoop` sets
  `ResponseFormatJSONSchema{Name: schema.Name, Schema: schema.Schema}` and `ToolChoiceNone{}`.
- **Synthetic finalize tool:** If any candidate route on turn 0 lacks `CapabilityStructuredOutputs`, `RunLoop` registers
  a tool named `schema.Name` with `llmclient.CoerceViaToolUse`. A name collision with a registered tool fails with
  `StopError`. On a finalize turn without native support, `RunLoop` forces `ToolChoiceTool{Name: schema.Name}` and
  extracts the JSON from the tool call. If the model calls the tool earlier, `RunLoop` extracts the artifact
  immediately.

The provider applies the schema. `RunLoop` checks only that the response is valid JSON, so validate the content in the
host or in a [verifier](./maker-checker.md).

If the JSON object has a string `content` field and no fields other than `content`, `citations`, `metadata`, and
`format`, its `content`, `citations`, and `metadata` populate the `Artifact`. A field of the wrong type ends the run
with an error. Otherwise, `Artifact.Content` holds the complete JSON text. `Artifact.Format` is always
`ArtifactSchema.Format`, or `"json"` when that is empty.

## Context compaction

A `ContextCompactor` in `LoopConfig.Compactor` shortens the conversation before it exceeds the model's context window:

```go
type ContextCompactor interface {
    Compact(
        ctx context.Context,
        messages []llmclient.Message,
        tc TurnContext,
    ) ([]llmclient.Message, error)
}
```

`RunLoop` passes a clone of the non-system messages to `Compact` before every turn after turn 0, except the finalize
turn and a turn that continues a paused response:

- Return `nil, nil` to keep the conversation.
- Return a non-empty slice to replace the conversation. `RunLoop` removes reasoning blocks, provider tool blocks,
  signatures, and tool result `Data`, merges adjacent user messages, resets the input token estimate, and emits a
  `compaction` event.
- Return an error to stop the run.

`RunLoop` does not check the returned history. Keep every tool call together with its results.

## Run result

| `RunResult` field | Content |
| --- | --- |
| `RunID` | Run ID of the request. |
| `StopReason`, `Err` | Outcome of the run and the error, if any. |
| `Artifact` | Final output. Valid only for `StopCompleted` and `StopNeedsApproval`. |
| `Verdicts` | Verifier verdicts of the last round (`RunVerified` only). |
| `Messages` | Conversation at the end of the run, including the system message. |
| `ProviderKind`, `ProfileID` | Provider family of the conversation. |
| `ContainerID` | Last code execution container; see [Container continuity](#container-continuity). |
| `Usage` | Input, cached input, and output tokens, web searches, media bytes, turns, tool calls, revisions, and duration. |
| `TraceDropped` | Number of trace events dropped by the router since its creation. |
| `Unverified` | `true` when a verifier ran out of budget before a verdict (`RunVerified` only). |

## Stop reasons and exit codes

Every `RunLoop` and `RunVerified` call returns a `RunResult` with one of ten `StopReason` values, defined in
[types.go](../../types.go). `StopReason.ExitCode()` returns the process exit code:

| Constant | String value | `ExitCode()` | Meaning |
| --- | --- | --- | --- |
| `StopCompleted` | `"completed"` | `0` | The loop produced an artifact, and all verifiers passed in `RunVerified`. |
| `StopShortCircuited` | `"short_circuited"` | `0` | Set by the host when it skips a run, for example after `ErrClaimed`. |
| `StopNeedsApproval` | `"needs_approval"` | `2` | All verifiers passed with `NeedsGate: true`. The artifact awaits approval. |
| `StopKillSwitched` | `"kill_switched"` | `3` | The kill switch halted the run, or its check failed. |
| `StopMaxTurns` | `"max_turns"` | `4` | `MaxTurns` or `MaxToolCalls` reached. |
| `StopMaxTokens` | `"max_tokens"` | `4` | `MaxTotalTokens`, `MaxOutputTokens`, or `MaxWebSearchRequests` reached, or a response truncated by `max_tokens`. |
| `StopTimeout` | `"timeout"` | `4` | `MaxWallClock` expired. |
| `StopVerificationFailed` | `"verification_failed"` | `5` | Verifiers rejected the artifact after `MaxRevisions`, or a Checker ran out of budget (`Unverified: true`). |
| `StopInterrupted` | `"interrupted"` | `6` | The caller's context was cancelled or its deadline expired. |
| `StopError` | `"error"` | `1` | Configuration error, provider error, filtered response, invalid JSON artifact, tool error, or failed required trace flush. |

Any other value has exit code `1`. `Err` can be nil for a stop without an error, for example `StopMaxTurns`. Test
`StopReason` instead of `Err`: when a guard cancels a model call, `Err` holds the error of that call.

When `LoopConfig.TraceRequired` is `true`, a failed flush of the trace sink changes `StopCompleted` or
`StopNeedsApproval` to `StopError`; see [State stores and traces](./stores.md#trace-events-and-flush-guarantees).

## Next steps

- Set limits in [Guards, budgets, and kill switches](./guards-and-budgets.md).
- Verify artifacts with [Maker-checker verification](./maker-checker.md).
