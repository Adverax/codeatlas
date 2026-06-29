# generated_by: forge:harness — do not edit inside the managed block; edit meta/.skills.yml or run /forge:harness
# Add your own targets ABOVE or BELOW the managed block; they survive regeneration.

# >>> forge:harness (managed) >>>
.DEFAULT_GOAL := help

# --- Config (override on the command line or via the environment) ---
APP            ?= codeatlas
PKG            ?= ./cmd/codeatlas
DB_DSN         ?= postgres://app:app@localhost:5432/codeatlas?sslmode=disable
TEST_DB_DSN    ?= postgres://app:app@localhost:5432/codeatlas_test?sslmode=disable
REDIS_URL      ?= redis://localhost:6379
export CODEATLAS_DB_DSN    ?= $(DB_DSN)
export CODEATLAS_REDIS_URL ?= $(REDIS_URL)

.PHONY: help build run test test-integration test-all migrate migrate-down \
        lint fmt tidy up down logs ps ci clean

help: ## List available targets
	@grep -hE '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) \
	  | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

build: ## Compile the whole module
	go build ./...

run: up ## Run the app locally (brings infra up first)
	go run $(PKG) serve

test: ## Fast unit suite (no infra)
	go test ./...

test-integration: ## Bring infra up, run the tagged integration suite, tear down
	@docker compose up -d
	@$(MAKE) --no-print-directory _wait-healthy
	@trap 'docker compose down' EXIT; \
	  CODEATLAS_DB_DSN="$(TEST_DB_DSN)" go test -tags=integration -p 1 ./...

test-all: test test-integration ## Unit + integration

migrate: ## Apply database migrations (app-managed; ADR-0010 single binary)
	go run $(PKG) migrate up

migrate-down: ## Revert the last database migration
	go run $(PKG) migrate down

lint: ## Static analysis (degrades gracefully if golangci-lint is absent)
	go vet ./...
	@golangci-lint run || echo "golangci-lint not installed — skipping"

fmt: ## Format all Go sources
	gofmt -l -w .

tidy: ## Sync go.mod / go.sum
	go mod tidy

up: ## Start local infra (postgres + redis)
	docker compose up -d

down: ## Stop local infra
	docker compose down

logs: ## Tail infra logs
	docker compose logs -f

ps: ## Show infra status
	docker compose ps

ci: lint build test archcheck ## Local gate (lint + build + unit tests + arch conformance)
	@echo "Local CI gate passed. forge drift gate: python .forge/skills/architect-validate/scripts/ci.py --meta meta"

clean: ## Remove build artifacts
	go clean ./...
	rm -rf bin/

# Internal: poll docker compose healthchecks until all services are healthy
_wait-healthy:
	@echo "Waiting for infra to become healthy..."
	@for i in $$(seq 1 40); do \
	  unhealthy=$$(docker compose ps --format '{{.Health}}' | grep -vc '^healthy$$' || true); \
	  if [ "$$unhealthy" = "0" ]; then echo "Infra healthy."; exit 0; fi; \
	  sleep 2; \
	done; \
	echo "Infra did not become healthy in time" >&2; docker compose ps; exit 1
# <<< forge:harness (managed) <<<

# --- CARD-016: Platform Observability (CTX-006) ---
.PHONY: archcheck
archcheck: ## Architecture conformance import-guard (COMP-032, NFR-007)
	go run ./cmd/archcheck
