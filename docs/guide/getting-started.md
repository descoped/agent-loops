---
title: "Getting started"
description: "Install agent-loops, run a bounded loop and the first example offline, and connect a loop to a provider."
order: 1
section: "Basics"
---

# Getting started

`agent-loops` is a Go library for bounded LLM agent loops. The root module depends only on
`github.com/descoped/llm-client/go`, which handles provider transport and credentials, and on the Go standard library.
See [Execution model](../execution-model.md) for the layers.

## Prerequisites

- Go 1.26 or later.
- For live calls only: an API key of a provider that `llm-client` supports, or a local OpenAI-compatible server such as
  Ollama. The examples run offline without a key.

## Installation

Add the root module to a Go module:

```bash
go get github.com/descoped/agent-loops@latest
```

Adapters with third-party dependencies are separate Go modules. Add only the ones the program imports:

```bash
go get github.com/descoped/agent-loops/adapters/<name>@latest
```

| Adapter | Provides |
| --- | --- |
| `sqlite` | State store, fact store, trace sink and kill switch in SQLite |
| `s3` | State store, fact store, trace sink and kill switch in AWS S3 or Cloudflare R2 |
| `gcs` | State store, fact store, trace sink and kill switch in Google Cloud Storage |
| `gcpauth` | OAuth2 token rotation for Vertex AI |
| `otel` | OpenTelemetry spans and metrics |
| `wasm` | WebAssembly (WASI Preview 1) runtime for tool and verifier plugins |

## Minimal offline program

This program runs one loop against a local HTTP server with a fixed response. It needs no key and no network access.

```go
package main

import (
    "context"
    "fmt"
    "net/http"
    "net/http/httptest"
    "os"

    agentloops "github.com/descoped/agent-loops"
    llmclient "github.com/descoped/llm-client/go"
)

func main() {
    os.Exit(run())
}

func run() int {
    // A local stand-in for an OpenAI-compatible server with one fixed response.
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        w.Header().Set("Content-Type", "application/json")
        fmt.Fprint(w, `{"id": "1", "model": "demo", "choices": [{"index": 0, "finish_reason": "stop",
            "message": {"role": "assistant", "content": "Hello from a bounded loop."}}],
            "usage": {"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18}}`)
    }))
    defer srv.Close()

    provider, err := llmclient.OpenAICompatible(srv.URL, "")
    if err != nil {
        fmt.Fprintln(os.Stderr, "provider:", err)
        return 1
    }
    defer func() { _ = provider.Close() }()

    res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
        Name:           "hello",
        SingleProvider: provider,
        TurnSelector:   agentloops.StaticTurn("demo", 256),
        Budget:         agentloops.Budget{MaxTurns: 2, MaxTotalTokens: 2000},
    }, agentloops.RunRequest{
        RunID: "hello-1",
        Prompt: agentloops.Prompt{
            Instructions: agentloops.TrustedString("Answer in one sentence."),
            Task:         "Say hello.",
        },
    })
    if res.Err != nil {
        fmt.Fprintln(os.Stderr, "run:", res.Err)
    }
    fmt.Printf("stop=%s turns=%d tokens=%d\n%s\n",
        res.StopReason, res.Usage.Turns, res.Usage.TotalTokens(), res.Artifact.Content)
    return res.StopReason.ExitCode()
}
```

```console
$ go run .
stop=completed turns=1 tokens=18
Hello from a bounded loop.
```

For a real model, replace `srv.URL` with the base URL of an OpenAI-compatible server, or `OpenAICompatible` with
`llmclient.Anthropic(key)`, `llmclient.OpenAI(key)` or `llmclient.Gemini(key)`, and set the model ID in `StaticTurn`.

## First example

[examples/morning_brief](../../examples/morning_brief/main.go) selects five Hacker News stories for a list of interests.
Without flags it reads sample stories and replays recorded responses from a [cassette](../glossary.md#cassette). Clone
the repository and run it from the root:

```console
$ git clone https://github.com/descoped/agent-loops
$ cd agent-loops
$ go run ./examples/morning_brief
Morning brief, 2026-12-24

1. A tour of the new Go garbage collector
   You follow Go, and this looks at how its garbage collector works.
   https://go.example.com/gc-tour

...

5. A debugger that runs backwards
   A developer tool that takes a different approach to debugging.
   https://tools.example.org/backwards

completed (model calls: 4, revisions: 1, tokens: 2880)
```

The first recorded response contains a story ID that is not on the front page. A [verifier](../glossary.md#verifier) in
Go code rejects it, and `RunVerified` starts one [revision](../glossary.md#revision). [Examples](./examples.md) covers
this example and the other three, with their flags.

## Loop with a router and a tool

This program configures one provider [profile](../glossary.md#profile) and one [role](../glossary.md#role), registers a
read-only typed tool, and sets a [budget](../glossary.md#budget) and a file [kill switch](../glossary.md#kill-switch).
It calls the Anthropic API and needs `ANTHROPIC_API_KEY`.

```go
package main

