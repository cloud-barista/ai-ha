# Makefile for AI-HA
#
# Usage:
#   make            # build all binaries into bin/
#   make build      # same as above
#   make test       # run unit tests
#   make demo       # diagnose the aiops-agent scenarios (AIOPS_ENV=<file>),
#                   # with an HTML page in out/demo/report.html
#   make clean      # remove build artifacts

BINARIES    := aiha-framework aiha-agent aiops-agent
BIN_DIR     := bin
MODULE      := github.com/cloud-barista/ai-ha
# Binary started by "make run".
BINARY      := aiha-agent

# aiha-rescue is aiha-agent built with "-tags rescue": the same program without
# the backup engine and repository backends, small enough for the rescue
# environment to download into RAM. It is built separately because its source
# directory does not match its binary name.
RESCUE_SRC  := aiha-agent
RESCUE_BIN  := aiha-rescue

# "make demo" diagnoses these scenarios in order.
# AIOPS_ENV names a file of AIOPS_* settings to source first, a copy of
# conf/template-aiops.env; without it the AI inference layer is off. ARGS go
# to "aiops-agent diagnose", such as ARGS=--no-llm.
DEMO_SCENARIOS := $(sort $(wildcard aiops-agent/scenarios/s*.json))
DEMO_OUT       := out/demo
AIOPS_ENV      ?=

# Version injected into <binary>/cmd.version at link time.
VERSION     ?= dev

GO          ?= go
GOOS        ?= $(shell $(GO) env GOOS)
GOARCH      ?= $(shell $(GO) env GOARCH)

# All dependencies (incl. modernc.org/sqlite and pgx) are pure Go, so the
# binaries are built statically without cgo.
CGO_ENABLED ?= 0

.PHONY: all build build-rescue run demo test test-race fmt vet lint swag tidy clean help

all: build

## build: compile all binaries into bin/
build: build-rescue
	@mkdir -p $(BIN_DIR)
	@for b in $(BINARIES); do \
		CGO_ENABLED=$(CGO_ENABLED) GOOS=$(GOOS) GOARCH=$(GOARCH) \
			$(GO) build -trimpath -ldflags "-s -w -X $(MODULE)/$$b/cmd.version=$(VERSION)" \
			-o $(BIN_DIR)/$$b ./$$b || exit 1; \
		echo "Built $(BIN_DIR)/$$b ($(GOOS)/$(GOARCH), version $(VERSION))"; \
	done

## build-rescue: compile the slim rescue-environment build of aiha-agent
build-rescue:
	@mkdir -p $(BIN_DIR)
	@CGO_ENABLED=$(CGO_ENABLED) GOOS=$(GOOS) GOARCH=$(GOARCH) \
		$(GO) build -trimpath -tags rescue \
		-ldflags "-s -w -X $(MODULE)/$(RESCUE_SRC)/cmd.version=$(VERSION)" \
		-o $(BIN_DIR)/$(RESCUE_BIN) ./$(RESCUE_SRC)
	@echo "Built $(BIN_DIR)/$(RESCUE_BIN) ($(GOOS)/$(GOARCH), version $(VERSION))"

## run: build and run aiha-agent; pass arguments with ARGS="..."
run: build
	@$(BIN_DIR)/$(BINARY) $(ARGS)

## demo: build and diagnose the aiops-agent scenarios; LLM settings from AIOPS_ENV=<file>
demo: build
	@set -e; \
	if [ -n "$(AIOPS_ENV)" ]; then \
		[ -f "$(abspath $(AIOPS_ENV))" ] || { echo "AIOPS_ENV: no file $(AIOPS_ENV)" >&2; exit 1; }; \
		set -a; . "$(abspath $(AIOPS_ENV))"; set +a; \
	fi; \
	$(BIN_DIR)/aiops-agent diagnose --out $(DEMO_OUT) --html $(DEMO_OUT)/report.html $(ARGS) $(DEMO_SCENARIOS)

## test: run unit tests (PostgreSQL tests run when AIHA_TEST_DB_DSN is set)
test:
	$(GO) test ./...

## test-race: run unit tests with the race detector (requires cgo)
test-race:
	CGO_ENABLED=1 $(GO) test -race ./...

## fmt: format all source files
fmt:
	$(GO) fmt ./...

## vet: run go vet
vet:
	$(GO) vet ./...

## lint: run golangci-lint
lint:
	golangci-lint run ./...

## swag: regenerate the OpenAPI document from the handler annotations
swag:
	$(GO) tool swag init -g pkg/api/rest/server.go -d ./ -o pkg/api/rest/docs \
		--outputTypes json,yaml --parseDependency false

## tidy: sync go.mod / go.sum
tidy:
	$(GO) mod tidy

## clean: remove build artifacts
clean:
	$(GO) clean
	rm -rf $(BIN_DIR)

## help: list available targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'
