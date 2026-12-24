---
title: "Architecture and module layout"
description: "Go modules, packages, root files, dependency graph and enforced invariants of agent-loops."
order: 1
---

# Architecture and module layout

The repository contains one root module and one Go module per adapter. The root module contains the loop engine and the
packages that need only the standard library and `github.com/descoped/llm-client/go`. For the boundary between
`agent-loops` and `llm-client`, see [Design](../design.md).

## Placement of new code

| Location | Content |
| --- | --- |
| Root package (`*.go`) | Loop, router, guards, prompts, typed tools, maker-checker orchestration and the port interfaces |
| Subpackages of the root module | Implementations of ports, verifiers, tools, plugin hosts and host-side helpers, without third-party modules |
| `adapters/<name>/` | Code that imports a third-party module, with its own `go.mod` |
| `examples/` | Host programs that show the library offline |
| `deploy/` | Dockerfiles, IAM policies and instructions for [AWS](../../deploy/aws/README.md) and [Google Cloud](../../deploy/gcp/README.md) |

Subpackages import the root package. The root package imports none of them.

## Dependency graph

```mermaid
flowchart LR
    subgraph Root["Root module"]
        Core["agentloops (*.go)"]
        Host["lifecycle, schedule, health"]
        Runtime["runtime/awslambda"]
        Store["store"]
        Verify["verify"]
        Tools["tools/workspace, tools/git, tools/http"]
        Plugin["plugin, plugin/mcp"]
    end
    subgraph Adapters["Adapter modules"]
        Stores["sqlite, s3, gcs"]
        Wasm["wasm"]
        Otel["otel"]
        GcpAuth["gcpauth"]
    end
    LLM["llm-client/go"]

    Host --> Core
    Runtime --> Core
    Store --> Core
    Verify --> Core
    Tools --> Core
    Plugin --> Core
    Core --> LLM

    Stores --> Core
    Wasm --> Plugin
    Wasm --> Core
    Otel --> Host
    Otel --> Core
    GcpAuth --> LLM
```

The packages `health`, `lifecycle`, `schedule`, `verify`, `plugin`, `plugin/mcp` and `tools/workspace` also import
`llm-client/go` directly, for its message and tool types.

## Root package files

| File | Responsibility |
| --- | --- |
| [doc.go](../../doc.go) | Package documentation |
| [types.go](../../types.go) | `StopReason` and `ExitCode`, sentinel errors, `Access`, `Budget`, `Usage`, `Artifact`, `Verdict`, `Fact`, `TraceEvent`, `RunRequest`, `RunResult` |
| [ports.go](../../ports.go) | Interfaces: `Tool`, `Verifier`, `StateStore`, `FactStore`, `KillSwitch`, `TraceSink`, `SpanStarter`, `TurnSelector`, `ContextCompactor`; also `StaticTurn` and `WrapTool` |
| [config.go](../../config.go) | `RouterConfig` and its strict JSON decoding (`ParseRouterConfig`), `Budget.Validate` |
| [prompt.go](../../prompt.go) | `Trusted` instructions, `Untrusted` context with SHA-256 framing, `Prompt.BuildMessages` |
| [registry.go](../../registry.go) | `NewTypedTool` with `WithStrict` and `WithDeferLoading`, `DomainError` |
| [guard.go](../../guard.go) | `BudgetTracker`, `StartGuard`, `CheckKillSwitch`, `FlushTrace`, `SharedRun` |
| [router.go](../../router.go) | `NewRouter`, `NewRouterFromProviders`, startup validation, dispatch, failover and the observer bridge |
| [loop.go](../../loop.go) | `RunLoop`: turns, tool calls, compaction and finalize turns |
| [maker_checker.go](../../maker_checker.go) | `RunVerified`: verifiers, revisions and the shared budget |

## Root module packages

| Package | Content | Guide |
| --- | --- | --- |
| [lifecycle](../../lifecycle) | `ClaimRun`, `CompleteRun`, `ReleaseRun`, `ApprovalCheckpoint`, `HashArtifact`, `CheckResume` | [Claims and approval checkpoints](../guide/claims-and-checkpoints.md) |
| [schedule](../../schedule) | `TurnSchedule`, a `TurnSelector` in JSON, and `LoopData` | [Running a loop](../guide/loops.md) |
| [health](../../health) | `ReconcileRouter`: compares the router's catalog with the model lists of the providers | [Router and profiles](../guide/router.md) |
| [store](../../store) | In-memory stores, `FSStateStore`, `JSONLFactStore`, `JSONLTraceSink`, `FileKillSwitch` | [State stores and traces](../guide/stores.md) |
| [verify](../../verify) | `FactVerifier`, `CitationPolicyVerifier`, `DecisionVerifier`, `Checker`, `Chain` | [Maker-checker verification](../guide/maker-checker.md) |
| [tools/workspace](../../tools/workspace) | File tools confined with `os.Root`, `read_media`, allowlisted `run_command` | [Built-in tools](../guide/tools.md) |
| [tools/git](../../tools/git) | `CreateWorktree` and `RemoveWorktree` for the host; `git_status`, `git_diff` and `git_log` tools | [Built-in tools](../guide/tools.md) |
| [tools/http](../../tools/http) | `http_fetch` with SSRF protection (package name `httptool`) | [Built-in tools](../guide/tools.md) |
| [plugin](../../plugin) | Plugin wire protocol and stdio subprocess host for tools and verifiers | [Plugins: stdio, MCP, and WASM](../guide/plugins.md) |
| [plugin/mcp](../../plugin/mcp) | MCP client over stdio | [Plugins: stdio, MCP, and WASM](../guide/plugins.md) |
| [runtime/awslambda](../../runtime/awslambda) | AWS Lambda custom runtime, `WithSignalInterrupt` for `SIGTERM` | [AWS deployment](../../deploy/aws/README.md) |

