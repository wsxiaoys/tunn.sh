# PLAN — QUIC Network Exit (`tunn up`)

Status: **Approved (Audited & Ready for PR 1)**
Last updated: 2026-12-16

## One-liner

Expose any QUIC-reachable (`StreamRelay`-capable) room node as a zero-root, zero-central-relay-bandwidth **network exit** over native QUIC Streams (TCP) and QUIC Datagrams (UDP), surfaced as a built-in feature of `tunn up` on a dedicated loopback unified Mixed (SOCKS5 + HTTP) port (`127.0.0.1:22880`, routing both `*.tunn` loopback and public Exit).

---

## Why

- Today `tunn.sh` has **no public network exit**: `innerServer.forward()` in `internal/node/sshd.go` strictly restricts SSH `direct-tcpip` (`ssh -L` and `ssh -D`) to loopback targets (`127.0.0.1` / `::1` / `localhost`) on the node.
- Simply relaxing `sshd.go`'s `direct-tcpip` loopback restriction to allow public egress would be the wrong architecture:
  1. **Central-relay bandwidth risk**: `ssh -D` over `tunn dial` or `ssh -J` can fall back to the central TCP edge relay, which is sized for terminal traffic, not bulk internet egress.
  2. **Cross-connection head-of-line blocking & double encryption**: every proxied TCP connection would share one inner SSH stream + `internal/resume` replay buffer.
  3. **No UDP**: OpenSSH `-D` does not support SOCKS5 `UDP ASSOCIATE`.
  4. **Blurred security boundary**: keeping `sshd` loopback-only and `internal/exit` public-only keeps internal loopback access and public internet egress strictly orthogonal.
- Meanwhile, `tunn.sh` already has QUIC hole-punching + Geneve `peer-relay` (`quic-go v0.66.0`, natively supporting RFC 9221 QUIC Datagrams), `internal/sysproxy`, and the `tunn up` desktop panel (`:22879`).
- By adding a lean, standalone `internal/exit` QUIC protocol (TCP per-stream + UDP per-datagram) that is **strictly QUIC-only**, desktop users get a fast, native exit proxy on `127.0.0.1:22880` that also plugs directly into Karing / Clash / sing-box / browsers / terminals as a single upstream (covering both `*.tunn` and public Exit)—without `tunn.sh` building a Proxy Layer (TUN, GeoIP, FakeIP, rule engines).

---

## Scope

### In scope
- **Protocol (`internal/proto`, `internal/exit`)**:
  - Dedicated ALPN `DirectALPNExit = "tunn-exit/1"` with its own `*tls.Config` (`SessionTicketsDisabled: true`), reusing `EncodeDirectSNI` punch tokens and `host_ed25519` TLS pinning.
  - Standalone `internal/exit` package (no `os/exec`, no `internal/node`, no server/mesh/Charm deps, so `cmd/tunn`, `internal/node`, and `cmd/libtunn` can all link it cleanly per `deps_test.go`).
  - Stream 0 client-initiated hello + SSH-key challenge-response auth + immediate revocation via `setKeys` (with lock-guarded TOCTOU re-check).
  - Stream 1..N per-connection outbound TCP (public unicast IPs only via `netiface.IsPublic`, DNS-rebinding safe).
  - QUIC Datagram outbound UDP (Full-Cone NAT per `SessionID`, dynamic `DatagramTooLargeError` MTU adaptation with floor guard, application-layer fragmentation with bounded all-or-nothing reassembly, public unicast IPs only).
- **Control plane (`internal/server/info.go`, `internal/dial`, `internal/node`, `cmd/tunn`)**:
  - Add minimal additive `Relay bool` field to `infoNode` (`internal/server/info.go`) so clients can see `StreamRelay`-capable exit candidates in `/info` without probing every node.
  - A node serves exit iff it advertises `StreamRelay` (peer-relay enabled; `--peer-relay=false` / `TUNN_PEER_RELAY=0` is the only opt-out — no separate exit flag).
  - `DialExitQUIC` in `internal/dial` (`direct` / `direct-wan` only; never central TCP `relay`, never in-room `peer-relay`; never `internal/resume`; bypasses `DirectALPN3` early-race/ticket paths; returns an owned `*ExitConn` whose `Close()` cleanly retires `tr`/`pc`).
  - Desktop control built into `tunn up` web panel (no new top-level `tunn exit` CLI subcommand; exit proxy always listens on `panelPort + 1` — `22880` for default `--port 22879`, never stored as a separate preference).
