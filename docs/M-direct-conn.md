# M-direct-conn — Direct Connections (LAN first, then hole punching)

Status: **draft / unscheduled** (isolated design roadmap; no milestone number
yet). Sibling to [`M-wireguard.md`](M-wireguard.md) but **not** a dependency on
it: this is a *session-transport* upgrade, not an L3 mesh.

**In one line:** give a `tunn`-installed caller an optional direct data path to
a node — starting with same-LAN reach, later extended to NAT hole punching —
so bulk traffic can bypass the relay, while **every bare-`ssh` caller keeps
today's path and CLI unchanged**.

```
today:     caller ── ssh ──▶ [ central relay ] ── yamux/ssh ──▶ node ──▶ inner sshd
goal:      caller ── ssh ──▶ tunn dial ──▶ direct (LAN) or punched (NAT) ──▶ node
                                   └──────── fallback: central relay ────────┘
```

---

## 1. Why

The relay is the only path today. That is fine for reach and for bare `ssh`,
but it has two costs that grow with use:

- **Bandwidth** — relay egress scales with concurrent links (the `~1M` cap is
  per link, see BACKLOG); bulk transfers pay it.
- **Latency / shape** — every byte takes the relay's detour, and the relay path
  is TCP (head-of-line blocking across muxed streams).

The highest-value traffic to move off the relay is exactly the traffic that is
already close: machines on the **same LAN**, the same VPC, or the same host.
That is a large fraction of real rooms (home, office, cloud region, CI runner
next to its target) and it needs **no NAT traversal at all**.

This doc therefore front-loads the easy, high-value rung (**LAN direct**) and
then extends the same machinery to NAT hole punching. Discovery, the local
agent (`tunn dial`), candidate exchange and fallback are shared by every rung —
only the *candidate types* and the *probing strategy* grow.

---

## 2. Scope / non-goals

**In scope**

- A direct data path between a `tunn`-installed caller and a node.
- LAN / directly-reachable peers first; NAT hole punching later.
- Transport selection (TCP vs QUIC) and its consequences.
- Interaction with the existing relay (fallback), `~/.ssh/config`, and Fly.

**Out of scope (here)**

- L3 / TUN / transparency — that is `M-wireguard.md`.
- Peer relay as a *relay* — sketched in §9, detailed elsewhere.
- Changing what a **bare `ssh`** caller can reach. It stays on the central
  relay; this doc never regresses it.

---

## 3. Baseline: today's path

- `tunn` (the node) dials **out** to the relay with stock `ssh` (subsystem
  `tunn.sh`) and runs a `yamux` mux on that channel
  (`internal/node/node.go`).
- Each relayed stream is served by an embedded SSH server (`innerServer`,
  `internal/node/sshd.go`), so caller → node is **end-to-end encrypted**; the
  relay only forwards.
- Callers reach a node with `ssh tunn.sh+<name>`; `~/.ssh/config` currently
  emits `ProxyJump tunn.sh` (`internal/sshconfig/sshconfig.go`).
- `tunn` has exactly one subcommand today: `connect` (`cmd/tunn/main.go`). There
  is **no `tunn dial` yet** — it is proposed here.

---

## 4. The ladder

Each rung adds *candidate types* and *probing*, never a new architecture.

| Rung | Adds | Works when | Complexity |
| --- | --- | --- | --- |
| **1. LAN direct** | host candidates, direct dial | same LAN / VPC / host | low |
| **2. Public + punching** | srflx candidates, simultaneous send | restricted-cone NATs | high |
| **3. Peer relay** | in-room relay nodes | punching fails, relay reachable | medium |
| **4. Central relay** | (already exists) | always | none |

**Decision: rungs 2 and 3 are *not* shipped as separate standalone steps** — 2
gathers srflx which is only useful *with* punching, and srflx-only has near-zero
value because most NATs are not full-cone. Ship rung 1 first; do "srflx +
punching" as one later milestone.

---

## 5. Rung 1 — LAN direct

