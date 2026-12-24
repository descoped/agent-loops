---
title: "Agent Loops: bounded LLM agent loops in Go"
description: >-
  Go library for LLM agent loops with budgets, kill switches, independent verification, idempotent runs and
  confined tools. Runs locally, on AWS Lambda and in containers.
eyebrow: "Go library · Apache 2.0"
headline: "Bounded LLM agent loops in Go"
subline: >-
  Run a model with tools under limits on turns, tokens and time. Verify the result in code or with a second model
  before your program uses it.
primary-label: "Get started"
primary-href: "/docs/guide/getting-started/"
secondary-label: "View on GitHub"
secondary-href: "https://github.com/descoped/agent-loops"
---

## Example: a daily news brief

`examples/morning_brief` selects five Hacker News stories for a list of interests and explains each choice. A verifier
in Go checks the selection against the front page. A draft with errors starts a revision.

The offline mode replays recorded responses and needs no API key. With `--live`, it reads the current front page and
calls Anthropic, OpenAI, Gemini or a local Ollama model.

[Examples](/docs/guide/examples/)

```console
$ go run ./examples/morning_brief
Morning brief, 2026-12-24

1. A tour of the new Go garbage collector
   You follow Go, and this looks at how its
   garbage collector works.
   https://go.example.com/gc-tour
...
completed (model calls: 4, revisions: 1, tokens: 2880)
```

## Loop execution

`RunLoop` sends the prompt to a model, executes the requested tools and appends their results to the conversation. It
repeats until the model finishes or a limit ends the run.

- **Structured output:** a JSON Schema adds a [finalize turn](/docs/glossary/#finalize-turn), which returns the result as
  JSON.
- **Model routing:** a [role](/docs/glossary/#role) maps to a model with fallbacks. Configuration errors are reported at
  startup.
- **Tracing:** every turn, tool call, fallback and stop is an event in the [trace sink](/docs/glossary/#trace-sink).

[Running a loop](/docs/guide/loops/)

## Verification

`RunVerified` separates the model that writes, the maker, from the verification of its draft. Verifiers in Go check
facts and citations without a model call. An LLM checker uses a different model and read-only tools.

A rejected draft starts a [revision](/docs/glossary/#revision): a new conversation that contains the findings. A verified
result can require human approval before your program commits or publishes it.

[Maker-checker verification](/docs/guide/maker-checker/)

## Budgets and kill switch

A [budget](/docs/glossary/#budget) limits turns, tokens, wall-clock time, tool calls, tool output, web searches and media.
The limits are checked before every model and tool call. Tokens and turns can be reserved for the checker.

A [kill switch](/docs/glossary/#kill-switch) stops a run from outside, and cancels a call in progress. A kill switch
that cannot be read also stops the run.

[Guards, budgets, and kill switches](/docs/guide/guards-and-budgets/)

## Unattended runs

Loops that start from a schedule or an event need a defined result, protection against duplicate events, and a boundary
for external content.

### Stop reasons

Every run ends with one of ten [stop reasons](/docs/glossary/#stop-reason), such as `completed`, `needs_approval`,
`max_tokens` or `interrupted`. Each has a process exit code for schedulers and CI.

[Stop reasons and exit codes](/docs/guide/loops/#stop-reasons-and-exit-codes)

### Idempotent runs

A [claim](/docs/glossary/#claim) on a key prevents a second run for the same event. A completed key stays completed. An
interrupted run releases its key, and a retry starts immediately.

[Claims and approval checkpoints](/docs/guide/claims-and-checkpoints/)

### Untrusted content

Instructions and content are separate types. Files and web pages in the prompt are framed as data. A run with an unsafe
combination of tools is refused.

[Prompts and tool access](/docs/guide/prompts-and-access/)

## Tools and plugins

Every tool declares its [access](/docs/glossary/#access-flags): write, exec, network or untrusted input.

### Workspace and git

File tools confined to one directory, commands from an allowlist, and git worktrees for isolated changes.

[Built-in tools](/docs/guide/tools/)

### HTTP

`http_fetch` requires HTTPS, blocks private and loopback addresses, and limits the size of the response.

[Built-in tools](/docs/guide/tools/)

### Plugins

External tools over stdio or the Model Context Protocol (MCP), and WebAssembly modules without file or network access.

[Plugins](/docs/guide/plugins/)

## Deployment

A run is a Go function call and needs no server. The same loop runs in a CLI, a container or a serverless function.

### AWS Lambda

A custom runtime without the AWS SDK. It stops a run before the function timeout, so that the trace is saved and a retry
can start immediately.

[AWS Lambda](/docs/guide/deployment/#aws-lambda)

### Containers

Fargate and Cloud Run jobs, with `SIGTERM` handling and Dockerfiles. State and traces are stored in Amazon S3 or Google
Cloud Storage.

[Containers](/docs/guide/deployment/#containers)

### OpenTelemetry

Spans and metrics for runs, turns, tools and verifiers, and a Grafana dashboard. Prompts and tool output are not
recorded.

[Observability](/docs/guide/observability/)

## Modules

The root module depends on [`llm-client`](https://github.com/descoped/llm-client) and the Go standard library. Stores,
tools, verifiers and the kill switch are Go interfaces.

Integrations are separate modules: Amazon S3, Google Cloud Storage, SQLite, OpenTelemetry, Google Cloud
authentication and WebAssembly. A program downloads only the modules that it imports.

[Architecture and module layout](/docs/developer/architecture/)

## Installation

Go 1.26 or later is required. The API can change before version 1.0.

[Getting started](/docs/guide/getting-started/)

<!-- label: Library, and an adapter when needed -->
```sh
go get github.com/descoped/agent-loops@latest
go get github.com/descoped/agent-loops/adapters/s3@latest
```
