---
title: "Tutorial: build a verified code-fixing agent"
description: "A Go agent that fixes a failing package in a git worktree, verifies the diff and stops for approval."
order: 2
section: "Basics"
---

# Tutorial: build a verified code-fixing agent

This tutorial explains [examples/local_code_maintenance/main.go](../../examples/local_code_maintenance/main.go) step by
step. The program receives a bug report for a Go package: `Add(a, b)` in `add.go` returns `a + b + 1`. It fixes the bug
in a temporary git worktree and runs `go test -count=1 ./...`. A second model with read-only tools reviews the diff.
The run then stops at an approval checkpoint, before any commit or push.

`llm-client` provides the provider calls, streaming and cassettes. `agent-loops` provides the loop, router, budgets,
tools and verification. The example is the [host application](../glossary.md#host-application): it defines the task,
the prompts and the approval boundary.

## Program overview

1. **Claim.** `lifecycle.ClaimRun` acquires the idempotency key. A duplicate run stops before the first LLM call.
2. **Isolation.** File edits and `go test` run in a temporary git worktree. The original checkout stays unchanged.
3. **Separate tools and models.** The maker edits files and runs `go`. The checker uses a different model and only
   `git_status`, `git_diff` and `git_log`.
4. **Limits.** Go code enforces the turn, token and wall-clock budgets, the checker reserve and the kill switch.
5. **Verification.** `FactVerifier` checks the citations without an LLM call. The checker then reviews the summary
   against the diff.
6. **Approval.** The run stops with `needs_approval`, and the program saves an
   [approval checkpoint](../glossary.md#approval-checkpoint).

```mermaid
flowchart TD
    T["Bug report"] --> C{"ClaimRun"}
    C -- "Already claimed or completed" --> SC["short_circuited (0 tokens)"]
    C -- "Claim acquired" --> WT["CreateWorktree (new branch)"]
    WT --> M["Maker (Anthropic): read_file, edit_file, run_command"]
    M --> FIN["Finalize turn: structured summary"]
    FIN --> FV["FactVerifier (0 tokens): fact-bug-1"]
    FV --> CHK["Checker (OpenAI, read-only): git_diff, verdict"]
    CHK -- "Passed" --> GATE["needs_approval (no commit or push)"]
    CHK -- "Failed" --> REV["Revision (at most 1)"]
    REV --> M
```

## Step 1: run the agent offline

`initSampleRepo` creates a temporary git repository with a `calc` package. The package contains a bug in `add.go` and a
failing test in `add_test.go`:

```go
// add.go
package calc

// Add returns the sum of a and b.
func Add(a, b int) int {
    return a + b + 1
}
```

```go
// add_test.go
func TestAdd(t *testing.T) {
    if got := Add(2, 3); got != 5 {
        t.Fatalf("Add(2, 3) = %d, want 5", got)
    }
    if got := Add(-1, 1); got != 0 {
        t.Fatalf("Add(-1, 1) = %d, want 0", got)
    }
}
```

Run the agent from the repository root. It needs `git` and `go` in `PATH`, and no API key. The LLM responses come from
[cassettes](../glossary.md#cassette). The tools edit the real file and execute `go test`:

```console
$ go run ./examples/local_code_maintenance
stop=needs_approval turns=8 tool_calls=4 checkpoint=307680ea67e4
# Code Maintenance Summary

- Fixed the off-by-one defect in `Add(a, b)` inside `add.go` (`return a + b + 1` -> `return a + b`) per fact-bug-1.
- Verified `go test ./...` exits 0 in the isolated git worktree.
```

Run the tests of the example:

```console
$ go test -v ./examples/local_code_maintenance
=== RUN   TestLocalCodeMaintenanceEndToEndOffline
--- PASS: TestLocalCodeMaintenanceEndToEndOffline (0.68s)
=== RUN   TestLiveConfigAndHelpers
--- PASS: TestLiveConfigAndHelpers (0.00s)
PASS
ok  	github.com/descoped/agent-loops/examples/local_code_maintenance	0.882s
```

`TestLocalCodeMaintenanceEndToEndOffline` asserts that `add.go` in the worktree is fixed and passes `go test`, and that
`add.go` in the original checkout still contains the bug.

Files of the example:

- [main.go](../../examples/local_code_maintenance/main.go): the host program
- [prompts/maker.txt](../../examples/local_code_maintenance/prompts/maker.txt): maker instructions
- [prompts/checker.txt](../../examples/local_code_maintenance/prompts/checker.txt): checker instructions
- [main_test.go](../../examples/local_code_maintenance/main_test.go): offline end-to-end test and cassette recorder

The snippets below come from `runMaintenance` in `main.go`. Some shorten the error handling.

## Step 2: claim the run

`runMaintenance` claims the idempotency key `maintenance-calc-add-1` before it creates the worktree or calls an LLM:

```go
claim, err := lifecycle.ClaimRun(ctx, stateStore, opts.IdempotencyKey, opts.RunID, time.Hour, opts.Now)
if err != nil {
    if errors.Is(err, lifecycle.ErrClaimed) {
        return maintenanceOutcome{
            Result: agentloops.RunResult{RunID: opts.RunID, StopReason: agentloops.StopShortCircuited},
        }, noopCleanup, nil
    }
    return maintenanceOutcome{}, noopCleanup, fmt.Errorf("claim run: %w", err)
}
defer func() {
    end := lifecycle.CompleteRun
    if err != nil {
        end = lifecycle.ReleaseRun
    }
    err = errors.Join(err, end(ctx, stateStore, claim))
}()
```

- `ClaimRun` writes the claim to the `FSStateStore` with a TTL of one hour. It returns `ErrClaimed` while another run
  holds the key, and `ErrCompleted`, which wraps `ErrClaimed`, after a completed run.
- `CompleteRun` marks the key as completed permanently.
- `ReleaseRun` releases the key after a failure, so a retry can claim it immediately.

If the process is killed, the claim blocks the key until the TTL expires. See
[Claims and approval checkpoints](./claims-and-checkpoints.md).

## Step 3: isolate the workspace and separate the tools

The program creates a git worktree on the branch `fix/add-off-by-one`:

```go
if err := gittools.CreateWorktree(ctx, opts.RepoDir, opts.WorktreeDir, opts.Branch); err != nil {
    return maintenanceOutcome{}, noopCleanup, fmt.Errorf("create worktree: %w", err)
}
```

It then creates two tool sets for the worktree:

```go
rwOpts := []workspace.RWOption{workspace.WithAllowedCommands("go")}
if opts.Live {
    rwOpts = append(rwOpts, workspace.WithEnvAllowlist("GOPROXY", "GOFLAGS"))
}
wsRW, err := workspace.NewReadWrite(opts.WorktreeDir, false, rwOpts...)
if err != nil {
    return maintenanceOutcome{}, noopCleanup, fmt.Errorf("open read-write workspace: %w", err)
}
defer func() { _ = wsRW.Close() }()

gitRO, err := gittools.NewReadOnlyTools(opts.WorktreeDir, false)
if err != nil {
    return maintenanceOutcome{}, noopCleanup, fmt.Errorf("open read-only git tools: %w", err)
}
```

- **Maker:** `wsRW.Tools()` and `gitRO.Tools()`. The workspace set contains `read_file`, `list_files`, `search_text`,
  `write_file`, `edit_file` and `run_command`, which accepts only the `go` binary.
- **Checker:** `gitRO.Tools()` only. `Access().IsReadOnly()` is true for `git_status`, `git_diff` and `git_log`.

> The command allowlist and the worktree are not a sandbox: `go test` executes the code in the worktree. Run agents on
> untrusted repositories in a container or a virtual machine.

With `--live`, the program sets `GOPROXY=off` unless the variable has a value, so `go test` cannot download modules. See
[Built-in tools](./tools.md) for workspace confinement and the git tools.

Offline, the program wraps `run_command` to normalise the durations in the `go test` output. A cassette matches the
digest of the whole request, so tool output must be deterministic. See
[Testing and cassettes](./testing-and-cassettes.md).

## Step 4: route the maker and the checker to different models

`routerConfigJSON` declares two provider profiles and two roles. The loop refers to roles, and only the router
configuration contains model IDs:

```json
{
  "profiles": [
    {"id": "anthropic", "kind": "anthropic"},
    {"id": "openai", "kind": "openai"}
  ],
  "catalog": [
    {
      "provider": "anthropic",
      "id": "claude-sonnet-4-6",
      "aliases": ["maker-model"],
      "context_window": 200000,
      "max_output": 8192,
      "capabilities": ["tool_use", "structured_outputs", "streaming"]
    },
    {
      "provider": "openai",
      "id": "gpt-5.4",
      "aliases": ["checker-model"],
      "context_window": 128000,
      "max_output": 8192,
      "capabilities": ["tool_use", "structured_outputs", "streaming"]
    }
  ],
  "roles": {
    "maker": {"target": "maker-model", "max_tokens": 1024, "require_tool_use": true},
    "checker": {"target": "checker-model", "max_tokens": 1024, "require_tool_use": true}
  }
}
```

The offline and the live mode use the same configuration. `--live` enables streaming for the maker role and creates the
router with credentials instead of replay providers:

```go
var router *agentloops.Router
if opts.Live {
    router, err = agentloops.NewRouter(rc, opts.Credentials, traceSink, opts.RunID)
} else {
    router, err = agentloops.NewRouterFromProviders(rc, opts.Providers, traceSink, opts.RunID)
}
```

With `--live`, the `OnChunk` callback prints text deltas and a `[tool:<name>]` line for each tool call. See
[Router and profiles](./router.md) and [Streaming output](./streaming.md).

## Step 5: configure the budget, the kill switch and the verifiers

The prompts are embedded in the binary. `LoadTrustedFS` loads them as trusted instructions. File content from the
worktree reaches the LLM only as tool results, never in the system message:

```go
makerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/maker.txt")
checkerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/checker.txt")
```

The checker is a verifier with its own conversation, role and tools:

```go
checker, err := verify.NewChecker(verify.CheckerConfig{
    Name:         "checker",
    Router:       router,
    TurnSelector: agentloops.StaticTurn("checker", 1024),
    Instructions: checkerInstructions,
    Tools:        gitRO.Tools(),
})
```

`RunVerified` runs the maker, then both verifiers in order, with one shared [budget](../glossary.md#budget) and
[kill switch](../glossary.md#kill-switch):

```go
killSwitch := store.NewFileKillSwitch(filepath.Join(opts.StateDir, "KILL"))
res := agentloops.RunVerified(ctx, agentloops.VerifiedConfig{
    Maker: agentloops.LoopConfig{
        Name:           "local-code-maintenance",
        Router:         router,
        TurnSelector:   agentloops.StaticTurn("maker", 1024),
        Tools:          makerTools,
        ArtifactSchema: maintenanceArtifactSchema(),
        Budget: agentloops.Budget{
            MaxTurns:       16,
            MaxTotalTokens: 64000,
            MaxWallClock:   agentloops.Duration(2 * time.Minute),
            MaxRevisions:   1,
            CheckerReserve: agentloops.Reserve{Tokens: 8000, Turns: 4},
        },
        KillSwitch:    killSwitch,
        TraceSink:     traceSink,
        TraceRequired: true,
        OnChunk:       onChunk,
    },
    Verifiers: []agentloops.Verifier{
        verify.NewFactVerifier(verify.WithRequireCitations(true)),
        checker,
    },
    Facts:     factStore,
    NeedsGate: true,
}, agentloops.RunRequest{
    RunID:          opts.RunID,
    IdempotencyKey: opts.IdempotencyKey,
    Prompt: agentloops.Prompt{
        Instructions: makerInstructions,
        Task: "Bug report (fact-bug-1): Add(a, b) in add.go has an off-by-one bug. " +
            "Inspect add.go, fix it with edit_file, run `go test -count=1 ./...` " +
            "with run_command, and return a concise markdown summary artifact citing fact-bug-1.",
    },
})
```

- `CheckerReserve` keeps 8,000 tokens and 4 turns of the budget for the checker.
- `TraceRequired` changes a successful result to `error` if the trace cannot be flushed.
- `NeedsGate` changes `completed` to `needs_approval`.

Reference:

- [Guards, budgets, and kill switches](./guards-and-budgets.md): `Budget`, `CheckerReserve`, `KillSwitch`
- [Prompts and tool access](./prompts-and-access.md): `LoadTrustedFS`, tool access flags
- [Maker-checker verification](./maker-checker.md): `RunVerified`, `FactVerifier`, `Checker`
- [State stores and traces](./stores.md): `JSONLTraceSink`, `TraceRequired`

## Step 6: follow the turns

The output in step 1 reports `turns=8 tool_calls=4`. The run consists of these turns:

| Turn | Role and model | Action |
| --- | --- | --- |
| 1 | `maker` (`claude-sonnet-4-6`) | Calls `read_file` for `add.go` |
| 2 | `maker` | Calls `edit_file` to replace `return a + b + 1` with `return a + b` |
| 3 | `maker` | Calls `run_command` with `go test -count=1 ./...` (exit code 0) |
| 4 | `maker` | Ends its work with a text response |
| 5 | `maker`, [finalize turn](../glossary.md#finalize-turn) | Returns the summary as JSON with the citation `fact-bug-1` |
| none | `FactVerifier` | Finds `fact-bug-1` in the fact store, without an LLM call |
| 6 | `checker` (`gpt-5.4`) | Calls `git_diff` in the worktree |
| 7 | `checker` | Ends its review with a text response |
| 8 | `checker`, finalize turn | Returns the verdict `passed: true` |

During the run, `JSONLTraceSink` writes these steps to `trace-run-maintenance-1.jsonl` in the state directory.
`turn_index` starts at 0 in each conversation, so it restarts for the checker. The program deletes its temporary
directory, including the trace, on exit. A deployed program uses a persistent state directory.

## Step 7: save the approval checkpoint

After `needs_approval`, the program saves the summary in the state store and records an `ApprovalCheckpoint` with the
state version, the artifact hash and an expiry of 24 hours:

```go
cp := lifecycle.ApprovalCheckpoint{
    RunID:          opts.RunID,
    IdempotencyKey: opts.IdempotencyKey,
    ArtifactHash:   lifecycle.HashArtifact(res.Artifact),
    StateKey:       stateKey,
    StateVersion:   ver,
    CreatedAt:      ts,
    ExpiresAt:      ts.Add(24 * time.Hour),
}
```

The example ends here. The program that commits or pushes after the approval calls `lifecycle.CheckResume` first:

```go
doc, err := stateStore.Load(ctx, cp.StateKey)
if err != nil {
    return err
}
if err := lifecycle.CheckResume(time.Now(), cp, doc.Version, approvedArtifactHash); err != nil {
    return err // ErrCheckpointExpired, ErrCheckpointDrift or ErrArtifactMismatch
}
```

See [Claims and approval checkpoints](./claims-and-checkpoints.md) for the resume workflow.

## Step 8: run with live models

`--live` calls the Anthropic and OpenAI APIs and streams the maker's output to the terminal:

```bash
export ANTHROPIC_API_KEY="..."
export OPENAI_API_KEY="..."
go run ./examples/local_code_maintenance --live
```

## Step 9: test the guardrails

Make each change separately in `main.go`, run `go run ./examples/local_code_maintenance`, and revert it.

1. **Write tools for the checker.** Change `Tools: gitRO.Tools()` in `verify.NewChecker` to `Tools: wsRW.Tools()`.
   `NewChecker` rejects the tools:

   ```text
   maintenance failed: checker: checker refuses non-read-only tool "write_file" (access=1)
   ```

2. **The same model for both roles.** Change the target of the `checker` role to `maker-model`. The router fails at
   startup:

   ```text
   maintenance failed: router: checker role "checker" shares canonical model "claude-sonnet-4-6" with authoring role
   ```

3. **Kill switch.** Create the kill switch file before the call to `runMaintenance` in `run`:

   ```go
   _ = os.MkdirAll(opts.StateDir, 0o700)
   _ = os.WriteFile(filepath.Join(opts.StateDir, "KILL"), nil, 0o600)
   ```

   The run stops before the first LLM call:

   ```text
   maintenance failed: expected StopNeedsApproval, got kill_switched: halted by kill switch: kill switch active
   ```

## Adaptation

Replace the prompts, tools, facts and artifact schema to build other agents with the same structure:

- A pull request reviewer: `git_diff` from `tools/git`, and repository rules as facts.
- An incident triage agent: `http_fetch` from `tools/http` for status endpoints, and an approval checkpoint before any
  change.
- A release digest: see [fact_checked_digest](./examples.md#fact_checked_digest), which also shows a revision on a
  different model.

## Next steps

- [Examples](./examples.md): the other example programs.
- [Running a loop](./loops.md): turn selection, finalize turns and compaction.
- [Built-in tools](./tools.md): workspace, git and HTTP tools.
- [Plugins: stdio, MCP, and WASM](./plugins.md): external tools and verifiers.
- [State stores and traces](./stores.md): stores for files, SQLite and cloud storage.
