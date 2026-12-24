---
title: "Testing and cassettes"
description: "Run deterministic offline tests with replay cassettes, scripted providers, and in-memory stores."
order: 13
section: "Testing"
---

# Testing and cassettes

Tests replay recorded LLM responses from [cassettes](../glossary.md#cassette) of `descoped/llm-client`. They run the
same `Router`, `RunLoop` and `RunVerified` code as production, without network access or API keys.

## Test building blocks

| Building block | Purpose |
| --- | --- |
| `llmclient.NewReplayProvider` + `NewRouterFromProviders` | Replay recorded responses through the `Router`. |
| `llmclient.NewRecordingProvider` | Record the responses of a live or scripted provider as a cassette. |
| Scripted `llmclient.Provider` | Return fixed responses and errors, for example to test failover. |
| `store.NewMemory*` | In-memory `StateStore`, `FactStore`, `TraceSink`, and fault-injectable `KillSwitch`. |
| `httptool` / `wasip1` test helpers | Test `http_fetch` against local `httptest` servers and compile WASI plugins during the test. |

## Replaying cassettes with NewRouterFromProviders

`agentloops.NewRouterFromProviders` constructs a `Router` over existing `llmclient.Provider` values and runs the same
[startup validation](./router.md#startup-validation) as `NewRouter`:

```go
raw, err := fs.ReadFile(embeddedFS, "cassettes/anthropic.json")
if err != nil {
    return err
}
var cas llmclient.LlmCassette
if err := json.Unmarshal(raw, &cas); err != nil {
    return err
}
anthReplay := llmclient.NewReplayProvider(
    llmclient.ProviderKindAnthropic,
    cas,
)

router, err := agentloops.NewRouterFromProviders(
    routerCfg,
    map[string]llmclient.Provider{
        "anthropic": anthReplay,
        "openai":    oaiReplay,
    },
    traceSink,
    runID,
)
```

For a loop without a router, set `LoopConfig.SingleProvider` to the replay provider.

Each cassette entry contains a `request_digest` and the recorded `LlmResponse`. The digest is the SHA-256 of the
canonical JSON (RFC 8785) of the whole request. A request without a matching entry fails with
`cassette miss for request digest <digest>`, and the run stops with `StopError`. Each entry is used once; identical
requests replay in recorded order.

Limitations of replay:

- `ReplayProvider` does not stream. Set `stream` to `false` on the roles of a replay test, also when the cassette lists
  the `streaming` capability.
- A cassette contains no failed calls and no decisions. Use a scripted provider for errors, and a stub
  `llmclient.Decider` for `verify.DecisionVerifier`.
- `NewRouterFromProviders` attaches no observer, so the trace contains no `llm_attempt` or `llm_call` events.

## Recording cassettes

Wrap a live or scripted `llmclient.Provider` with `llmclient.NewRecordingProvider` and write the result of
`IntoCassette(scenario)` as JSON:

```go
rec := llmclient.NewRecordingProvider(innerProvider)
// Run loop or RunVerified against rec...
cas := rec.IntoCassette("fact-checked-digest-anthropic")
raw, err := json.MarshalIndent(cas, "", "  ")
```

The recorder stores only successful non-streaming calls. A cassette contains the full responses, so review it for
personal or confidential data before you commit it.

Record again after any change to the request: prompts, tool names or schemas, tool output, model IDs, or `max_tokens`. A
budget change can also change `max_tokens`, because `RunLoop` clamps it to the remaining budget.

## Scripted providers

A provider for tests embeds `llmclient.NoCalls` and implements `Provider` and `Chat`. This one returns fixed results in
order:

```go
type scriptedProvider struct {
    llmclient.NoCalls
    kind    llmclient.ProviderKind
    results []func() (*llmclient.LlmResponse, error)
}

func (p *scriptedProvider) Name() string                         { return "scripted" }
func (p *scriptedProvider) Kind() llmclient.ProviderKind         { return p.kind }
func (p *scriptedProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeUnspecified }
func (p *scriptedProvider) Chat() (llmclient.Chat, bool)         { return p, true }
func (p *scriptedProvider) MinOutputTokens() uint32              { return 1 }
func (p *scriptedProvider) Close() error                         { return nil }
func (p *scriptedProvider) Capabilities() llmclient.ChatCapabilitySet {
    return llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
}
func (p *scriptedProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) { return nil, nil }
func (p *scriptedProvider) DispatchStream(
    context.Context, llmclient.LlmRequest,
) (*llmclient.ChunkStream, error) {
    return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *scriptedProvider) Dispatch(context.Context, llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
    if len(p.results) == 0 {
        return nil, llmclient.NewInternalError("no scripted result left")
    }
    next := p.results[0]
    p.results = p.results[1:]
    return next()
}
```

To test failover, return a retryable error from the primary provider, such as
`llmclient.NewTransientError(503, "overloaded")`, and assert the `TraceRouteFallback` event in the trace sink.

## Non-deterministic tool output

The request of the next turn contains the tool output. Timestamps, random paths or elapsed times in it change the digest
and break the replay.

Normalize such output with a tool wrapper, for example with `agentloops.WrapTool`:

```go
var elapsed = regexp.MustCompile(`[0-9]+\.[0-9]+s`)

func withoutTimings(tool agentloops.Tool) agentloops.Tool {
    return agentloops.WrapTool(tool, func(
        ctx context.Context,
        input json.RawMessage,
        next func(context.Context, json.RawMessage) (agentloops.ToolOutput, error),
    ) (agentloops.ToolOutput, error) {
        out, err := next(ctx, input)
        out.Content = elapsed.ReplaceAllString(out.Content, "0.000s")
        return out, err
    })
}
```

[examples/local_code_maintenance/main.go](../../examples/local_code_maintenance/main.go) wraps `run_command` in this way
(`normalizingCommandTool`): it runs the real `go test` in a temporary git worktree and replaces the elapsed times.

## In-memory stores and test helpers

- **Stores and traces:** `store.NewMemoryStateStore()`, `store.NewMemoryFactStore()`, and `store.NewMemoryTraceSink()`
  (inspect emitted events with `sink.Events()` and verify closure with `sink.Closed()`).
- **Kill switch:** `store.NewMemoryKillSwitch()` has `Set(true, "reason")` to halt a run and `SetError(err)` to simulate
  a failed check, which also halts the run.
- **HTTP fetch:** pass `httptool.WithAllowHTTPForTesting(true)` and `httptool.WithAllowLoopbackForTesting(true)`
  to test `http_fetch` against local `net/http/httptest` servers while keeping private RFC 1918 and link-local ranges
  blocked.
- **WASM plugins:** compile Go WASI test plugins into a temporary directory with
  `GOOS=wasip1 GOARCH=wasm GOWORK=off go build` and share a `wazero.NewCompilationCache()` across tests, as in
  [adapters/wasm/wasm_test.go](../../adapters/wasm/wasm_test.go).

## Example test suites

The examples run and test complete hosts offline. For walkthroughs, see [Getting started](./getting-started.md) and
the [Tutorial](./tutorial.md).

| Example | LLM responses | Tested behaviour |
| --- | --- | --- |
| [morning_brief](../../examples/morning_brief/main.go) | Cassette | Custom verifier, one revision, one saved result per day and set of interests. |
| [fact_checked_digest](../../examples/fact_checked_digest/main.go) | Cassettes | `ClaimRun` short-circuit, `FactVerifier` and cross-vendor `Checker`, fresh revision, `ApprovalCheckpoint` and `CheckResume` (valid, expired, drifted, tampered). |
| [local_code_maintenance](../../examples/local_code_maintenance/main.go) | Cassettes | Git worktree, `edit_file` and allowlisted `go test`, read-only git `Checker`, checkpoint resume, JSONL trace. |
| [aws_worker](../../examples/aws_worker/main.go) | Scripted provider | Reusable `Router`, claims, interruption, Lambda and one-shot modes. |

Run the tests of all examples:

```console
$ go test -race -count=1 ./examples/...
```

The cassettes of the examples are recorded from scripted providers in their tests, without a live call. After a change
to the requests of an example, record its cassettes again and rerun the tests without the variable:

```console
$ RECORD_CASSETTES=1 go test -count=1 -run EndToEndOffline ./examples/fact_checked_digest
```

`local_code_maintenance` also runs against the live streaming APIs. It sets `GOPROXY=off` unless the variable is set:

```console
$ ANTHROPIC_API_KEY=... OPENAI_API_KEY=... go run ./examples/local_code_maintenance --live
```

## Next steps

- Inspect the codebase layout in [Architecture and module layout](../developer/architecture.md).
- Run the full verification suite described in [Contributing and quality gates](../developer/contributing.md).
