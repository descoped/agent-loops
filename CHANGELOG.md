# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.0] - 2026-12-28

### Added

- **A tool can end the run with its result.** `ToolOutput.Final` ends `RunLoop` with `StopCompleted` after the other tool
  calls of the turn, without another model call. The content of the result is the artifact. An error result is never
  final, and checker runs ignore the field.

### Changed

- **Long tool results keep their tail.** `run_command` and `RunLoop` kept only the head of a long output, so the error at
  the end of a build log was lost. Both now keep the head and the tail, with the full size between them. `run_command`
  also returns `stdout_bytes` and `stderr_bytes` for truncated streams.
- **`search_text` reports what it did not search:** text files over the size limit, and files and directories that cannot
  be read, are listed in `not_searched`.
- **`git_diff` reports untracked files:** an unstaged diff lists them in `untracked`.
- **`git_status` no longer takes `index.lock`,** so it cannot make a git command of the host fail.
- The descriptions of `search_text` and `git_diff` changed, so cassettes recorded with these tools must be recorded again.

### Security

- **`v0.1.0` is retracted.** Untrusted text could leave its `<untrusted>` frame in that version; `v0.1.1` fixed it. The
  `go` command no longer selects `v0.1.0` by default and warns programs that still require it.

## [0.1.1] - 2026-12-25

### Security

- **Untrusted content stays in its frame.** Untrusted text could end its own `<untrusted>` frame, so the text after it
  stood outside: with certain Unicode characters before a closing tag in `Content`, or with a closing tag in `Source`.
  The same characters could also cause a panic. All programs that pass external text as `Untrusted` or call
  `FormatUntrusted` should upgrade.

## [0.1.0] - 2026-12-24

The first release: a Go library for bounded agent loops, built on
[`descoped/llm-client`](https://github.com/descoped/llm-client). Documentation: https://al.descoped.io

### Added

- **Loops:** `RunLoop` runs a conversation with tools until the model finishes or a limit ends it. Every run ends with
  one of ten stop reasons, each with a process exit code. Optional: a finalize turn that returns JSON for a schema,
  streaming, compaction and a schedule of roles per turn.
- **Limits:** a `Budget` caps turns, tokens, wall-clock time, tool calls, tool output, web searches and media. A kill
  switch stops a run from outside; a kill switch that cannot be read also stops it.
- **Routing:** `Router` maps roles to models with fallbacks, and validates profiles, credentials and capabilities before
  the first request. `health` compares the model catalog with the provider's list of models.
- **Verification:** `RunVerified` runs a maker, verifies its draft and starts a revision with the findings. The verifiers
  in `verify` check facts and citations without a model, or use a second model with read-only tools.
- **Prompts and tool access:** instructions and external content are separate types. A run is refused when its tools
  combine untrusted input, write or exec access, and network access, unless the program accepts it.
- **Idempotency and approval:** `lifecycle` claims a key before a run, completes or releases it afterwards, and verifies an
  approval checkpoint before a run resumes.
- **Tools:** workspace files confined to one directory, commands from an allowlist, git worktrees and inspection, and HTTP
  with protection against server-side request forgery. Plugins run as a subprocess, as an MCP server or as WebAssembly.
- **Stores:** state, facts, traces and the kill switch in memory or on the filesystem.
- **AWS Lambda and containers:** `runtime/awslambda` is a custom runtime without the AWS SDK. It ends a run before the
  function's timeout, and `WithSignalInterrupt` does the same for `SIGTERM` in a container. `deploy/` has Dockerfiles,
  IAM policies and guides for AWS and Google Cloud.
- **Adapters,** each a separate Go module at the same version:
  - `adapters/s3` and `adapters/gcs`: stores on Amazon S3, Cloudflare R2 and Google Cloud Storage.
  - `adapters/sqlite`: stores in SQLite.
  - `adapters/otel`: OpenTelemetry spans and metrics, with a Grafana dashboard.
  - `adapters/gcpauth`: refresh of Google Cloud access tokens for Vertex AI.
  - `adapters/wasm`: the runtime for WebAssembly plugins.
- **Examples** that run offline from recorded responses: `morning_brief`, `fact_checked_digest` and
  `local_code_maintenance`.

### Installation

```sh
go get github.com/descoped/agent-loops@v0.1.0
go get github.com/descoped/agent-loops/adapters/s3@v0.1.0   # an adapter, when needed
```

Go 1.26 or later is required. The API can change before version 1.0.
