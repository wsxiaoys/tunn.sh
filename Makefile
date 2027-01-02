# tunn.sh — developer Makefile

GO      ?= go
ADDR    ?= :2222
PUBLIC  ?= 127.0.0.1:2222
STATE   ?= .dev
DIST    ?= dist
BUILD_TS ?=
LDFLAGS ?= -s -w
EFFECTIVE_LDFLAGS = $(LDFLAGS)$(if $(strip $(BUILD_TS)), -X tunn.sh/internal/buildinfo.BuildTime=$(strip $(BUILD_TS)))
# Binaries `make sign-clients` signs; defaults to core tunn + tunn-app macOS
# arm64 binaries so operator-local signing stays in sync with release.yml.
SIGN_CLIENTS ?= $(DIST)/tunn-darwin-arm64 $(DIST)/tunn-app-darwin-arm64

# Passed through to scripts/sign-clients.sh. Nothing here
# is a secret: CODESIGN_P12 and CODESIGN_P12_PASS_FILE are *paths* to the
# operator's certificate and password file, held outside the tree. The script
# no-ops, exiting 0, when CODESIGN_P12 is unset, so a build without the
# certificate stays green.
#
# The TUNN_ASC_* / TUNN_IOS_* / TUNN_PLAY_* / DRY_RUN variables pass through to
# scripts/release-ios.sh and scripts/play-upload.sh the same way: keys are only
# ever *paths* (TUNN_ASC_KEY_FILE, TUNN_PLAY_SA_FILE), and the scripts no-op,
# exiting 0, when unset.
export CODESIGN_P12 CODESIGN_P12_PASS_FILE CODESIGN_IDENTIFIER RC_SIGN NOTARY_API_KEY_FILE
export TUNN_ASC_KEY_FILE TUNN_ASC_KEY_ID TUNN_ASC_KEY_ISSUER
export TUNN_IOS_UPLOADER TUNN_IOS_BUILD_NAME TUNN_IOS_BUILD_NUMBER TUNN_IOS_SKIP_DIAL TUNN_IOS_APP_ID
export TUNN_IOS_PROFILE_NAME TUNN_IOS_PROFILE_UUID TUNN_IOS_NSE_PROFILE_NAME TUNN_IOS_NSE_PROFILE_UUID TUNN_IOS_LA_PROFILE_NAME TUNN_IOS_LA_PROFILE_UUID TUNN_IOS_SE_PROFILE_NAME TUNN_IOS_SE_PROFILE_UUID TUNN_IOS_PT_PROFILE_NAME TUNN_IOS_PT_PROFILE_UUID
export TUNN_PLAY_SA_FILE TUNN_PLAY_BUNDLE TUNN_PLAY_PACKAGE TUNN_PLAY_TRACK TUNN_PLAY_STATUS TUNN_PLAY_RELEASE_NOTES TUNN_PLAY_TIMEOUT TUNN_PLAY_API_BASE TUNN_PLAY_UPLOAD_BASE TUNN_PLAY_TOKEN_URL
export DRY_RUN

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

## build: build the web UI and compile the server (bin/tunn.sh) and static client (bin/tunn); plain `go build` embeds a placeholder panel
.PHONY: build
build: webui
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o bin/tunn.sh ./cmd/tunn.sh
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o bin/tunn ./cmd/tunn
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o bin/tunn-app ./cmd/tunn-app

DIST_CLIENT_SPECS := \
	linux:amd64:tunn-linux-amd64:./cmd/tunn \
	linux:arm64:tunn-linux-arm64:./cmd/tunn \
	darwin:arm64:tunn-darwin-arm64:./cmd/tunn \
	windows:amd64:tunn-windows-amd64.exe:./cmd/tunn \
	windows:arm64:tunn-windows-arm64.exe:./cmd/tunn

DIST_EXT_SPECS := \
	linux:amd64:tunn-app-linux-amd64:./cmd/tunn-app \
	linux:arm64:tunn-app-linux-arm64:./cmd/tunn-app \
	darwin:arm64:tunn-app-darwin-arm64:./cmd/tunn-app \
	windows:amd64:tunn-app-windows-amd64.exe:./cmd/tunn-app \
	windows:arm64:tunn-app-windows-arm64.exe:./cmd/tunn-app

DIST_SERVER_SPECS := \
	linux:amd64:tunn.sh-linux-amd64:./cmd/tunn.sh

