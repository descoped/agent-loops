---
title: "Execution model"
description: "Layers, loop execution, maker-checker verification, guards, claims and checkpoints of agent-loops."
order: 1
---

# Execution model

`agent-loops` is a Go execution engine for bounded, tool-using agent loops. Your
[host application](glossary.md#host-application) calls `RunLoop` or `RunVerified` as a plain Go function. The library
enforces limits before every model and tool call and returns a typed [stop reason](glossary.md#stop-reason), the final
[artifact](glossary.md#artifact), and usage counts.

## Layers

Each layer has one responsibility:

```mermaid
flowchart TB
  App["Layer 3: your program"]
  SDK["Layer 2: agent-loops"]
  Client["Layer 1: llm-client"]
  API["Provider API"]
  App --> SDK
  SDK --> Client
  Client --> API
```

- **Layer 1 (`descoped/llm-client`)** handles provider APIs, credentials and secret wiping, HTTP timeouts, `429`
  retries, token streaming, observers, and offline [cassettes](glossary.md#cassette).
- **Layer 2 (`descoped/agent-loops`)** runs bounded loops, resolves roles to models, enforces budgets and kill switches,
  separates trusted prompts from untrusted data, runs confined tools, verifies outputs, and records traces.
- **Layer 3 (Your Go app)** is a specialized worker such as a PR fixer, release-digest bot, incident triager, CI
  reviewer, or interactive CLI. It owns the trigger, credentials, domain tools, approval flow, and final side effects
  such as committing, pushing, posting, or deploying.

## Loop execution

`RunLoop` runs one conversation from a configuration and a request:

```mermaid
flowchart LR
  Req["RunRequest (Trusted prompt + Task + Untrusted context)"] --> Guard["Guard + Budget check"]
  Guard --> Select["Select role via Router"]
  Select --> Clamp["Clamp max_tokens + Dispatch via llm-client"]
  Clamp --> Finish{"Finish reason"}
  Finish -- "tool_use" --> Tools["Execute tools (timeout + output limit)"]
  Tools --> Guard
  Finish -- "paused" --> Guard
  Finish -- "end_turn + ArtifactSchema" --> Finalize["Finalize turn (structured JSON)"]
  Finalize --> Done["RunResult (StopReason + Artifact + Usage)"]
  Finish -- "end_turn (plain text)" --> Done
```

Before turn 0 starts, `RunLoop` validates the [budget](glossary.md#budget) and the tool names. By default, it rejects
tools that combine untrusted input, writes or command execution, and outbound network access. It builds the opening
conversation from your [trusted prompt](glossary.md#trusted-prompt) and any
[untrusted context](glossary.md#untrusted-context). See [Prompts and tool access](guide/prompts-and-access.md).

On each turn:

1. **Guard and budget check.** The loop stops if the wall-clock deadline has expired, the run is cancelled, the
   [kill switch](glossary.md#kill-switch) is active, or a turn, token, or web search limit is reached. See
   [Guards, budgets, and kill switches](guide/guards-and-budgets.md).
2. **Optional compaction.** After turn 0, a configured compactor can replace the conversation with a shorter one, so
   that long runs stay within the context window. See
   [Context compaction](guide/loops.md#context-compaction).
3. **Route resolution and clamping.** The turn selector returns a [role](glossary.md#role) or model. The
   [router](glossary.md#router) resolves it within the provider family of the conversation. The loop reduces
   `max_tokens` to the remaining budget. See
   [Router and profiles](guide/router.md).
4. **Model dispatch.** The router calls `llm-client` in unary or streaming mode. It tries fallback routes only on
   retryable provider errors, and never after the first streamed chunk. See
   [Streaming output](guide/streaming.md).
5. **Tool execution or completion.** Requested tools run sequentially with a timeout and a limit on output and media
   size. When the model finishes and an `ArtifactSchema` is configured, the loop runs a
   [finalize turn](glossary.md#finalize-turn) that returns structured JSON. See
   [Finish reasons](guide/loops.md#finish-reasons).

Runs, turns, tool calls, and model calls emit structured events to your [trace sink](glossary.md#trace-sink). With
`TraceRequired`, a run whose trace flush fails does not count as completed. See
[State stores and traces](guide/stores.md).

## Maker-checker verification

`RunVerified` runs Maker with `RunLoop` and passes the artifact to independent verifiers. All of them share one budget,
one guard, and one trace sink:

```mermaid
flowchart LR
  Maker["Maker loop (Model A, budget minus reserve)"] --> Verifiers["Verifiers (FactVerifier + read-only Checker)"]
  Verifiers -- "all passed" --> Gate{"Approval gate?"}
  Gate -- "yes" --> Approval["needs_approval + ApprovalCheckpoint"]
  Gate -- "no" --> Complete["completed"]
  Verifiers -- "failed and revisions left" --> Revise["Fresh revision (issues as Untrusted)"]
  Revise --> Maker
  Verifiers -- "failed and limit reached" --> Failed["verification_failed"]
```

`RunVerified`, `Router`, and package `verify` enforce these rules:

- **Distinct models by default.** `NewRouter` returns an error if the checker role shares a target or fallback model
  with the maker role or another authoring role. Set `require_distinct_checker` to `false` to disable the check.
- **Reserved checker budget.** A [checker reserve](glossary.md#checker-reserve) reserves turns and tokens that Maker
  cannot use.
- **Ordered verifiers.** Verifiers run in the configured order, and every one must pass. Put deterministic verifiers
  such as `verify.FactVerifier`, which use no tokens, before an LLM Checker. To skip the Checker after an earlier
  failure, combine them in a `verify.Chain` with `WithStopOnFailure(true)`.
- **Read-only checker tools.** `verify.NewChecker` rejects tools that can write, execute commands, or send outbound
  network traffic.
- **Fresh revisions.** When a verifier rejects the artifact and revisions remain, Maker starts a new conversation and
  receives the failed verdicts as untrusted context.
- **Approval gate.** With `NeedsGate: true`, a run that passes every verifier stops with `needs_approval`. Your app
  saves an [approval checkpoint](glossary.md#approval-checkpoint) and acts after the approval.

See [Maker-checker verification](guide/maker-checker.md) for configuration and revision details.

## Guards, claims, and checkpoints

The host claims and resumes runs with package `lifecycle`. The guard is part of every run:

- **Duplicate protection.** `lifecycle.ClaimRun` acquires a time-bounded [claim](glossary.md#claim) in your state store
  before the run, so a duplicate trigger stops without a model call. `CompleteRun` marks the work as completed, and
  `ReleaseRun` releases the claim of an incomplete run.
- **Background guard.** Each run enforces its wall-clock deadline and polls your external
  [kill switch](glossary.md#kill-switch). A halt, or a failed check, cancels the calls in progress.
- **Resume validation.** Before your app acts on an approved artifact, `lifecycle.CheckResume` verifies that the
  checkpoint has not expired, the state version is unchanged, and the SHA-256 digest of the artifact matches.

See [Claims and approval checkpoints](guide/claims-and-checkpoints.md) and
[Guards, budgets, and kill switches](guide/guards-and-budgets.md).

## Next steps

- [Design](design.md): the invariants behind the layer boundaries.
- [Getting started](guide/getting-started.md): installation and the offline examples.
- [Tutorial](guide/tutorial.md): a complete code-fixing agent.
- [Glossary](glossary.md): definitions of all terms.
