# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-12-15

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

**Why `--shell` is not enough.** Today `tunn connect -f --shell 'docker exec -it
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

## Room OIDC federated identity for CI / ephemeral workloads

Allow CI runners (GitHub Actions, GitLab CI, Kubernetes, cloud workloads) to
join an existing room as transient, `Restricted` nodes with **zero static
secrets**, **full concurrency**, and **zero room-revision churn** — built
directly on top of #979 (`Room.Devices` / `Room.Nodes` + `Node.Restricted`).

**Why OIDC over fixed keys or roomless tunnels.** A fixed pre-authorized node
key stored as a CI secret forces serial execution (concurrent runs kick each
other off `tunn:node:<key>` and collide on node name) and requires manual
rotation; a separate CI room breaks `<node>.tunn` ergonomics. With #979's
`Node.Restricted`, CI can safely join the user's own room (unable to see or
dial any peer node, excluded from other nodes' `CallerKeys`) while remaining
directly reachable as `ssh <ci-node>.tunn` from CLI and the mobile app.

**Shape:**

- **Room trust policy (`Room.OIDC`):** configure issuer + claim matchers per
  room (e.g. `iss = https://token.actions.githubusercontent.com`,
  `repository == "wsxiaoys/tunn.sh"`, `event_name == "workflow_dispatch"`,
  `actor == "wsxiaoys"`). Relay caches the issuer's public JWKS in RAM for
  offline signature verification.
- **Audience binding (`aud = tunn.sh/<room>`):** the runner requests its OIDC
  JWT with `audience=tunn.sh/<room>` (e.g. appending `&audience=tunn.sh/<room>`
  to `ACTIONS_ID_TOKEN_REQUEST_URL`) and passes it via `TUNN_OIDC_TOKEN` env
  var (keeping `tunn` platform-agnostic with no GitHub-specific fetch code).
  Binding `aud` to the target room prevents cross-room replay and lets multiple
  rooms safely trust the same repository. Runtime knobs (`--ttl`, `--name`,
  `--idle-timeout`) stay on `ssh tunn.sh connect --foreground` and are sent in
  `hello`, with `--ttl` clamped by `rule.max_ttl`.
- **Unified public entry (`ssh tunn.sh connect --foreground --room <room> | sh`)
  & handshake (`proto.Msg` `TypeHello`):** keep `ssh tunn.sh connect` as the
  single stable public interface — the server bootstrapper handles OS/arch
  download, SHA-256 verification, and `exec "$bin" daemon …`, leaving internal
  `tunn daemon` flags free to evolve. On a fresh runner, mint an ephemeral
  Ed25519 key (in memory via native `x/crypto/ssh` or a throwaway key in
  `$RUNNER_TEMP`), and send `room` + `oidc_token` (+ optional `ttl`/`name`) in
  the encrypted `hello` message.
- **Transient `Restricted` admission & lease (no `Room.Nodes` write):** because
  an OIDC node is strictly `Restricted: true` (never added to other nodes'
  `CallerKeys`), it does not need to mutate `tunn:room:<id>` or bump room
  revisions. Once the OIDC JWT verifies, record the ephemeral public key's
  transient admission in Redis with a server-controlled TTL (e.g. 1 h, so
  uplink reconnects work directly via SSH pubkey auth even after the ~5 min
  GitHub JWT expires, and revoking/kicking it is a single `DEL`) alongside its
  live room-scoped lease (`EX 30`, refreshed on heartbeat, `DEL` on disconnect)
  with a unique per-run name (e.g. `ci-ubuntu-<run_id>`). Pair with foreground
  exit controls (`--idle-timeout`, `--exit-on-disconnect`, or in-session
  `tunn done`).

**Trigger:** recurring unattended CI runner debugging / live acceptance testing
(e.g. hosted Android emulator) or ephemeral cloud/K8s workloads that should
appear directly in the room without managing secrets or leaving offline nodes.

Related: issue #979, `internal/proto/proto.go`, `internal/server/server.go`,
`internal/mesh/redis.go`, `internal/store/store.go`, `cmd/tunn/connect.go`.

---

## Signed Room (`tunn lock` / `unlock`) & Ed25519 release signing

Close the remaining control-plane trust gaps beyond PR #1035 (which pinned
`selfupdate.AllowedURLPrefix` to official GitHub Releases and moved `SKILL.md`
to local embedded rendering):

### 1. Signed Room (`tunn lock` / `unlock`) — zero-trust control plane

Eliminate control-plane authority to inject rogue SSH keys (`setKeys`) or MITM
first-time `host_ed25519` TOFU dials, without breaking zero-install `ssh tunn.sh`
TUI ergonomics or OIDC auto-join on unlocked rooms.

**Shape (single Day-1 signed model, no dual unlocked/locked codepaths):**

- **One `Room` struct — no parallel `RoomManifest`:** reuse `store.Room` (adding
  `Epoch`, `SignerHash`, and `Node.HostKey` alongside existing monotonic `Rev`
  and immutable `Created`/`Added`) inside a `SignedRoom` envelope
  (`{raw, signer_fp, sig}` signing `"tunn-room-v1\n" || raw`). Always verify
  over raw bytes before `json.Unmarshal`, avoiding canonical-JSON drift.
