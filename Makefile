# Use Go and PostgreSQL 16 (PG_BIN or PATH). Only contract builds need Node.js.
SHELL := /bin/bash
GO := nice go
P ?= 6
BENCH_ARGS ?=

.PHONY: build setup test check-artifacts report demo bench bench-smoke clean

build:
	$(GO) build -p $(P) -o bin/ ./cmd/...

# Recompile the contracts with the pinned compiler.
setup:
	cd contracts && npm ci --ignore-scripts --no-audit --no-fund && node build.js

# If the compiler is missing, say which check we skipped and how to run it.
check-artifacts:
	@if [ -d contracts/node_modules ]; then cd contracts && node build.js --check; \
	else echo "SKIPPED: artifacts not compared with sources; run 'make setup' first"; fi

test: build check-artifacts
	$(GO) vet ./...
	$(GO) test -count=1 -p $(P) ./...

report: build
	WRITE_REPORT=1 $(GO) test -count=1 -run RuleMatrix ./contracts/test

demo: build
	./bin/lab demo

bench: build
	./bin/lab bench $(BENCH_ARGS)

bench-smoke: build
	nice ./bin/lab bench -invoices 20 -clients 1,10 -label "smoke run on a shared machine"

clean:
	rm -rf bin
