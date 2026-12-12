.PHONY: help workspace fmt lint test integration audit run run-origin redis compose-up compose-down docker-build

.DEFAULT: help
help:
	@echo "make workspace"
	@echo "	create a local go.work for zerohttp, config, and contrib"
	@echo "make fmt"
	@echo "	fix code format issues"
	@echo "make lint"
	@echo "	run lint checks"
	@echo "make test"
	@echo "	run unit tests with the race detector"
	@echo "make integration"
	@echo "	run integration tests (requires Docker)"
	@echo "make audit"
	@echo "	run dependency and vulnerability checks"
	@echo "make run"
	@echo "	run the edge with config.example.toml"
	@echo "make run-origin"
	@echo "	run the demo origin on :8081"
	@echo "make redis"
	@echo "	run Redis on :6379"
	@echo "make compose-up"
	@echo "	run the edge, origin, and Redis in Docker"
	@echo "make compose-down"
	@echo "	stop the Docker services"
	@echo "make docker-build"
	@echo "	build the Docker image"

GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

# Local checkouts used to build against the unreleased v2 modules.
ZEROHTTP_DIR ?= ../zerohttp
CONFIG_DIR ?= ../zerohttp-config
CONTRIB_DIR ?= ../zerohttp-contrib

# Temporary scaffolding for unreleased v2 modules. Remove the workspace
# target and local checkouts once the modules resolve from the module proxy.
workspace:
	rm -f go.work go.work.sum
	go work init
	go work edit -go=1.27.0
	go work use .
	@if [ -f "$(ZEROHTTP_DIR)/go.mod" ]; then \
		go work use "$(ZEROHTTP_DIR)"; \
		go work edit -replace=go.zerohttp.dev/zerohttp/v2@v2.0.0="$(ZEROHTTP_DIR)"; \
	fi
	@if [ -f "$(CONFIG_DIR)/go.mod" ]; then \
		go work use "$(CONFIG_DIR)"; \
		go work edit -replace=go.zerohttp.dev/config/v2@v2.0.0="$(CONFIG_DIR)"; \
	fi
	@if [ -f "$(CONTRIB_DIR)/middleware/tracer/otel/go.mod" ]; then \
		go work use "$(CONTRIB_DIR)/middleware/tracer/otel"; \
		go work edit -replace=go.zerohttp.dev/contrib/middleware/tracer/otel/v2@v2.0.0="$(CONTRIB_DIR)/middleware/tracer/otel"; \
	fi
	@if [ -f "$(CONTRIB_DIR)/storage/redis/go.mod" ]; then \
		go work use "$(CONTRIB_DIR)/storage/redis"; \
		go work edit -replace=go.zerohttp.dev/contrib/storage/redis/v2@v2.0.0="$(CONTRIB_DIR)/storage/redis"; \
	fi

fmt: workspace
	$(GOLANGCI_LINT) fmt

lint: workspace
	$(GOLANGCI_LINT) run

test: workspace
	go test -race -count=1 -shuffle=on ./...

integration: workspace
	TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration -race -count=1 ./integration/...

audit: workspace
	go mod verify
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

run: workspace
	go run ./cmd/edge --config config.example.toml

run-origin:
	go run ./cmd/origin --bind-addr :8081 --name origin

redis:
	docker run --rm -p 6379:6379 redis:8-alpine

compose-up:
	docker compose up --build

compose-down:
	docker compose down

docker-build: workspace
	docker build -t zerohttp-edge-cache .
