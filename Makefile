.PHONY: help run test build build-linux-amd64 build-linux-arm64 build-windows build-all release deploy clean

VERSION ?= latest
BINARY_NAME := sea-value-job
DEPLOY_DIR := deploy
BIN_DIR := bin

.DEFAULT_GOAL := help

help: ## Show available make commands
	@echo "Sea Value Job Service - Makefile Commands:"
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

run: ## Run service locally
	go run ./cmd

test: ## Run Go unit tests
	go test ./...

build: ## Build binary for current OS/Arch into ./bin/
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -ldflags="-s -w" -o $(BIN_DIR)/$(BINARY_NAME) ./cmd
	@echo "✅ Built $(BIN_DIR)/$(BINARY_NAME)"

build-linux-amd64: ## Build Linux amd64 binary into ./deploy/
	@mkdir -p $(DEPLOY_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o $(DEPLOY_DIR)/$(BINARY_NAME)-linux-amd64 ./cmd
	@echo "✅ Built $(DEPLOY_DIR)/$(BINARY_NAME)-linux-amd64"

build-linux-arm64: ## Build Linux arm64 binary into ./deploy/
	@mkdir -p $(DEPLOY_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o $(DEPLOY_DIR)/$(BINARY_NAME)-linux-arm64 ./cmd
	@echo "✅ Built $(DEPLOY_DIR)/$(BINARY_NAME)-linux-arm64"

build-windows: ## Build Windows amd64 binary and installer into ./deploy/
	@mkdir -p $(DEPLOY_DIR)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o $(DEPLOY_DIR)/$(BINARY_NAME)-windows-amd64.exe ./cmd
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o $(DEPLOY_DIR)/install.exe ./$(DEPLOY_DIR)/installer
	@echo "✅ Built Windows binaries in $(DEPLOY_DIR)/"

build-all: build-linux-amd64 build-linux-arm64 build-windows ## Build all release binaries (Linux amd64/arm64 + Windows)

release: build-all ## Build all binaries and upload release to S3/R2 (e.g. make release VERSION=v1.0.1)
	@echo "☁️ Uploading release [$(VERSION)]..."
	go run ./$(DEPLOY_DIR)/uploader/main.go -version "$(VERSION)"
	@echo "🎉 Release [$(VERSION)] uploaded successfully!"

deploy: release ## Alias for 'make release'

clean: ## Remove local ./bin build directory
	rm -rf $(BIN_DIR)
	@echo "🧹 Cleaned $(BIN_DIR)/"
