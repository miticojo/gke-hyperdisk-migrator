BINARY := migrator
PKG := github.com/giorgioc/gke-hyperdisk-migrator
BIN_DIR := bin

.PHONY: all build test test-race lint fmt vet tidy clean e2e help

all: lint test build ## Lint, test, build

build: ## Build the migrator binary into ./bin
	@mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/$(BINARY) ./cmd/migrator

test: ## Run unit tests
	go test ./...

test-race: ## Run unit tests with the race detector
	go test -race ./...

vet: ## go vet
	go vet ./...

fmt: ## Format all Go files
	gofmt -w .

lint: vet ## Run vet (+ golangci-lint if installed)
	@command -v golangci-lint >/dev/null 2>&1 && golangci-lint run ./... || echo "golangci-lint not installed; ran go vet only"

tidy: ## Tidy modules
	go mod tidy

clean: ## Remove build artifacts
	rm -rf $(BIN_DIR) dist

# E2E runs the full Copy-Migrate cycle against a real GKE cluster.
# Requires the env vars below and a kube-context + GCP credentials with the
# permissions listed in docs/e2e.md. See that file before running.
e2e: ## Run e2e tests against a real GKE cluster (see docs/e2e.md)
	MIGRATOR_E2E_PROJECT?=$(MIGRATOR_E2E_PROJECT) \
	go test -tags e2e -timeout 45m -v ./test/e2e/...

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'