import (
    "context"
    "fmt"
    "os"
    "time"

    agentloops "github.com/descoped/agent-loops"
    "github.com/descoped/agent-loops/store"
    llmclient "github.com/descoped/llm-client/go"
)

const routerJSON = `{
  "profiles": [
    {"id": "anthropic", "kind": "anthropic"}
  ],
  "catalog": [
    {
      "provider": "anthropic",
      "id": "claude-haiku-5-5",
      "aliases": ["maker-model"],
      "context_window": 1000000,
      "max_output": 128000,
      "capabilities": ["tool_use", "structured_outputs"]
    }
  ],
  "roles": {
    "maker": {
      "target": "maker-model",
      "max_tokens": 1024,
      "require_tool_use": true
    }
  }
}`

type lookupInput struct {
    Service string `json:"service"`
}

type lookupOutput struct {
    Version string `json:"version"`
}

func main() {
    os.Exit(run())
}

func run() int {
    cfg, err := agentloops.ParseRouterConfig([]byte(routerJSON))
    if err != nil {
        fmt.Fprintln(os.Stderr, "router config:", err)
        return 1
    }
    cred, err := llmclient.NewAPIKeyCredential(os.Getenv("ANTHROPIC_API_KEY"))
    if err != nil {
        fmt.Fprintln(os.Stderr, "credential:", err)
        return 1
    }

    traceSink := store.NewMemoryTraceSink()
    router, err := agentloops.NewRouter(
        cfg,
        map[string]*llmclient.ProviderCredential{"anthropic": cred},
        traceSink,
        "run-1",
    )
    if err != nil {
        _ = cred.Close()
        fmt.Fprintln(os.Stderr, "router:", err)
        return 1
    }
    defer func() { _ = router.Close() }()

    lookupTool := agentloops.NewTypedTool(
        "lookup_version",
        "Look up the deployed version of a service.",
        map[string]any{
            "type":                 "object",
            "additionalProperties": false,
            "required":             []string{"service"},
            "properties": map[string]any{
                "service": map[string]any{"type": "string"},
            },
        },
        0, // read-only, trusted input
        func(_ context.Context, in lookupInput) (lookupOutput, error) {
            if in.Service == "billing" {
                return lookupOutput{Version: "1.4.2"}, nil
            }
            return lookupOutput{}, agentloops.DomainError("unknown service")
        },
    )

    res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
        Name:         "version-report",
        Router:       router,
        TurnSelector: agentloops.StaticTurn("maker", 1024),
        Tools:        []agentloops.Tool{lookupTool},
        Budget: agentloops.Budget{
            MaxTurns:       6,
            MaxTotalTokens: 16000,
            MaxWallClock:   agentloops.Duration(30 * time.Second),
        },
        KillSwitch: store.NewFileKillSwitch("./KILL"),
        TraceSink:  traceSink,
    }, agentloops.RunRequest{
        RunID: "run-1",
        Prompt: agentloops.Prompt{
            Instructions: agentloops.TrustedString("Answer concisely. Use lookup_version."),
            Task:         "Which version of billing is deployed?",
        },
    })
    if res.Err != nil {
        fmt.Fprintln(os.Stderr, "run:", res.Err)
    }
    fmt.Printf("stop=%s turns=%d tokens=%d\n",
        res.StopReason, res.Usage.Turns, res.Usage.TotalTokens())
    if res.StopReason == agentloops.StopCompleted {
        fmt.Println(res.Artifact.Content)
    }
    return res.StopReason.ExitCode()
}
```

- `ParseRouterConfig` rejects unknown JSON fields. `NewRouter` resolves every role and fallback before the first
  request.
- `router.Close` closes every provider and wipes the credentials it owns. If `NewRouter` fails, it closes the providers
  it created, and the caller closes `cred`.
- `agentloops.TrustedString` marks host text as trusted. `Prompt.Instructions`, the system message, accepts only
  trusted text.
- `agentloops.DomainError` returns an expected error to the LLM as a tool result with `IsError: true`, and the run
  continues.
- A `KILL` file in the working directory stops the run with `kill_switched`.
- `StopReason.ExitCode` maps each [stop reason](../glossary.md#stop-reason) to a process exit code. See
  [Stop reasons and exit codes](./loops.md#stop-reasons-and-exit-codes).

## Next steps

- [Examples](./examples.md): the four example programs, their flags and their output.
- [Tutorial](./tutorial.md): a code-fixing agent with a separate checker, step by step.
- [Router and profiles](./router.md): profiles, aliases and fallbacks.
- [Running a loop](./loops.md): turn selection, finalize turns and compaction.
- [Guards, budgets, and kill switches](./guards-and-budgets.md): limits of a run.
- [Maker-checker verification](./maker-checker.md): verifiers and revisions.
