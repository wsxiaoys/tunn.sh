# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-12-13

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-<name>.md` with a real
scope and phases, and is removed once shipped (git history keeps the record).

---

## Transport, NAT traversal & mobile resilience candidates

**Consciously excluded from this layer** (so they are not re-derived):
- **Corporate proxy auth (NTLM / Kerberos / SPNEGO) & `SOCKS5` tunneling on `ssh443`** —
  standard `HTTP_PROXY` / `HTTPS_PROXY` (`HTTP CONNECT` + Basic auth) is supported
  on `ssh443`, while corporate NTLM/Kerberos/SOCKS5 proxy auth remains low ROI
  for target users relative to its edge-case surface.
- **TUN / userspace netstack / L3 routing / eBPF interception** — violates the
  zero-root, no-`/dev/net/tun`, single-static-binary contract.
- **UPnP IGD / NAT-PMP / PCP port mapping** — low ROI: residential networks
  that fail STUN are overwhelmingly behind carrier CGNAT (where router port
  mapping still yields a private/100.64 address), while public-IP routers are
  usually cone NATs that STUN already punches, without maintaining quirky
  router XML/SSDP parsers.
- **256-port birthday probing** — fits always-on VPN daemons, not on-demand
  `tunn dial` sessions that already have peer-relay and central-relay fallback,
  and risks tripping enterprise IDS/UDP rate limits.
- **Central relay QUIC:443 race** — central relay is a last-resort fallback
  behind direct + peer-relay; maintaining a separate server-side `443/udp`
  stack across L7 proxies/PaaS adds disproportionate ops cost.
- **Multipath QUIC (iroh-style)** — requires end-to-end QUIC across every path
  (including central-relay datagram forwarding) plus a multipath QUIC stack not
  available out of the box in `quic-go`; `resume` + `SwapTransport` already
  covers make-before-break path switching across heterogeneous transports
  (TCP/SSH central relay, QUIC direct, peer-relay) without packet-level
  striping complexity.
- **Lazy peer-mesh connections** — solves $O(N^2)$ idle mesh keepalives;
  `tunn dial` is already on-demand.
- **Custom UDP GSO/GRO batching** — handing the raw `*net.UDPConn` straight to
  `quic.Transport` already inherits `quic-go`'s offloads.
- **External post-quantum key-exchange daemon** — unnecessary because Go 1.24+
  TLS 1.3 and OpenSSH 9.9+ already negotiate hybrid ML-KEM-768 + X25519
  natively.
- **Node uplink Make-Before-Break edge handoff** — `resume` already absorbs
  occasional 1–2 s edge deploy blips; maintaining dual concurrent node uplinks
  and lease handoff adds disproportionate state-machine complexity.
- **Replacing host `ssh` subprocess with native Go SSH for node uplink** —
  would require reimplementing OpenSSH `~/.ssh/config` semantics (`Include`,
  `Match`, `ProxyJump`, `IdentityAgent`, hardware keys, `known_hosts`). Keep
  native `x/crypto/ssh` strictly as an optional fallback for slim containers
  lacking `openssh-client` (see `tunn expose` below).
- **Warm LAN `dialTicketWinner` opening stream before `HandshakeComplete()`** —
  verified on `quic-go v0.66.0` that waiting for `HandshakeComplete()` +
  `DidResume` is required by the warm-start contract: ticket-only SNI carries
  no punch token, so returning early from `DialEarly` lets a blackholed cached
  IP or a node with a rotated ticket key false-win `ticketDirectRace` and skip
  cold-start signaling.

---

## Ephemeral container / Pod node (`tunn expose`)

Expose a running Docker container or Kubernetes Pod as a temporary room node
(`tunn expose docker <container>` / `tunn expose k8s <pod>`) without rebuilding
the image, installing `sshd`, or leaving keys inside the container.

**Why `--shell` is not enough.** Today `tunn daemon --shell 'docker exec -it
<c> sh'` only covers interactive PTY logins: SSH `exec` ignores `--shell` and
runs on the host (`internal/node/session.go`), `-L` / `*.tunn:<port>` dials the
host's loopback (`internal/node/sshd.go`), SFTP serves the host filesystem
(`internal/node/session_sftp.go`), `cwd` tracks the host CLI process, and the
single-instance daemon lock + shared node key prevent exposing multiple
containers concurrently.

**Shape (host-side proxy, zero writes into the container):**

