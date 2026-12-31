UNAME_S := $(shell uname -s)
BIN_DIR := bin
BIN := $(BIN_DIR)/pulse
LDFLAGS := -s -w
SDK_FILES := index.html pulse-video-worker.js pulse-video-client.js pulse-audio-worklet.js pulse-viewer.js

.DEFAULT_GOAL := build

.PHONY: help sync-sdk check-sdk-sync build build-macos build-linux test docker clean

help: ## Show available targets
	@grep -E '^[a-zA-Z0-9_-]+:.*##' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  %-16s %s\n", $$1, $$2}'

sync-sdk: ## Copy canonical web/ SDK files into embedded Linux and macOS webui/ directories
	@for f in $(SDK_FILES); do \
		cp web/$$f server/linux/webui/$$f; \
		cp web/$$f server/macos/webui/$$f; \
	done
	@echo "Synced canonical web/ SDK into server/linux/webui and server/macos/webui"

check-sdk-sync: ## Verify embedded Linux and macOS webui/ files match canonical web/
	@for f in $(SDK_FILES); do \
		diff -u web/$$f server/linux/webui/$$f || exit 1; \
		diff -u web/$$f server/macos/webui/$$f || exit 1; \
	done
	@echo "SDK sync verified: web/, server/linux/webui/, and server/macos/webui/ are identical"

build: ## Auto-detect OS and build ./bin/pulse
ifeq ($(UNAME_S),Darwin)
	@$(MAKE) build-macos
else ifeq ($(UNAME_S),Linux)
	@$(MAKE) build-linux
else
	@echo "Unsupported OS: $(UNAME_S). Run 'make build-linux' on Linux or 'make build-macos' on macOS." >&2
	@exit 1
endif

build-macos: ## Build macOS Apple Silicon VideoToolbox host into ./bin/pulse
	@mkdir -p $(BIN_DIR)
	cd server/macos && CGO_ENABLED=1 go build -trimpath -ldflags="$(LDFLAGS)" -o ../../$(BIN) .
	@echo "Built $(BIN) (macOS VideoToolbox host)"

build-linux: ## Build Linux X11 + libx264/NVENC/VAAPI host into ./bin/pulse
	@mkdir -p $(BIN_DIR)
	cd server/linux && CGO_ENABLED=1 go build -trimpath -ldflags="$(LDFLAGS)" -o ../../$(BIN) .
	@echo "Built $(BIN) (Linux X11 + libx264/GPU host)"

test: ## Run Go race tests, canonical Web SDK tests, and SDK sync check
	cd server/linux && go test -race ./...
	cd server/linux-gpu && go test -race ./...
ifeq ($(UNAME_S),Darwin)
	cd server/macos && go test -race ./...
endif
	node web/test-sdk.mjs
	@$(MAKE) check-sdk-sync

docker: ## Build headless Linux sandbox image (pulse-sandbox:latest)
	docker build -t pulse-sandbox:latest .

clean: ## Remove build outputs
	rm -rf $(BIN_DIR)
