# tunn.sh — developer Makefile

GO      ?= go
ADDR    ?= :2222
PUBLIC  ?= 127.0.0.1:2222
STATE   ?= .dev
LDFLAGS ?= -s -w

.DEFAULT_GOAL := help

## help: show this help
.PHONY: help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'

## dev: build and run the server locally (state in .dev/)
.PHONY: dev
dev: build
	@echo "admin TUI:    ssh -p 2222 127.0.0.1"
	@echo "connect node: ssh -p 2222 127.0.0.1 connect | sh"
	./bin/tunn.sh --rooms $(STATE)/rooms --key $(STATE)/host_ed25519 --addr $(ADDR) --public $(PUBLIC)

## build: compile the server (bin/tunn.sh) and the static client it hands out (bin/tunn)
.PHONY: build
build:
	$(GO) build -o bin/tunn.sh ./cmd/tunn.sh
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/tunn ./cmd/tunn

## test: run the full test suite (unit + e2e), uncached
.PHONY: test
test:
	$(GO) test ./... -count=1

## e2e: run only the end-to-end tests, verbosely
.PHONY: e2e
e2e:
	$(GO) test ./e2e/ -count=1 -v

## preview: render the admin TUI to stdout without SSH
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

## clean: remove build artifacts and local dev state
.PHONY: clean
clean:
	rm -rf bin $(STATE)
