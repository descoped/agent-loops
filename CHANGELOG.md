# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Optional pure-Go AWS S3 & Cloudflare R2 adapter submodule (`adapters/s3`: `aws-sdk-go-v2/service/s3`, `CGO_ENABLED=0`) implementing `StateStore` (single-part conditional `PutObject` mapping `412`, `409 ConditionalRequestConflict`, and `404` on non-empty `Version` to `ErrVersionConflict`), fail-closed sentinel `KillSwitch`, sharded create-only `FactStore`, and segmented preemption-safe `TraceSink`.
- Minimal zero-dependency `SpanStarter` context-parenting hook in core (`LoopConfig.SpanStarter`, `SharedRun.SpanStarter`; `OnChunk` now receives the turn span context) plus optional pure-Go OpenTelemetry adapter submodule (`adapters/otel`: bridges `agent.run`/`revision`/`turn`/`tool`/`verify`/`claim` spans and low-cardinality `io.descoped.agent_loops.*` metrics with `github.com/descoped/llm-client/otel/go v0.2.0`, zero metric double-counting, companion Grafana dashboard).
- `RouterConfig.Observer` for synchronous context-preserving `llmclient.LlmObserver` fan-out (with panic isolation) alongside `TraceSink`, context-scoped reusable `Router` support (`RunID`, `ThreadID`, and `TraceSink` resolved from `SharedRunFromContext`), enriched `TraceRouteFallback` diagnostics (`rate_limit_reason`, `retry_after_seconds`, `http_status`, `timeout_phase`), and same-profile skipping on `RateLimitReasonQuota`.
- Mechanical budget caps for server-side web searches (`Budget.MaxWebSearchRequests`, checked between authoring turns while preserving the checker reserve and stopping authoring with `StopMaxTokens`) and encoded tool media outputs (`Budget.MaxToolMediaBytes`, `Budget.MaxTotalMediaBytes`, `Budget.MaxMediaBlocksPerTurn`, plus `Usage.MediaBytes`), failing closed with `IsError: true` instead of truncating binary payloads, refusing media when `ToolOutput.IsError` is true or a block/source is unsupported/nil, and recording media counts/bytes on `TraceToolEnd`.
- Initial Go 1.26+ repository foundation, `justfile`, `golangci-lint` configuration, and GitHub Actions CI and review workflows.
- Core contracts (`StopReason`, `Access`, `Budget`/`Reserve`, `Prompt` `Trusted`/`Untrusted` framing, strict JSON config decoding, `BudgetTracker`, `StartGuard`, and `NewTypedTool`), plus zero-dependency host packages `lifecycle/` (`ClaimRun`, `ApprovalCheckpoint`/`CheckResume`) and `schedule/` (`LoopData`, `TurnSchedule`).
- Zero-dependency stores (`store/`: memory, local FS CAS with `O_CREATE|O_EXCL` lockfiles, JSONL fact/trace stores, file kill switch) and read-only `os.Root` workspace tools (`tools/workspace/`).
- Fail-closed multi-profile `Router` (`NewRouter`, `NewRouterFromProviders`, startup validation, distinct-checker enforcement, bounded observer bridge, and 12-kind failover matrix) and bounded append-only `RunLoop` (structured/coerced finalize turns, compaction, tool resilience, guards, and cassette replay).
- Maker ≠ Checker orchestration (`RunVerified`), mechanical-first `verify.Chain`, deterministic `verify.FactVerifier`, read-only-enforced `verify.Checker`, and offline replay-cassette example (`examples/fact_checked_digest`).
- Opt-in per-role and per-turn streaming (`RoleConfig.Stream`, `TurnTarget.Stream`, `LoopConfig.OnChunk`, `Router.DispatchRoleStream`, and `ProfileClientConfig` `awaiting_response` / `stream_idle` durations) with fail-closed `CapabilityStreaming` validation and pre-first-chunk failover.
- Read-write `os.Root` workspace tools (`tools/workspace`: `write_file`, `edit_file`, and allowlisted `run_command` with scrubbed environment and process-group reaping) and git worktree/inspect tools (`tools/git`: `CreateWorktree`, `RemoveWorktree`, `git_status`, `git_diff`, `git_log`).
- SSRF-guarded, DNS-pinned, redirect-free outbound HTTP tool (`tools/http`: `http_fetch`) with strict host allowlisting and bounded response capture.
- Versioned plugin wire protocol and stdio subprocess host (`plugin/protocol.go`, `plugin/stdio.go`) plus zero-dep stdio MCP client (`plugin/mcp`) with host-assigned `Access` masks.
- Optional pure-Go SQLite adapter submodule (`adapters/sqlite`: `modernc.org/sqlite` implementing `StateStore`, `FactStore`, `TraceSink`, and `KillSwitch`) and `just adapters-check` + CI `adapters` matrix job.
- Optional pure-Go WebAssembly WASI Preview 1 plugin adapter submodule (`adapters/wasm`: `wazero` with zero host FS/network/env/args, fresh per-call instances, bounded stdout/stderr, memory-page caps, and `WithCloseOnContextDone` timeout enforcement).
- Offline/live local code maintenance example (`examples/local_code_maintenance`) demonstrating isolated git worktree edits, `run_command` verification, read-only git Checker inspection, CAS `ApprovalCheckpoint` persistence, RFC 8785 cassette replay, and `--live` streaming mode.

