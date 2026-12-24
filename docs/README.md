---
title: "Documentation"
description: "Index of the agent-loops documentation: concepts, guides for library users, and contributor documentation."
order: 0
---

# Documentation

`agent-loops` is a Go library for bounded LLM agent loops. It runs a model with tools under hard limits, verifies the
result, and records what happened. It is built on [`llm-client`](https://github.com/descoped/llm-client), which handles
provider APIs, credentials, streaming and retries.

## Concepts

| Page | Content |
|---|---|
| [Execution model](execution-model.md) | Layers, execution of a run, verification and limits |
| [Design](design.md) | Design principles, dependencies and responsibilities of the library |
| [Glossary](glossary.md) | Definitions of the terms in this documentation |

## Basics

| Page | Content |
|---|---|
| [Getting started](guide/getting-started.md) | Installation, a first loop offline, and a loop with a provider |
| [Examples](guide/examples.md) | The example programs, with commands and output |
| [Tutorial: build a verified code-fixing agent](guide/tutorial.md) | A maker and a checker in an isolated git worktree |
| [Router and profiles](guide/router.md) | Profiles, model catalog, roles and fallbacks |
| [Running a loop](guide/loops.md) | `RunLoop`, turn selection, finalize turn, compaction and stop reasons |
| [Streaming output](guide/streaming.md) | `OnChunk` and failover before the first chunk |

## Safety and verification

| Page | Content |
|---|---|
| [Guards, budgets, and kill switches](guide/guards-and-budgets.md) | Limits on turns, tokens, tools, media and time |
| [Prompts and tool access](guide/prompts-and-access.md) | Trusted instructions, untrusted content and access flags |
| [Maker-checker verification](guide/maker-checker.md) | Verifiers, LLM checker and revisions |
| [Claims and approval checkpoints](guide/claims-and-checkpoints.md) | Idempotent runs and human approval |

## Stores, tools and plugins

| Page | Content |
|---|---|
| [State stores and traces](guide/stores.md) | Memory, files, SQLite, S3 and Google Cloud Storage |
| [Built-in tools](guide/tools.md) | Workspace, git and HTTP tools, and typed tools |
| [Plugins: stdio, MCP, and WASM](guide/plugins.md) | Tools and verifiers outside the process |

## Testing and operations

| Page | Content |
|---|---|
| [Testing and cassettes](guide/testing-and-cassettes.md) | Offline tests with recorded responses |
| [Observability](guide/observability.md) | OpenTelemetry spans and metrics |
| [Deployment](guide/deployment.md) | AWS Lambda, Fargate and Cloud Run jobs |

## Contributing

| Page | Content |
|---|---|
| [Architecture and module layout](developer/architecture.md) | Modules, packages and dependency rules |
| [Contributing and quality gates](developer/contributing.md) | `just` recipes, checks and CI |