- **Pluggable `innerServer` target backend.** Abstract shell/exec launching and
  loopback dialing in `internal/node/sshd.go` + `session.go`:
  - `shell` & `exec` bridge directly into `docker exec` / `kubectl exec`.
  - `-L` / `*.tunn:<port>` forwards into the container network (Docker container
    IP / Linux `nsenter -t <pid> -n`, or Kubernetes `port-forward` API), so even
    air-gapped, read-only-rootfs, or `FROM scratch` containers can be reached
    and previewed in `tunn web` / the mobile Browser.
  - SFTP either disables cleanly or bridges via container rootfs / `tar` copy
    when available, rather than leaking host files.
- **Ephemeral node lifecycle.** Mint a short-lived Ed25519 key in memory using
  the caller's existing device authority to enroll an ephemeral, isolated
  (inbound-only, `--peer-relay=false`) node under an isolated temp state dir;
  tear down and remove the node from the room automatically on exit or idle
  timeout.
- **Optional in-container fallback.** When no host Docker/`kubectl` access
  exists (e.g. inside a cloud sandbox or CI job), replacing `node.go`'s external
  `ssh` subprocess with native `golang.org/x/crypto/ssh` uplink dialing lets the
  single static `tunn` binary join rooms inside minimal images that lack
  `openssh-client`.

**Trigger:** recurring debugging of running containers/Pods (especially slim,
read-only, or air-gapped workloads) where rebuilding images or installing
`openssh-client` is impractical.

Related: `cmd/tunn/connect.go`, `internal/node/sshd.go`,
`internal/node/session.go`, `internal/node/session_sftp.go`,
`internal/node/node.go`.

---

## Multi-edge placement & drain polish (Phase 4)

- **Target-aware edge selection / Home Edge probing**: BGP anycast knows
  neither edge load nor which edge already holds the target node, so callers
  can land on an edge that has to inter-edge splice. Once running a larger
  multi-region fleet, consider client-side latency probing with hysteresis or a
  placement policy that prefers the edge holding the target, then the
  least-loaded edge in the caller's region. *Trigger:* multi-region edge scale
  where inter-edge splice overhead becomes measurable.
- **Fail health checks at drain start**: during a busy deploy, a draining edge
  keeps receiving new connections from the LB until the drain finishes (up to
  8 s) and refuses them fast. Measure whether failing `/healthz` at drain start
  pulls the instance out of routing sooner. *Trigger:* user-visible refused
  connects during deploys.

Related: `internal/server/drain.go`, `internal/interedge/interedge.go`,
`internal/edgehttp/edgehttp.go`.

---

## Zero-wait blocked-agent reply during cold start & cross-tab jump

When a user taps a push notification for a blocked agent, the app already opens
`TerminalPage` immediately via speculative cold start (`_trySpeculativeColdStartPush`),
renders `previewSnippet`, and surfaces `TerminalBlockedKeypad` (`1 2 3 4 5 y n`),
while `TUNN_INITIAL_TAB` skips the post-attach `selectTab` round-trip on fresh
connects. Two edge windows still break "tap immediately without waiting":

1. **Cold start / first connect before SSH session is live**: while the SSH
   handshake and `shell` channel are still establishing (`_getSession() == null`),
   tapping a key on `TerminalBlockedKeypad` drops the input in
   `TerminalSessionIOBridge._sendUserInputString` (`_reportNoLiveSession`), yet
   `TerminalBlockedKeypad` still calls `markActiveTabOptimisticallyUnblocked()`,
   hiding the keypad as if the reply succeeded.
2. **Warm resume with cross-tab jump (`selectTab` in flight)**: `resume` orders
   raw bytes beneath SSH, but `ctrl` (`selectTab`) and `shell` (PTY input) are
   separate SSH channels served by independent goroutines on the node. Sending
   a keystroke before `selectTab(targetTab)` finishes switching the muxer can
   deliver bytes into the previously focused tab.

**Open design question (not yet settled):** whether this is best solved by
(a) a thin, short-TTL app-layer pending input queue gated on `session != null`
and `activeTab == targetTab`, (b) a tab-addressed `sendInput(tabId, text)` on
the `ctrl` channel (for muxers that support direct tab addressing) so cross-tab
misdelivery is structurally impossible, or (c) revisiting how session/resume
layering handles pre-live input.

Related: `flutter/lib/features/terminal/presentation/terminal_session_io_bridge.dart`,
`flutter/lib/features/terminal/presentation/widgets/terminal_blocked_keypad.dart`,
`flutter/lib/app/shell_navigation_coordinator.dart`,
`internal/node/session_env.go`.

---

## OS Share Extension / Android `ACTION_SEND` to Agent

