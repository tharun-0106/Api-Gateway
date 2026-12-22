# Works from Git Bash on Windows as well as Linux and macOS.

.DEFAULT_GOAL := help

GOLANGCI_VERSION := v2.16.0
EXE := $(shell go env GOEXE)
# The version is in the file name, so changing the pin installs the new one.
GOLANGCI := bin/golangci-lint-$(GOLANGCI_VERSION)$(EXE)
.PHONY: help up down test lint bench chaos

help: ## List targets
	@grep -E '^[a-z ]+:.*## ' $(MAKEFILE_LIST) | sed -E 's/:.*## /\t/'

up: .env ## Build and start the stack, waiting until every service is healthy
	docker compose up -d --build --wait

# Made once from the example, with a random admin token; never overwritten.
.env:
	sed "s/^ADMIN_TOKEN=.*/ADMIN_TOKEN=$$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')/" .env.example > $@
	@echo "created .env with a random ADMIN_TOKEN"

down: ## Stop the stack (Postgres data is kept)
	docker compose down

test: ## Run all tests with the race detector
	go test -race ./...

lint: $(GOLANGCI) ## Vet and lint
	go vet ./...
	$(GOLANGCI) run

$(GOLANGCI):
	GOBIN="$(CURDIR)/bin" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	mv bin/golangci-lint$(EXE) $@

bench chaos: ## Not built yet
	@echo "make $@: not implemented yet" >&2; exit 1
