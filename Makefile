BINARY := migrator
PKG := github.com/miticojo/gke-hyperdisk-migrator
BIN_DIR := bin
DIST_DIR := dist

# Version metadata (override on the command line: make release VERSION=v0.1.0).
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X $(PKG)/internal/cli.version=$(VERSION) \
	-X $(PKG)/internal/cli.commit=$(COMMIT) \
	-X $(PKG)/internal/cli.date=$(DATE)

# Release target platforms (osx arm64/x64 + linux arm64/x64).
PLATFORMS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64

.PHONY: all build test test-race lint fmt vet tidy clean e2e release help

all: lint test build ## Lint, test, build

build: ## Build the migrator binary into ./bin
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY) ./cmd/migrator

release: ## Build versioned binaries + checksums for all platforms into ./dist (VERSION=...)
	@rm -rf $(DIST_DIR) && mkdir -p $(DIST_DIR)
	@echo "Building $(BINARY) $(VERSION) ($(COMMIT)) for: $(PLATFORMS)"
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		name=$(BINARY)_$(VERSION)_$${os}_$${arch}; \
		echo "  → $$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch \
			go build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/$$name/$(BINARY) ./cmd/migrator || exit 1; \
		cp LICENSE README.md $(DIST_DIR)/$$name/ 2>/dev/null || true; \
		tar -C $(DIST_DIR) -czf $(DIST_DIR)/$$name.tar.gz $$name; \
		rm -rf $(DIST_DIR)/$$name; \
	done
	@cd $(DIST_DIR) && shasum -a 256 *.tar.gz > checksums.txt
	@echo "Artifacts in $(DIST_DIR):" && ls -1 $(DIST_DIR)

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
