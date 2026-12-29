---
title: "Built-in tools"
description: "Typed tools in Go and the built-in packages for workspace files, git and SSRF-guarded HTTP."
order: 11
section: "Stores, tools & plugins"
---

# Built-in tools

Tools implement `agentloops.Tool` (`Definition`, `Access`, `Execute`). The root package provides `NewTypedTool` and
`WrapTool` for tools in Go. Three packages under `tools/` provide file, git and HTTP tools. They are part of the root
module and add no dependencies.

## Tool packages

| Need | Package or API | Notes |
| --- | --- | --- |
| Custom Go logic or internal APIs | `agentloops.NewTypedTool` | Strict JSON decoding into a Go struct, explicit `Access` mask. |
| File access and commands | `tools/workspace` | Confined to one directory with `os.Root`. `run_command` needs an allowlist. |
| Git inspection and worktrees | `tools/git` | Read-only `git_status`, `git_diff` and `git_log`, and worktree functions for the host. |
| HTTP requests | `tools/http` (package `httptool`) | HTTPS-only `http_fetch` that blocks non-public addresses. |
| Other languages, MCP servers, WASM | [Plugins](./plugins.md) | Subprocess, MCP server or WASI Preview 1 module. |

## Custom typed tools and middleware

Use `NewTypedTool` ([registry.go](../../registry.go)) to bind a Go function to a JSON Schema and an
[access flag](../glossary.md#access-flags) bitmask:

```go
type LookupInput struct {
    ID string `json:"id"`
}
type LookupOutput struct {
    Title string `json:"title"`
}

lookupTool := agentloops.NewTypedTool(
    "lookup_ticket",
    "Read a ticket title by ID.",
    map[string]any{
        "type":                 "object",
        "additionalProperties": false,
        "required":             []string{"id"},
        "properties": map[string]any{
            "id": map[string]any{"type": "string"},
        },
    },
    agentloops.AccessUntrustedInput,
    func(ctx context.Context, in LookupInput) (LookupOutput, error) {
        if in.ID == "" {
            return LookupOutput{}, agentloops.DomainError("id is required")
        }
        return LookupOutput{Title: "Example"}, nil
    },
)
```

Input JSON is decoded strictly: unknown fields and trailing data are errors. Empty input is decoded as `{}`. The return
value is encoded as JSON and becomes the text of the tool result.

| Error | Cause | Effect on the run |
| --- | --- | --- |
| Recoverable | `agentloops.DomainError(msg)`, invalid JSON arguments, or `Budget.ToolTimeout` | The model receives a tool result with `IsError: true` and can correct its call. |
| Fatal | Any other error from the handler | The run ends with `StopError`, or with the stop reason of the cancelled context. |

`RunLoop` truncates the text of every tool result to `Budget.MaxToolOutputBytes` (default 32 KiB) and keeps the head and
the tail. This is lower than the 64 KiB defaults of the built-in tools below. Raise both limits for longer results.

`NewTypedTool` accepts options after the handler:

| Option | Effect |
| --- | --- |
| `WithStrict(bool)` | Sets `ToolDefinition.Strict`, which requests strict schema adherence from the provider. |
| `WithDeferLoading(bool)` | Sets `ToolDefinition.DeferLoading`, for use with `llmclient.ToolSearchTool`. |

`NewTypedTool` returns text only. To return images or documents, implement `agentloops.Tool` and set `ToolOutput.Media`.
See [Media limits](#media-limits).

`WrapTool(tool, mw)` ([ports.go](../../ports.go)) adds a `ToolMiddleware` around `Execute`, for example for logging or
rate limits. The wrapped tool keeps its `Definition()` and `Access()`.

`NewTypedTool` does not set `ToolOutput.Final`. Wrap the tool to end the run when it accepts its input. An error result,
such as one from `DomainError`, still goes back to the model:

```go
submitTool := agentloops.WrapTool(typedSubmitTool, func(ctx context.Context, input json.RawMessage,
    next func(context.Context, json.RawMessage) (agentloops.ToolOutput, error)) (agentloops.ToolOutput, error) {
    out, err := next(ctx, input)
    out.Final = true
    return out, err
})
```

See [Final tool results](./loops.md#final-tool-results).

## Workspace tools (`tools/workspace`)

Package `github.com/descoped/agent-loops/tools/workspace` confines every file operation to one directory with Go's
`os.OpenRoot`. Paths with `..`, absolute paths, backslashes, NUL bytes, and symlinks that point outside the root are
rejected. Call `Close()` on the set to release the directory handle.

### Read-only workspace set

`NewReadOnly(rootDir, untrusted, opts...)` ([tools/workspace/readonly.go](../../tools/workspace/readonly.go)) provides
three tools: `read_file`, `list_files` and `search_text`. A fourth tool, [`read_media`](#read_media), is opt-in.

```go
ws, err := workspace.NewReadOnly(
    workspaceDir,
    true, // sets AccessUntrustedInput; still IsReadOnly() == true
    workspace.WithMaxFileBytes(64*1024),
    workspace.WithMaxEntries(500),
    workspace.WithMaxMatches(100),
)
if err != nil {
    return err
}
defer func() { _ = ws.Close() }()
```

| Option | Default | Effect |
| --- | --- | --- |
| `WithMaxFileBytes(n)` | 64 KiB | `read_file` truncates longer files. `search_text` does not search them and lists them in the result. |
| `WithMaxEntries(n)` | 500 | Maximum number of paths from `list_files`. |
| `WithMaxMatches(n)` | 100 | Maximum number of matching lines from `search_text`. |
| `WithMaxMediaBytes(n)` | 2 MiB | Maximum file size for `read_media`. |

- **Access mask:** `0` if `untrusted` is `false`, `AccessUntrustedInput` if it is `true`. Both are read-only, so
  `verify.Checker` accepts the tools.
- **`read_file`:** rejects non-regular files, files that contain NUL bytes and invalid UTF-8.
- **`list_files` and `search_text`:** search all subdirectories, including hidden ones such as `.git`. `search_text`
  matches a literal substring and skips files that contain NUL bytes.
- **`not_searched` in the result of `search_text`:** the text files over `WithMaxFileBytes`, and the files and
  directories that cannot be read. The tool reads the start of each larger file to tell text from binary. The list has
  at most 100 paths; `not_searched_truncated` is `true` when there are more.

### read_media

`ReadMediaTool()` returns a tool that reads one image (PNG, JPEG, GIF, WebP) or PDF file as media. `Tools()` does not
include it:

```go
tools := append(ws.Tools(), ws.ReadMediaTool())
```

The file extension selects the MIME type, and the first bytes of the file must match it. Symlinks, empty files and files
over `WithMaxMediaBytes` are rejected. An image becomes an `llmclient.ImageBlock`, a PDF an `llmclient.DocumentBlock`
with the file name. The access mask is the mask of the set.

`ReadWriteSet` has no `ReadMediaTool`. Open a second set with `NewReadOnly` on the same directory.

### Media limits

`RunLoop` checks the media of every tool result, from any tool or [plugin](./plugins.md):

| `Budget` field | Default | Limit |
| --- | --- | --- |
| `MaxToolMediaBytes` | 4 MiB | Encoded bytes per tool result |
| `MaxTotalMediaBytes` | 16 MiB | Encoded bytes per run, including prompt media |
| `MaxMediaBlocksPerTurn` | 8 | Media blocks per turn |

Encoded bytes are the length of the base64 text, about 4/3 of the file size, or the length of the URL. A result over a
limit is not truncated: the model receives a tool error without the media. Media in a result with `IsError: true` is
discarded.

### Read-write workspace set

`NewReadWrite(rootDir, untrusted, opts...)` ([tools/workspace/readwrite.go](../../tools/workspace/readwrite.go))
includes the three read-only tools plus `write_file`, `edit_file`, and an optional allowlisted `run_command`:

```go
ws, err := workspace.NewReadWrite(
    worktreeDir,
    false,
    workspace.WithROOptions(workspace.WithMaxFileBytes(128*1024)),
    workspace.WithMaxWriteBytes(256*1024),
    workspace.WithAllowedCommands("go"),
    workspace.WithEnvAllowlist("GOPROXY", "GOFLAGS"),
    workspace.WithCommandTimeout(30*time.Second),
)
if err != nil {
    return err
}
defer func() { _ = ws.Close() }()
```

| Option | Default | Effect |
| --- | --- | --- |
| `WithROOptions(opts...)` | `ReadOnlySet` defaults | Options for `read_file`, `list_files` and `search_text`. |
| `WithMaxWriteBytes(n)` | `256 KiB` (`DefaultMaxWriteBytes`) | Maximum file size for `write_file` and `edit_file`. |
| `WithAllowedCommands(cmds...)` | Empty (`run_command` omitted) | Adds `run_command` for these executable names, without path separators. |
| `WithEnvAllowlist(keys...)` | `PATH`, `HOME`, `TMPDIR`, `LANG`, `LC_ALL` | Additional host environment variables passed to the command. |
| `WithMaxCommandOutputBytes(n)` | `64 KiB` (`DefaultMaxCommandOutputBytes`) | Maximum captured bytes of stdout and of stderr. Longer output is truncated in the middle. |
| `WithCommandTimeout(d)` | `30s` (`DefaultCommandTimeout`) | Timeout of one `run_command` call. |

**`write_file` and `edit_file`**

- Refuse symlinks, also as directory components, and any path with a `.git` segment, also in the other spellings that
  HFS+ and Windows resolve to `.git`, such as `.GIT`, `GIT~1` or a name with invisible Unicode characters.
- Write to a temporary file `.agentloops-tmp-*`, sync it and commit it with an atomic rename.
- `write_file` creates missing parent directories. An existing file keeps its permissions.
- `edit_file` requires `target` to occur exactly once in the file.

**`run_command`**

- The input is `command`, `args` and an optional `dir` inside the workspace. The command runs without a shell and
  without stdin. The arguments are not restricted.
- The result has `exit_code`, `stdout`, `stderr` and `truncated`. A non-zero exit code is a normal result. A timeout is
  a tool error with `IsError: true`.
- A truncated stream has `...[truncated: N bytes in total]...` on a line between its head and its tail. `stdout_bytes`
  and `stderr_bytes` give the full size of each truncated stream.
- When stdout and stderr are both long, the limit of `RunLoop` can remove the tail of stdout. Set
  `WithMaxCommandOutputBytes` below half of `Budget.MaxToolOutputBytes` to keep the tail of both. Leave room for JSON
  escaping: a line break takes two bytes.
- A path such as `./mvnw` is refused, also in the allowlist: it names a file in the workspace, which the model can
  replace with `write_file`. Allowlist the installed program (`mvn`), or write a
  [typed tool](#custom-typed-tools-and-middleware) that starts the script.
- On Unix, a timeout or cancellation kills the process group of the command with `SIGKILL`.
- On Linux, the first call sets `PR_SET_DUMPABLE=0` on the host process. This blocks `ptrace` and `/proc/<pid>/mem`
  access by processes of the same user.

`os.Root` confines the file tools, not the processes that `run_command` starts. An allowlisted build tool, package
manager or interpreter (`go`, `make`, `npm`, a shell) can execute arbitrary code from repository files and has the file
and network access of the host process. Run untrusted repositories in a container or an OS sandbox.

## Git helpers and inspection tools (`tools/git`)

Package `github.com/descoped/agent-loops/tools/git` ([tools/git/git.go](../../tools/git/git.go)) runs the `git`
executable. Worktree functions are for host code. The inspection tools are for the model.

### Host worktree helpers

- `CreateWorktree(ctx, repoDir, worktreeDir, branch)`: adds a git worktree. An empty `branch` gives a detached
  HEAD. Otherwise the function checks out the local branch, or creates it if it does not exist.
- `RemoveWorktree(ctx, repoDir, worktreeDir)`: runs `git worktree remove --force`. Uncommitted changes in the
  worktree are lost.

### Read-only git inspection tools

`NewReadOnlyTools(repoDir, untrusted, opts...)` returns a set with `git_status`, `git_diff` and `git_log`:

- **Options and defaults**: `WithMaxOutputBytes` (`DefaultMaxOutputBytes = 64 KiB`) and `WithTimeout`
  (`DefaultTimeout = 15s`).
- **`git_status`**: runs `git status --porcelain=v1 -uall`.
- **`git_diff`**: runs `git diff --no-ext-diff --no-textconv` with optional `staged` boolean and relative `path`. The
  diff does not contain untracked files. Without `staged`, the result lists them in `untracked`: at most 100 paths,
  without ignored files. `untracked_truncated` is `true` when there are more.
- **`git_log`**: returns `DefaultLogLimit = 20` commits (capped at `MaxLogLimit = 100`) formatted as
  `hash<TAB>author-ISO<TAB>subject`, with optional relative `path`.
- **Environment**: `PATH`, `HOME`, `TMPDIR`, `LANG` and `LC_ALL` from the host, plus `GIT_TERMINAL_PROMPT=0`,
  `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=<devnull>`, `GIT_LITERAL_PATHSPECS=1` and
  `GIT_OPTIONAL_LOCKS=0`. With the last one, `git status` does not take `index.lock`. `git diff` still takes it for a
  moment when only the timestamp of a file changed.
- **Flags**: `--no-pager` and `-c core.fsmonitor=false`, and `-c core.hooksPath=<devnull>`, so that hooks do not run.
- **Paths**: a leading `-` or `:`, absolute paths, `..`, backslashes and NUL bytes are rejected.

System and global git configuration is ignored, but the configuration of the repository applies. A `filter.<name>.clean`
command in `.git/config` can run during `git_status` and `git_diff`. Use these functions only on repositories whose
`.git` directory you control, such as a fresh clone.

## SSRF-guarded HTTP fetch tool (`tools/http`)

Package `github.com/descoped/agent-loops/tools/http` (package name `httptool`,
[tools/http/fetch.go](../../tools/http/fetch.go)) provides the tool `http_fetch`. It blocks requests to loopback,
private and link-local addresses, including cloud metadata endpoints (`169.254.169.254`). Its access mask is always
`AccessEgress | AccessUntrustedInput`.

```go
fetchTool, err := httptool.NewFetchTool(
    httptool.WithAllowedHosts("api.example.com"),
    httptool.WithTimeout(15*time.Second),
    httptool.WithMaxResponseBytes(64*1024),
    httptool.WithMaxRedirects(0),
)
```

The model sets `url` and `method` (`GET` or `HEAD`). The result has `status_code`, `content_type`, `body` and
`truncated`. A `4xx` or `5xx` response is a normal result. A blocked address or a failed request is a tool error with
`IsError: true`.

| Option | Default | Effect |
| --- | --- | --- |
| `WithTimeout(d)` | `15s` (`DefaultTimeout`) | Timeout of the whole request, including redirects and the body. |
| `WithMaxResponseBytes(n)` | `64 KiB` (`DefaultMaxResponseBytes`) | Maximum body size. A longer body is truncated. |
| `WithMaxRedirects(n)` | `0` (`DefaultMaxRedirects`) | Maximum number of redirects. With `0`, a redirect response is an error. |
| `WithAllowedHosts(hosts...)` | Unset (any public host) | Case-insensitive allowlist for the URL and every redirect. `host` matches any port, `host:port` one port. |
| `WithUserAgent(ua)` | `"agent-loops-http-fetch"` | `User-Agent` header. |
| `WithHeaderProvider(fn)` | None | Adds request headers from the host. See [Authentication headers](#authentication-headers). |
| `WithAllowHTTPForTesting(bool)` | `false` | Permits `http://` URLs in tests. |
| `WithAllowLoopbackForTesting(bool)` | `false` | Permits loopback addresses (`127.0.0.0/8`, `::1`) in tests. |

### Address guard

- **URL:** only `https://`. URLs with embedded credentials are rejected.
- **Check at connection time:** the address is checked after DNS resolution, for every connection. A DNS answer that
  changes between requests (DNS rebinding) does not bypass the check.
- **Blocked addresses:** loopback, private (RFC 1918 and IPv6 ULA), link-local, carrier-grade NAT (`100.64.0.0/10`),
  multicast, documentation, benchmarking and other reserved ranges, deprecated IPv6 site-local (`fec0::/10`), NAT64,
  6to4 and Teredo, the Azure platform address `168.63.129.16`, and IPv6 addresses with a zone. IPv4-mapped IPv6
  addresses are checked as IPv4.
- **Allowlisted hosts:** the address check also applies to hosts in `WithAllowedHosts`. The tool cannot reach a service
  on a private network; use a [custom typed tool](#custom-typed-tools-and-middleware) for it.
- **Proxies:** `HTTP_PROXY` and `HTTPS_PROXY` are ignored.
- **Redirects:** each target passes the same URL, allowlist and address checks.

### Authentication headers

`WithHeaderProvider` adds headers such as `Authorization` in host code. The model does not see the credentials:

```go
fetchTool, err := httptool.NewFetchTool(
    httptool.WithAllowedHosts("api.example.com"),
    httptool.WithHeaderProvider(func(ctx context.Context, host string) (http.Header, error) {
        return http.Header{"Authorization": {"Bearer " + token}}, nil
    }),
)
```

- `NewFetchTool` returns an error if `WithHeaderProvider` is set without `WithAllowedHosts`.
- The function is called once per `http_fetch` call, after the URL checks. `host` is the lowercase host name of the URL,
  without port and trailing dot. Return headers only for the hosts that need them.
- The headers replace headers of the same name, including `User-Agent`. A `Host` header is refused.
- If the function returns an error, the model receives `host header provider failed` without the error text.
- A redirect to another origin (scheme, host and port) removes all injected headers and `Authorization`,
  `Proxy-Authorization`, `Cookie` and `Cookie2`. A redirect within the origin keeps them.
- The response body is returned to the model unchanged. Do not allowlist an endpoint that echoes request headers.

## Tool access summary

| Package | Tool name | Access flags (`untrusted=false` / `true`) |
| --- | --- | --- |
| `tools/workspace` | `read_file`, `list_files`, `search_text`, `read_media` (opt-in) | `0` / `AccessUntrustedInput` |
| `tools/workspace` | `write_file`, `edit_file` | `AccessWrite` / `AccessWrite \| AccessUntrustedInput` |
| `tools/workspace` | `run_command` (opt-in) | `AccessExec` / `AccessExec \| AccessUntrustedInput` |
| `tools/git` | `git_status`, `git_diff`, `git_log` | `0` / `AccessUntrustedInput` |
| `tools/http` | `http_fetch` | Always `AccessEgress \| AccessUntrustedInput` |

`RunLoop` refuses to start with a combination of `AccessUntrustedInput`, `AccessWrite` or `AccessExec`, and
`AccessEgress` unless `AcceptUntrustedExec` is set. See [Prompts and tool access](./prompts-and-access.md).

## Next steps

- Host external tools and verifiers in [Plugins: stdio, MCP, and WASM](./plugins.md).
- Test tools offline with [Testing and cassettes](./testing-and-cassettes.md).
