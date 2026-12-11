[private]
default:
    @just --list

# Build the ksync binary into ./ksync.
build:
    CGO_ENABLED=0 go build -o ksync ./cmd/ksync

# Run all tests (includes internal/leakcheck, the no-leak guard).
test:
    go test ./...

# Run all tests under the race detector. Kept separate from `test`/`pre-commit`
# (it needs cgo and runs ~2-3x slower); CI runs it on every push/PR.
test-race:
    CGO_ENABLED=1 go test -race ./...

# Static checks: gofmt gate + go vet + (advisory) golangci-lint.
check:
    @u="$(gofmt -l cmd internal)"; if [ -n "$u" ]; then echo "gofmt needed:"; echo "$u"; exit 1; fi
    go vet ./...
    golangci-lint run ./... || true

# Scan the repo for machine-local identifiers (see AGENTS.md, leakage rule).
leakcheck:
    go test ./internal/leakcheck/

# Commit gate: build, gofmt, vet and tests, including the leak guard.
pre-commit: build
    @u="$(gofmt -l cmd internal)"; if [ -n "$u" ]; then echo "gofmt needed:"; echo "$u"; exit 1; fi
    go vet ./...
    go test ./...

# Build the flake package; the commit hook runs this for dependency and flake changes.
nix-build:
    nix build .#ksync --no-link --print-build-logs

# Format Go sources.
fmt:
    go fmt ./...
