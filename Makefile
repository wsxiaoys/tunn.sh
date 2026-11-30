# tunn.sh — developer Makefile

GO      ?= go
ADDR    ?= :2222
PUBLIC  ?= 127.0.0.1:2222
STATE   ?= .dev
DIST    ?= dist
LDFLAGS ?= -s -w
# Binaries `make sign-clients` signs; empty = the script's default
# (dist/tunn-darwin-arm64).
SIGN_CLIENTS ?=

# Passed through to scripts/sign-clients.sh. Nothing here
# is a secret: CODESIGN_P12 and CODESIGN_P12_PASS_FILE are *paths* to the
# operator's certificate and password file, held outside the tree. The script
# no-ops, exiting 0, when CODESIGN_P12 is unset, so a build without the
# certificate stays green.
export CODESIGN_P12 CODESIGN_P12_PASS_FILE CODESIGN_IDENTIFIER RC_SIGN NOTARY_API_KEY_FILE

# Offline update signing (make sign-updates). TUNN_SIGN_KEY_FILE is a *path* to
# the operator's Ed25519 private key, held outside the tree; UPDATE_VERSION is
# the monotonic release version. scripts/sign-updates.sh no-ops, exiting 0, when
# TUNN_SIGN_KEY_FILE is unset, so a from-source build stays green.
#
# Release flow:
#   go run ./cmd/tunn-sign keygen --out tunn-sign.key      # once; keep the key offline
#   UPDATE_VERSION=20260101120000 \
#   LDFLAGS="-s -w -X tunn.sh/internal/updatesig.BuildVersion=20260101120000 \
#            -X tunn.sh/internal/updatesig.TrustedPubKeys=<base64 public key>" \
#     make dist
#   TUNN_SIGN_KEY_FILE=tunn-sign.key UPDATE_VERSION=20260101120000 make sign-updates
# The server serves dist/*.sig alongside each tunn-<os>-<arch>; a node with the
# public key compiled in then verifies the signature and a strictly increasing
# version before it replaces $cache/tunn.
export TUNN_SIGN_KEY_FILE UPDATE_VERSION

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
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/tunn.sh ./cmd/tunn.sh
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/tunn ./cmd/tunn

## dist: build release binaries into dist/ (linux/amd64 + linux/arm64 + darwin/arm64, static)
.PHONY: dist
dist:
	rm -rf $(DIST)
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn.sh-linux-amd64 ./cmd/tunn.sh
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn.sh-linux-arm64 ./cmd/tunn.sh
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn.sh-darwin-arm64 ./cmd/tunn.sh
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn-linux-amd64 ./cmd/tunn
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn-linux-arm64 ./cmd/tunn
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(DIST)/tunn-darwin-arm64 ./cmd/tunn
	@cd $(DIST) && { if command -v sha256sum >/dev/null 2>&1; then sha256sum tunn.sh-linux-amd64 tunn.sh-linux-arm64 tunn.sh-darwin-arm64 tunn-linux-amd64 tunn-linux-arm64 tunn-darwin-arm64 > SHA256SUMS; else shasum -a 256 tunn.sh-linux-amd64 tunn.sh-linux-arm64 tunn.sh-darwin-arm64 tunn-linux-amd64 tunn-linux-arm64 tunn-darwin-arm64 > SHA256SUMS; fi; }
	@ls -lh $(DIST)

## sign-clients: Developer ID-sign the macOS client in dist/ (no-op without CODESIGN_P12)
.PHONY: sign-clients
sign-clients:
	scripts/sign-clients.sh $(SIGN_CLIENTS)

## sign-updates: offline-sign dist/tunn-<os>-<arch> with the Ed25519 update key (no-op without TUNN_SIGN_KEY_FILE)
.PHONY: sign-updates
sign-updates:
	scripts/sign-updates.sh $(DIST)

## docker: build the server image (packages the dist/ binaries; run `make dist` first)
.PHONY: docker
docker:
	docker build -t tunn.sh:latest .

## test: run the full test suite (unit + e2e), uncached
.PHONY: test
test:
	$(GO) test ./... -count=1

## web: install the web app's dependencies (web/app, app.tunn.sh)
.PHONY: web
web:
	cd web/app && npm ci

## web-dev: run a throwaway relay + node (auto-approved pairing link) and the page on :5173
.PHONY: web-dev
web-dev:
	@echo "open the printed link in a browser"
	$(GO) run ./e2e/webharness --app-url http://localhost:5173 & cd web/app && npx vite --port 5173

## web-build: build the static app into web/app/dist (deploy to Cloudflare Pages)
.PHONY: web-build
web-build:
	cd web/app && npm run build

## web-test: protocol vectors (vitest) + browser e2e (Playwright, Chromium)
.PHONY: web-test
web-test:
	cd web/app && npx vitest run && npx playwright test

## yamux-interop: the browser's yamux lib against the node's (hashicorp/yamux), both ways
.PHONY: yamux-interop
yamux-interop:
	cd e2e/yamuxconformance && npm ci && node run.mjs

## dial-lib: build the embedded dial library (libtunn.dylib + libtunn.h) for the Flutter macOS app (run on macOS)
.PHONY: dial-lib
dial-lib:
	@mkdir -p flutter/macos/Frameworks
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 $(GO) build -buildmode=c-shared -o flutter/macos/Frameworks/libtunn.dylib ./cmd/libtunn
	@ls -lh flutter/macos/Frameworks/libtunn.dylib

## dial-lib-ios: build the embedded dial engine (TunnDial.xcframework) for the Flutter iOS app (run on macOS)
.PHONY: dial-lib-ios
dial-lib-ios:
	sh flutter/tool/build_tunn_dial_ios.sh

## e2e: run only the end-to-end tests, verbosely
.PHONY: e2e
e2e:
	$(GO) test ./e2e/ -count=1 -v

## loadtest: build the load harness and run the local edge load test (no cloud account)
.PHONY: loadtest
loadtest: build
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/loadgen ./e2e/loadgen
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/loadtest ./e2e/loadtest
	./bin/loadtest $(LOADTEST_ARGS)

## preview: render the admin TUI to stdout without SSH (auto light/dark; PREVIEW_THEME=light|dark forces)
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