## Adapter modules

| Module | Third-party dependency | Content |
| --- | --- | --- |
| [adapters/sqlite](../../adapters/sqlite) | `modernc.org/sqlite` | `StateStore`, `FactStore`, `TraceSink`, `KillSwitch` |
| [adapters/s3](../../adapters/s3/README.md) | `aws-sdk-go-v2` | The same four ports on AWS S3 and Cloudflare R2 |
| [adapters/gcs](../../adapters/gcs/README.md) | `cloud.google.com/go/storage` | The same four ports on Google Cloud Storage |
| [adapters/gcpauth](../../adapters/gcpauth/README.md) | `golang.org/x/oauth2` | Vertex AI provider with OAuth2 token rotation, `ValidateTokenTTL` |
| [adapters/otel](../../adapters/otel/README.md) | `go.opentelemetry.io/otel` | `SpanStarter`, metrics and trace context propagation |
| [adapters/wasm](../../adapters/wasm) | `github.com/tetratelabs/wazero` | WASI Preview 1 runtime for tool and verifier plugins |

All adapters are pure Go: their tests also pass with `CGO_ENABLED=0`. Except for `gcpauth`, which imports only
`llm-client/go`, each `go.mod` contains `replace github.com/descoped/agent-loops => ../..`. Inside the repository, an
adapter therefore builds against the working tree. Go ignores the directive in programs that import the adapter.

`adapters/s3` and `adapters/gcs` implement the same ports with the same failure rules. A fix in one applies to the other
unless the storage API differs.

## Invariants

| Invariant | Enforced in | Guide |
| --- | --- | --- |
| The root module depends only on `llm-client/go` | `just deps-check`, CI | [Contributing](./contributing.md#enforced-limits) |
| At most 2,200 lines of code in the root package, without tests | `just loc`, CI | [Contributing](./contributing.md#enforced-limits) |
| JSON configuration with unknown fields is rejected | [config.go](../../config.go), [schedule/schedule.go](../../schedule/schedule.go) | [Router and profiles](../guide/router.md) |
| Every role and fallback resolves at startup | [router.go](../../router.go) (`validateStartup`) | [Router and profiles](../guide/router.md) |
| Failover only on retryable errors, and across provider kinds only on turn 0 | [router.go](../../router.go) (`failoverKind`, `dispatchCandidates`) | [Router and profiles](../guide/router.md) |
| Append-only conversations with one provider kind | [loop.go](../../loop.go) (`RunLoop`), [router.go](../../router.go) (`resolveCandidates`) | [Running a loop](../guide/loops.md) |
| One budget per run, with a reserve for the checker | [guard.go](../../guard.go) (`BudgetTracker`), [maker_checker.go](../../maker_checker.go) | [Guards, budgets, and kill switches](../guide/guards-and-budgets.md) |
| A kill switch error stops the run | [guard.go](../../guard.go) (`CheckKillSwitch`, `StartGuard`) | [Guards, budgets, and kill switches](../guide/guards-and-budgets.md) |
| Oversized media is rejected, never truncated | [loop.go](../../loop.go) (`enforceToolMedia`, `checkPromptMedia`) | [Guards, budgets, and kill switches](../guide/guards-and-budgets.md) |
| By default, the checker uses a different model from every authoring role | [router.go](../../router.go) (`validateStartup`), [loop.go](../../loop.go) | [Maker-checker verification](../guide/maker-checker.md) |
| Checker tools are read-only | [verify/checker.go](../../verify/checker.go), [loop.go](../../loop.go) for provider tools | [Maker-checker verification](../guide/maker-checker.md) |
| A failed verdict is never overridden by a later verifier | [maker_checker.go](../../maker_checker.go), [verify/chain.go](../../verify/chain.go) | [Maker-checker verification](../guide/maker-checker.md) |
| Prompt instructions are trusted text; context is framed as untrusted | [prompt.go](../../prompt.go) | [Prompts and tool access](../guide/prompts-and-access.md) |
| Untrusted input, write or exec, and egress are not combined without `AcceptUntrustedExec` | [loop.go](../../loop.go) (`checkUntrustedExec`) | [Prompts and tool access](../guide/prompts-and-access.md) |
| The host assigns the access flags of plugins and MCP tools | [plugin/stdio.go](../../plugin/stdio.go), [plugin/mcp/client.go](../../plugin/mcp/client.go), [adapters/wasm/runtime.go](../../adapters/wasm/runtime.go) | [Plugins: stdio, MCP, and WASM](../guide/plugins.md) |
| `http_fetch` cannot connect to non-public addresses | [tools/http/fetch.go](../../tools/http/fetch.go) | [Built-in tools](../guide/tools.md) |
| One run per idempotency key; no resume after drift | [lifecycle/claim.go](../../lifecycle/claim.go), [lifecycle/checkpoint.go](../../lifecycle/checkpoint.go) | [Claims and approval checkpoints](../guide/claims-and-checkpoints.md) |
| Switches over closed types list every case | `exhaustive` in [.golangci.yml](../../.golangci.yml) | [Contributing](./contributing.md#linter-configuration) |

## Next steps

- [Contributing and quality gates](./contributing.md): local commands and CI checks.
