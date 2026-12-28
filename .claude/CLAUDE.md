# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`descoped/agent-loops` is a Go library (package `agentloops`, module `github.com/descoped/agent-loops`) for bounded,
fail-closed LLM agent loops, built directly on `github.com/descoped/llm-client/go`. `llm-client` owns the wire boundary
(profiles, credentials, adapters, streaming, timeouts, retries, observers, cassettes); `agent-loops` owns what sits
above it: routing roles to models, the append-only loop, budgets and kill switches, state and fact stores, Maker ≠
Checker verification, and local harness tools. It is a library: there is no CLI, server, or database in the core.
Domain workflows (what a loop is for) live in the host programs that import it, never here.

**Status:** released from `0.1.0`; the API can change before 1.0. Go 1.26 floor; CI runs the floor and the latest stable.

## Repository layout

```text
*.go                    # package agentloops: types, ports, prompts, config, guards, typed tools,
                        #   Router, RunLoop, RunVerified (Maker ≠ Checker)
lifecycle/              # host side: ClaimRun, CompleteRun, ReleaseRun, ApprovalCheckpoint, HashArtifact, CheckResume
schedule/               # JSON TurnSchedule (a TurnSelector) and LoopData
health/                 # opt-in ReconcileRouter: catalog against the provider's live model list
store/                  # memory stores, filesystem CAS StateStore, JSONL FactStore and TraceSink, FileKillSwitch
verify/                 # Chain (mechanical first), FactVerifier, CitationPolicyVerifier, DecisionVerifier, LLM Checker
tools/workspace/        # os.Root read-only and read-write tools, opt-in read_media, allowlisted run_command
tools/git/              # worktree lifecycle for the host, read-only git_status/git_diff/git_log tools
tools/http/             # http_fetch: SSRF-guarded, DNS-pinned, no redirects by default, host-injected headers
plugin/, plugin/mcp/    # versioned plugin wire protocol and stdio host; stdio MCP client
runtime/awslambda/      # stdlib-only Lambda custom runtime; WithSignalInterrupt for SIGTERM
adapters/<name>/        # one go.mod each, pure Go: gcpauth (Vertex token rotation), gcs and s3 (cloud stores),
                        #   otel (spans and metrics), sqlite (stores), wasm (wazero plugin runtime)
deploy/aws/, deploy/gcp/ # Dockerfiles, IAM policies and runbooks, placeholders only
docs/, site/            # documentation in Markdown; the website https://al.descoped.io renders it (site/README.md).
                        #   pages.yml builds it on main; `just check` does not cover it
examples/               # morning_brief (start here), fact_checked_digest, local_code_maintenance (cassettes),
                        #   aws_worker (offline stub)
```

Subpackages import the root package, never the reverse. `adapters/*/go.mod` build against the working tree through
`replace github.com/descoped/agent-loops => ../..`. Users of an adapter do not get the `replace`: they get the version in
`require`, which must be the version being released (`.github/scripts/check-release.sh`).

## Invariants (never violate)

- **Public-repo neutrality:** every tracked file, commit and pull request is public. No private repository names, private
  paths, internal URLs, account IDs, personal data or secrets. Plans, reviews, decisions and records of
  use (test runs, deployments, measurements) are kept outside this repository, never in tracked files, commit messages
  or pull requests.
- **One dependency in the root module:** the root `go.mod` requires only `github.com/descoped/llm-client/go`; everything
  else is the standard library (`just deps-check`). A connector that needs a third-party module goes in its own
  `adapters/<name>/go.mod`, pure Go (`CGO_ENABLED=0` tests pass). No cloud or SaaS SDKs, servers or databases in the root.
- **Small core:** root non-test Go stays at or under 2,200 non-blank, non-comment lines (`just loc`; CI repeats the
  number). It is a few lines from the ceiling: make code smaller or put it in a subpackage; raising the ceiling is the
  owner's decision.
- **Fail closed:** strict config decoding (unknown keys refused); Router startup validation (`RefuseAmbiguousRoutes`,
  explicit route resolution for every role and fallback, reasoning and max-output checks, distinct checker on by
  default); failover only on `rate_limited`, `transient`, `upstream_timeout` and `http`, across kinds only on turn 0,
  and never to the same profile after a `quota` error; hard turn, token, wall-clock, web-search and media budgets, with
  the checker's reserve kept from the maker; oversized media is refused, never truncated; a kill switch that cannot be
  reached counts as killed. Every switch over a closed llm-client or agent-loops type is exhaustive (`exhaustive`
  linter, no `default` standing in for cases).
- **Append-only conversations of one provider kind:** `system` and `tools` are fixed for a conversation; messages are
  only appended (the finalize turn appends one fixed user message and keeps the tools); compaction starts a new
  conversation without thinking blocks. The provider kind changes only between conversations: Maker → Checker and Maker
  → fresh revision.