- **Keep `Notes` outside `SignedRoom`:** `Node.Note` is the only mutable display
  field independent of membership changes; store `Notes map[string]string` on
  the outer `RoomRecord` beside `SignedRoom` so editing notes never requires
  re-signing or bumping `Rev` (or keep `Note` inside `Room` if agent-routing
  tamper resistance is preferred; never do partial-field signing).
- **Two-layer storage (bounded on server, strictly O(1) on every client):**
  - `SignerChain` (`[]SignerEntry`: `{epoch, prev_hash, signers[], signer_fp, sig}`):
    appended **only** when `ssh` signers change or on `lock`/`unlock` (capped on
    the server, e.g. last 64 epochs), so high-churn ephemeral/CI nodes never
    bloat the chain.
  - `SignedRoom`: strictly **O(1)** latest signed snapshot overwritten on each
    `Rev++`.
  - Nodes, `tunn` CLI, and the Flutter app each persist a single **O(1)**
    `manifest.json`/record (`epoch`, `signer_hash`, `signers[]`, `rev`, `Room`)
    and reuse existing local SSH private keys / `ssh-agent` for signing.
    Zero-install `ssh -J` stores 0 bytes and continues working unchanged.
- **Per-deployment managed server signer (`TUNN_SIGNER_KEY`):** a single
  deployment-wide Ed25519 key kept in server env/secrets (separate from
  `TUNN_HOST_KEY`, never stored in Redis). On Day 1, `signers` contains the
  user's `ssh` key(s) plus the server signer, preserving server-side TUI
  approvals and OIDC admission. Emergency rotation is supported via an optional
  `TUNN_SIGNER_KEY_OLD` signing a normal `SignerEntry` swap (no routine rotation
  required).
- **`tunn lock` / `tunn unlock` & recovery:**
  - `tunn lock`: prints all current members/nodes with provenance (highlighting
    keys added by the managed server signer) for explicit audit before signing a
    `SignerEntry` that removes the server signer. Optional birth-locked creation
    (`tunn room create --locked`) and optional offline recovery key in `signers`
    (solving total `ssh`-device loss without a separate disablement-secret
    protocol).
  - `tunn unlock`: local `ssh` device signs a `SignerEntry` re-adding the
    server's current `signer_pub` after fingerprint confirmation.
  - OIDC interaction: locked rooms intentionally block server-side OIDC
    admission (keep OIDC rooms unlocked, or run a user-controlled auto-signer).

### 2. Ed25519 release signing for `selfupdate`

Close the residual GitHub Release rollback gap left by URL-prefix pinning and
enable untrusted mirrors/CDNs:

- Sign per-platform `(platform, sha256, release_unix_ts)` into
  `dist/SHA256SUMS.sig` in `.github/workflows/release.yml` using an offline/CI
  Ed25519 secret (`RELEASE_SIGN_KEY_BASE64`, never deployed to runtime edges).
- Embed verifying pubkey(s) in `internal/selfupdate` (overridable via
  `-ldflags`) and stamp `build_ts` into `internal/buildinfo`; verify signature
  and `release_ts >= build_ts` before `Preflight`.

**Trigger:** adversarial-relay / enterprise threat-model demand, or adding
regional binary mirrors/CDNs outside GitHub Releases.

Related: `docs/security-model.md`, `internal/store/store.go`,
`internal/selfupdate/selfupdate.go`, `internal/proto/proto.go`,
`.github/workflows/release.yml`.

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

### Zero-wait queued blocked-agent reply during cold start & cross-tab jump — dropped 2026-12-14

Buffering blocked-keypad taps in a speculative app-layer queue before the SSH
session is live or while `selectTab` is still in flight. **Dropped:** queuing
unseen keystrokes risks misdelivering a reply if the prompt changed, timed out,
or resolved while connecting, and adds state-machine complexity for a sub-second
window. Instead, `TerminalBlockedKeypad` stays mounted (preserving layout) with
its terminal-input keys disabled and dimmed until `isBlockedKeypadReady`
(`isConnected && isSessionAlive && !isSwitchingTab && !hasInFlightTabActions`).

Revival trigger: replying directly from the Inbox or OS notification actions
without attaching a shell, implemented via a tab-addressed `ctrl` `sendInput`
RPC rather than a client-side speculative PTY queue.

### Built-in Voice-to-Prompt / Speech Input — dropped 2026-12-13

Embedding a dedicated speech-to-text / Whisper dictation pipeline inside the
Flutter app's Compose bar. **Dropped:** OS-level keyboard dictation (iOS/Android
built-in dictation, Wispr Flow, etc.) already works directly inside the Compose
input bar with zero maintenance, app-size bloat, microphone permission surface,
or model-bundling cost.

### Node Keep-Awake & Peer Wake-on-LAN — dropped 2026-12-13

Adding macOS sleep-prevention (`IOPMAssertion` / `caffeinate`-style keep-awake)
to the node daemon or routing Wake-on-LAN magic packets through an online peer
node. **Dropped:** low ROI relative to OS power-management edge cases (battery
drain, lid-closed clamshell semantics, WoL BIOS/NIC/subnet quirks); users who
want an always-on host already manage sleep policy at the OS level (`pmset` /
`caffeinate` / server host).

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
