GO ?= go

.PHONY: build test lint run web-dev web-build check

build:
	$(GO) build -o bin/orchestrator ./cmd/orchestrator

test:
	$(GO) test -race -count=1 ./...

lint:
	golangci-lint run

run:
	$(GO) run ./cmd/orchestrator

web-dev:
	cd web && pnpm dev

web-build:
	cd web && pnpm build

check: lint test
	cd web && pnpm lint && pnpm typecheck
