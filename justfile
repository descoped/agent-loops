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

# Vet, lint, and test optional adapter submodules under adapters/.
adapters-check:
    @for mod in adapters/*/go.mod; do \
        [ -f "$mod" ] || continue; \
        dir=$(dirname "$mod"); \
        echo "Checking submodule $dir"; \
        (cd "$dir" && GOWORK=off go vet ./... && GOWORK=off golangci-lint run ./... && GOWORK=off go test -race -count=1 ./... && CGO_ENABLED=0 GOWORK=off go test -count=1 ./...); \
        if [ "$dir" = "adapters/s3" ] || [ "$dir" = "adapters/gcs" ]; then \
            (cd "$dir" && GOWORK=off go test -tags=integration -c -o /dev/null .); \
        fi; \
    done

# Enforce the 2,200-SLOC ceiling on root non-test Go source files (non-blank, non-comment lines).
loc:
    @total=$(find . -maxdepth 1 -name '*.go' ! -name '*_test.go' -exec cat {} + | awk '!/^[[:space:]]*($|\/\/)/ {n++} END {print n+0}'); \
    echo "Root non-test Go SLOC: $total / 2200"; \
    if [ "$total" -gt 2200 ]; then \
        echo "ERROR: root non-test Go SLOC ($total) exceeds 2200-line ceiling"; \
        exit 1; \
    fi

# Verify root go.mod keeps only github.com/descoped/llm-client/go as its runtime dependency.
deps-check:
    @extra=$(GOWORK=off go list -m all | tail -n +2 | grep -v '^github.com/descoped/llm-client/go ' || true); \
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
check: fmt-check vet lint test adapters-check loc deps-check workflow-lint
