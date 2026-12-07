.PHONY: help fmt lint test integration audit run run-origin redis compose-up compose-down docker-build

.DEFAULT: help
help:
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

fmt:
	$(GOLANGCI_LINT) fmt

lint:
	$(GOLANGCI_LINT) run

test:
	go test -race -count=1 -shuffle=on ./...

integration:
	TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration -race -count=1 ./integration/...

audit:
	go mod verify
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

run:
	go run ./cmd/edge --config config.example.toml

run-origin:
	go run ./cmd/origin --bind-addr :8081 --name origin

redis:
	docker run --rm -p 6379:6379 redis:8-alpine

compose-up:
	docker compose up --build

compose-down:
	docker compose down

docker-build:
	docker build -t zerohttp-edge-cache .
