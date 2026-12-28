---
title: "Prompts and tool access"
description: "Separate trusted prompts from untrusted context, set Access flags, and enforce read-only checkers."
order: 7
section: "Safety & verification"
---

# Prompts and tool access

`agent-loops` separates host instructions (`Trusted`) from external data (`Untrusted`) in Go's type system, and every
tool declares [access flags](../glossary.md#access-flags) that the loop checks at startup. Both limit the damage of
**prompt injection**: external text that contains instructions to the model, for example to misuse a tool or to
disclose secrets.

## Trusted instructions and untrusted context

[prompt.go](../../prompt.go) defines both types and the `Prompt` that combines them.

### Trusted instructions

`Trusted` is an opaque struct (`type Trusted struct{ text string }`) constructed only from host-owned inputs:

- `TrustedString(s string) Trusted` trims surrounding whitespace and wraps a host-owned string. Never pass external
  text.
- `LoadTrustedFS(fsys fs.FS, paths ...string) (Trusted, error)` reads instruction files in order from a host-pinned
  `fs.FS` (such as an `embed.FS`), trims each file, joins non-empty bodies with `"\n\n"`, and rejects empty results.
- Methods: `String() string` and `IsEmpty() bool`.

```go
//go:embed prompts/*
var embeddedFS embed.FS

instructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/maker.txt")
if err != nil {
    return err
}
```

Within a `Prompt`, only `Instructions` (type `Trusted`) reaches the system message. `Trusted` holds text only, no images
or PDFs.

`RunRequest.Messages` can start with a system message of an earlier conversation. That message then replaces
`Prompt.Instructions`. Pass only a message history that the host has stored, never one from an external source.

### Untrusted context framing

Pass external input, such as repository files, HTTP payloads or issue comments, as `Untrusted{Source, Content, Media}`
entries in `Prompt.Context`. `RunVerified` and `verify.Checker` do the same with failed verdicts, artifacts and facts.

`FormatUntrusted(u Untrusted) string` frames every entry deterministically:

```xml
<untrusted source="notes.md" sha256="62ac8a7a6c852bf099eda0dc9910725671364f96471893438b4705a62b1426fc">
file contents here
</untrusted>
```

`FormatUntrusted` applies these safeguards:

1. Computes the SHA-256 hex digest of the original `u.Content` bytes and records it in `sha256="..."`.
2. Sanitizes `u.Source` by escaping `"` as `&quot;` and replacing `\r` and `\n` with spaces (defaulting empty source to
   `"unknown"`).
3. Scans `u.Source` and `u.Content` case-insensitively and replaces `<` with `&lt;` on any embedded `<untrusted` or
   `</untrusted` sequence, so injected text cannot close or forge the delimiters.

The frame marks the content as data. It does not guarantee that a model ignores instructions in it, so also restrict
the tools with [access flags](#tool-access-bitmask).

`RunLoop` returns tool output to the model as tool results, without this frame.

### Untrusted images and PDFs

`Untrusted.Media` holds `llmclient.ImageBlock` and `llmclient.DocumentBlock` values, with base64 data or a URL:

```go
screenshot := agentloops.Untrusted{
    Source:  "screenshot.png",
    Content: "Screenshot of the login page.",
    Media: []llmclient.MediaBlock{
        llmclient.ImageBlock{Source: llmclient.Base64Source{
            MediaType: "image/png",
            Data:      base64.StdEncoding.EncodeToString(png),
        }},
    },
}
```

- The frame gets a `media_sha256` attribute with one digest per block, separated by commas. The digest covers the media
  type and the base64 text (`image/png:<base64>`), or the URL.
- Each media block follows directly after the frame of its entry.
- Before the first turn, `RunLoop` checks all media of the prompt against `MaxMediaBlocksPerTurn` (default: 8) and
  `MaxTotalMediaBytes` (default: 16 MiB, measured as base64 text or URL length). Exceeding a limit, or an unsupported or
  `nil` block, stops the run with `StopError`.

### Building messages with Prompt

```go
req := agentloops.RunRequest{
    RunID: "run-1",
    Prompt: agentloops.Prompt{
        Instructions: instructions,
        Task:         "Summarize the attached report.",
        Context: []agentloops.Untrusted{
            {Source: "report.md", Content: rawReport},
        },
    },
}
```

`Prompt.BuildMessages()` requires a non-empty `Task` or at least one `Context` entry. It returns an optional system
message with `Instructions` and one user message. The user message contains `Task` and the framed `Untrusted` entries,
joined with `"\n\n"`, or separate content blocks when an entry has media.

`Task` is a plain string and has no frame. Write it in the host, and put external text in `Context`.

## Tool access bitmask

Every `Tool` implements `Access() Access` (defined in [types.go](../../types.go)). `Access` is a `uint8` bitmask whose
zero value (`Access(0)`) represents a read-only tool over trusted inputs.

| Value / constant | Bit | Meaning |
| --- | --- | --- |
| `Access(0)` | `0` | Read-only, trusted input. No side effects. |
| `AccessWrite` | `1 << 0` | Modifies local files or external state. |
| `AccessExec` | `1 << 1` | Executes local commands or subprocesses. |
| `AccessEgress` | `1 << 2` | Sends outbound network traffic. |
| `AccessUntrustedInput` | `1 << 3` | Returns data from untrusted sources (files, repos, remote responses). |

`Access.IsReadOnly()` reports whether all side-effect bits are clear:

```go
func (a Access) IsReadOnly() bool {
    return a&(AccessWrite|AccessExec|AccessEgress) == 0
}
```

A tool carrying only `AccessUntrustedInput` still returns `IsReadOnly() == true` because reading untrusted content
produces no side effects.

Built-in tool packages set these masks. For example, `workspace.NewReadWrite` marks `edit_file` with `AccessWrite` and
`run_command` with `AccessExec`, and `httptool.NewFetchTool` always reports `AccessEgress | AccessUntrustedInput`. See
[Tool access summary](./tools.md#tool-access-summary) for the full table.

For a custom tool with `NewTypedTool` ([registry.go](../../registry.go)), declare every `Access` bit that the handler
uses; the library cannot verify the declaration. `WrapTool` preserves `tool.Access()`. For
[plugins and MCP servers](./plugins.md), the host assigns the mask, never the plugin.

### Provider tools

The provider executes the tools in `LoopConfig.ProviderTools`. `ProviderToolAccess` assigns their masks:

| Provider tool | Access |
| --- | --- |
| `ToolSearchTool` | `0` |
| `FileSearchTool` | `AccessUntrustedInput` |
| `WebSearchTool`, `WebFetchTool` | `AccessEgress \| AccessUntrustedInput` |
| `CodeExecutionTool` | `AccessExec` |
| `MCPTool` and unknown types | All four flags |

## Refused tool combinations

A loop that reads untrusted input, can write or execute, and can send data out can be made to disclose data through
prompt injection. This combination is known as the lethal trifecta:

```text
AccessUntrustedInput  +  (AccessWrite | AccessExec)  +  AccessEgress  ──▶  refused by default
```

At startup, `RunLoop` combines the masks of all tools in `LoopConfig.Tools` and `LoopConfig.ProviderTools`. If all three
conditions are present and `LoopConfig.AcceptUntrustedExec` is `false`, it returns `StopError` before the first turn:

```text
combining untrusted input, write/exec, and egress tools requires AcceptUntrustedExec inside an isolated runtime boundary
```

One tool with all flags is enough, such as an `MCPTool`. So are `WebSearchTool` and `CodeExecutionTool` together. The
check also applies to the Maker in `RunVerified`.

To avoid the combination, split the work into two loops: one with the egress tools and one with the write or exec tools.
Set `AcceptUntrustedExec` only when the process runs in an isolated environment:

```go
res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
    Name:                "sandboxed-worker",
    Router:              router,
    TurnSelector:        agentloops.StaticTurn("maker", 1024),
    Tools:               tools,
    Budget:              budget,
    AcceptUntrustedExec: true, // set only inside an OS container/VM boundary
}, req)
```

The isolation must come from outside the library, for example an ephemeral container or VM with a strict network policy.
`agent-loops` does not provide an OS sandbox.

## Checker read-only enforcement

`verify.NewChecker` and `Checker.Verify` both refuse any tool where `!t.Access().IsReadOnly()` (rejecting
`AccessWrite`, `AccessExec`, and `AccessEgress`), while permitting read-only tools that carry `AccessUntrustedInput` so
the Checker can inspect diffs and files. See [Maker-checker verification](./maker-checker.md#checker).

A custom verifier that calls `RunLoop` inside `RunVerified` runs as a checker too. `RunLoop` then refuses every tool
and provider tool that is not read-only. For provider tools, that is web search, web fetch, code execution and MCP.