**Goal:** when caller and node share a LAN/VPC/host, connect directly and never
touch the relay.

### 5a. Candidates

- Each node reports its **host candidates**: the `ip:port` of a listening socket
  on each eligible interface.
- **Filter interfaces**: exclude loopback-as-candidate (handled specially),
  `docker0`/bridge/veth, VPN tunnels, and link-local. Keep RFC1918 / ULA and the
  primary interface(s). Order by interface priority.
- A candidate is always an **`ip:port`**, never a bare IP — it names the socket
  the peer must reach.
- Same-host case may use loopback or a unix socket.

### 5b. Who dials, who listens

- Every node already needs a listener for peer links; for rung 1 a **TCP**
  listener is enough (see §8).
- The dialer is `tunn dial` on the caller side. A node-to-node direct link
  (e.g. for future peer relay) uses the same primitive.
- Bare-`ssh` callers do **not** participate: they cannot run `tunn dial`, so
  they stay on the relay.

### 5c. Discovery / reporting

- The node reports its host candidates to the **control plane** over its
  existing outbound SSH channel, and refreshes them as interfaces change.
- `tunn dial` reads the **target's** candidates from the directory; it does not
  discover them itself.
- The control plane is the same room store; this adds a small per-node
  "endpoints" record, not a new service.

### 5d. What runs over the direct link

- The direct link carries the **same** caller→node SSH stream that the relay
  would carry; `tunn dial` is an opaque `stdin`/`stdout` `ProxyCommand` pipe.
- End-to-end encryption is unchanged: the `innerServer` handshake still gates
  access with the room's keys, so a direct link is **not** more trusted than the
  relay — the relay was never trusted with plaintext anyway.

### 5e. Fallback

- Try all candidates with a short per-candidate timeout, in parallel, then fall
  back to the central relay. The relay is always the floor.
- `~/.ssh/config` switches from `ProxyJump tunn.sh` to
  `ProxyCommand <cache>/tunn dial %h` for `tunn`-installed machines, so the
  user's command is literally unchanged.

**The two mechanisms coexist; they are not a replacement.** `ProxyJump tunn.sh`
is the always-available path and needs nothing installed; `tunn dial` is purely
additive — when present, it *may* find a non-relay path, and when it fails or is
absent, the same `ssh <relay>+<name>` still works verbatim. A machine with no
`tunn`, a stale `tunn`, or a failed dial is never worse off than today. This is
why the feature is *transparent*: it only ever removes relay load, never adds a
new failure mode to the caller.

### 5f. Worked example

```sh
# user types exactly today's command
ssh tunn.sh+desk

# under the hood: dial finds desk's host candidate on the LAN and connects
# directly; the relay is not used. If no candidate answers, it uses the relay.
```

### 5g. Acceptance

- A room with two nodes on one LAN: `ssh tunn.sh+<node>` succeeds with the
  relay **not** carrying data (verifiable by relay stats), across process
  restart on both sides.
- An unreachable-LAN case still connects (via relay) with no user change.

---

## 6. Rung 2 — public candidates + hole punching

### 6a. NAT properties are independent

A NAT has three **independent** behaviors; conflating them is the usual bug:

| Property | Meaning | Who reveals it |
| --- | --- | --- |
| **Mapping** | the public `ip:port` it assigns | STUN |
| **Filtering** | which inbound packets reach you | probing |
| **Symmetric** | mapping differs per destination | comparing STUN results |

`STUN solves only mapping.` Reaching you also depends on filtering; a correct
mapping that stays unused is **not** connectable.

### 6b. srflx candidates

- `tunn dial` opens the P2P socket and learns its **server-reflexive** mapping
  via STUN, from that *same* socket (the mapping is per-socket).
- Report `[host, srflx]` as candidates.
- Public STUN (Google/Cloudflare) is fine to start; a self-hosted STUN can come
  later (§10).

### 6c. Punching (why 2 and 3 merge)

- For restricted-cone NATs, a peer's packet to your srflx is **dropped unless you
  sent first**. "Sending first" *is* hole punching, and it is the **same packet**
  that opens the filter.
