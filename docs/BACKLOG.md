# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-11-25

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-M*.md` with a real
scope and phases. Current plans: [`PLAN-M3.md`](PLAN-M3.md) (Ovis discovery +
`ssh -L`), [`PLAN-M2.md`](PLAN-M2.md) (node model).

---

## P2P / NAT traversal

**The idea:** whenever two ends can reach each other directly, carry the same
end-to-end encrypted inner SSH over that path instead of through the tunn.sh
relay. Today tunn.sh is a star: node → server → caller. Node→node reach is
already authorized in policy (`Allowed(caller.Node, target.Reachable)`), it
just physically flows through the server. P2P makes the server a control
plane only.

**Why this is tractable here (unlike generic P2P):** two pieces that generic
NAT traversal has to invent already exist:

1. an always-on authenticated control channel to every node (the yamux/SSH
   tunnel), which is a free signaling plane;
2. a working relay (the current `ssh -J` path), which is a free fallback.

So the whole problem collapses to **candidate discovery + hole punching +
reliable framing**, with the relay always available underneath.

### Why not WireGuard

WireGuard is a data-plane crypto layer, not discovery/NAT traversal. It would
replace the framing cell while leaving discovery, signaling, punching and
fallback untouched — i.e. it does not delete any of the hard parts. It also
adds a TUN device / `CAP_NET_ADMIN`, needs UDP (often blocked), and its
`AllowedIPs` is network-level, widening a member key's blast radius from
per-service to the whole subnet. tunn.sh already has a better fit in that
cell: the inner SSH that every caller already speaks. Revisit only if
tunn.sh ever decides to be an L3 fabric ("every app, transparently"), which
is explicitly not the M3 positioning.

### Sketch

Four problems, and where each lands:

| Problem | Approach |
| --- | --- |
| Discovery (learn public addr) | server doubles as STUN (it already sees every node) |
| Signaling (swap candidates) | reuse `hello` / control messages; on-demand request for `tunn dial` |
| Punching (open the NAT) | simultaneous UDP sends from the punching socket |
| Framing (reliable stream) | QUIC, each stream fed to `innerServer.serveConn` |
| Fallback | existing relay via `ssh -W node+<name>:22 tunn.sh` |

Candidate kinds, gathered on the same UDP socket used to punch:

- **host** — local interface IPs (same enumeration as the proposed
  `hello.direct`);
- **srflx** — server-reflexive, from a STUN binding request answered by the
  server;
- **v6** — a public IPv6 address is a direct path with no NAT at all; common
  on mobile, cheap to support;
- **UPnP / NAT-PMP** — optional stable inbound mapping on cooperative routers.

Because the **inner SSH remains the real auth**, the untrusted punch path
needs no new trust model: caller-key auth and node host-key pinning are
identical to the relayed path. The server brokers candidates and never sees
data — the blind-relay property holds.

### Command shape

Unchanged UX; `tunn dial` becomes the direct-first, relay-fallback
ProxyCommand.

```sh
ssh -o ProxyCommand='tunn dial macbook' macbook
# internally: gather -> signal -> race direct candidates -> else relay
# prints "direct <addr>" or "relayed via tunn.sh"
```

`info` / TUI could report per node: `direct (v6)` / `direct (srflx)` /
`relayed` / `symmetric NAT`.

### Fallback and lifetime

- Never all-or-nothing: race direct candidates against a warm relay and use
  whichever connects first.
- QUIC keepalive + connection migration keeps a punched path alive across NAT
  rebinds and network changes.
- On path death, re-punch or drop to relay.

### Suggested build order (if pursued)

1. **mDNS + host candidates** — same-LAN direct with zero server involvement
   and no new port. Best payoff per line.
2. **IPv6 direct** — free direct path for a large slice of clients.
3. **STUN + signaling + punch + QUIC** — real NAT traversal.
4. **Relay always as fallback**, plus resume/re-punch.

### Limits / open questions

- **Symmetric NAT / CGNAT** (common on mobile and some ISPs) will not punch;
  a meaningful fraction stays relayed. Accept and rely on fallback.
- **UDP is sometimes blocked** — the same reason M3 declines to compete with
  Tailscale. Relay fallback covers it.
- **Deployment:** the Fly service currently exposes only TCP 22
  (`fly.toml`); STUN/punch needs a UDP service or a separate public host.
- Should there be an explicit `--p2p` opt-in per node, or is it on by default
  with relay always available?
- Does exposing a direct listener (LAN/UDP) need a lightweight pre-auth gate
  so port scans don't reach the SSH banner, or is key-auth at the inner SSH
  enough?
- Signaling messages: extend `hello`/`keys`, or a separate on-demand
  request/response for `tunn dial`?
- mDNS discovery on a hostile LAN is spoofable; host-key pinning makes a
  spoofed advertiser harmless, but is it worth the surface?

---

## Local apps beyond M3

Moved out of the M3 draft when M3 was narrowed to Ovis discovery + desktop
`ssh -L`. Builds on M3's probe, `apps` / `caps` and node `direct-tcpip`.

### Positioning: a shared layer, not a competing relay

We do not compete with Tailscale (network-level reachability, every native
app works, OS keeps it alive; but VPN app + account on the phone, one VPN at a
time on iOS, UDP blocked on some networks). In practice we would compete with
the apps' own relays (Ovis relay, T3 Connect), which also carry product
features: accounts, pairing, push, billing. For "use *one* app from my
phone", the app's relay wins. Where tunn.sh wins is being **one layer for
everything on your machines** — shell / exec / sftp, coding agents using
`ssh -J`, and every local web app — with no account, self-hostable. So aim to
be **a connection option inside those apps**, not a replacement.

### More detectors and ports

- **T3 Code** probe: `~/.t3/runtime`, `t3 status --json`, default port
  `3773`. Needs a test environment.
- **Arbitrary loopback ports** (dev servers) with an explicit per-node
  opt-in; LAN / SOCKS egress.
- **Separate forward permission** (`forward:7317`) narrower than `Allowed`.
- **`ssh tunn.sh info --json`** as a read-only listing for app integrations.

### Mobile access

**First choice: no app of our own.** Ovis's mobile app already has an "SSH
PC" mode (phone-side SSH client + `direct-tcpip` + WebView). If it supports a
jump host (ProxyJump), tunn.sh is simply one way to reach the PC over SSH.
Ask / contribute that first; same idea for T3 Code's apps.

**Only if that fails: a mobile app shell** — a generic SSH client whose home
screen is the room's apps.

- **Transport:** embedded SSH client (SwiftNIO SSH on iOS, ConnectBot
  `sshlib` on Android). Two hops: SSH to `tunn.sh` → `direct-tcpip` to the
  node → inner SSH → `direct-tcpip` to `127.0.0.1:<app port>`.
- **Presentation:** one phone-local loopback listener per app; WebView loads
  `http://127.0.0.1:<port>` (secure context for free, one origin per app). A
  random `HttpOnly` gate cookie per listener keeps other phone apps out.
