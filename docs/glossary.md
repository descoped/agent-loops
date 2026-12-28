---
title: "Glossary"
description: "Definitions of the terms in the agent-loops documentation and API."
order: 3
---

# Glossary

## Access flags

Permissions declared by every tool to describe its possible side effects and trust boundary before the loop invokes it.
Implemented as the `Access` bitmask (`AccessWrite`, `AccessExec`, `AccessEgress`, `AccessUntrustedInput`, with zero
meaning read-only). Read-only checkers reject non-read-only tools, and `RunLoop` blocks unsafe combinations at startup;
see [Prompts and tool access](guide/prompts-and-access.md).

## Approval checkpoint

A saved pause record created by your app before executing irreversible side effects such as committing, pushing, or
deploying. Represented by `ApprovalCheckpoint`, storing the run ID, idempotency key, SHA-256 artifact hash, state
version, and expiry time. `CheckResume` validates expiry, state drift, and artifact hash before your app acts; see
[Claims and approval checkpoints](guide/claims-and-checkpoints.md).

## Artifact

The final text or structured JSON output produced by a completed or approval-gated run. Represented by `Artifact`
(`Format`, `Content`, optional `Citations`, and `Metadata`) and populated on `RunResult.Artifact` when a run ends with
`completed` or `needs_approval`. See [Running a loop](guide/loops.md).

## Budget

The limits of a run: turns, tokens, wall-clock time, tool calls, tool output, web searches, media and revisions. Set by
the program in `Budget` and enforced before every model and tool call.
See [Guards, budgets, and kill switches](guide/guards-and-budgets.md).

## Cassette

A recorded file of LLM requests and responses used to replay runs deterministically offline with zero network calls or
API keys. Built on `llmclient.LlmCassette` and `llmclient.NewReplayProvider`, keyed by the SHA-256 digest of each
request's canonical JSON. See [Testing and cassettes](guide/testing-and-cassettes.md).

## Checker reserve

Turns and tokens held back from Maker during verified runs so the independent Checker still has budget left to review
the draft. Configured via `Budget.CheckerReserve` (`Reserve{Tokens, Turns}`) and deducted from Maker's effective caps
inside `RunVerified`. See [Maker-checker verification](guide/maker-checker.md).

## Claim

An idempotency lock with an expiry time that prevents duplicate triggers (such as retried webhooks or overlapping cron
jobs) from running the same task twice. `lifecycle.ClaimRun` acquires it with compare-and-swap on a `StateStore` before
the first model call. `CompleteRun` marks the key as completed permanently, and `ReleaseRun` releases it for a retry.
See [Claims and approval checkpoints](guide/claims-and-checkpoints.md).

## Compaction

Optional history trimming between turns so long-running conversations stay within the model's context window. Performed
by a `ContextCompactor` after turn 0 (never during a finalize turn), stripping vendor thinking blocks and recording a
`TraceCompaction` event. See [Running a loop](guide/loops.md).

## Finalize turn

An automatic closing turn that requests the result of a finished conversation as JSON for a schema.
Triggered by `RunLoop` (`TurnPhaseFinalize`) when `LoopConfig.ArtifactSchema` is set, using native JSON Schema outputs
or coerced tool use. See [Running a loop](guide/loops.md).

## Host application

Your Go program (Layer 3 of the stack) that imports `agent-loops` to build a specialized worker such as a PR fixer,
release-digest bot, incident triager, CI reviewer, or interactive CLI. The host application owns the trigger,
credentials, domain tools, approval flow, and final side effects. See [Execution model](execution-model.md).

## Kill switch

An external stop signal for running loops, set by an operator or another system. Implemented via the `KillSwitch`
interface (`Check`) and polled by `StartGuard`. A halted state and a read error both cancel the run. See [Guards,
budgets, and kill switches](guide/guards-and-budgets.md).

## Maker-checker

A verification pattern where one loop (Maker) produces a draft and separate verifiers inspect it before the run can
finish. Implemented by `RunVerified`, combining zero-token checks and a read-only LLM Checker on a distinct model under
one shared budget. See [Maker-checker verification](guide/maker-checker.md).

## Profile

A named provider configuration specifying an endpoint and vendor kind without embedding API keys. Stored as
`*llmclient.ProviderProfile` entries in `RouterConfig.Profiles`, paired with credentials supplied separately to
`NewRouter`. See [Router and profiles](guide/router.md).

## Revision

A fresh Maker attempt started automatically when a verifier rejects the previous draft and retries remain. Managed by
`RunVerified` up to `Budget.MaxRevisions`, clearing prior conversation history and passing the failed findings as
`Untrusted` context. See [Maker-checker verification](guide/maker-checker.md).

## Role

A logical name (such as `maker`, `revision`, or `checker`) that decouples your loop code from hard-coded provider model
IDs. Configured in `RouterConfig.Roles` with a primary target, optional fallback list, token defaults, and streaming
preferences. See [Router and profiles](guide/router.md).

## Router

The component that maps roles to models. It validates profiles, credentials, capabilities and the separation of maker
and checker at startup, before the first request. Created by `NewRouter` or `NewRouterFromProviders`, it handles
provider-family pinning, retryable failover, and `llm-client` trace bridging. See [Router and
profiles](guide/router.md).

## Run

One execution of `RunLoop` or `RunVerified`, identified by a run ID. It returns a `RunResult` with the stop reason, the
artifact and the usage. See [Running a loop](guide/loops.md).

## Stop reason

The reason a run ended (`StopReason`), with a process exit code from `ExitCode()`. See
[Stop reasons and exit codes](guide/loops.md#stop-reasons-and-exit-codes).

## Trace sink

An append-only audit destination that receives structured events for turns, tool calls, fallbacks, verifications, and
stop decisions. Implemented via the `TraceSink` interface (`Emit`, `Close`), with `TraceRequired` ensuring a flush
failure never hides audit loss. See [State stores and traces](guide/stores.md).

## Turn

One model call within a run, with the tool calls that the response requests. See [Running a loop](guide/loops.md).

## Trusted prompt

System instructions authored by your Go app that define the agent's rules and boundaries. Constructed as a `Trusted`
value via `TrustedString` or `LoadTrustedFS`, ensuring only app-owned text enters `llmclient.SystemMessage`. See
[Prompts and tool access](guide/prompts-and-access.md).

## Untrusted context

External data such as workspace files, web responses, or prior verification issues passed alongside a task without
mixing into system instructions. Represented by `Untrusted{Source, Content}` in `Prompt.Context` and wrapped by
`FormatUntrusted` so embedded text cannot close the `<untrusted>` delimiter. See
[Prompts and tool access](guide/prompts-and-access.md).

## Verifier

A check that inspects Maker's draft artifact and returns a pass or fail verdict before completion. Implemented via the
`Verifier` interface (`Name`, `Verify`), including built-in `verify.FactVerifier`, `verify.Chain`, and read-only
`verify.Checker`, plus stdio and WASI WebAssembly plugins. See [Maker-checker verification](guide/maker-checker.md).
