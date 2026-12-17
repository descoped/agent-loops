# agent-loops

Cloud-agnostic, local-first, serverless agent loop orchestrator in Go, built directly on [`descoped/llm-client`](https://github.com/descoped/llm-client).

## Boundary

- **`descoped/llm-client`** owns the wire boundary: validated profiles and credentials, vendor adapters, streaming aggregation, timeouts, `429` retries, observers, and offline cassettes.
- **`descoped/agent-loops`** owns bounded loop orchestration above `llm-client`: fail-closed routing and aliases, shared budgets and kill switches, optimistic-concurrency state stores, fact stores, independent Maker ≠ Checker verification, and hardened zero-dependency local harness connectors.
- **No servers, no databases, no cloud SDKs in core.** The root Go module depends only on `github.com/descoped/llm-client/go` and the Go standard library. Optional heavy adapters live in separate `go.mod` submodules.

## Development

Requires Go 1.26+, [`just`](https://github.com/casey/just), and [`golangci-lint`](https://golangci-lint.run/).

```bash
just check      # fmt-check, vet, lint, test -race, loc ceiling, deps-check, actionlint
just test       # go test -race -count=1 ./...
just lint       # golangci-lint run ./...
just loc        # verify root non-test Go source stays <= 2,000 SLOC (non-blank, non-comment lines)
```

## License

Apache License 2.0 — see [LICENSE](LICENSE).
