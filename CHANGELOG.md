# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Initial Go 1.26+ repository foundation, `justfile`, `golangci-lint` configuration, and GitHub Actions CI and review workflows.
- Core contracts (`StopReason`, `Access`, `Budget`/`Reserve`, `Prompt` `Trusted`/`Untrusted` framing, strict JSON config decoding, `BudgetTracker`, `StartGuard`, `ClaimRun`, `ApprovalCheckpoint`/`CheckResume`, and `NewTypedTool`).
- Zero-dependency stores (`store/`: memory, local FS CAS with `O_CREATE|O_EXCL` lockfiles, JSONL fact/trace stores, file kill switch) and read-only `os.Root` workspace tools (`tools/workspace/`).
- Fail-closed multi-profile `Router` (`NewRouter`, `NewRouterFromProviders`, startup validation, distinct-checker enforcement, bounded observer bridge, and 12-kind failover matrix) and bounded append-only `RunLoop` (structured/coerced finalize turns, compaction, tool resilience, guards, and cassette replay).
- Maker ≠ Checker orchestration (`RunVerified`), mechanical-first `verify.Chain`, deterministic `verify.FactVerifier`, read-only-enforced `verify.Checker`, and offline replay-cassette example (`examples/fact_checked_digest`).
- Opt-in per-role and per-turn streaming (`RoleConfig.Stream`, `TurnTarget.Stream`, `LoopConfig.OnChunk`, `Router.DispatchRoleStream`, and `ProfileClientConfig` `awaiting_response` / `stream_idle` durations) with fail-closed `CapabilityStreaming` validation and pre-first-chunk failover.

### Changed
- Calibrated the root `loc` gate in `justfile` and CI from 1,500 raw lines to 2,000 non-blank, non-comment SLOC so doc comments are not penalized while keeping the core router and loop cleanly in root `package agentloops` without `internal/` indirection.
- Added `AcceptUntrustedExec` lethal-trifecta startup lint in `RunLoop` (protecting `RunVerified` as well), failing closed with `StopError` before turn 0 when tools combine `AccessUntrustedInput`, `AccessWrite|AccessExec`, and `AccessEgress` without opt-in.
- Ignored local `go.work` and `go.work.sum` in `.gitignore` and updated `justfile` `deps-check` to run with `GOWORK=off`.