Allow sharing screenshots, images, files, or text snippets from any other app
directly into a running node/tab via the native OS share sheet (iOS Share
Extension + App Group handoff; Android `ACTION_SEND` / `ACTION_SEND_MULTIPLE`
intent).

- **Flow:** share from Safari / Photos / Screenshot preview → pick `tunn.sh` →
  choose target node/tab (defaulting to the most recently active tab) →
  optionally pass images through the existing `TerminalImageMarkupPage` → upload
  via the existing SFTP upload path and insert the remote path / text into the
  Compose bar or active terminal.
- **Trigger:** recurring mobile workflow of spotting a visual bug, screenshot,
  or error snippet in another app and handing it straight to an active coding
  agent without saving to Photos and re-picking inside `tunn.sh`.

Related: `flutter/lib/features/terminal/presentation/widgets/terminal_upload_sheet.dart`,
`flutter/lib/features/terminal/presentation/widgets/terminal_image_markup_page.dart`,
`flutter/ios/Runner/AppDelegate.swift`,
`flutter/android/app/src/main/kotlin/sh/tunn/app/MainActivity.kt`.

---

## Technical debt backlog (2026-12-12 status)

Deferred items from the December 2026 codebase-wide technical debt review — worth doing on demand, not urgent:

- **Split remaining large Go packages & Flutter files on demand**: On the Go side, PR #911 split the `internal/muxer` `rex`/`hc` state machines (`rex_stream.go` 1,378 → 624 LOC, `rex_hub.go` 1,093 → 160 LOC, `hc_hub.go` 978 → 179 LOC, `hc_proto.go` 1,016 → 189 LOC; largest remaining non-test file is `muxer_herdr.go` at 837 LOC), PR #886 moved the CLI `os/exec` stack out of `internal/dial` into `internal/dialcli`, and PR #891 unified `internal/dial` race orchestration; PR #913 split `internal/dial`'s three remaining over-1k files (`race.go` 1,392 → 547 LOC, `relaypool.go` 1,281 → 171 LOC, `relayclient.go` 1,138 → 122 LOC; largest remaining non-test file is `learn.go` at 786 LOC). On the Flutter side, PR #903 split `app_palette.dart` (1,665 → 349 LOC, data parts 868 / 507 LOC), PR #909 split `terminal_page.dart` (2,446 → 1,073 LOC), and PR #912 split `app_shell.dart` (1,558 → 923 LOC); remaining >1k-LOC non-generated Dart files are `terminal_floating_dock.dart` (1,483 LOC), `terminal_dev_preview_overlay.dart` (1,354 LOC), `terminal_file_viewer.dart` (1,247 LOC), `browser_page.dart` (1,177 LOC), `theme_sheet.dart` (1,135 LOC), `terminal_video_player.dart` (1,109 LOC), `room_info_page.dart` (1,109 LOC), `terminal_page.dart` (1,073 LOC), `feedback_sheet.dart` (1,037 LOC), `inbox_page.dart` (1,025 LOC), and `terminal_inline_comments.dart` (1,009 LOC).
- **Dart DL ABI verification for `cmd/libtunn/dart_dl.go`**: Done. PR #880 added Dart FFI binding generation and drift verification (`cmd/libtunn/gen_exports.go`, `flutter/lib/core/native/tunn_ffi_bindings.g.dart`, `cmd/libtunn/export_test.go`), and PR #907 added `TestDartDLABIAgainstSDKHeaders` in `cmd/libtunn/dart_dl_abi_test.go` (`//go:build cgo`), which compiles and runs a C probe against the real Dart SDK headers (`dart_api_dl.h`, `dart_native_api.h`, `dart_version.h`) to verify major version, enum values, `Dart_CObject` field offsets, and minimum struct/union sizes against `dart_dl.go`. Header search order is `$TUNN_DART_SDK_INCLUDE`, then `$FLUTTER_ROOT/bin/cache/dart-sdk/include`, then `flutter` on `PATH` resolved to `<root>/bin/cache/dart-sdk/include`; C compiler lookup order is `$CC`, `cc`, `gcc`, `clang`. The test enforces a 64-bit-only check (`unsafe.Sizeof(uintptr(0)) == 8`, skipping otherwise) and skips — reporting every path/compiler it tried — when the Dart SDK headers or a C compiler are absent on the host.
- **Basic server metrics**: Expose basic runtime/splice/cache metrics via `expvar` or `/metrics`.
- **Third-party fork hygiene & build scripts**: Document/upstream `dartssh2_conduit` fork deltas, and remove the private `markdown_engine_flutter/src/built_in_mermaid.dart` import when exported upstream.
- **Flutter `material_ui` migration**: Migrate `package:flutter/material.dart` imports to `package:material_ui/material_ui.dart` once the ecosystem stabilizes.

