---
title: "Plugins: stdio, MCP, and WASM"
description: "External tools and verifiers as stdio subprocesses, MCP servers or sandboxed WASI Preview 1 modules."
order: 12
section: "Stores, tools & plugins"
---

# Plugins: stdio, MCP, and WASM

Plugins are tools and verifiers that run outside the host's Go code: as a subprocess, an MCP server or a WebAssembly
module. The host wraps each one as an `agentloops.Tool` or `agentloops.Verifier`.

## Plugin hosts

| Host | Package or module | Isolation and lifecycle | Supports |
| --- | --- | --- | --- |
| MCP client | `plugin/mcp` | One long-lived subprocess with a restricted environment | Tools |
| Stdio subprocess | `plugin` | One subprocess per call with a restricted environment | Tools and verifiers |
| WASM runtime | `adapters/wasm` (separate `go.mod`) | One sandboxed instance per call | Tools and verifiers |

For tools in Go, use `NewTypedTool`; see [Built-in tools](./tools.md).

The MCP and stdio hosts are not a sandbox: the subprocess has the file and network access of the host process. Use
`adapters/wasm`, a container or an OS sandbox for untrusted code.

The host assigns the [access flags](../glossary.md#access-flags) of every plugin. A plugin cannot declare its own.

## Stdio MCP client (`plugin/mcp`)

Package `github.com/descoped/agent-loops/plugin/mcp` ([plugin/mcp/client.go](../../plugin/mcp/client.go)) is a client
for Model Context Protocol servers over stdio (`ProtocolVersion = "2024-11-05"`). It supports tools, but not resources,
prompts, sampling or HTTP transports.

```go
client, err := mcp.NewStdioClient(
    ctx,
    "/usr/local/bin/my-mcp-server",
    mcp.WithArgs("--stdio"),
    mcp.WithRequestTimeout(30*time.Second),
    mcp.WithMaxMessageBytes(1024*1024),
)
if err != nil {
    return err
}
defer func() { _ = client.Close() }()

tools, err := client.Tools(ctx, map[string]agentloops.Access{
    "search_docs": agentloops.AccessUntrustedInput,
}, nil) // nil: other tools get DefaultToolAccess
```

| Option | Default | Effect |
| --- | --- | --- |
| `WithArgs(args...)` | None | Command-line arguments passed to the MCP server binary. |
| `WithWorkDir(dir)` | Process default | Working directory of the MCP server subprocess. |
| `WithEnvAllowlist(keys...)` | `PATH`, `TMPDIR`, `LANG`, `LC_ALL` | Additional host environment variables passed to the server. |
| `WithExtraEnv(kv...)` | None | `KEY=VALUE` entries. They override host variables of the same name. |
| `WithRequestTimeout(d)` | `30s` (`DefaultRequestTimeout`) | Timeout of each JSON-RPC request. |
| `WithMaxMessageBytes(n)` | `1 MiB` (`DefaultMaxMessageBytes`) | Maximum length of one JSON-RPC message in either direction. |
| `WithClientInfo(name, ver)` | `"agent-loops"`, `"0.3.0"` | `clientInfo` advertised in `initialize`. |

- **Access flags:** `accessByTool[name]`, or else `*defaultAccess` if it is not `nil`, or else `DefaultToolAccess` (all
  four flags). Server annotations such as `readOnlyHint` are ignored. A tool with `DefaultToolAccess` triggers the
  [startup check](./prompts-and-access.md) of `RunLoop` unless `AcceptUntrustedExec` is set.
- **Tool descriptions:** the names, descriptions and schemas of the server are sent to the model. Review them for an
  untrusted server.
- **Discovery:** `Tools` and `ListTools` follow pagination (up to 100 pages) and reject duplicate names and names that
  do not match `^[a-zA-Z0-9_-]{1,64}$`.
- **Recoverable errors:** invalid JSON arguments, JSON-RPC errors, request timeouts and results with `isError: true`
  become tool results with `IsError: true`.
- **Fatal errors:** an invalid or oversized message, or the exit of the server, ends the session. Every later call
  returns an error.
- **Concurrency:** a client sends one request at a time.
- **Stderr:** the stderr output of the server is discarded.
- **Shutdown:** `Close()` closes stdin, waits up to `250ms` for the server to exit and then kills it, on Unix with its
  process group. Cancelling the context of `NewStdioClient` after it has returned does not stop the server.

### MCP media

`image` blocks with the MIME type `image/png`, `image/jpeg`, `image/gif` or `image/webp` are forwarded as
`ToolOutput.Media`. `text` blocks are joined with newlines. Other blocks are added to the text as JSON with the fields
`type`, `text`, `data` and `mimeType`; other fields, such as an embedded resource, are lost. Media in a result with
`isError: true` is discarded.

A message that contains a base64 image often exceeds the default `WithMaxMessageBytes`, which ends the session. Raise it
together with the [media limits](./tools.md#media-limits) of the run.

## Stdio subprocess plugins (`plugin`)

Package `github.com/descoped/agent-loops/plugin` ([plugin/stdio.go](../../plugin/stdio.go)) starts one subprocess per
call, without a shell. The plugin implements the [JSON wire protocol](#json-wire-protocol).

```go
tool, err := plugin.NewStdioTool(
    ctx,
    "/usr/local/bin/my-tool",
    agentloops.AccessUntrustedInput,
    plugin.WithArgs("--mode=strict"),
    plugin.WithTimeout(15*time.Second),
    plugin.WithMaxOutputBytes(256*1024),
)
if err != nil {
    return err
}

verifier, err := plugin.NewStdioVerifier(
    ctx,
    "/usr/local/bin/my-verifier",
    plugin.WithTimeout(15*time.Second),
)
```

| Option | Default | Effect |
| --- | --- | --- |
| `WithArgs(args...)` | None | Arguments of the plugin binary. |
| `WithWorkDir(dir)` | Process default | Working directory for the subprocess. |
| `WithTimeout(d)` | `30s` (`DefaultStdioTimeout`) | Timeout of each call. |
| `WithMaxOutputBytes(n)` | `256 KiB` (`DefaultStdioMaxOutputBytes`) | Maximum stdout. More output kills the plugin, and the call fails. Also the limit for captured stderr. |
| `WithEnvAllowlist(keys...)` | `PATH`, `TMPDIR`, `LANG`, `LC_ALL` | Additional host environment variables passed to the subprocess. |
| `WithExtraEnv(kv...)` | None | `KEY=VALUE` entries. They override host variables of the same name. |

- **Startup:** `NewStdioTool` calls the plugin with `describe_tool` and requires a name and an `input_schema`.
  `NewStdioVerifier` calls it with `describe_verifier` and requires a name.
- **Tool calls:** a timeout is a tool result with `IsError: true`. Cancellation of the run, too much stdout, a non-zero
  exit code, `ok: false` and an invalid response are fatal errors.
- **Verifier calls:** the host queries the facts in `Artifact.Citations` and sends them with the artifact. Every error,
  including a timeout, is returned as an error, and the artifact does not pass. The host sets `Verdict.Verifier` to the
  name from the manifest.
- **Stderr:** up to 1 KiB of stderr is included in the error of a failed process. Do not pass secrets to a plugin that
  can print them.
- **Process group:** on Unix, the plugin runs in its own process group. The host kills the group after every call,
  including child processes that are still running.

## WASI Preview 1 WASM runtime (`adapters/wasm`)

Module `github.com/descoped/agent-loops/adapters/wasm` ([adapters/wasm/runtime.go](../../adapters/wasm/runtime.go))
runs WebAssembly modules with `wazero`, a runtime in pure Go (`CGO_ENABLED=0`). A module exports `_start` and implements
the [JSON wire protocol](#json-wire-protocol) over WASI stdin and stdout.

```go
cache := wazero.NewCompilationCache()
defer func() { _ = cache.Close(ctx) }()

tool, err := wasm.NewWasmTool(
    ctx,
    wasmBytes,
    agentloops.Access(0),
    wasm.WithTimeout(15*time.Second),
    wasm.WithMaxOutputBytes(256*1024),
    wasm.WithMaxMemoryPages(1024),
    wasm.WithCompilationCache(cache),
)
if err != nil {
    return err
}
defer func() { _ = tool.Close(ctx) }()
```

`wasm.NewWasmVerifier(ctx, wasmBytes, opts...)` returns a verifier with the same options and `Close(ctx)`. Startup, tool
and verifier calls follow the rules of the stdio host.

| Option | Default | Effect |
| --- | --- | --- |
| `WithTimeout(d)` | `15s` (`DefaultTimeout`) | Timeout of each call. |
| `WithMaxOutputBytes(n)` | `256 KiB` (`DefaultMaxOutputBytes`) | Maximum stdout. More output stops the module, and the call fails. Also the limit for captured stderr. |
| `WithMaxMemoryPages(pages)` | `1024` (`DefaultMaxMemoryPages`, 64 MiB) | Maximum memory of an instance, in pages of 64 KiB. |
| `WithCompilationCache(c)` | None | Shares compiled code between tools and verifiers. The caller closes the cache. |

Sandbox properties:

- A module has no access to host files, network, environment variables or arguments.
- The module is compiled once. Each call uses a new instance, so no memory is kept between calls.
- The timeout, the cancellation of the run and the stdout limit stop a running module, including an infinite loop.
- The clock and the random source are the `wazero` defaults: a fake clock and deterministic random bytes. Do not use
  them for timestamps or keys.

Compile a plugin in Go:

```console
$ GOOS=wasip1 GOARCH=wasm go build -o myplugin.wasm ./cmd/myplugin
```

## JSON wire protocol

Stdio and WASM plugins implement `ProtocolVersion = 1`, defined in [plugin/protocol.go](../../plugin/protocol.go). Each
call reads one JSON request from stdin and writes one JSON response to stdout. The host rejects empty output, `null`,
unknown fields, trailing data and any other `version`. A failed call returns `"ok": false` and an `error` text.

| Constant | `op` | Request and response |
| --- | --- | --- |
| `OpDescribeTool` | `"describe_tool"` | Returns `tool`: `name`, `description`, `input_schema`. |
| `OpExecuteTool` | `"execute_tool"` | Sends `input`. Returns `output`: `content`, `is_error`, `media`. |
| `OpDescribeVerifier` | `"describe_verifier"` | Returns `verifier`: `name`. |
| `OpVerify` | `"verify"` | Sends `artifact` and the cited `facts`. Returns `verdict`. |

### Tool execution

```json
{
  "version": 1,
  "op": "execute_tool",
  "input": {
    "query": "status"
  }
}
```

```json
{
  "version": 1,
  "ok": true,
  "output": {
    "content": "{\"ok\":true}",
    "is_error": false
  }
}
```

A tool that reports an error to the model returns `"ok": true` with `"is_error": true`. `"ok": false` is a fatal error
and ends the run.

A plugin cannot set `ToolOutput.Final`, and neither can an MCP server. Only the host decides that a result ends the run,
with [`WrapTool`](./tools.md#custom-typed-tools-and-middleware).

### Media output

`output.media` is a list of images and documents. The host forwards them as `ToolOutput.Media`:

```json
{
  "version": 1,
  "ok": true,
  "output": {
    "content": "2 files",
    "media": [
      {"type": "image", "media_type": "image/png", "data": "iVBORw0KGgo="},
      {"type": "document", "url": "https://example.com/report.pdf", "filename": "report.pdf"}
    ]
  }
}
```

| Field | Value |
| --- | --- |
| `type` | `image` or `document` |
| `data` | Base64 content. Requires `media_type`. |
| `url` | URL of the content. Set either `data` or `url`. Requires `AccessEgress`: the model provider requests the URL. |
| `filename` | Optional file name of a `document` |

The host rejects a response with an invalid media entry. The base64 text counts towards `WithMaxOutputBytes`: raise it
for plugins that return images. The [media limits](./tools.md#media-limits) of the run also apply.

### Verification

```json
{
  "version": 1,
  "op": "verify",
  "artifact": {
    "format": "markdown",
    "content": "# Digest",
    "citations": ["fact-1"]
  },
  "facts": [
    {
      "id": "fact-1",
      "subject": "release",
      "predicate": "milestone",
      "object": "beta",
      "source": "notes.md",
      "observed_at": "2026-01-15T10:00:00Z"
    }
  ]
}
```

```json
{
  "version": 1,
  "ok": true,
  "verdict": {
    "passed": true,
    "verifier": "policy-check",
    "summary": "all rules passed"
  }
}
```

`Artifact.Media` is not sent to verifier plugins.

## Next steps

- Add file, git and HTTP tools with [Built-in tools](./tools.md).
- Test plugins and loops offline with [Testing and cassettes](./testing-and-cassettes.md).