- **Maker ≠ Checker:** the checker resolves to a different model than every authoring role and fallback; checker tools
  must be read-only (`Access.IsReadOnly`); a mechanical verifier's failure is never overridden by an LLM checker.
- **Trust boundaries:** only `Trusted` text (host string or pinned `fs.FS`) reaches the system message; everything else
  is `Untrusted`, framed with its sha256 in user turns, and images and PDFs are always `Untrusted`. Tool `Access` is
  assigned by the host, never self-declared by a plugin or MCP server (MCP defaults to all flags); `ProviderToolAccess`
  does it for tools the provider runs. Tools combining untrusted input, write/exec and egress are refused unless
  `AcceptUntrustedExec` is set.
- **Secrets:** credentials go only through `llm-client` and never appear in traces, errors, logs or fixtures;
  `run_command`, plugins and MCP servers start with a scrubbed environment. OpenTelemetry attributes are allowlisted: no
  prompts, tool arguments or outputs, and no run ids on metrics.
- **Offline tests:** `go test` needs no network and no API keys. LLM calls in tests and examples replay checked-in
  cassettes; live calls happen only behind an explicit flag (`--live`).
- **Pinned CI and owner-gated releases:** pin every GitHub Action by full commit SHA with a `# vX.Y.Z` comment. Changes
  land on `main` through pull requests. Tags (the root module and each `adapters/*` module) only on the owner's word.

## Working in this repository

- **Done means:** `just check` passes, `CHANGELOG.md` has the change under `Unreleased`, and `README.md` says the same
  as the code.
- **Cassettes:** digests cover the whole request, so they are recorded, never written by hand. After a change to what an
  example sends, re-record from its scripted source and commit the result: `RECORD_CASSETTES=1 go test -run
  TestFactCheckedDigestEndToEndOffline ./examples/fact_checked_digest` (and `TestLocalCodeMaintenanceEndToEndOffline`
  for `local_code_maintenance`, `TestMorningBriefEndToEndOffline` for `morning_brief`), then run the tests again without
  the variable.
- **Adapters are separate modules:** run their checks inside the directory with `GOWORK=off` (`just adapters-check` does
  all of them). A local `go.work` is ignored by git and must never be committed.
- **`adapters/s3` and `adapters/gcs` are twins:** same ports, keys and failure rules. A fix in one goes into the other
  in the same pull request, unless the vendor's API makes it different.
- **Cloud integration tests** (`-tags=integration` in those two) need a real or emulated bucket and never run in CI;
  `just adapters-check` only compiles them.
- **Sharing the checkout:** another assistant may work in this checkout at the same time. Leave other sessions'
  uncommitted or untracked files and branches alone; work on your own branch, or in a worktree.

## Releases

One version for the root module and all adapters. Only on the owner's word:

1. Pull request: `## [Unreleased]` in `CHANGELOG.md` becomes `## [X.Y.Z] - date`, every `adapters/*/go.mod` that
   requires the root module requires `vX.Y.Z`, and `X.Y.Z` is set in `adapters/otel/otel.go` (`Version`),
   `plugin/mcp/client.go` (`DefaultClientVersion`) and `docs/guide/plugins.md` (`WithClientInfo`). Check with
   `.github/scripts/check-release.sh X.Y.Z`; the CI job `Release files` runs it for the newest version in the changelog.
   Merge and wait for CI on `main`.
2. Dry run: `gh workflow run release.yml -f version=X.Y.Z`. It must pass before the tag: a published version of a Go
   module cannot be changed or withdrawn.
3. Tag `vX.Y.Z` on `main` and push it. `release.yml` tags the adapters on the same commit, installs every module from
   `proxy.golang.org` and creates the GitHub release from the changelog section. Do not run `go get` for the version
   before the tag exists: the proxy caches "not found" for up to 30 minutes.

## Commands

```sh
just check                # fmt-check, vet, golangci-lint, go test -race, adapters-check, loc, deps-check, actionlint
just test                 # go test -race -count=1 ./...
go test -race -count=1 -run TestName ./verify   # run one test
just adapters-check       # vet, lint, race tests and CGO_ENABLED=0 tests in every adapters/*/go.mod
just loc                  # root non-test SLOC against the ceiling
just deps-check           # root module requires only llm-client
just fmt                  # gofmt -w .
go run ./examples/morning_brief                # offline; --live reads the real front page and calls a model
go run ./examples/fact_checked_digest          # offline end-to-end Maker ≠ Checker run
go run ./examples/local_code_maintenance       # offline; --live needs ANTHROPIC_API_KEY and OPENAI_API_KEY
go run ./examples/aws_worker                   # offline one-shot; a Lambda runtime when AWS_LAMBDA_RUNTIME_API is set
```
