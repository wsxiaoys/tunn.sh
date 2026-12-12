# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-12-12

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-<name>.md` with a real
scope and phases, and is removed once shipped (git history keeps the record).

---

## Transport, NAT traversal & mobile resilience candidates

Remaining candidate in this layer:

- **Speculative local echo in Flutter terminal**: Mosh-style
  lightweight local echo prediction for printable keystrokes on high-RTT links
  (200–400 ms), auto-disabling on no-echo (password) and alt-screen TUI modes
  and reconciling against server output. *Trigger:* high-RTT mobile typing
  latency complaints.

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

Related: `flutter/lib/features/terminal/presentation/terminal_session_io_bridge.dart`,
`flutter/lib/features/terminal/presentation/terminal_session_controller.dart`.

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

## Technical debt backlog (2026-12-12 status)

Deferred items from the December 2026 codebase-wide technical debt review — worth doing on demand, not urgent:

- **Split remaining large Go packages & Flutter files on demand**: `internal/muxer` (`rex_stream.go` ~1.3k LOC, `rex_hub.go` ~1.1k LOC), `internal/dial` (`race.go` vs `relayfirst.go` and dual CLI/embedded relay & signal stacks), and large Flutter files (`app_shell.dart` ~1.3k LOC, `app_palette.dart` ~1.7k LOC).
- **Dart DL ABI verification for `cmd/libtunn/dart_dl.go`**: PR #880 implemented Dart FFI binding generation and drift verification by extending `cmd/libtunn/gen_exports.go` (`flutter/lib/core/native/tunn_ffi_bindings.g.dart` + `cmd/libtunn/export_test.go`); only Dart DL ABI verification for `cmd/libtunn/dart_dl.go` remains as a low-priority optional item.
- **Move `RoomAgentsBlob` unsealing into `cmd/libtunn`**: Optional cleanup to move `RoomAgentsBlob` unsealing/validation into `cmd/libtunn` (dropping `features/room/data/room_agents_codec.dart` and evaluating alternatives for `pinenacl`'s remaining Ed25519 call sites).
- **Basic server metrics**: Expose basic runtime/splice/cache metrics via `expvar` or `/metrics`.
- **Third-party fork hygiene & build scripts**: Document/upstream `dartssh2_conduit` fork deltas, and remove the private `markdown_engine_flutter/src/built_in_mermaid.dart` import when exported upstream.
- **Flutter `material_ui` migration**: Migrate `package:flutter/material.dart` imports to `package:material_ui/material_ui.dart` once the ecosystem stabilizes.

---

## Dropped ideas

Considered and consciously not done. Kept so they are not re-derived — each
carries why it was dropped and what would revive it.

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