---

## Dropped ideas

Considered and consciously not done. Kept so they are not re-derived — each
carries why it was dropped and what would revive it.

### Built-in Voice-to-Prompt / Speech Input — dropped 2026-12-13

Embedding a dedicated speech-to-text / Whisper dictation pipeline inside the
Flutter app's Compose bar. **Dropped:** OS-level keyboard dictation (iOS/Android
built-in dictation, Wispr Flow, etc.) already works directly inside the Compose
input bar with zero maintenance, app-size bloat, microphone permission surface,
or model-bundling cost.

### Node Keep-Awake & Peer Wake-on-LAN — dropped 2026-12-13

Adding macOS sleep-prevention (`IOPMAssertion` / `caffeinate`-style keep-awake)
to `tunn daemon` or routing Wake-on-LAN magic packets through an online peer
node. **Dropped:** low ROI relative to OS power-management edge cases (battery
drain, lid-closed clamshell semantics, WoL BIOS/NIC/subnet quirks); users who
want an always-on host already manage sleep policy at the OS level (`pmset` /
`caffeinate` / server host).

### Signed Room Manifest — dropped 2026-12-09

Signing room membership and node `host_ed25519` manifests with an admin SSH key
and monotonic revision (similar to Tailscale Lock) would prevent a compromised
central relay from MITMing first-time TOFU dials or injecting a rogue member
key. **Dropped:** disproportionate product and operational complexity for
personal/small-team rooms — it introduces a root signing key / recovery-key
lockout hazard, multi-admin signing chains with CAS revision conflict handling,
local anti-rollback persistence on every node and client, and breaks
zero-friction auto-enrollment of newly booted nodes (which would block until an
online signing device counter-signs).

Revival trigger: enterprise / adversarial-relay threat-model demand, implemented
strictly as an opt-in room setting (default off).

### Cloud VM spawning & orchestration — dropped 2026-12-08

Building multi-cloud VM provisioning, GPU placement, spend caps, and
anti-orphan lifecycle management inside tunn.sh is out of scope — it rebuilds
an infrastructure orchestrator on top of a zero-account SSH transport tool. Any
cloud VM or container can already join a room in one line via
`ssh tunn.sh connect --code … | sh` (or a pre-authorized key). If ephemeral
compute ever needs first-class support, keep it scoped to a node-side
`--idle-exit` / TTL flag rather than cloud-provider APIs.

### ADE/ACP integration & owning a session supervisor — dropped 2026-12-08

Server-API muxers (`herdr-core` / `hc` and `rex`) already shipped in
`internal/muxer`. The remaining open questions from the 2026-12-04 discussion —
integrating ADE/ACP-first tools and having tunn.sh own a session
supervisor/muxer itself — are dropped: tunn.sh stays focused on reach/resume,
attaching to the host's muxer, and node-side agent metadata (`OSC 7501` + local
transcripts).

### Tell a revoked caller why its session closed (node client) — dropped 2026-11-28

Revoking a caller's key closes its live `ssh -J` / `-L` / `tunn.sh open` session
at the edge that granted it, and the caller
sees only `Connection to … closed by remote host.` — like a network drop. A
node-side `SSH_MSG_DISCONNECT` with a reason ("key revoked") would say why.
**Dropped:** every option that meets the goal costs more than the diagnostic is
worth.

- **No public API.** `golang.org/x/crypto/ssh` exposes no way to send
  `SSH_MSG_DISCONNECT` on an established connection: `(*ServerConn)` offers only
  the `Conn` interface, and `disconnectMsg` / `mux.sendMessage` /
  `transport.writePacket` are unexported, with the TODO still open
  (`connection.go:72-74`). Verified absent in v0.57.0 and v0.59.0. Delivering it
  needs a fork of the package or vendoring it (~20k lines); `//go:linkname` is
  blocked by Go 1.23+ `-checklinkname` and is unreviewable anyway.
- **The granting edge races it anyway.** On revocation the edge closes the
  caller's channel first — `internal/server/server.go:689`
  (`go func(){ ch.Close(); stream.Close() }()`). Edge and node react to the same
  `room.changed` in different processes, so the node's packet cannot reliably
  reach the client first; a reliable reason needs the edge changed too, beyond a
  node-only scope.

Revival trigger: if upstream lands the proposed `Disconnect` method on `Conn`,
this becomes a routine node change. A zero-cost alternative covering the
`tunn.sh open` client (not the bare `ssh -J`) — print a hint when the remote
closes the connection — was left undone with it.
