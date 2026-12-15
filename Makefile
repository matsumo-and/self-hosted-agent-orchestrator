GO ?= go
# Pinned to match CI; `go run` avoids a stale locally installed binary.
GOLANGCI_LINT ?= GOFLAGS= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0

.PHONY: build test lint run web-dev web-build web-check check e2e-fake e2e-real install uninstall

build:
	$(GO) build -o bin/orchestrator ./cmd/orchestrator

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI_LINT) run ./...

run:
	$(GO) run ./cmd/orchestrator

web-dev:
	cd web && pnpm dev

web-build:
	cd web && pnpm build

web-check:
	cd web && pnpm lint && pnpm typecheck

# Everything CI checks except the security workflow.
check: lint test web-check e2e-fake

# End-to-end run of the binary with the fake agent CLI (free, ~30s).
e2e-fake:
	scripts/e2e.sh

# Build and install under $ORCH_HOME/app and (re)load the launchd jobs (docs/operations.md).
install:
	scripts/install.sh

uninstall:
	scripts/uninstall.sh

# End-to-end run with the real `claude` CLI. Costs money (~$0.2 with sonnet).
e2e-real:
	E2E_RUNTIME=real scripts/e2e.sh