- So the implementation is: `probe all candidates continuously from the same
  socket while the peer does the same`. There is no separate "report srflx" step
  in code; srflx gathering is a prerequisite for the loop.
- Signaling (call-me-maybe style) can ride the existing **TCP** relay/DERP path;
  the punch itself is node↔node **UDP**.

### 6d. Validation and keepalive

- Validate a new path before trusting it (challenge/response) to avoid hijack.
- Keepalive to hold NAT mappings; re-gather + re-punch on mapping change.

### 6e. Symmetric NAT

Symmetric NAT (per-destination mapping) defeats STUN + punching; fall through to
rung 3/4. Do not try to "fix" it client-side.

---

## 7. `tunn dial` — data plane (proposed)

`tunn dial` is a **byte-transparent `ProxyCommand`**: whatever OpenSSH writes to
its `stdin` it ships to the node, and vice-versa. Its data plane is deliberately
thin — one **QUIC** connection carrying the caller's proxied SSH bytes into the
node, where an existing serve path takes over.

```
caller ssh ──stdin/stdout── tunn dial ══QUIC/UDP══▶ node direct listener
                                                         │ (loopback)
                                                         ▼
                                                    innerServer  (unchanged)
```

- **Transport:** QUIC over UDP, ALPN `tunn-dial/1`. UDP because rung 2 requires
  a punchable transport; QUIC supplies reliability, muxing, congestion control
  and migration on top of it (see §8).
- **Where QUIC runs:** the QUIC link is **node↔node only** — a direct link, or
  via an in-room peer relay. It **never terminates on Fly**, and the central
  relay stays **TCP** (see §8, §9). Fly's anycast-UDP-hates-stateful-QUIC
  limitation therefore does **not** apply to this transport.
- **Authentication:** mutually authenticated QUIC/TLS bound to the **room
  identity**, verified by *pinning* against the directory's known key for the
  peer (no CA). The node always holds an ed25519 host key
  (`internal/node/sshd.go:203`), so the caller can pin it; the caller's identity
  is whatever the room holds. See the key-type note in §7a.

- **Payload:** exactly the bytes OpenSSH would have sent through the relay —
  the caller's SSH protocol addressed to the node's `innerServer`. End-to-end
  encryption is therefore preserved; the QUIC layer is an outer link, not a
  replacement.
- **Framing:** one `tunn dial` invocation = one QUIC connection = one
  bidirectional stream carrying the pipe bytes verbatim (1 stream = 1 pipe; no
  extra framing; stream FIN = pipe EOF). The node accepts the stream, wraps it
  as a `net.Conn` and feeds `innerServer` — the **same serve path as a relayed
  stream**, so `innerServer` is unchanged.
- **Fallback:** on any direct failure the identical bytes go over the central
  relay's mux; pipe semantics are the same, so the caller's `ssh` cannot tell.
- **Migration / keepalive:** QUIC connection IDs let the link survive a source
  address change (VPN switch, Wi-Fi ↔ 5G); an application keepalive holds NAT
  mappings.
- **Process model:** start with a **per-invocation** `tunn dial` process (what
  `ProxyCommand` naturally gives). A persistent local daemon — stable UDP port,
  multiplexed streams — is a later option; a stable port is friendlier to NAT
  mappings, but the single-shot form is simpler and sufficient for rung 1.
- **Multiplexing (future):** one QUIC connection can carry many streams (one per
  ssh session / `-L` forward / agent), which is the reason to prefer QUIC-native
  streams over reusing `yamux`.

### 7a. Key types — rooms are not ed25519-only

Room membership accepts **any** SSH public key: `store.NormalizeKey` is just
`ssh.ParseAuthorizedKey` + `MarshalAuthorizedKey` (`internal/store/store.go:291`),
so RSA / ECDSA / ed25519 all enroll. But binding a static X25519 key to the link
(the `M-wireguard.md` §4 trick) is only clean for **ed25519**. Two options:

