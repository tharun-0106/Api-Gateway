# Works from Git Bash on Windows as well as Linux and macOS.

.DEFAULT_GOAL := help
.PHONY: help up down test lint bench chaos

help: ## List targets
	@grep -E '^[a-z ]+:.*## ' $(MAKEFILE_LIST) | sed -E 's/:.*## /\t/'

up: ## Build and start the stack, waiting until every service is healthy
	docker compose up -d --build --wait

down: ## Stop the stack (Postgres data is kept)
	docker compose down

test: ## Run all tests with the race detector
	go test -race ./...

lint: ## Vet and lint
	go vet ./...

bench chaos: ## Not built yet
	@echo "make $@: not implemented yet" >&2; exit 1
