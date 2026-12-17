set shell := ["bash", "-euo", "pipefail", "-c"]

# Default recipe runs the full offline verification suite.
default: check

# Format all Go files in place.
fmt:
    gofmt -w .

# Fail if any Go file is not gofmt-clean.
fmt-check:
    @unformatted=$(gofmt -l .); \
    if [ -n "$unformatted" ]; then \
        echo "Unformatted Go files:"; \
        echo "$unformatted"; \
        exit 1; \
    fi

# Run go vet across all packages.
vet:
    go vet ./...

# Run golangci-lint (including exhaustive checks).
lint:
    golangci-lint run ./...

# Run all offline tests with the race detector.
test:
    go test -race -count=1 ./...

# Enforce the 1,500-LOC ceiling on root non-test Go source files.
loc:
    @total=$(find . -maxdepth 1 -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l | tr -d ' '); \
    echo "Root non-test Go LOC: $total / 1500"; \
    if [ "$total" -gt 1500 ]; then \
        echo "ERROR: root non-test Go LOC ($total) exceeds 1500-line ceiling"; \
        exit 1; \
    fi

# Verify root go.mod keeps only github.com/descoped/llm-client/go as its runtime dependency.
deps-check:
    @extra=$(go list -m all | tail -n +2 | grep -v '^github.com/descoped/llm-client/go ' || true); \
    if [ -n "$extra" ]; then \
        echo "ERROR: unexpected root module dependency:"; \
        echo "$extra"; \
        exit 1; \
    fi

# Validate GitHub Actions workflows when actionlint is available.
workflow-lint:
    @if command -v actionlint >/dev/null 2>&1; then \
        actionlint; \
    else \
        echo "actionlint not installed; skipping local workflow lint"; \
    fi

# Run the complete local verification gate.
check: fmt-check vet lint test loc deps-check workflow-lint