| Option | Eligibility | Cost |
| --- | --- | --- |
| **A (recommended)** | the direct link is **ed25519-only**; other key types stay on the relay | small; matches `M-wireguard.md` §4 and the web-device path (`internal/web/web.go:263`) |
| **B** | any key type: ephemeral TLS keys + a room-key **signature** over the handshake transcript, verified against the directory | more design work; no member left out |

Either way this stays **additive**: a non-ed25519 peer is never worse off — it
just keeps today's relay path.

### 7b. Wire format (v1)

```
transport : QUIC v1 (RFC 9000) over UDP
ALPN      : tunn-dial/1
auth      : TLS 1.3; peer verified by pinning against the directory's known
            room key (no CA). ed25519-only by default (see §7a)
streams   : client-initiated bidirectional; one per pipe
```

**Stream header** — the first bytes of every client-opened bidi stream, so a
later version can add stream kinds without a new ALPN:

```
byte 0      version  0x01
byte 1      kind     0x00 = control (reserved) / 0x01 = ssh pipe
bytes 2..3  flags    reserved, 0
---- kind-specific body follows ----
kind 0x01 (ssh pipe): the body is the raw proxied SSH byte stream, no framing
                      (it is already end-to-end encrypted by the caller's SSH)
```

- The node reads the 4-byte header; for `0x01` it wraps the rest of the stream as
  a `net.Conn` and hands it to `innerServer`. Unknown version/kind → close the
  stream with an error, no body.
- **EOF:** stream FIN in either direction = pipe EOF (`stdin` / `stdout` close).
  Half-close is preserved: client FIN ≠ tear down the other direction.
- **No reply header:** for `0x01` the node's `innerServer` already sends the SSH
  banner; a refusal is a stream close, not a payload.
- **Keepalive:** QUIC PING / a short idle timeout. A dead path is replaced by a
  fresh dial, not by TCP-style timeouts.
- **Fallback carries no `tunn-dial` header:** over the central relay the same
  bytes ride the existing `yamux` stream, so this header exists *only* on the
  direct path. The two entry points are distinct (direct QUIC listener vs
  relay-fed stream), so the node always knows whether to expect it.

That 4-byte header is the **entire** application framing on the direct path;
retransmission, ordering, flow control, multiplexing, crypto and migration are
all QUIC's.

---

## 8. Transport selection: TCP vs QUIC (the "support UDP" question)

"Support UDP" has two meanings that must not be mixed:

**(A) The tunnel's own transport.** For a *direct* link:

- **TCP** gives a reliable byte stream for free; LAN direct over TCP is trivial
  (`net.Dial("tcp", peer)`, then the same mux/inner-ssh).
- **UDP gives no stream.** A UDP transport means building reliability +
  multiplexing + congestion + encryption on top — which in practice means
  **QUIC**. You do not hand-roll this.

**Why ever use UDP/QUIC?** Not throughput — **hole punching** (TCP simultaneous
open is unreliable and widely blocked) and **connection migration** (survives
Wi-Fi ↔ 5G / VPN-node changes). If the roadmap includes rung 2, the data
transport must be UDP-based.

**Decision:** because rung 2 will happen, use **QUIC as the direct data
transport from the start**, including for rung 1. Running QUIC on a LAN is
fine, and it avoids throwing away a TCP data plane later. (Rejected: TCP for
rung 1 then swap — it forces a rewrite and TCP can never punch.)

**(B) Carrying a user's UDP traffic** (DNS, games, QUIC, mosh) is a separate
feature, unrelated to (A):

- OpenSSH `-L` is TCP-only.
- Options: a **UDP-over-stream relay** (SOCKS5 `UDP ASSOCIATE`-style, no root),
  or **L3 TUN** (`M-wireguard.md`, root). Out of scope here.

**Consequence for the relay:** the central relay stays **TCP** (DERP-style). A
relay only needs UDP if it forwards *UDP data*; signaling and fallback are fine
over TCP.

---

