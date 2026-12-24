# agent-loops

Cloud-agnostic, local-first, serverless agent loop orchestrator in Go, built directly on [`descoped/llm-client`](https://github.com/descoped/llm-client).

Documentation: <https://al.descoped.io>

## Installation

Go 1.26 or later:

```bash
go get github.com/descoped/agent-loops@latest
go get github.com/descoped/agent-loops/adapters/s3@latest   # an adapter, when needed
```

The API can change before version 1.0.

## Boundary

- **`descoped/llm-client`** owns the wire boundary: validated profiles and credentials, vendor adapters, streaming aggregation, timeouts, `429` retries, observers, and offline cassettes.
- **`descoped/agent-loops`** owns bounded loop orchestration above `llm-client`: fail-closed routing and aliases, shared budgets and kill switches, optimistic-concurrency state stores, fact stores, independent Maker ≠ Checker verification, and hardened zero-dependency local harness connectors.
- **No servers, no databases, no cloud SDKs in core.** The root Go module depends only on `github.com/descoped/llm-client/go` and the Go standard library. Optional heavy adapters live in separate `go.mod` submodules.

## Packages

- `github.com/descoped/agent-loops` — core types (`Artifact.Media`), ports, `Trusted`/`Untrusted` (`Untrusted.Media` with `media_sha256` framing) prompt framing, strict config decoding, `BudgetTracker` + `StartGuard` + `KillSwitch`, `NewTypedTool` (`WithStrict`, `WithDeferLoading`), `ProviderToolAccess`, fail-closed `Router` (reusable process-wide via `NewRouter(cfg, creds, nil, "")`, optional `RouterConfig.Observer` fan-out, `RouterConfig.TraceContext` W3C trace propagation, per-profile `TrustAnchorsPEM` / `ClientIdentity` TLS options, unary and opt-in streaming via `DispatchRoleStream`), append-only `RunLoop` (with opt-in `OnChunk` streaming, intra-loop `CodeExecutionTool` `RunResult.ContainerID` continuity, and `AcceptUntrustedExec` lethal-trifecta startup lint), and `RunVerified` (Maker ≠ Checker).
- `github.com/descoped/agent-loops/health` — opt-in pre-flight catalog reconciliation (`ReconcileRouter`) over `llmclient.Provider.ListModels` and `ReconcileCatalog`, reporting truthful tri-state per-profile health (`StatusReconciled`, `StatusUnsupported` for Gemini Vertex `gcp_adc`/`ReplayProvider`, `StatusError`), blocking `UnlistedReferenced` active role/fallback models, informational `Uncataloged` models, and published `CapabilityMismatches`.
- `github.com/descoped/agent-loops/lifecycle` — host-side idempotent run claiming (`ClaimRun`, ended with `CompleteRun` or `ReleaseRun`) and human-approval checkpoints (`ApprovalCheckpoint`, `HashArtifact`, `CheckResume`) built on `StateStore` and `Artifact`.
- `github.com/descoped/agent-loops/runtime/awslambda` — zero-dependency AWS Lambda custom runtime (`provided.al2023`) runner translating `Lambda-Runtime-Deadline-Ms` into `ErrInterrupted` minus a shutdown margin, plus `WithSignalInterrupt` for deterministic `SIGTERM`/`StopInterrupted` handling on ECS Fargate Spot.
- `github.com/descoped/agent-loops/schedule` — declarative JSON `TurnSchedule` / `LoopData` (`ParseLoopData`, `DecodeLoopData`) implementing `TurnSelector`.
- `github.com/descoped/agent-loops/store` — zero-dep in-memory stores, local filesystem CAS `StateStore` (`O_CREATE|O_EXCL` lockfile + atomic rename), append-only JSONL `FactStore` & `TraceSink`, and `FileKillSwitch`.
- `github.com/descoped/agent-loops/verify` — mechanical-first `Chain`, deterministic 0-token `FactVerifier` and `CitationPolicyVerifier` (`ExtractCitations` with Unicode code-point slicing), single-call typed `DecisionVerifier` (over `llmclient.Decider` `yes_no`/`choice`/`score` rubrics with optional `ImageBlock` `PartsState`), and read-only-enforced LLM `Checker`.
- `github.com/descoped/agent-loops/tools/workspace` — `os.Root`-confined read-only (`read_file`, `list_files`, `search_text`, plus opt-in `read_media` for PNG/JPEG/GIF/WebP/PDF) and read-write (`write_file`, `edit_file`, plus opt-in allowlisted `run_command` with scrubbed environment and process-group reaping) workspace tools.
- `github.com/descoped/agent-loops/tools/git` — host-managed git worktree lifecycle helpers (`CreateWorktree`, `RemoveWorktree`) and read-only git inspection tools (`git_status`, `git_diff`, `git_log`).
- `github.com/descoped/agent-loops/tools/http` — SSRF-guarded, DNS-pinned, redirect-free outbound HTTP tool (`http_fetch`) with strict host allowlisting, opt-in host-injected auth headers (`WithHeaderProvider`, requiring `WithAllowedHosts` and stripping injected headers on cross-origin redirects), and bounded response capture.
- `github.com/descoped/agent-loops/plugin` & `github.com/descoped/agent-loops/plugin/mcp` — versioned JSON plugin wire protocol (`OpDescribeTool`, `OpExecuteTool`, `OpDescribeVerifier`, `OpVerify`, forwarding `ToolOutput.Media`; configure `WithMaxOutputBytes` above the 256 KiB default when plugins return large base64 screenshots), scrubbed-environment stdio subprocess host, and zero-dep stdio MCP client (`tools/list`, `tools/call` mapping allowlisted MCP `image` blocks to `ToolOutput.Media`) with host-assigned `Access` masks.
- `github.com/descoped/agent-loops/adapters/gcpauth` *(separate `go.mod`)* — pure-Go (`golang.org/x/oauth2`, `CGO_ENABLED=0`) GCP ADC token TTL pre-flight guard (`ValidateTokenTTL`) and ref-counted automatic OAuth2 token-rotating Vertex AI provider (`NewRefreshingVertexProvider`) preserving shared `ClientOptions` (`Limiter`, `RetryPolicy`, `Observer`, `TraceContext`, TLS options).
- `github.com/descoped/agent-loops/adapters/gcs` *(separate `go.mod`)* — pure-Go (`cloud.google.com/go/storage`, `CGO_ENABLED=0`) Google Cloud Storage conditional CAS `StateStore` (`Generation` preconditions mapping `412` and `404` on non-empty `Version` to `ErrVersionConflict`), IAM-isolatable `KillSwitch`, sharded `FactStore`, and segmented create-only `TraceSink`.
- `github.com/descoped/agent-loops/adapters/otel` *(separate `go.mod`)* — pure-Go (`CGO_ENABLED=0`) OpenTelemetry instrumentation adapter bridging `SpanStarter` (`agent.run`/`revision`/`turn`/`tool`/`verify`/`claim` spans and low-cardinality `io.descoped.agent_loops.*` metrics) and W3C `TraceContext()` HTTP header propagation with `github.com/descoped/llm-client/otel/go`, plus a companion Grafana dashboard.
- `github.com/descoped/agent-loops/adapters/s3` *(separate `go.mod`)* — pure-Go (`aws-sdk-go-v2/service/s3`, `CGO_ENABLED=0`) AWS S3 & Cloudflare R2 conditional CAS `StateStore` (`409`+`412`+`404` conflict handling), IAM-isolatable `KillSwitch`, sharded `FactStore`, and segmented create-only `TraceSink`.
- `github.com/descoped/agent-loops/adapters/sqlite` *(separate `go.mod`)* — pure-Go (`modernc.org/sqlite`, `CGO_ENABLED=0`) SQLite `StateStore`, `FactStore`, `TraceSink`, and `KillSwitch` adapter.
- `github.com/descoped/agent-loops/adapters/wasm` *(separate `go.mod`)* — pure-Go (`wazero`, `CGO_ENABLED=0`) WASI Preview 1 plugin runtime for tools and verifiers with zero host FS/network/env/args, fresh per-call module instances, bounded stdout/stderr, memory-page caps, and `WithCloseOnContextDone` timeout enforcement.
- `examples/morning_brief` — start here: picks the five Hacker News stories that match your interests and says why, with one model, no tools, a verifier in ordinary code that sends mistakes back for revision, and one saved brief per day and set of interests (`go run ./examples/morning_brief` offline, or `--live` with an Anthropic, OpenAI or Gemini key or a local Ollama model).
- `examples/fact_checked_digest` — runnable offline end-to-end Maker ≠ Checker digest host backed by checked-in replay cassettes (`go run ./examples/fact_checked_digest`).
- `examples/local_code_maintenance` — runnable Maker ≠ Checker code maintenance host in an isolated git worktree (`go run ./examples/local_code_maintenance` offline via replay cassettes, or `--live` with `ANTHROPIC_API_KEY` + `OPENAI_API_KEY` and streaming deltas; note that allowlisting `go` in a worktree is a local demo convenience, not an OS sandbox).
- `examples/aws_worker` — dual-mode offline reference worker running as an AWS Lambda custom runtime (`provided.al2023`, warm reusable `Router`) when `AWS_LAMBDA_RUNTIME_API` is set or as an ECS Fargate Spot one-shot task (`WithSignalInterrupt` + `ClaimRun` + `StopReason.ExitCode()`) when unset. See `deploy/aws/` (`Dockerfile.fargate`, `Dockerfile.lambda`, `ecs-task-definition.example.json`, `s3-lifecycle.example.json`, least-privilege IAM policies) and `deploy/gcp/` (`Dockerfile.cloudrun`, Cloud Run Jobs IAM/SIGTERM/GCS runbook) for local-first → cloud deployment blueprints.

## Development

Requires Go 1.26+, [`just`](https://github.com/casey/just), and [`golangci-lint`](https://golangci-lint.run/).

```bash
just check          # fmt-check, vet, lint, test -race, adapters-check, loc ceiling, deps-check, actionlint
just test           # go test -race -count=1 ./...
just adapters-check # vet, lint, test -race, and CGO_ENABLED=0 tests across adapters/*/go.mod
just lint           # golangci-lint run ./...
just loc            # verify root non-test Go source stays <= 2,200 SLOC (non-blank, non-comment lines)
```

To test an adapter submodule directly:

```bash
cd adapters/wasm && GOWORK=off go test -race -count=1 ./...
```

## License

Apache License 2.0 — see [LICENSE](LICENSE).
