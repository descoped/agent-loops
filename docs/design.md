---
title: "Design"
description: "Design principles of agent-loops: dependencies, interfaces, fail-closed defaults, and responsibilities."
order: 2
---

# Design

`agent-loops` executes bounded agent runs. The design has three goals: predictable orchestration, offline tests, and no
dependency on a cloud provider.

## Dependencies

The root module depends on `github.com/descoped/llm-client/go` and the Go standard library (`just deps-check`). The size
of the root package has a ceiling in CI (`just loc`), so that the runtime stays small enough to audit.

Integrations with third-party dependencies are separate Go modules under `adapters/`. All are pure Go and build with
`CGO_ENABLED=0`.

| Module | Integration |
|---|---|
| `adapters/gcpauth` | Google Cloud access tokens for Vertex AI |
| `adapters/gcs` | Stores on Google Cloud Storage |
| `adapters/otel` | OpenTelemetry spans and metrics |
| `adapters/s3` | Stores on Amazon S3 and Cloudflare R2 |
| `adapters/sqlite` | Stores in SQLite |
| `adapters/wasm` | WebAssembly plugins |

A program that does not import an adapter does not download its dependencies.

## Interfaces

The loop reaches its environment through the interfaces in [`ports.go`](../ports.go):

| Interface | Responsibility |
|---|---|
| `StateStore` | Load and save of versioned documents with compare-and-swap |
| `FactStore` | Query and append of facts |
| `KillSwitch` | External stop signal |
| `TraceSink` | Audit events of a run |
| `Tool` | A function that the model can call, with its access flags |
| `Verifier` | Verification of an artifact |
| `TurnSelector` | Role or model per turn |
| `ContextCompactor` | Reduction of the conversation history |
| `SpanStarter` | Tracing spans |

The same loop code runs with files on a laptop, with memory stores and [cassettes](glossary.md#cassette) in tests, and
with S3 or Google Cloud Storage in production.

## Model access

`llm-client` is the only transport to a model. It implements the provider APIs, authentication, streaming, timeouts and
retries of rate-limited requests. `Router` adds the rules above it:

- Profiles, credentials, model aliases and capabilities are validated at startup. An ambiguous or incomplete
  configuration fails before the first request.
- A conversation stays with one provider kind after the first turn, because reasoning signatures and thinking blocks are
  not portable between providers.
- `Router.Close` closes the providers, which erases their credentials from memory.

## Fail-closed defaults

The library enforces these rules in code, independent of the prompt:

- **Instructions and content are separate types.** Only `Trusted` text reaches the system message. Files, web pages and
  verifier findings are `Untrusted` and framed as data. See [Prompts and tool access](guide/prompts-and-access.md).
- **Tools declare their access.** A run is refused at startup when its tools combine untrusted input, write or exec
  access, and network access, unless `AcceptUntrustedExec` is set.
- **The checker is independent.** Maker and checker must use different models by default, and the LLM checker accepts
  only read-only tools. See [Maker-checker verification](guide/maker-checker.md).
- **JSON decoding is strict.** Configuration, tool input and verdicts with unknown fields or trailing data are rejected.
- **An unreadable kill switch stops the run.** See [Guards, budgets, and kill switches](guide/guards-and-budgets.md).

## Responsibilities of the program

These concerns belong to the program that imports the library:

- **Triggers, queues and user interfaces.** A run is a function call. The library has no daemon, queue or control plane.
- **Workflows.** A pipeline of several loops is ordinary Go code. The library has no workflow language.
- **Credentials.** The program loads the secrets and passes them to `NewRouter`.
- **Side effects.** The program commits, publishes or deploys the artifact, after approval when required.
- **Sandboxing.** The workspace tools confine paths to one directory and start commands with a reduced
  environment. They are not an operating system sandbox. Run untrusted code in a container or a virtual machine.

## Next steps

- [Execution model](execution-model.md): layers and execution of a run.
- [Architecture and module layout](developer/architecture.md): packages of the repository.