## dist-clients: build the tunn clients into dist/ (linux/amd64 + linux/arm64 + darwin/arm64 + windows/amd64 + windows/arm64, static)
.PHONY: dist-clients
dist-clients: webui
	rm -rf $(DIST)
	mkdir -p $(DIST)
	@set -eu; \
	rc=0; pids=""; \
	for spec in $(DIST_CLIENT_SPECS) $(DIST_EXT_SPECS); do \
		os=$${spec%%:*}; rest=$${spec#*:}; arch=$${rest%%:*}; rest=$${rest#*:}; out=$${rest%%:*}; pkg=$${rest#*:}; \
		echo "CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o $(DIST)/$$out $$pkg"; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o "$(DIST)/$$out" "$$pkg" & \
		pids="$$pids $$!"; \
	done; \
	for pid in $$pids; do wait "$$pid" || rc=1; done; \
	exit $$rc

## dist: build all release binaries into dist/ (the 5 clients + linux/amd64 server) in one parallel wave
.PHONY: dist
dist: webui
	rm -rf $(DIST)
	mkdir -p $(DIST)
	@set -eu; \
	rc=0; pids=""; \
	for spec in $(DIST_CLIENT_SPECS) $(DIST_EXT_SPECS) $(DIST_SERVER_SPECS); do \
		os=$${spec%%:*}; rest=$${spec#*:}; arch=$${rest%%:*}; rest=$${rest#*:}; out=$${rest%%:*}; pkg=$${rest#*:}; \
		echo "CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o $(DIST)/$$out $$pkg"; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o "$(DIST)/$$out" "$$pkg" & \
		pids="$$pids $$!"; \
	done; \
	for pid in $$pids; do wait "$$pid" || rc=1; done; \
	exit $$rc
	$(GO) run ./internal/selfupdate/cmd/signmanifest --unsigned --dir $(DIST) --out $(DIST)/manifest.json
	$(GO) run ./internal/selfupdate/cmd/signmanifest --ext --unsigned --dir $(DIST) --out $(DIST)/manifest-ext.json
	@ls -lh $(DIST)

## sign-clients: Developer ID-sign the macOS client in dist/ (no-op without CODESIGN_P12; run before generating or signing dist/manifest.json)
.PHONY: sign-clients
sign-clients:
	scripts/sign-clients.sh $(SIGN_CLIENTS)

## docker: build the server image (packages the dist/ binaries; run `make dist` first)
.PHONY: docker
docker:
	docker build -t tunn.sh:latest .

## test: run the full test suite (unit + e2e), uncached
.PHONY: test
test:
	$(GO) test ./... -count=1

FUZZTIME  ?= 15s
FUZZ_PKGS ?= ./internal/tun ./internal/x/link ./internal/x/link/internal/resume ./internal/exit ./internal/sshconfig ./internal/x/stun ./internal/edgehttp ./cmd/tunn-app/internal/muxer ./internal/ssh443

## fuzz: run all Go native fuzz targets across parser packages (override FUZZTIME=30s)
.PHONY: fuzz
fuzz:
	@set -eu; \
	for pkg in $(FUZZ_PKGS); do \
		tests=$$($(GO) test -list '^Fuzz' "$$pkg" | grep '^Fuzz' || true); \
		for fn in $$tests; do \
			echo "=== fuzz $$pkg :: $$fn (FUZZTIME=$(FUZZTIME)) ==="; \
			$(GO) test -run '^$$' -fuzz "^$${fn}\$$" -fuzztime="$(FUZZTIME)" "$$pkg"; \
		done; \
	done

## ffi-exports: regenerate iOS export list, xcconfig, and Dart/Swift/C FFI bindings from cmd/libtunn/export.go
.PHONY: ffi-exports
ffi-exports:
	$(GO) generate ./cmd/libtunn

PIGEON_INPUTS := $(sort $(wildcard flutter/pigeons/*.dart))

## pigeon: regenerate all Pigeon platform bridges from flutter/pigeons/
.PHONY: pigeon
pigeon:
	@set -e; for f in $(patsubst flutter/%,%,$(PIGEON_INPUTS)); do \
		echo "cd flutter && $(DART) run pigeon --input $$f"; \
		(cd flutter && $(DART) run pigeon --input "$$f"); \
	done

## dial-lib: build the embedded dial library (libtunn.dylib + libtunn.h) for the Flutter macOS app (run on macOS; override GOARCH=...)
.PHONY: dial-lib
dial-lib:
	sh flutter/tool/build_tunn_dial.sh

## dial-lib-ios: build the embedded dial engine (TunnDial.xcframework) for the Flutter iOS app (run on macOS)
.PHONY: dial-lib-ios
dial-lib-ios:
	sh flutter/tool/build_tunn_dial_ios.sh

## dial-lib-android: build the embedded dial/proxy library (libtunn.so) for the Flutter Android app
.PHONY: dial-lib-android
dial-lib-android:
	sh flutter/tool/build_tunn_dial_android.sh

## dial-lib-linux: build the embedded dial library (bin/libtunn.so) for headless Linux QA tests
.PHONY: dial-lib-linux
dial-lib-linux:
	@mkdir -p bin
	CGO_ENABLED=1 $(GO) build -buildmode=c-shared -o bin/libtunn.so ./cmd/libtunn

## dial-lib-linux-selftest: build the test-only dial library (bin/libtunn_selftest.so, never shipped) with the Dart DL selftest export
.PHONY: dial-lib-linux-selftest
dial-lib-linux-selftest:
	@mkdir -p bin
	CGO_ENABLED=1 $(GO) build -tags tunn_dart_selftest -buildmode=c-shared -o bin/libtunn_selftest.so ./cmd/libtunn

QA_RACE         ?= 1
QA_TUNN_BIN     ?= $(if $(filter 1 true yes,$(QA_RACE)),$(CURDIR)/bin/tunn-race,$(CURDIR)/bin/tunn)
QA_TUNN_APP_BIN ?= $(if $(filter 1 true yes,$(QA_RACE)),$(CURDIR)/bin/tunn-app-race,$(CURDIR)/bin/tunn-app)
QA_MUXERS      ?= auto
QA_NETS        ?= clean,slow
QA_SCENARIOS   ?=
QA_SEED        ?=
QA_CHAOS_STEPS ?=
QA_OUT_ROOT    ?= /tmp/tunn-qa
QA_REQUIRE_EXECUTED ?= 0
FLUTTER        ?= flutter
DART           ?= dart
PUB_CACHE      ?=

## qa: build binaries + libtunn.so and run the headless cross-stack QA matrix (QA_RACE, QA_TUNN_BIN, QA_MUXERS, QA_NETS, QA_SCENARIOS, QA_SEED)
.PHONY: qa
qa: build dial-lib-linux
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(EFFECTIVE_LDFLAGS)' -o bin/tunn-app ./cmd/tunn-app
	@if [ "$(QA_RACE)" = "1" ] || [ "$(QA_RACE)" = "true" ] || [ "$(QA_RACE)" = "yes" ]; then \
		echo "CGO_ENABLED=1 $(GO) build -race -trimpath -o bin/tunn-race ./cmd/tunn"; \
		CGO_ENABLED=1 $(GO) build -race -trimpath -o bin/tunn-race ./cmd/tunn; \
		echo "CGO_ENABLED=1 $(GO) build -race -trimpath -o bin/tunn-app-race ./cmd/tunn-app"; \
		CGO_ENABLED=1 $(GO) build -race -trimpath -o bin/tunn-app-race ./cmd/tunn-app; \
	fi
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/qaharness ./e2e/tools/qaharness
	@set -u; \
	rc=0; \
	ts=$$(date -u +%Y%m%d-%H%M%S); \
	muxers="$(QA_MUXERS)"; \
	if [ "$$muxers" = "auto" ]; then \
		muxers="hc,rex,herdr,tuios"; \
	fi; \
	nets="$(QA_NETS)"; \
	old_ifs="$$IFS"; \
	IFS=','; \
	for m in $$muxers; do \
		for n in $$nets; do \
			IFS="$$old_ifs"; \
			out="$(QA_OUT_ROOT)/$$ts-$$m-$$n"; \
			echo "=== QA run: muxer=$$m net=$$n tunn=$(QA_TUNN_BIN) out=$$out ==="; \
			( \
				export TUNN_DIAL_LIB="$(CURDIR)/bin/libtunn.so"; \
				export QA_SCENARIOS="$(QA_SCENARIOS)"; \
				if [ -n "$(QA_SEED)" ]; then export QA_SEED="$(QA_SEED)"; fi; \
				if [ -n "$(QA_CHAOS_STEPS)" ]; then export QA_CHAOS_STEPS="$(QA_CHAOS_STEPS)"; fi; \
				if [ -n "$(PUB_CACHE)" ]; then export PUB_CACHE="$(PUB_CACHE)"; fi; \
				exec ./bin/qaharness --muxer "$$m" --net "$$n" --tunn-bin "$(QA_TUNN_BIN)" --tunn-app-bin "$(QA_TUNN_APP_BIN)" --out "$$out" \
					--workdir "$(CURDIR)/flutter" -- \
					"$(FLUTTER)" test --concurrency=1 --reporter=expanded \
					test_live/qa_lifecycle_test.dart \
					test_live/qa_route_test.dart \
					test_live/qa_fault_test.dart \
					test_live/qa_resilience_test.dart \
					test_live/qa_scenarios_cover_test.dart \
			) || rc=1; \
			IFS=','; \
		done; \
	done; \
	IFS="$$old_ifs"; \
	executed=0; skipped=0; \
	for rpt in "$(QA_OUT_ROOT)/$$ts-"*/report.md; do \
		[ -f "$$rpt" ] || continue; \
		if grep -q "^# QA Report: SKIP$$" "$$rpt"; then \
			skipped=$$((skipped + 1)); \
		else \
			executed=$$((executed + 1)); \
		fi; \
	done; \
	echo "=== QA summary: executed=$$executed skipped=$$skipped ==="; \
	if [ "$(QA_REQUIRE_EXECUTED)" = "1" ] || [ "$(QA_REQUIRE_EXECUTED)" = "true" ] || [ "$(QA_REQUIRE_EXECUTED)" = "yes" ]; then \
		if [ "$$executed" -eq 0 ]; then \
			echo "QA error: 0 matrix cells executed ($$skipped skipped; install at least one muxer: hc, rex, herdr, or tuios)" >&2; \
			rc=1; \
		fi; \
	fi; \
	exit $$rc

## release-ios: build, export and upload the Flutter iOS app to TestFlight (macOS; no-op without TUNN_ASC_*)
.PHONY: release-ios
release-ios:
	scripts/release-ios.sh

## play-upload: upload a built .aab to Google Play (no-op without TUNN_PLAY_SA_FILE)
.PHONY: play-upload
play-upload:
	scripts/play-upload.sh

## e2e: run only the end-to-end tests, verbosely
.PHONY: e2e
e2e:
	$(GO) test ./e2e/integration/ -count=1 -v

## loadtest: build the load harness and run the local edge load test (no cloud account)
.PHONY: loadtest
loadtest: build
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/loadgen ./e2e/tools/loadgen
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/loadtest ./e2e/tools/loadtest
	./bin/loadtest $(LOADTEST_ARGS)

## preview: render the admin TUI to stdout without SSH (auto light/dark; PREVIEW_THEME=light|dark forces)
.PHONY: preview
preview:
	@PREVIEW=1 $(GO) test ./internal/tui/ -run TestPreview -count=1 -v

cmd/tunn/webui/node_modules/.package-lock.json: cmd/tunn/webui/package-lock.json
	cd cmd/tunn/webui && npm ci --no-audit --no-fund

## webui: install deps (when lockfile changes) and build the embedded `tunn up` web UI into cmd/tunn/webui/dist/
.PHONY: webui
webui: cmd/tunn/webui/node_modules/.package-lock.json
	cd cmd/tunn/webui && npm run build && touch dist/.gitkeep

## webui-dev: run the `tunn up` web UI Vite dev server
.PHONY: webui-dev
webui-dev:
	cd cmd/tunn/webui && npm run dev

## webui-check: install deps and run typecheck and unit tests for the `tunn up` web UI
.PHONY: webui-check
webui-check:
	cd cmd/tunn/webui && npm ci --no-audit --no-fund && npm run typecheck && npm test

## web-app-dev: serve web/app locally (uses wrangler dev when installed, else python3 http.server)
.PHONY: web-app-dev
web-app-dev:
	@if [ -x web/app/node_modules/.bin/wrangler ]; then \
		cd web/app && npx wrangler dev; \
	else \
		echo "Preview: http://127.0.0.1:8787/  (pair: http://127.0.0.1:8787/#t=demo)"; \
		python3 -m http.server 8787 --bind 127.0.0.1 --directory web/app/public; \
	fi

## deploy-web-app: deploy the web/app Cloudflare Worker
.PHONY: deploy-web-app
deploy-web-app:
	cd web/app && npx wrangler deploy

## fmt: gofmt all Go files
.PHONY: fmt
fmt:
	$(GO) fmt ./...

## vet: run go vet
.PHONY: vet
vet:
	$(GO) vet ./...

## ratchets: check static anti-pattern ratchets and sunset expiry markers
.PHONY: ratchets
ratchets:
	$(GO) run ./scripts/checkratchets

## ratchets-tighten: monotonically tighten scripts/checkratchets/ratchets.json to current counts
.PHONY: ratchets-tighten
ratchets-tighten:
	$(GO) run ./scripts/checkratchets -tighten

## tidy: tidy go.mod / go.sum
.PHONY: tidy
tidy:
	$(GO) mod tidy

## clean: remove build artifacts, generated web UI dist, and local dev state
.PHONY: clean
clean:
	rm -rf bin $(DIST) $(STATE) cmd/tunn/webui/node_modules web/app/node_modules
	@mkdir -p cmd/tunn/webui/dist
	find cmd/tunn/webui/dist -mindepth 1 ! -name .gitkeep -exec rm -rf {} +
	@touch cmd/tunn/webui/dist/.gitkeep
