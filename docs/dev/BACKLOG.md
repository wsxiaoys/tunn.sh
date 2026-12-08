# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-12-08

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-<name>.md` with a real
scope and phases, and is removed once shipped (git history keeps the record).

---

## Transport & NAT traversal candidates (2026-12-08)

High-ROI transport and NAT traversal improvements not yet in `tunn.sh`, kept
with concrete triggers (skipping items already shipped: single-socket
`quic.Transport` demux, relay-first + zero-drop `SwapTransport`, 0-RTT
`earlyLink`, `natcache`/`peercache`, lateral peer-relay RTT dual-gate
hysteresis, `QUICInitialPacketSize=1200` + PMTUD, `netmon`, `ssh443`):

- **Dual-stack IPv4/IPv6 sockets + IPv6 STUN / Happy Eyeballs**:
  `internal/node/direct_stun.go` resolves STUN with `"udp"` (single family).
  Separating IPv4 and IPv6 UDP sockets + STUN lets CGNAT / mobile callers punch
  over globally routable IPv6 (stateful firewall only, no NAT port remapping).
  *Trigger:* measured CGNAT / mobile direct-rate gap where both ends have IPv6.
- **Captive portal + NAT hairpinning detection**: add a plaintext HTTP `:80`
  `GET /generate_204` handler to `internal/edgehttp` echoing a challenge header
  (`X-Tunn-Challenge` → `X-Tunn-Response`, exempt from `:80 → :443` force-HTTPS
  redirects) and probe it in `internal/netcheck` with redirects disabled
  (`http.ErrUseLastResponse`) so hotel/airport Wi-Fi walls surface an actionable
  sign-in hint + portal URL instead of opaque TLS/WS timeouts (and resist
  spoofed `204` middleboxes). Separately, test NAT hairpinning client-side by
  sending a small nonce from a temp UDP socket to our own STUN `srflx` and
  caching `hairpin` in `natcache` so same-public-IP dials skip futile WAN
  punches when AP isolation blocks LAN. *Trigger:* public-Wi-Fi UX complaints
  or same-NAT hairpin blackholes.
- **Native OS path monitors: Apple `NWPathMonitor` + Android
  `registerDefaultNetworkCallback`**: `connectivity_plus` collapses paths to
  coarse enums (`wifi`/`mobile`) and misses same-type roams (Wi-Fi A→B, VPN
  toggle, DHCP/gateway change), while Go's `net.Interfaces()` poll in
  `internal/netmon` hits Android 11+ SELinux `RTM_GETLINK` restrictions
  (`golang/go#40569`). Replace/augment `ConnectivityPlusNetwork` with ~40-line
  native monitors feeding the existing `r.cfg.Probe` hook: Swift
  `NWPathMonitor` on iOS/macOS (`status`, ordered interfaces, gateways) and
  Kotlin `ConnectivityManager.registerDefaultNetworkCallback` on Android
  (`minSdk = 24` and `ACCESS_NETWORK_STATE` are already in place; fingerprint
  `networkHandle`, `LinkProperties` iface/addresses/routes, and capabilities —
  including free OS `NET_CAPABILITY_CAPTIVE_PORTAL`, with 50–100 ms debounce
  against Android's triple-callback burst). *Trigger:* mobile roaming latency
  or Android background/roam reconnect misses.
- **QUIC active connection migration (`quic-go` `AddPath`)**: `quic-go v0.66.0`
  already ships `(*quic.Conn).AddPath(*quic.Transport)` + `Path.Probe(ctx)` +
  `Path.Switch()`. On a path-change event while riding `pathDirect`, bind a
  fresh UDP socket on the new default route (optionally explicit
  `android_setsocknetwork` via `networkHandle` for true make-before-break on
  Android) and run a bounded 500–800 ms `AddPath` + `Probe` **before** tearing
  down the old transport. Against public-IP or full-cone/port-mapped targets
  this achieves **1-RTT zero-signaling roaming** without touching the central
  relay or `resume` reattach; on port-restricted cone targets `Probe` times out
  harmlessly and falls through to existing `cl.ProbeNow()` → `redial()` +
  `SwapTransport`. When `Switch()` wins, promote the new `quic.Transport` (and
  its `readNonQUIC` loop) to `runner.tr`. *Trigger:* mobile Wi-Fi↔5G roaming
  polish against cloud/direct nodes.
- **One-sided symmetric NAT port-stride prediction**: today a symmetric caller
  against a port-restricted cone node fails `direct-wan` because the node's
  spray misses the caller's newly allocated port. Dual-STUN already yields two
  mapped ports `(p1, p2)`, so spraying a small window around `p2 + Δ` is nearly
  free for linear NAT444 allocators. *Trigger:* telemetry showing frequent
  symmetric-caller → cone-node fallback to relay.
- **Signed Room Manifest**: today the node's QUIC cert is pinned to the host
  key learned over authenticated signaling, so a compromised control plane
  could still MITM a first-time TOFU dial or inject a rogue member key. Signing
  the room membership + node host-key manifest with an admin SSH key and
  monotonic revision lets nodes and dialers verify offline without trusting the
  central server. *Trigger:* security hardening milestone or
  enterprise/self-host threat-model demand.

**Consciously excluded from this layer** (so they are not re-derived):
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
- **Lazy peer-mesh connections** — solves $O(N^2)$ idle mesh keepalives;
  `tunn dial` is already on-demand.
- **Custom UDP GSO/GRO batching** — handing the raw `*net.UDPConn` straight to
  `quic.Transport` already inherits `quic-go`'s offloads.
- **External post-quantum key-exchange daemon** — unnecessary because Go 1.24+
  TLS 1.3 and OpenSSH 9.9+ already negotiate hybrid ML-KEM-768 + X25519
  natively.

Related: `internal/node/direct_stun.go`, `internal/dial/race.go`,
`internal/dial/resume_runner.go`, `internal/netcheck/netcheck.go`,
`internal/edgehttp/edgehttp.go`, `internal/netmon/netmon.go`,
`internal/ssh443/ssh443.go`,
`flutter/lib/features/terminal/data/connectivity_plus_network.dart`.

---

## Transparent UDP peer relay (Geneve / VNI forwarding)

Today's in-room peer relay (`internal/node/direct_relay.go`) terminates two
separate QUIC+TLS connections on relay node `R` (`A ↔ R` and `R ↔ B`) and
splices their streams with `io.Copy`. That works well for low-concurrency
interactive traffic, but `R` pays double TLS/QUIC CPU + receive-window memory
and introduces split congestion control (bufferbloat on `R` when one leg stalls
while the other pushes bulk data).

**Shape (RFC 8926 Geneve).** Turn `R` into a stateless-crypto UDP packet
forwarder that never terminates QUIC:

- **Wire header (8 B fixed, `OptLen=0`).** Bytes `0..1` = `0x00 0x00`, bytes
  `2..3` = custom EtherType (control vs QUIC), bytes `4..6` = 24-bit `VNI`,
  byte `7` = `0x00`. On the existing shared UDP socket this is **byte-level
  orthogonal** to all three current protocols: QUIC (`b[0]&0x40 != 0`), STUN
  (`0x0001`/`0x0101` + `0x2112A442` at bytes `4..7`), and `PunchMagic`
  (`\x00tunnpnc`, byte 1 = `'t'`). `quic.Transport` routes Geneve packets
  straight to `ReadNonQUICPacket`, so `A`, `B`, and `R` all reuse their single
  NAT-mapped UDP socket with no new port or STUN mapping.
- **Anti-amplification 3-way bind.** Signaling allocates `(vni, tokenA, tokenB)`
  with short `BindLifetime` and idle `SteadyStateLifetime`. Each peer binds its
  live UDP `AddrPort` via `BindReq(vni, token)` → `BindChallenge(vni, nonce)` →
  `BindAnswer(vni, nonce)` before `R` forwards any data to that address
  (prevents spoofed-source UDP reflection/amplification). This folds cleanly
  into the existing punch spray: `BindReq` opens `R`'s pinhole, and the peer
  can send QUIC `ClientHello` right behind `BindAnswer` (~1 RTT to `R`).
- **Hot path on `R`.** In `readNonQUIC`, look up `vni`, verify `src == addrA`
  (or `addrB`), and `WriteTo(rawPkt, partnerAddr)` **in place** without even
  rewriting the 8-byte header (both legs share the same `VNI`). Re-binding with
  a fresh challenge updates `addrA`/`addrB` on NAT port changes or roams.
- **Dual `quic.Transport` on `A` and `B`.** Keep `directTr` bound directly to
  the raw `*net.UDPConn` so LAN/WAN direct paths retain full GSO/ECN/DF. Bridge
  stripped Geneve packets from `readNonQUIC` into a lightweight virtual
  `genevePacketConn` (`net.PacketConn` using `geneveAddr{relay, vni}`) owned by
  a second `relayTr`. `A` then handshakes `tunn-direct/3` **end-to-end with
  `B`** — directly pinning `B`'s host key, reusing `B`'s 0-RTT session tickets,
  and running a single end-to-end QUIC congestion loop.

**Caveats.**
- MTU shrinks by 8 B: `QUICInitialPacketSize = 1200` still fits inside 1280 B
  IPv6 (`1200 + 8 + 8 + 40 = 1256`), but the virtual `PacketConn` cannot set DF
  or run kernel PMTUD, so `relayTr` must disable PMTUD and cap payload size
  conservatively (~1200–1232 B).
- `A`/`B` lose GSO/ECN offload on the relayed leg (direct paths are untouched);
  acceptable for WAN peer-relay speeds while eliminating `R`'s bottleneck.
- UDP-only; UDP-blocked networks still fall back to central relay (`:22`/`443`).

**Trigger:** low-spec peer-relay hosts hitting CPU/memory pressure under splice
load, interactive latency spikes during concurrent bulk transfers over a peer
relay, or wanting end-to-end 0-RTT and unified `tunn-direct/3` handling on
relayed legs.

Related: `internal/node/direct_relay.go`, `internal/node/direct_quic.go`,
`internal/proto/direct.go`, `internal/netwin/netwin.go`.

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

## Technical debt backlog (2026-12-08 status)

Deferred items from the December 2026 codebase-wide technical debt review — worth doing on demand, not urgent:

- **Split remaining large Go packages & Flutter widgets on demand**: `internal/muxer` (~9.4k LOC; `rex_proto.go`, `rex_hub.go`, `hc_hub.go`, `hc_proto.go`), `internal/dial` (~8.9k LOC; `race.go` vs `relayfirst.go`, dual CLI/embedded relay & signal stacks), and remaining ~1k-LOC Flutter/native files (`browser_page.dart`, `theme_sheet.dart`, `app_shell.dart`, `inbox_page.dart`, `TunnBrowserWebView.swift`). (`internal/node/session.go` and the 7 large `features/terminal` files were split in PR #622 and `fd471ae`.)
- **Dart DL ABI verification / `ffigen` for `cmd/libtunn`**: FFI symbol exports are now derived from `cmd/libtunn/export.go` as the single source of truth (`make ffi-exports` + `TestFFIExportsSSOT` drift tests), and the dylib-loading boilerplate was extracted into `flutter/lib/core/native/tunn_dylib_loader.dart`; remaining deferred work is evaluating `ffigen` / Dart DL ABI verification for `cmd/libtunn/dart_dl.go`.
- **Move `RoomAgentsBlob` unsealing into `cmd/libtunn`**: Shared Go/Dart golden JSON contract tests shipped in `a84a21f`; remaining optional cleanup is moving `RoomAgentsBlob` unsealing/validation into `cmd/libtunn` (dropping `room_agents_codec.dart` and evaluating alternatives for `pinenacl`'s remaining Ed25519 call sites).
- **Remaining Go test parallelization & timing tail**: PR #628 moved `node`/`dial` test seams into structs, enabled `t.Parallel()` across ~70% of Go tests (964/1,402), and cut test `time.Sleep` calls roughly in half (~100 remaining, mostly in `e2e`, `internal/mesh`, `internal/server`, and `internal/resume`); remaining tail is parallelizing `cmd/tunn`, `cmd/libtunn`, and further trimming remaining sleeps.
- **Basic server metrics**: Server logging moved to `log/slog` in `aaea7c9`; remaining deferred work is exposing basic runtime/splice/cache metrics via `expvar` or `/metrics`.
- **Flutter package metadata & third-party fork hygiene**: Rename `pubspec.yaml` package from `conduit` and update its description (still says `"tunn.sh macOS client"` despite iOS/Android support), document/upstream `dartssh2_conduit` and `conduit_vt` fork deltas, remove the private `markdown_engine_flutter/src/built_in_mermaid.dart` import when exported upstream, and parameterize `GOARCH` in `flutter/tool/build_tunn_dial.sh`.
- **Windows cold-dial follow-ups** (found fixing the ProxyCommand fd-state hang): Win32-OpenSSH's `ssh.exe` sets `SSH_AUTH_SOCK=\\.\pipe\openssh-ssh-agent` when it is unset, so a ProxyCommand `tunn dial` keys its `_signal` socket on a different identity than the one `tunn install` warmed from PowerShell, and the first `ssh <node>.tunn` spawns its own proxy instead of reusing the warm one (canonicalize the default agent pipe in `signalIdentity` on Windows). `DialRelay`'s readiness `SetReadDeadline` is a no-op on Windows anonymous pipes, so a wedged `ssh -W` blocks forever instead of failing after `relayStartTimeout`. A `_signal` proxy an older build spawned from a ProxyCommand still carries the leaked fd state, and `signalDialable` keeps reusing it (each request stalls for `signalRequestTimeout`, 20s; its idle timer resets per request and nothing replaces it), so upgraded Windows clients need it killed by hand — consider stamping the proxy with the build version and replacing a mismatched one.
- **Theme palette file & Flutter `material_ui` migration**: Split `flutter/lib/core/theme/app_palette.dart` (1.5k LOC) if palette churn grows, and migrate `package:flutter/material.dart` imports to `package:material_ui/material_ui.dart` once the ecosystem stabilizes.

---

## Dropped ideas

Considered and consciously not done. Kept so they are not re-derived — each
carries why it was dropped and what would revive it.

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