## 9. Rung 3 — peer relay (sketch)

- A node may advertise itself as an in-room relay (a UDP port, off by default).
- Authorized by **room membership + ed25519 key**, never open (contrast a naive
  public `derper`).
- An address-restricted relay still works: it pokes each peer outbound first,
  which opens its filter; endpoint-independent *mapping* is what makes one
  mapping usable for many peers.
- Multihop: `direct → in-room peer relay → central`.
- Full design lives with the relay model (see `relay-derp-model` memory /
  follow-up doc).

---

## 10. Fly fit — what stays, what would move

The control plane, TCP signaling, the TCP fallback relay, and **stateless
STUN** can all stay on Fly (see `.prod/fly.toml`: 4 edges, anycast:22,
relay:443, no UDP today).

- **STUN** is one request/response, stateless → **anycast UDP is fine** (unlike
  a stateful QUIC relay, where BGP drift + no Connection-ID routing breaks the
  connection). Needs a UDP `[[services]]`, `fly-global-services` binding, a
  dedicated IPv4; **verify Fly preserves the client source IP *and port***, or
  STUN reports the wrong mapping.
- **Hole punching is node↔node** — it does not touch Fly at all.
- **Only a stateful UDP/QUIC central relay breaks** on anycast. Fix without
  leaving Fly: **per-region unicast IPs**; or move the relay fleet to plain
  VPS (cheaper egress, standard UDP).

So rung 2 does **not** force leaving Fly.

---

## 11. Bare-`ssh` boundary (must not regress)

- Native `ssh` is TCP-only and cannot reach a UDP peer relay or punch; its first
  hop stays the central relay.
- `tunn dial` and QUIC benefit **only** `tunn`-installed callers.
- The asymmetry — heavy authenticated node, zero-install caller — is the
  product; this doc must keep `ssh tunn.sh+<name>` working with nothing
  installed.

---

## 12. Open questions

- Candidate reporting cadence and how a node learns its *own* srflx without a
  third-party STUN (self-hosted vs public).
- QUIC vs. a smaller stream layer over UDP if QUIC's dependency cost is a
  concern (QUIC is the recommendation; confirm).
- Whether the direct link reuses the existing `yamux` shape or is QUIC-native
  streams (leaning QUIC-native for migration).
- Keepalive/expiry policy for host + srflx candidates.
- Interface candidate policy (which interfaces count) across Linux/macOS.
- Same-host fast path (loopback / unix socket) — worth it?
- Extra platform firewall prompts from a UDP listener (macOS TCC), and how to
  present it.

## 13. Decisions

- **Rung 1 (LAN direct) first.** Zero NAT complexity, immediate value.
- **Rungs 2/3 are one later milestone** (srflx + punching), not separate steps.
- **QUIC (UDP) is the direct data transport from rung 1**, because rung 2
  requires UDP and TCP cannot punch.
- **Central relay stays TCP**; only a UDP *data* relay would need UDP.
- **`tunn dial` is a `ProxyCommand` pipe**; `ssh tunn.sh+<name>` is unchanged.
- **Bare-`ssh` callers are untouched** and always have the relay.
- **`tunn dial` data plane = one QUIC connection, one bidi stream per pipe**, terminated at the node into the existing `innerServer` (see §7); the direct link is an outer transport, never a replacement for end-to-end SSH.
- **Direct link is ed25519-only by default** (Option A, §7a); other room key types keep the relay. Option B (room-key signature binding) is the escape hatch if that eligibility is too narrow.

## 14. Related

- `docs/M-wireguard.md` — the L3/TUN mode (root; different axis).
- `docs/BACKLOG.md` — per-link cap and relay-cost notes.
- `internal/node/{node.go,sshd.go}` — the existing dial-out + `innerServer`.
- `internal/sshconfig/sshconfig.go` — where `ProxyJump` → `ProxyCommand` flips.
- `cmd/tunn/main.go` — where `tunn dial` would be added.
- `.prod/fly.toml` — edges, anycast:22, relay:443.