- **Data plane (`internal/exit`, `internal/node/quic.go`, `internal/dial/quic.go`, `cmd/tunn/up*`)**:
  - Dedicated loopback-only unified Mixed (SOCKS5 TCP+UDP + HTTP/1.1 keep-alive) proxy in `internal/exit` on `127.0.0.1:22880` (no auth on loopback, no non-loopback bind, leaving mobile `internal/socks.Server` untouched):
    - `*.tunn:<port>` → routes to the target room node's loopback;
    - Public domains/IPs → routes through the active Exit node (strictly public-only) when Exit is enabled.
  - `:22879` stays dedicated to the `tunn up` web panel, local API, `/proxy.pac`, and `*.tunn` HTTP handler.

### Explicitly out of scope (non-goals)
- **No central TCP edge relay or peer-relay fallback for Exit**: Exit is `direct` / `direct-wan` only (fail-closed if no direct QUIC path can be established, and the node's Geneve `peer-relay` listener refuses `DirectALPNExit`).
- **No `internal/resume` on Exit**: bulk short-lived egress connections reconnect on network change instead of buffering megabytes in `replayBuffer`.
- **No L3 TUN / Proxy Layer / GeoIP / FakeIP / rule engine**: desktop users who want complex routing point Karing / Clash / sing-box / SwitchyOmega at `127.0.0.1:22880`.
- **No iOS / Android system VPN extension in this milestone**: mobile stays on in-app browser (`libtunn`) only; system VPN (`NEPacketTunnelProvider` / `VpnService` + `hev-socks5-tunnel`) is deferred to a separate milestone.
- **No private-network / loopback egress via Exit (strict public-only)**: Exit rejects loopback, link-local / cloud metadata, RFC 1918 / ULA, CGNAT, `198.18.0.0/15`, and multicast destinations (no `--exit-allow-private` flag in MVP). Loopback services continue to use `<node>.tunn:<port>` / `ssh -L`.
- **No symmetric-NAT multi-hop exit** (`Caller → peer-relay → symmetric-NAT exit`) in MVP: only `StreamRelay`-advertised nodes are listed as exit candidates.
- **No anti-censorship camouflage / active-probing masquerade**: keep explicit `DirectALPNExit = "tunn-exit/1"`, `EncodeDirectSNI`, and standard `quic-go` congestion control (no `"h3"` masquerading, website reverse-proxy, or Brutal congestion control) to stay aligned with `tunn.sh`'s private-network and App Store positioning.

---

## Design

### 1. Protocol (`internal/proto/direct.go` + `internal/exit`)

#### Handshake & Framing
- Adds dedicated ALPN `DirectALPNExit = "tunn-exit/1"` alongside `DirectALPN3 = "tunn-direct/3"`, with a separate `exitTLS` `*tls.Config` (`NextProtos: []string{proto.DirectALPNExit}`, `SessionTicketsDisabled: true`) in `internal/node/direct_quic.go`:
  - Clean break (no backward-compat shim): nodes without `DirectALPNExit` fail TLS ALPN negotiation directly.
  - `ParseDirectTicketSNI` / `d.ticketConf` stay strictly scoped to `DirectALPN3` so 0-RTT tickets can never cross ALPNs or bypass Stream 0 nonce auth.
  - Reuses `EncodeDirectSNI` one-time `punchToken` and `host_ed25519` TLS certificate pinning.

#### Stream 0 — Control & Authentication (Client Writes First)
Preserves `docs/security-model.md` (inner cryptographic auth + immediate revocation) without routing through `sshd`, while respecting `quic-go`'s lazy `OpenStreamSync` and `handleQUIC`'s `AcceptStream`-before-token-consume invariant:
1. **Caller writes first**: Caller opens Stream 0 and immediately writes `[ver=1 (1B)][flags=0 (1B)]` so a `STREAM` frame goes on the wire and wakes `conn.AcceptStream(sctx)` on the Node.
2. Node validates/consumes the punch token, keeps `unauthSlot` held (bounded by `prefaceTimeout`), and writes `[ver=1 (1B)][status=OK (1B)][nonce (32B)]`. (A non-`StreamRelay` node refuses the `tunn-exit/1` ALPN during the TLS handshake before Stream 0 is ever opened.)
3. Caller signs `"tunn-exit/1" || nodeHostPub || nonce` via its `SignerSource` and sends a count-prefixed bounded list of proofs: `[count (1B)]` (1..16) followed by `count` `[pubKeyLen (2B)][pubKey][sigLen (2B)][sig]` entries for multi-key `ssh-agent` / `~/.ssh/` setups, avoiding burning one-time punch tokens on non-matching keys.
4. Node checks each `pubKey` against `s.keys` and validates `sig` (supporting all SSH key types); on the first match it registers `(fingerprint → *quic.Conn)` **under the same `s.mu` lock re-checking `s.fps[fp]`** (eliminating `setKeys` revocation TOCTOU, matching `sshd.go:trackConn`):
   - On failure: replies `[status=ErrAuth (1B)]` and closes (releasing `unauthSlot`).
   - On success: releases `unauthSlot`, replies `[status=OK (1B)]`, and starts accepting outbound streams + datagrams.
5. Post-auth control frames on Stream 0:
   - `CtrlCloseUDP (0x01) + SessionID (2B)`: caller notifies node that a SOCKS5 `UDP ASSOCIATE` TCP control socket closed, freeing the remote UDP socket immediately.
   - `CtrlNotice (0x02) + Code (1B)`: node notifies caller on `revoked` / `shutting_down`.

#### Stream 1..N — Outbound TCP
Each outbound TCP connection opens one independent bidirectional QUIC stream:
```text
Caller → Node: [Ver=1 (1B)] [Cmd=TCP (1B)] [ATYP (1B)] [Addr (var)] [Port (2B)] [initial payload...]
Node → Caller: [Status (1B)] [response payload...]
```
- `ATYP` matches SOCKS5 (`0x01` IPv4 4B, `0x03` Domain 1B-len + bytes, `0x04` IPv6 16B).
- Node resolves any domain target, filters to `netiface.IsPublic` IPs, and dials via userspace `net.DialContext("tcp", ip:port)` (no root, no TUN).
- Bidirectional `io.Copy` with `CloseWrite` half-close propagation.

#### QUIC Datagram (RFC 9221) — Outbound UDP
Symmetric framing in both directions (TUIC v5 compact binary addressing + Hysteria 2 adaptive fragmentation):
```text
+------------+-----------+-----------+---------+------+----------+------+---------+
| SessionID  | PacketID  | FragTotal | FragID  | ATYP |   Addr   | Port | Payload |
|  2 bytes   |  2 bytes  |  1 byte   | 1 byte  |  1B  | Variable |  2B  |  var    |
+------------+-----------+-----------+---------+------+----------+------+---------+
```
- **Fast path (`FragTotal == 1 && FragID == 0`)**: bypasses reassembler completely.
- **Fragmented path (`1 < FragTotal <= 8`)**:
  - Sender starts with conservative `maxDatagramSize` below the 1200B QUIC packet size to account for QUIC headers + CID + AEAD tag: **`1140` on `direct`/`direct-wan`**.
  - If `conn.SendDatagram` returns `*quic.DatagramTooLargeError`:
    - If `err.MaxDatagramPayloadSize <= maxHeaderLen` (including `0`): treat datagrams as unsupported on this path and fail/drop cleanly (never loop).
    - Otherwise update `maxDatagramSize = err.MaxDatagramPayloadSize`, re-fragment once, and retry.
  - Receiver keeps a bounded per-session reassembly cache (up to 4 in-flight `PacketID`s, 1.5s TTL). All-or-nothing: any missing/evicted fragment drops the whole packet without retransmission.
- **Lazy UDP socket creation & Full-Cone NAT**:
  - Node creates `net.ListenUDP("udp", nil)` on the first datagram for a `SessionID` (saving 1 RTT), and spawns a read loop that wraps replies with the remote `SourceAddr` back into QUIC Datagrams.
  - Every `SessionID` is reclaimed on: `CtrlCloseUDP`, 60s idle timeout, connection close, or `setKeys` revocation.

---

### 2. Control Plane

- **Minimal server change (`internal/server/info.go`)**:
  - Add additive `Relay bool` (`json:"relay,omitempty"`) to `infoNode` derived from `node.Serves(proto.StreamRelay)` (verified non-breaking for `testdata/contracts/room_info.json` and Flutter `RoomNode.fromJson`). Desktop UI filters/prefers `relay == true && nat != "symmetric"`.
- **QUIC-only dialing & transport ownership (`internal/dial`)**:
  - Expose `DialExitQUIC(ctx, cfg) (*ExitConn, error)` where `ExitConn` owns `{Conn *quic.Conn, PathKind string}` plus a `Close() error` backed by `retireUDPBundle` (closing `ec.Conn`, calling `r.removeRetired(ru)`, and calling `ru.close()` unconditionally so `ru.once.Do` guarantees `tr`/`relayTr`/`genevePC`/`pc`/`udpCancel` teardown completes before `Close()` returns).
  - Pass `context.Background()` (not the bounded dial `ctx`) to `r.initUDP(...)` so the retired UDP bundle's lifetime is bound to `ExitConn.Close()` rather than the dial timeout; on any failure before returning `*ExitConn`, call `r.shutdownUDP()` to avoid leaking sockets/goroutines.
  - Set `r.token = newToken()` with `defer r.clearPendingPunch()` before `learnNoEarly` (failing immediately on error without `r.lastPeer` fallback, skipping `DirectALPN3` warm-LAN/mDNS/ticket-cache paths), set `allowRelay: false, allowPeerRelay: false`, guard `w.rw == nil` in `probeQUIC`/`abortLosers`, and call `cnt.relayStarted()` in `race.go` when `!opts.allowRelay` so `runRace` returns promptly when all direct QUIC candidates fail.
- **Desktop signer source (`cmd/tunn` → `internal/exit.SignerSource`)**:
  - `internal/exit` accepts `SignerSource func(ctx) ([]ssh.Signer, func(), error)` and a dial callback (zero `os/exec` and zero `internal/dial` imports inside `internal/exit`, keeping `TestLibtunnDeps` and `internal/node` dependency-clean).
  - Desktop `cmd/tunn` parses `ssh -G <relay>` for `IdentityAgent` (`none`, `SSH_AUTH_SOCK`, `~`, env vars, Windows named pipe `\\.\pipe\openssh-ssh-agent` via `os.OpenFile` in `_windows.go`) and all existing `IdentityFile` paths, signs via agent first then unencrypted files, and closes the agent socket immediately after Stream 0 auth (zero FD leak in long-running `tunn _up`).
- **Node revocation & `StreamRelay` gating (`internal/node`)**:
  - `setKeys` revokes removed `fp`s via `exitRegistry.CloseByOwner(revokedFP)` alongside `s.revokeResume(prevFps, fps)`; `exitRegistry` registers under `s.mu.Lock()` re-checking `s.fps[fp]` (matching `sshd.go:trackConn`) and holds `unauthSlot` (with `d.prefaceTimeout` on Stream 0) until Stream 0 SSH auth succeeds.
  - A node serves exit iff it advertises `StreamRelay` (peer-relay enabled; `--peer-relay=false` / `TUNN_PEER_RELAY=0` opts out of both peer-relay and exit, and non-`StreamRelay` nodes refuse the `tunn-exit/1` ALPN at the TLS handshake).
- **Desktop UX (`cmd/tunn/up*`, `internal/webproxy`, `internal/prefs`)**:
  - Built into `tunn up` (no new top-level `tunn exit` CLI subcommand); exit proxy always listens on `panelPort + 1` (`22880` for default `--port 22879`), with only `{Port}` persisted in `up.json` and nothing in `prefs.json`.
  - `tunn _up` fetches/caches the room node list via `ssh <relay> info --json` (`name`, `online`, `hostKey`, `relay`, `nat`) for the Exit selector.
  - Selecting an exit node immediately runs `DialExitQUIC` to verify reachability and display status (`direct` / `direct-wan` / `idle` / `UDP blocked`); the connection is reused while active, reaped after 15m idle (matching `webproxy.IdleTimeout`), and re-dialed lazily on subsequent traffic.
  - **Decoupled `*.tunn`-only PAC**: `/proxy.pac` uses only normalized hostname suffix matching (never `isInNet()` or `dnsResolve()`), routing `*.tunn` → `PROXY 127.0.0.1:22880` and returning `DIRECT` for everything else. Toggling or switching Exit Node never modifies `/proxy.pac` or OS system proxy settings.

---

### 3. Data Plane & Resource Caps

- **QUIC config (`internal/node/quic.go`, `internal/dial/quic.go`, `internal/netwin/netwin.go`)**:
  - Set `EnableDatagrams: true` on both dialer and listener `quic.Config`.
  - Raise listener `MaxIncomingStreams` from `4` (`netwin.QUICMaxIncomingStreams`) to `513` (Stream 0 + 512 concurrent outbound TCP streams; updating `internal/netwin/netwin_test.go` and `internal/node/quic_test.go`), while enforcing in `handleQUIC` that **`DirectALPN3` connections still accept at most 1 stream** (actively closing via a canceled `watchCtx` watcher if a 2nd stream arrives) and **`DirectALPNExit` connections do not accept streams 1..N until Stream 0 SSH auth completes**.
- **Strict public-only egress guard (DNS-rebinding safe)**:
  - Before dialing TCP or sending UDP, Node resolves any domain target to concrete IP(s) first and validates each IP: reject `ip.Zone() != ""` **before** `ip.Unmap()`, require `netiface.IsPublic(ip)`, and additionally reject IPv4 `0.0.0.0/8`, `192.0.0.0/24`, `192.88.99.0/24`, `240.0.0.0/4`, and for non-4-in-6 IPv6 require `2000::/3` while excluding `2002::/16` (6to4), `2001::/32` (Teredo), `2001:2::/48`, `2001:10::/28`, and `2001:20::/28`. (Leaves `netiface_test.go` doc-IP assertions untouched.)
  - TCP tries valid public IPs in order (or Happy Eyeballs); UDP caches resolved public IPs briefly (30s TTL) preferring IPv4 then IPv6. Rejected TCP streams return `ErrAddrNotAllowed`; rejected UDP datagrams are dropped.
- **Per-connection caps on Node**:
  - Max concurrent outbound TCP streams per Exit conn: `512`.
  - Max active UDP `SessionID`s per Exit conn: `256`.
  - Max fragments per UDP packet: `8`.
- **Dedicated Unified Local Mixed Proxy (`internal/exit` on `127.0.0.1:22880`)**:
  - Separate from mobile `internal/socks.Server` (avoiding iOS regressions, mandatory RFC 1929 auth, and `Connection: close`).
  - Loopback-only (`127.0.0.1:22880`, no auth), supporting HTTP/1.1 keep-alive proxy (`CONNECT` + plain HTTP), SOCKS5 `CONNECT` (TCP), and SOCKS5 `UDP ASSOCIATE` (`CMD=0x03`, reusing `UDP 127.0.0.1:22880`).
  - All HTTP, SOCKS5 TCP, and SOCKS5 UDP traffic to the active exit node multiplexes over a **single `*ExitConn`** (independent QUIC Streams + Datagrams sharing congestion control and PMTUD); `*.tunn:<port>` TCP branches to an injected `(*webproxy.Handler).DialNode(ctx, node, port)` callback (reusing `webproxy`'s SSH pool without making `internal/exit` import `webproxy` and independent of `web.enabled`), rejecting SOCKS5 UDP targeting `*.tunn`. Public traffic is rejected cleanly when no Exit node is selected.
  - **DNS semantics**: traffic sent to `127.0.0.1:22880` via `http://` or `socks5h://` sends domain names to `22880` and resolves DNS remotely on the exit node (zero local ISP DNS leak; panel copy buttons default to `socks5h://127.0.0.1:22880`). `/proxy.pac` only routes `*.tunn` to `22880` and leaves public traffic `DIRECT`. `socks5://` without `h` resolves locally before dialing; non-proxied OS tools (e.g. `dig`) remain on system DNS.
  - **Exit self-IP hairpin bypass**: when a TCP connection on `127.0.0.1:22880` targets a public IP literal matching the active exit node's own remote IP (`exit.Client.RemoteIP()`), the Mixed proxy dials that IP directly from the local machine instead of forwarding through the exit (avoiding NAT/EIP hairpin failure on cloud VMs). Domain names are never resolved locally (preserving `socks5h` zero-DNS-leak semantics), and private/loopback IPs are never bypassed.
  - Switching exit nodes swaps the `exit.Client` target without closing `127.0.0.1:22880`.

---

## Phases (2 PRs)

### PR 1 — Core Exit Protocol (TCP + UDP) + Node + `DialExitQUIC` + `/info` Relay Field + e2e
- Add `DirectALPNExit` in `internal/proto/direct.go`.
- Add `Relay bool` (`json:"relay,omitempty"`) to `infoNode` in `internal/server/info.go`.
- Implement `internal/exit`:
  - Stream 0 client-first hello + SSH-key challenge-response auth + revocation registry (with lock-guarded TOCTOU check) + `CtrlCloseUDP` / `CtrlNotice`.
  - Stream 1..N outbound TCP forwarding + `netiface.IsPublic` egress guard (DNS-rebinding safe).
  - QUIC Datagram outbound UDP (Full-Cone NAT per `SessionID`, `1140`/`1080` initial max + `DatagramTooLargeError` adaptive fragmentation with floor guard, bounded all-or-nothing reassembler, 60s idle / `CtrlCloseUDP` cleanup, `netiface.IsPublic` guard).
- Wire into `internal/node` (`quic.go`, `direct_quic.go` `exitTLS` + `handleQUIC`, `setKeys` revocation, `StreamRelay` / `!cfg.NoRelay` gating with TLS ALPN refusal when peer-relay is disabled) and `internal/dial` (`DialExitQUIC` returning owned `*ExitConn`).
- Add unit + e2e tests covering `direct`, `direct-wan`, `peer-relay`, TCP + fragmented UDP, `setKeys` revocation, ALPN refusal when `--peer-relay=false`, `netiface.IsPublic` blocking, and rejection of central TCP fallback.

### PR 2 — Desktop Unified Mixed Proxy (`22880`) + `tunn up` Panel & `proxy.pac`
- Implement the loopback-only unified Mixed proxy (HTTP/1.1 keep-alive + SOCKS5 TCP + SOCKS5 `UDP ASSOCIATE`, routing `*.tunn` loopback + public Exit) in `internal/exit` (leaving mobile `internal/socks.Server` untouched).
- Implement desktop `SignerSource` in `cmd/tunn` (`ssh -G` `IdentityAgent` + existing `IdentityFile`s, closing agent unix socket after each handshake).
- Wire room node discovery, `exit.Client` (immediate connect-on-select + 15m idle reap + lazy reconnect), derived `panelPort + 1` (`22880`) exit listener, `tunn up` web panel Exit controls, and leak-free `/proxy.pac` routing.
- Verify with browser, `curl --proxy socks5h://127.0.0.1:22880`, UDP test, `*.tunn` access through `22880`, and Karing / Clash upstream.

---

## Open Questions

None — all MVP design decisions are resolved and code-audited below.

---

## Decisions

- **Direct-QUIC-only, fail-closed**: Exit traffic is `direct` / `direct-wan` only and never traverses the central TCP edge relay (`tunn.sh`) or in-room Geneve `peer-relay`.
- **No `internal/resume` on Exit**: Exit runs directly on QUIC Streams and Datagrams; reconnects establish a fresh `*ExitConn`.
- **Dedicated ALPN (`tunn-exit/1`) & isolated `exitTLS`**: Clean break (no backward-compat shims), `SessionTicketsDisabled: true`, and client-writes-first Stream 0 hello to avoid `OpenStreamSync` / `AcceptStream` deadlock.
- **Minimal `/info` addition (`Relay bool`)**: Exposes `StreamRelay`-capable nodes cleanly to `tunn up` without probing; a node serves exit iff it advertises `StreamRelay` (`--peer-relay=false` opts out of both).
- **Unified loopback-only proxy on `127.0.0.1:22880`**: Built into `tunn up` (no `tunn exit` CLI subcommand), separate from `:22879` (panel/API/PAC) and mobile `internal/socks.Server`. Handles both `*.tunn` loopback and public Exit on one Mixed (SOCKS5 TCP+UDP + HTTP/1.1) port with no auth on loopback.
- **Lifecycle & `proxy.pac`**: Connect immediately on exit selection to verify QUIC reachability, reap after 15m idle, and re-dial lazily on new traffic. `/proxy.pac` stays `*.tunn`-only (`PROXY 127.0.0.1:22880` for `*.tunn`, `DIRECT` for everything else) and Exit Node never modifies `/proxy.pac` or OS system proxy settings.
- **Strict public-only egress (no private-network jump in MVP)**: Node validates resolved IPs with `netiface.IsPublic` before dialing TCP or sending UDP.
- **Keep `internal/exit` dependency-clean**: Must satisfy `deps_test.go` (`TestClientDeps`, `TestNodeDeps`, `TestLibtunnDeps`) for future mobile reuse.
- **Delivery split into 2 PRs**: PR 1 (protocol + node + dial + `/info` + e2e), PR 2 (desktop `22880` unified Mixed proxy + signer source + `tunn up` panel + `proxy.pac`).