- **Discovery:** node list + `apps` from `info --json`.
- **Lifecycle:** iOS suspends sockets in the background → reconnect on
  foreground, never resend a draft (Ovis's `SshTunnel.wake` behaviour).
- **Identity:** device key in Keychain / Secure Enclave or Android Keystore,
  authorized as an admin key (or a future narrower "viewer" member). Host
  keys of tunn.sh and nodes pinned.
- Secure-context-only features (web push, PWA, mic, clipboard) replaced
  natively; SOCKS inside the shell possible but not needed.
- App Store guideline 4.2: must carry real native value (key management, host
  pinning, terminal).
- Open: first platform (iOS / Android), same repo or separate.

### Relay gateway

Browser access without any app: `https://<node>.relay.tunn.sh:<port>` routed
by SNI + destination port to the node's loopback port through node
`direct-tcpip`. One wildcard certificate (per hostname, never per port).

- **Unsettled: where TLS terminates.** Gateway (simple, but tunn.sh sees
  plaintext — breaks the blind-relay promise) vs node (keeps E2EE; per-node
  certificates via DNS-01). Keep routing independent of termination.
- The gateway must authenticate requests itself (Ovis trusts loopback).
- Cookies are not port-isolated across one node's ports.
- SSH has no SNI, so `ssh <node>.tunn.sh` is not a goal; `ssh -J` stays.
