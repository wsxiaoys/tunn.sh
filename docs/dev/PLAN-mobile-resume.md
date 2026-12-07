# PLAN — Mobile Eternal Terminal Reliability (In-Process FFI Byte-Stream & Instant Resume)

**Status:** PR 1 merged; PR 2 implemented  
**One-liner:** Eliminate mobile full-screen terminal disconnects across app suspend/resume and network handoffs by replacing the `127.0.0.1` loopback TCP bridge between Flutter (`dartssh2`) and Go (`dialbridge`) with a pure in-process FFI byte-stream, and pairing it with foreground resume probing and debounced reconnecting UI.

No backward compatibility (clean break): replaces `tunn_dial_start` loopback address replies and `tunn_dial_status` polling with opaque session IDs (`{"id":"d1"}`), `tunn_dial_write`, and pushed `Dart_PostCObject_DL` data/status/close events over a per-session `Dart_Port`. `tunn_dial_status` is removed cleanly.

---

## 1. Why

Mobile terminals already ride `internal/resume` (Eternal Terminal-style session survival) inside Go's `internal/dial` engine. However, the Flutter client previously bridged `dartssh2` to `dialbridge` over a local `127.0.0.1` loopback TCP socket (`Proxy` listening on `127.0.0.1:0` + `TcpSshSocket.connect` + 1s `tunn_dial_status` polling):

- When iOS suspends the app, XNU reclaims local `127.0.0.1` TCP sockets.
- `dartssh2` observes TCP EOF/RST on the loopback socket and tears down the SSH session (entering the full-screen `TerminalDisconnectedOverlay`).
- Simultaneously, `dialbridge.Proxy.handle` sees EOF on its accepted loopback `net.Conn`, causing `dial.Run` to close `resume.Client` — destroying the very Eternal Terminal session designed to survive suspend/roam.
- Polling `tunn_dial_status` every second added unnecessary FFI overhead and up to 1s delay surfacing link/route changes.

---

## 2. Design

### PR 1 — In-Process FFI Byte-Stream & Push Status (`dial/ffi-stream`) — Merged

1. **Go `internal/dialbridge` (`Session` replaces loopback `Proxy`):**
   - `Start(cfg Config) (*Session, error)` launches `dial.Run` directly against in-process memory buffers — no `net.Listen("tcp", "127.0.0.1:0")` socket exists.
   - **Dart → Go (`Session.Write`):** goroutine-safe bounded in-memory byte queue (`4 MiB` cap) feeding `dial.Config.Stdin`. `Write` copies bytes and returns immediately without blocking the Flutter UI isolate (`ErrWriteBufferFull` on overflow, `io.ErrClosedPipe` once closed).
   - **Go → Dart (`Config.OnData` / `Config.OnClose`):** `dial.Config.Stdout` writes invoke `OnData(chunk)` directly; returning `false` (closed `Dart_Port`) stops the session cleanly. `OnClose(err)` fires once after `dial.Run` exits, strictly after the final `OnData`.
   - **Cached combined status:** `Session` caches the latest `Route` and `Link` state under its mutex so every `OnRoute` or `OnLink` transition emits the complete status snapshot (`state`, `route`, `rtt_ms`, `link`).

2. **Go `cmd/libtunn` (`Dart_PostCObject_DL` TypedData + `tunn_dial_write`):**
   - Extend `cmd/libtunn/dart_dl.go` with `Dart_CObject_kTypedData` (`Uint8List`) posting (`postDartBytes`) alongside string posting (`postDartString`).
   - `tunn_dial_start(..., cPortID int64, cDartAPI void*)` validates `port != 0`, initializes Dart API DL once, registers the `*dialbridge.Session` under an opaque ID (`d1`, `d2`, ...), and returns `{"id":"d1"}` or `{"error":"..."}`.
   - Go pushes raw SSH stream bytes as `Uint8List` and JSON control events (`{"event":"status",...}` and `{"event":"closed",...}`) as `String` over the same `Dart_Port`.
   - `tunn_dial_write(id, data, len)` returns `0` on success, `-1` on unknown/closed session or invalid length, `-2` on write-buffer-full.
   - `tunn_dial_stop(id)` closes and unregisters the session idempotently.
   - `tunn_dial_status` is removed cleanly across `cmd/libtunn/export.go`, `flutter/ios/Runner/tunn-exports.txt`, `Runner.xcodeproj/project.pbxproj`, `flutter/tool/build_tunn_dial_ios.sh`, `scripts/release-ios.sh`, and `flutter/tool/test_release_ios.sh` (keeping the exported symbol count at 15).