### Changed
- Recalibrated the root `loc` ceiling in `justfile` and CI from 2,000 to 2,200 non-blank, non-comment SLOC (per approved v0.2 product plan) so `llm-client v0.2.0` media/web-search caps, multi-observer/reusable `Router`, `SpanStarter`, `ContainerID`, and multimodal `Prompt` stay clear and readable without compressing code into one-liners.
- Moved host-only lifecycle helpers (`ClaimRun`, `ApprovalCheckpoint`, `HashArtifact`, `CheckResume`) into `lifecycle/` and declarative JSON turn scheduling (`LoopData`, `TurnSchedule`, `TurnRule`) into `schedule/`, exporting `Budget.Validate()` and reclaiming ~190 SLOC of root headroom while keeping the root module well under the 2,000-SLOC ceiling.

### Fixed
- Implemented `KillSwitch` (`KillSwitch()`, `SetKillSwitch`, `Check`) in `adapters/sqlite` backed by a single-row `kill_switch` table (matching fail-closed closed-store semantics and the existing documentation).
- Upgraded `github.com/descoped/llm-client/go` across root and adapter submodules to released `v0.2.0`: switched capability checks from removed `CapabilitiesFor` to `Capabilities`, updated `LlmObserver` to accept `context.Context` and emit `model`/`provider_kind`/`provider`/`queued_ms` on `llm_attempt` traces, exposed `ProfileClientConfig.RetryPolicy` and `Limiter`, wired `LoopConfig.ProviderTools`, `TurnTarget.ProviderOptions`, `ToolOutput.Media`/`Data`, and `Usage.WebSearchRequests`, continued `FinishReasonPaused` turns inside existing budgets (preserving phase and skipping immediate compaction), counted `ProviderTools` as `AccessUntrustedInput|AccessEgress` in `AcceptUntrustedExec` lint, and treated `ProviderToolBlock` plus `ToolUseBlock.Namespace`/`Toolset` as provider-opaque at entry and compaction.
- Calibrated the root `loc` gate in `justfile` and CI from 1,500 raw lines to 2,000 non-blank, non-comment SLOC so doc comments are not penalized while keeping the core router and loop cleanly in root `package agentloops` without `internal/` indirection.
- Added `AcceptUntrustedExec` lethal-trifecta startup lint in `RunLoop` (protecting `RunVerified` as well), failing closed with `StopError` before turn 0 when tools combine `AccessUntrustedInput`, `AccessWrite|AccessExec`, and `AccessEgress` without opt-in.
- Ignored local `go.work` and `go.work.sum` in `.gitignore` and updated `justfile` `deps-check` to run with `GOWORK=off`.
