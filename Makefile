# Works from Git Bash on Windows as well as Linux and macOS.

.DEFAULT_GOAL := help

GOLANGCI_VERSION := v2.16.0
EXE := $(shell go env GOEXE)
# The version is in the file name, so changing the pin installs the new one.
GOLANGCI := bin/golangci-lint-$(GOLANGCI_VERSION)$(EXE)
.PHONY: help up down demo test lint bench chaos

# Settings from .env, when it exists, so the tests reach the Compose databases.
-include .env
POSTGRES_USER ?= gateway
POSTGRES_PASSWORD ?= gateway
POSTGRES_DB ?= gateway
POSTGRES_HOST_PORT ?= 5433
REDIS_HOST_PORT ?= 6379
# Set these in the environment to test against other servers.
TEST_DATABASE_URL ?= postgres://$(POSTGRES_USER):$(POSTGRES_PASSWORD)@127.0.0.1:$(POSTGRES_HOST_PORT)/$(POSTGRES_DB)?sslmode=disable
TEST_REDIS_URL ?= redis://127.0.0.1:$(REDIS_HOST_PORT)/0

help: ## List targets
	@grep -E '^[a-z ]+:.*## ' $(firstword $(MAKEFILE_LIST)) | sed -E 's/:.*## /\t/'

up: .env ## Build and start the stack, waiting until every service is healthy
	docker compose up -d --build --wait

# Made once from the example, with a random admin token; never overwritten.
.env:
	sed "s/^ADMIN_TOKEN=.*/ADMIN_TOKEN=$$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')/" .env.example > $@
	@echo "created .env with a random ADMIN_TOKEN"

down: ## Stop the stack (Postgres data is kept)
	docker compose down

demo: ## Kill a gateway under load and compare quota with billing (needs `make up`)
	@bash scripts/demo.sh

# Exported rather than written on the command line, so make does not print it.
test: export TEST_DATABASE_URL := $(TEST_DATABASE_URL)
test: export TEST_REDIS_URL := $(TEST_REDIS_URL)
test: ## Run all tests with the race detector (database tests need `make up`)
	go test -race ./...

lint: $(GOLANGCI) ## Vet and lint
	go vet ./...
	$(GOLANGCI) run

$(GOLANGCI):
	GOBIN="$(CURDIR)/bin" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	mv bin/golangci-lint$(EXE) $@

# Crash runs per quota mode, the first seed, how many stacks run side by side, and the
# results file (empty: only print).
RUNS ?= 20
SEED ?= 1
STACKS ?= 2
OUT ?= docs/RESULTS.md

chaos: ## Crash tests on stacks of their own; writes docs/RESULTS.md
	go run ./cmd/chaos -runs $(RUNS) -seed $(SEED) -stacks $(STACKS) -out "$(OUT)"

# Repeats of every measurement, requests per second for the loads at a fixed rate, and
# how long each load warms up and is measured. Then crash runs for each batch setting.
REPEATS ?= 5
RATE ?= 1300
WARM_UP ?= 3s
MEASURE ?= 10s
CRASH_RUNS ?= 10

bench: ## Compare the quota modes and batch settings; writes docs/RESULTS.md
	go run ./cmd/bench -repeats $(REPEATS) -rate $(RATE) -warm-up $(WARM_UP) -measure $(MEASURE) -crash-runs $(CRASH_RUNS) -out "$(OUT)"
