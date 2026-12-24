---
title: "Examples"
description: "The example programs in examples/: purpose, offline command, flags, output, and keys for live runs."
order: 1.5
section: "Basics"
---

# Examples

The [examples](../../examples) directory contains four host programs. Each one runs offline from the repository root,
without API keys. Three replay LLM responses from a [cassette](../glossary.md#cassette) embedded in the binary, and
`aws_worker` uses a stub provider.

| Example | Demonstrates | Live mode |
| --- | --- | --- |
| [morning_brief](#morning_brief) | One LLM, a verifier in Go code, revisions, one saved result per day | `--live` |
| [fact_checked_digest](#fact_checked_digest) | Maker and checker, fact citations, approval checkpoint | None |
| [local_code_maintenance](#local_code_maintenance) | Edits and commands in a git worktree, streaming | `--live` |
| [aws_worker](#aws_worker) | AWS Lambda and one-shot containers, claims, signals | None |

`go run` exits with code 1 for every non-zero exit code of the program. Build the binary with `go build` to read the
exit codes below.

## morning_brief

[examples/morning_brief](../../examples/morning_brief/main.go) selects the five Hacker News stories that best match a
list of interests and gives a reason for each. It is the smallest of the examples: one provider, no router and no tools.

- The host fetches the stories and passes them to the LLM as [untrusted context](../glossary.md#untrusted-context). The
  LLM returns story IDs and reasons. The host adds the titles and links.
- `picksVerifier` checks the count, the IDs, duplicates and the length of each reason in Go code. On failure,
  `RunVerified` starts a [revision](../glossary.md#revision), at most two.
- The brief is saved in an `FSStateStore`, one per day and set of interests. A second run with the same date and
  interests prints the saved brief without an LLM call and stops with `short_circuited`.

```console
$ go run ./examples/morning_brief
Morning brief, 2026-12-24

1. A tour of the new Go garbage collector
   You follow Go, and this looks at how its garbage collector works.
   https://go.example.com/gc-tour

2. Exactly-once delivery is still a lie
   Delivery guarantees are a classic distributed systems question.
   https://queues.example.org/exactly-once

...

completed (model calls: 4, revisions: 1, tokens: 2880)
```

The first response in the cassette contains an unknown story ID, so the offline run includes one revision. Offline runs
use sample stories and a temporary state directory, and ignore every flag except `--live`.

| Flag | Default | Description |
| --- | --- | --- |
| `--live` | `false` | Fetches the current front page and calls an LLM |
| `--interests` | `Go, distributed systems, databases, AI agents and developer tools` | Topics to match |
| `--provider` | `anthropic` | `anthropic`, `openai`, `gemini` or `ollama` |
| `--model` | A small model of the provider | Model ID. Required for `ollama`. |
| `--state` | `agent-loops/morning-brief` in the user cache directory | Directory for briefs, traces and the `KILL` file |

`--live` needs the key of the selected provider: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `GEMINI_API_KEY`. If the
variable is not set, the example reads the file `<provider>-api-key` in `LLM_CLIENT_SECRETS_DIR` (default:
`~/.config/llm-client/secrets`). `ollama` needs no key and connects to `http://127.0.0.1:11434`.

The exit code is `StopReason.ExitCode()`: 0 for a new or saved brief, 3 if the state directory contains a `KILL` file.

## fact_checked_digest

[examples/fact_checked_digest](../../examples/fact_checked_digest/main.go) writes a release digest from `notes.md` with
citations of facts in a fact store.

- The router assigns three [roles](../glossary.md#role) to three models: `maker` on Anthropic, `revision` and `checker`
  on OpenAI. `authoring_roles` adds `revision` to the roles that must use a different model from the checker.
- `FactVerifier` checks the citations against the fact store without an LLM call. The LLM checker then reviews the
  digest with read-only workspace tools.
- The first draft cites a fact ID that does not exist. Both verifiers reject it, and the revision runs in a new
  conversation with the `revision` model.
- `lifecycle.ClaimRun` prevents duplicate runs. The run stops with `needs_approval`, and the example saves the digest
  and an [approval checkpoint](../glossary.md#approval-checkpoint).

```console
$ go run ./examples/fact_checked_digest
stop=needs_approval revisions=1 turns=10 checkpoint=4a353ccba6cc
# Weekly Digest

- Release v0.1.0 completed core loop and zero-dep store milestones (fact-1).
- All integration tests execute offline via replay cassettes (fact-2).
```

`checkpoint` is the first 12 characters of the artifact's SHA-256 hash. The example has no flags and no live mode. It
exits with code 0 when the digest awaits approval, and 1 for every other result.

## local_code_maintenance

[examples/local_code_maintenance](../../examples/local_code_maintenance/main.go) fixes a bug in a small Go package. The
[tutorial](./tutorial.md) explains the program step by step.

- The maker edits files and runs `go test` in a temporary git worktree. The original checkout stays unchanged.
- The checker uses a different model and only `git_status`, `git_diff` and `git_log`.
- The run stops with `needs_approval` before any commit or push.

The offline run replays the LLM responses and executes the file edits, `git` and `go test`. It needs `git` and `go` in
`PATH`.

```console
$ go run ./examples/local_code_maintenance
stop=needs_approval turns=8 tool_calls=4 checkpoint=307680ea67e4
# Code Maintenance Summary

- Fixed the off-by-one defect in `Add(a, b)` inside `add.go` (`return a + b + 1` -> `return a + b`) per fact-bug-1.
- Verified `go test ./...` exits 0 in the isolated git worktree.
```

| Flag | Default | Description |
| --- | --- | --- |
| `--live` | `false` | Calls the Anthropic and OpenAI APIs and streams the maker's output to the terminal |

`--live` needs both `ANTHROPIC_API_KEY` and `OPENAI_API_KEY`. It sets `GOPROXY=off` if the variable is empty, so
`go test` cannot download modules. The program exits with code 0 when the fix awaits approval, and 1 for every other
result.

> The `run_command` allowlist and the worktree are not a sandbox. Run agents on untrusted repositories in a container
> or a virtual machine.

## aws_worker

[examples/aws_worker](../../examples/aws_worker/main.go) is one binary with two modes. If `AWS_LAMBDA_RUNTIME_API` is
set, it runs as an AWS Lambda custom runtime. Otherwise it runs one task and exits, for a container or a terminal.

- The router is created once per process. Each run gets its own run ID and trace sink.
- `lifecycle.ClaimRun` rejects a duplicate `run_key`. A completed run keeps its claim, and every other result releases
  it.
- `awslambda.WithSignalInterrupt` turns `SIGTERM` and `SIGINT` into the stop reason `interrupted` (exit code 6).
  `awslambda.Run` does the same shortly before the function timeout.

```console
$ RUN_KEY=demo go run ./examples/aws_worker
{
  "run_key": "demo",
  "stop_reason": "completed",
  "summary": "Checked repository status: no pending dependency alerts.",
  "tokens": 54,
  "traces": 4
}
```

The example has no flags and no live mode. Environment variables configure the one-shot mode:

| Variable | Default | Description |
| --- | --- | --- |
| `RUN_KEY` | `daily-<UTC date>` | Idempotency key of the run |
| `RUN_ID` | `fargate-<UTC timestamp>` | Run ID in the claim and the trace |

The state store is in memory, so claims do not persist between processes. For a deployment, use the stores of
`adapters/s3` and a router with real providers. [deploy/aws](../../deploy/aws/README.md) contains the Dockerfiles, IAM
policies and instructions, and [deploy/gcp](../../deploy/gcp/README.md) covers Cloud Run jobs.

## Next steps

- [Tutorial](./tutorial.md): `local_code_maintenance` step by step.
- [Testing and cassettes](./testing-and-cassettes.md): recording and replaying cassettes.
