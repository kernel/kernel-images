SHELL := /bin/bash
.PHONY: oapi-generate repl-help-generate repl-help-check runtime-typecheck build dev test test-unit test-runtime test-e2e clean

BIN_DIR ?= $(CURDIR)/bin
RECORDING_DIR ?= $(CURDIR)/recordings

$(BIN_DIR):
	mkdir -p $(BIN_DIR)

$(RECORDING_DIR):
	mkdir -p $(RECORDING_DIR)

# Generate Go code from the OpenAPI spec
# 1. Convert 3.1 → 3.0 since oapi-codegen doesn't support 3.1 yet (https://github.com/oapi-codegen/oapi-codegen/issues/373)
# 2. Run oapi-codegen with our config. `go run pkg@version` pins the version and builds it
#    with its own dependencies, not this module's kin-openapi, which v2.6.0 can't compile against.
# 3. go mod tidy to pull deps
runtime-typecheck:
	npm ci --ignore-scripts --no-audit --no-fund --prefix ./runtime
	npm run typecheck --prefix ./runtime

repl-help-generate:
	node --no-warnings ./scripts/replhelp/main.mjs

repl-help-check:
	node --no-warnings ./scripts/replhelp/main.mjs --check

oapi-generate: repl-help-generate
	pnpm i -g @apiture/openapi-down-convert
	openapi-down-convert --input openapi.yaml --output openapi-3.0.yaml --allOf
	go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.6.0 -config ./oapi-codegen.yaml ./openapi-3.0.yaml
	@echo "Fixing oapi-codegen issue https://github.com/oapi-codegen/oapi-codegen/issues/1764..."
	go run ./scripts/oapi/patch_sse_methods -file ./lib/oapi/oapi.go -expected-replacements 4
	go fmt ./lib/oapi/oapi.go
	go generate ./lib/events/...
	go mod tidy

build: | $(BIN_DIR)
	go build -o $(BIN_DIR)/api ./cmd/api

dev: build $(RECORDING_DIR)
	OUTPUT_DIR=$(RECORDING_DIR) DISPLAY_NUM=$(DISPLAY_NUM) ./bin/api

# `test` runs Go unit, runtime unit, and e2e tests. The suites are split so
# callers (e.g. the Hypeman CI job) can run just the e2e suite, and so e2e logs
# stream as they run instead of waiting for all unit tests to complete.
test: test-unit test-runtime test-e2e

test-unit:
	go vet ./...
	go test -v -race $$(go list ./... | grep -v /e2e$$)

test-runtime: runtime-typecheck repl-help-check
	node --experimental-vm-modules --test runtime/*.test.ts

test-e2e:
	@echo ""
	@echo "=== Running e2e tests (this may take a few minutes) ==="
	@echo ""
	go test -v -race -count=1 -timeout 120m ./e2e/

clean:
	@rm -rf $(BIN_DIR)
	@rm -f openapi-3.0.yaml
	@echo "Clean complete"

DISPLAY_NUM := $(shell \
	if [ "$$(uname)" = "Linux" ]; then \
		echo "1"; \
	elif [ "$$(uname)" = "Darwin" ]; then \
		ffmpeg -f avfoundation -list_devices true -i "" 2>&1 | grep "Capture screen" | head -1 | sed 's/.*\[\([0-9]*\)\].*/\1/' 2>/dev/null || echo "2"; \
	else \
		echo "0"; \
	fi)
