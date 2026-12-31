# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- **Go 1.27 in the container images:** the Dockerfiles for Lambda, Fargate and Cloud Run build with
  `golang:1.27-alpine`. The module still supports Go 1.26.

## [0.4.0] - 2026-12-30

### Security

- **Fixed a bypass of the `.git` write protection:** `write_file` and `edit_file` accepted other spellings of `.git`,
  such as a name with an invisible Unicode character on HFS+ or `GIT~1` on Windows. A model could change `.git/config`,
  which can make `git` run commands. Affects `v0.1.0` to `v0.3.0` on these file systems.
- **Fixed data exfiltration through media URLs of plugins:** a stdio or WASM plugin tool without `AccessEgress` could
  return media with a URL, which the model provider then requested. Such a result is now an error. Affects `v0.1.0` to
  `v0.3.0`. Assign `AccessEgress` to a plugin tool that returns URLs. The new function `plugin.CheckMediaAccess` makes
  this check; a program with its own plugin runtime should call it for every tool result.
- **Fixed gaps in the SSRF address filter of `http_fetch`:** it now blocks the Azure platform address `168.63.129.16`,
  IPv6 site-local addresses (`fec0::/10`), `3fff::/20` and `5f00::/16`. Affects `v0.1.0` to `v0.3.0`.
- **Fixed a secret in an error message:** `mcp.NewStdioClient` printed a malformed `WithExtraEnv` entry with its value.
  The error now has the index of the entry. Affects `v0.1.0` to `v0.3.0`.

## [0.3.0] - 2026-12-29

### Added

- **Prompt cache write telemetry:** the observer of `llm-client/otel/go` `v0.5.0`, which `adapters/otel` uses, reports
  the span attribute `gen_ai.usage.cache_write.input_tokens` and the counter
  `gen_ai.client.inference.usage.cache_write.input_tokens`, for providers that return the count.

### Changed

- **Updated `llm-client` to `v0.5.0`,** and its OpenTelemetry package in `adapters/otel`. A program that also uses
  `llm-client` directly gets this version. `llmclient.TokenUsage` can no longer be compared with `==` or be a map key.
- **Default `User-Agent` of `http_fetch`:** `DefaultUserAgent` in `tools/http` is now `agent-loops-http-fetch`, without a
  version. Before, it was `agent-loops-http-fetch/0.1` in every release. `WithUserAgent` sets another value.
- **Retraction message of `v0.1.0`:** the warning of the `go` command names the prompt injection vulnerability that
  `v0.1.1` fixed.

## [0.2.0] - 2026-12-28

### Added

- **Final tool results:** `ToolOutput.Final` ends `RunLoop` with `StopCompleted` after the other tool calls of the
  turn, without another model call. The content of the result is the artifact. Error results are never final, and
  checker runs ignore the field.

### Changed

- **Head and tail truncation for long tool output:** `run_command` and `RunLoop` truncate the middle of a long output
  and insert its full size there. Before, they removed the end, which often contains the error of a build log.
  `run_command` also returns `stdout_bytes` and `stderr_bytes` for truncated streams.
- **`search_text` lists skipped files in `not_searched`:** text files over the size limit, and files and directories
  that cannot be read.
- **`git_diff` lists untracked files in `untracked`** when the diff is unstaged.
- **`git_status` runs without `index.lock`.** Before, the lock could make a concurrent git command of the host fail.
- **Changed tool descriptions:** `search_text` and `git_diff` have new descriptions. Record cassettes that use these
  tools again.

### Security

- **Retracted `v0.1.0`** because of the prompt injection vulnerability fixed in `v0.1.1`. The `go` command does not
  select `v0.1.0` by default and prints a warning for programs that require it.

## [0.1.1] - 2026-12-25

### Security

- **Fixed a prompt injection vulnerability in `v0.1.0`:** untrusted text could close the `<untrusted>` delimiter, so
  the model received the text after it outside the delimiters. Two inputs caused it: certain Unicode characters before
  a closing tag in `Content`, and a closing tag in `Source`. The same Unicode characters could also cause a panic.
  Upgrade to `v0.1.1` or later if your program passes external text as `Untrusted` or calls `FormatUntrusted`.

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
