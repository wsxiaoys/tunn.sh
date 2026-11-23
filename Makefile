# tunn.sh — developer Makefile

GO          ?= go
BIN         ?= bin/tunn.sh
PKG         ?= ./cmd/tunn.sh

# Local dev server settings (override on the command line, e.g. make dev DOWN=1MiB/s).
ADDR        ?= :2222
HOST_KEY    ?= .dev/host_ed25519
ALLOWED_KEYS?=
DOWN        ?= 64KB/s
UP          ?= 16KB/s
MAX_CONNS   ?= 3
TUI         ?= true

FLAGS = -addr=$(ADDR) -host-key=$(HOST_KEY) -allowed-keys=$(ALLOWED_KEYS) \
        -down=$(DOWN) -up=$(UP) -max-conns=$(MAX_CONNS) -tui=$(TUI)

.DEFAULT_GOAL := help

## help: show this help
.PHONY: help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'

## dev: run the server locally with dev defaults (open auth)
.PHONY: dev
dev:
	@echo "starting tunn.sh on $(ADDR) (down=$(DOWN) up=$(UP) max-conns=$(MAX_CONNS))"
	@echo "  TUI:     ssh 127.0.0.1 -p $(lastword $(subst :, ,$(ADDR)))"
	@echo "  proxy:   ssh -N -D 1080 127.0.0.1 -p $(lastword $(subst :, ,$(ADDR)))   (-N hides the TUI)"
	@echo "  both:    ssh -D 1080 127.0.0.1 -p $(lastword $(subst :, ,$(ADDR)))"
	$(GO) run $(PKG) $(FLAGS)

## build: compile the binary to bin/tunn.sh
.PHONY: build
build:
	$(GO) build -o $(BIN) $(PKG)

## install: install the binary into GOBIN
.PHONY: install
install:
	$(GO) install $(PKG)

## test: run the full test suite (unit + e2e), uncached
.PHONY: test
test:
	$(GO) test ./... -count=1

## e2e: run only the end-to-end tests, verbosely
.PHONY: e2e
e2e:
	$(GO) test ./e2e/ -count=1 -v

## preview: render the TUI (wide + narrow) to stdout without SSH
.PHONY: preview
preview:
	@PREVIEW=1 $(GO) test ./internal/tui/ -run TestPreview -count=1 -v

## fmt: gofmt all Go files
.PHONY: fmt
fmt:
	$(GO) fmt ./...

## vet: run go vet
.PHONY: vet
vet:
	$(GO) vet ./...

## tidy: tidy go.mod / go.sum
.PHONY: tidy
tidy:
	$(GO) mod tidy

## dev-key: generate a throwaway client key for manual testing
.PHONY: dev-key
dev-key:
	@mkdir -p .dev
	@test -f .dev/id_ed25519 || ssh-keygen -t ed25519 -N "" -q -f .dev/id_ed25519
	@echo "client key ready: .dev/id_ed25519"
	@echo "try:  ssh -i .dev/id_ed25519 -N -D 1080 $$USER@127.0.0.1 -p $(lastword $(subst :, ,$(ADDR)))"

## clean: remove build artifacts and local dev state
.PHONY: clean
clean:
	rm -rf bin .dev
