---
title: "Contributing and quality gates"
description: "Prerequisites, just recipes, linter configuration, enforced limits, CI jobs and adapter module setup."
order: 2
---

# Contributing and quality gates

Changes reach `main` through pull requests. Run `just check` before opening one. It runs the formatting check, `go vet`,
`golangci-lint`, race tests, the adapter checks and the checks of the [enforced limits](#enforced-limits). The tests
need no API keys and make no external requests.

## Prerequisites

- Go 1.26 or later ([go.mod](../../go.mod))
- [`just`](https://github.com/casey/just)
- [`golangci-lint`](https://golangci-lint.run/) v2 (CI uses v2.16.0)
- `git`, for the tests of `tools/git` and the examples
- `actionlint` (optional; `just workflow-lint` skips the check without it)

## Just recipes

The [justfile](../../justfile) defines the local commands. `just` without arguments runs `check`.

| Recipe | Action |
| --- | --- |
| `just fmt` | Formats all Go files with `gofmt -w .` |
| `just fmt-check` | Fails if `gofmt -l .` lists a file |
| `just vet` | `go vet ./...` in the root module |
| `just lint` | `golangci-lint run ./...` in the root module |
| `just test` | `go test -race -count=1 ./...` in the root module |
| `just adapters-check` | `go vet`, `golangci-lint`, race tests and `CGO_ENABLED=0` tests in every adapter module; compiles the integration tests of `s3` and `gcs` |
| `just loc` | Fails if the root package exceeds 2,200 lines of code |
| `just deps-check` | Fails if the root module depends on any module except `github.com/descoped/llm-client/go` |
| `just workflow-lint` | Runs `actionlint` on the GitHub Actions workflows |
| `just check` | `fmt-check`, `vet`, `lint`, `test`, `adapters-check`, `loc`, `deps-check` and `workflow-lint` |

Run one test, or the tests of one adapter:

```bash
go test -race -count=1 -run TestName ./verify
cd adapters/sqlite && GOWORK=off go test -race -count=1 ./...
```

`GOWORK=off` makes an adapter resolve against its own `go.mod`. Git ignores a local `go.work` file. Do not commit one.

## Linter configuration

[.golangci.yml](../../.golangci.yml) enables the `gofmt` formatter, the `standard` linter set and these linters:

| Linter | Check |
| --- | --- |
| `bodyclose` | HTTP response bodies are closed (not in `_test.go` files) |
| `errorlint` | Errors are wrapped with `%w` and compared with `errors.Is` and `errors.As` |
| `exhaustive` | `switch` statements and map literals over enum types list every value, also when a `default` case exists |
| `misspell` | Common spelling mistakes |
| `nilerr` | No `nil` return after a non-nil error check |
| `noctx` | HTTP requests, commands and network calls use a context (not in `_test.go` files) |

## Enforced limits

- **Root package size:** at most 2,200 lines of code. `just loc` and CI count the lines of `*.go` in the repository
  root, without `_test.go` files, blank lines and lines that start with `//`. Place optional code in a subpackage or an
  adapter module.
- **Root dependencies:** `github.com/descoped/llm-client/go` and the standard library only. `just deps-check` and CI
  verify the module list.

See [Architecture and module layout](./architecture.md#placement-of-new-code) for the placement of new code.

## CI workflows

[ci.yml](../../.github/workflows/ci.yml) runs on pull requests and pushes to `main` that change Go files, `go.mod`,
`go.sum`, `.golangci.yml`, the `justfile`, `ci.yml`, non-Markdown files in `.github/scripts/`, `CHANGELOG.md` or
`docs/guide/plugins.md`. It also supports manual runs.

| Job | Matrix | Checks |
| --- | --- | --- |
| `go` | `floor` (Go version of `go.mod`), `latest` (stable Go) | `gofmt`, `go vet`, race tests and both enforced limits; `golangci-lint` in `latest` only |
| `adapters` | One entry per directory in `adapters/`, on stable Go | `go vet`, race tests, `CGO_ENABLED=0` tests and `golangci-lint`, all with `GOWORK=off` |
| `release-files` | none | `.github/scripts/check-release.sh`: changelog, adapter modules and version strings |

[claude.yml](../../.github/workflows/claude.yml) posts an automated review when a pull request is opened or reopened.
Later pushes do not start a new review. Pull requests that change only `docs/`, `site/` or other excluded paths get no
review. The workflow also answers comments that mention `@claude`, from the owner, organisation members and
collaborators only.

[pages.yml](../../.github/workflows/pages.yml) builds the website from `docs/` and `site/`, checks its links and its
layout, and deploys it on pushes to `main`. On pull requests, it runs only when the site's packages change. To check a
documentation change, run in `site/`:

```bash
pnpm install
pnpm build
pnpm check-links
pnpm exec playwright-core install --only-shell chromium webkit   # once
pnpm check:screens
```

[release.yml](../../.github/workflows/release.yml) starts on a tag `v<version>` on `main`, which only the owner creates.
It tags the adapter modules at the same version, installs every module from `proxy.golang.org` and creates the GitHub
release from `CHANGELOG.md`.

## New adapter modules

An integration with a third-party Go module goes in its own adapter module:

1. Create `adapters/<name>/` with its own `go.mod`. Use pure Go dependencies: the tests must pass with `CGO_ENABLED=0`.
2. Require a published version of `github.com/descoped/agent-loops` and add
   `replace github.com/descoped/agent-loops => ../..`. The `replace` directive applies only inside this repository, so
   `go get` of the adapter fails if the required version does not exist.
3. Add the directory to the `adapters` matrix in [ci.yml](../../.github/workflows/ci.yml). `just adapters-check` finds
   it without configuration.

## Tests and cassettes

- Tests run without network access and API keys. Use `llm-client` cassettes, the in-memory stores of `store` or
  loopback `httptest` servers. See [Testing and cassettes](../guide/testing-and-cassettes.md).
- Cassettes are recorded, never edited: each entry is keyed by the digest of the whole request. After a change to the
  requests of an example, record its cassettes again and run the tests without the variable:

  ```bash
  RECORD_CASSETTES=1 go test -run TestMorningBriefEndToEndOffline ./examples/morning_brief
  RECORD_CASSETTES=1 go test -run TestFactCheckedDigestEndToEndOffline ./examples/fact_checked_digest
  RECORD_CASSETTES=1 go test -run TestLocalCodeMaintenanceEndToEndOffline ./examples/local_code_maintenance
  ```

- The integration tests of `adapters/s3` and `adapters/gcs` (`-tags=integration`) need a bucket or an emulator. CI does
  not run them.
- Tests compile WebAssembly plugins from source. Do not commit `.wasm` files.

## Repository rules

- Add each change to `Unreleased` in [CHANGELOG.md](../../CHANGELOG.md), and update [README.md](../../README.md) and the
  documentation when behaviour changes.
- Keep code, tests, fixtures, documentation and commit messages free of credentials, personal data, cloud account IDs,
  internal URLs and private repository names.
- Pin each GitHub Action by its full commit SHA with a `# vX.Y.Z` comment.