3. **Flutter `TunnDialLibrary` / `NativeTunnDial` / `TunnDialSocket`:**
   - `NativeTunnDial.connect` opens a `ReceivePort`, starts the native session with `receivePort.sendPort.nativePort` and `NativeApi.initializeApiDLData`, and returns a `TunnDialSocket` implementing `SSHSocket` directly over the `ReceivePort` + `tunn_dial_write` + `tunn_dial_stop`.
   - No `TcpSshSocket`, no `127.0.0.1` loopback socket, and no `Timer.periodic` status polling.
   - Single-subscription `StreamController<Uint8List>` buffers early SSH banner bytes arriving before `dartssh2` subscribes.
   - Status events update `ValueNotifier<TunnelRoute?>` immediately; `{"event":"closed"}` completes `done` and closes the stream cleanly.

### PR 2 — Foreground Resume Probe, Roam Recovery & Debounced Reconnecting UI (`dial/mobile-resume-recovery`) — Implemented

- Add regression tests first (R2–R5: stale UDP socket rebind, silent blackhole wake probe, non-destructive `RelayPool.Reset()`, and transient UI banner debounce).
- Replace 500ms `watchLink` polling in `internal/dial` with event-driven `OnTransport` callbacks so link transitions push immediately.
- Rebind `runner`'s UDP socket (`r.pc` / `r.tr`) in `redial()` when a wake/roam or UDP error occurred, so iOS suspend and Wi-Fi↔5G handoffs never wedge on a defunct UDP socket.
- Make `DefaultRelayPool().Reset()` non-destructive for live ET streams: retire pooled connections with `activeRefs > 0` from the pool without force-closing them (closing automatically once `activeRefs` drops to 0), while immediately closing idle entries.
- Expose `tunn_dial_probe(id)` (probing all active sessions when `id == ""`), wire it to `AppResumeCoordinator._resumeFromBackground` and implement `RoamingTerminalSession` on `DartSshTerminalSession` so `ConnectivityPlusNetwork` triggers immediate liveness probing.
- Apply a **1.5s UI debounce** before displaying `TerminalReconnectingNotice` on `link: down` so fast sub-second foreground reattaches feel completely invisible while longer outages still show non-destructive reconnecting feedback.

---

## 3. Decisions

- **Split into 2 PRs:** Land the transport foundation (PR 1: FFI byte-stream + pushed status) independently from foreground probing and UI debounce (PR 2) so each PR is self-contained and cleanly testable.
- **Clean-break removal of `tunn_dial_status`:** Per repo conventions (no backward compatibility), remove `tunn_dial_status` immediately rather than keeping a dual poll+push API.
- **1.5s reconnecting notice debounce (PR 2):** Prevents UI flicker when `resume.Client` reattaches quickly on foreground wake, while preserving clear feedback for genuine network drops.

---

## 4. Verification

- **Phase 0 (red-first):** Reproduction test in `internal/dialbridge` proving the legacy `127.0.0.1` loopback proxy tears down `resume.Client` when the loopback TCP socket drops.
- **PR 1 Go tests:** `go test -race ./internal/dialbridge/... ./cmd/libtunn/... ./internal/dial/... ./internal/resume/...` and `go vet ./...` — including R1 regression tests proving a real `resume.Manager` + `dial.Run` session survives remote transport drop/reattach through `dialbridge.Session` with zero loopback listener and ordered replay of buffered writes, plus `Dart_CObject` ABI size/offset checks.
- **PR 1 Flutter tests:** `cd flutter && flutter test` — including R1 regression tests for `NativeTunnDial` / `TunnDialSocket` (early byte buffering, bidirectional I/O, pushed status transitions, clean close), `TerminalSessionController` + `AppResumeCoordinator` survival across `paused -> inactive -> resumed` + `link: down -> up` without entering `TerminalOverlayDisconnected`, and `architecture_boundary_test.dart`.
- **PR 1 iOS & C-shared verification:** `bash flutter/tool/test_release_ios.sh` and `CGO_ENABLED=1 go build -buildmode=c-shared` symbol check.
- **PR 2 Go tests:** `go test -count=1 -race ./internal/resume/... ./internal/dial/... ./internal/dialbridge/... ./cmd/libtunn/...` and `go vet ./...` — including R2 (broken UDP socket rebind on redial + relay fallback on bind failure), R3 (silent blackhole wake probe via `Config.Probe` and `dialbridge.Session.Probe`), R4 (non-destructive `RelayPool.Reset()` retiring active streams while closing idle entries), and `dialProbe` single/all unit tests.
- **PR 2 C-shared & iOS verification:** `CGO_ENABLED=1 go build -buildmode=c-shared` verifying all 16 `tunn_*` symbols (including `tunn_dial_probe`), `TUNN_DIAL_LIB=... flutter test test/core/native/tunn_native_library_test.dart`, and `bash flutter/tool/test_release_ios.sh`.
- **PR 2 Flutter tests:** `flutter test` for `terminal_reconnecting_test.dart` (R1 + R5 1.5s grace delay and timer cleanup), `tunn_dial_test.dart`, `app_resume_lifecycle_test.dart` (`probe('')` ordering after `resetRelay`), `terminal_ctrl_fallback_test.dart`, `terminal_loading_unification_test.dart`, `architecture_boundary_test.dart`, plus `flutter analyze`.
