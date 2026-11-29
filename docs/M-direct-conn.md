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

## 5. Rung 1 — LAN direct (deliverable: `tunn dial`)

**Goal:** when caller and node share a LAN/VPC/host, connect directly and never
touch the relay.

**Deliverable:** this rung builds **`tunn dial`** — the `ProxyCommand` agent, its
LAN direct leg, and its relay fallback (its data plane is §7). Done when
`ssh tunn.sh+<node>` between two LAN nodes stops carrying data on the relay,
with the relay untouched as the floor.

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

### 5c. Control-plane additions (one field + one command)

The node learns its own LAN addresses (it enumerates its interfaces,
`net.Interfaces`) and binds its direct listener **before** dialling the relay, so
the port is known at hello time. Rung 1 adds one field and one command —
metadata, never LAN bytes. The relay is a directory, not a data path.

**1. Report — node → relay**, as a new field on the existing **`hello`** message
(`internal/proto/proto.go`):

```
{"type":"hello","version":1,"host_key":"ssh-ed25519 …","platform":"linux/amd64",
 "streams":["ssh","web","mux"],"candidates":[{"type":"host","host":"192.168.1.20","port":2222},{"type":"host","host":"10.8.0.3","port":2222}]}
```

New `Msg` field `Candidates []Candidate` (`Candidate{type, host, port}` — ICE
naming: `type` is `host` now, `srflx`/`relay` later). It is part of the node's
self-description at connect time; the relay stores it for the life of the session
and drops it on disconnect. **No separate message is needed:** the candidate
changes that matter (the primary LAN IP changing, an interface going down) also
drop the node→relay control connection, so the node reconnects and re-`hello`s. A
live refresh message is deferred — it would only cover a *secondary* interface
changing without dropping the control connection.

**2. Resolve — caller → relay**, a new command (`ssh tunn.sh resolve <name>`),
dispatched like the existing ones (`internal/server/server.go:353`):

```
$ ssh tunn.sh resolve desk
{"name":"desk","candidates":[{"type":"host","host":"192.168.1.20","port":2222}]}
```

Request = the target name. Auth/authorization reuse the caller's member key and
`Mesh.Resolve` (the same check `direct-tcpip` does). Response = one JSON line on
stdout, exit 0; empty `candidates` if the target reports none; non-zero + stderr
if unknown or denied.

`tunn dial` runs (2), then `net.Dial`s the candidates from (1) directly (§7c),
falling back to the relay leg (§7b) if none answer. Bare-`ssh` callers do not
participate.

### 5d. What runs over the direct link

- The direct link carries the **same** caller→node SSH stream that the relay
  would carry; `tunn dial` is an opaque `stdin`/`stdout` `ProxyCommand` pipe.
- End-to-end encryption is unchanged: the `innerServer` handshake still gates
  access with the room's keys, so a direct link is **not** more trusted than the
  relay — the relay was never trusted with plaintext anyway.
- **On the wire there is no new packet**: from byte 0 the connection is the
  caller's SSH stream (byte sketch in §7c).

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

## 7. `tunn dial` — data plane (built in Rung 1)

`tunn dial` is a **byte-transparent `ProxyCommand`**: OpenSSH execs it and talks
to its `stdin`/`stdout`; `tunn dial` never parses those bytes. The pipe (§7a) is
fixed; the relay leg (§7b) and the **LAN direct leg (§7c) are Rung 1**; the WAN
direct leg (§7d) is deferred.

### 7a. `tunn dial` ↔ OpenSSH (fixed)

The pipe carries the caller's **inner SSH** byte stream — the connection OpenSSH
would have opened to the node's `innerServer`. `tunn dial` copies bytes in both
directions and nothing else, so the caller's `ssh` is unchanged and still
end-to-end encrypted to the node.

### 7b. `tunn dial` ↔ relay (the baseline data plane — no new protocol)

This hop is **exactly what `ProxyJump tunn.sh` does today**, just driven from a
process instead of by OpenSSH:

- `tunn dial` is a normal **SSH client to the relay**, authenticating with the
  caller's member key.
- It opens a **`direct-tcpip`** channel naming the target node
  (`internal/server/server.go:647`, `handleDirectTCPIP`) — the channel a jump
  host forwards.
- The relay resolves the name and opens an `"ssh"` stream to the node
  (`s.Mesh.Open(t, proto.StreamSSH)`, `internal/server/server.go:698`), then
  splices the two (`stream.Relay`, `internal/server/server.go:687`); the node
  hands that stream to `innerServer`.
- So the wire on this hop is: **SSH transport to the relay + one `direct-tcpip`
  channel + the opaque inner-SSH bytes** (`internal/proto/proto.go`).

```
OpenSSH ──stdin/stdout── tunn dial ──[SSH client, direct-tcpip]──▶ relay
                                                                    │ "ssh" stream (yamux)
                                                                    ▼
                                                                   node ──▶ innerServer
```

Consequences:

- **No new relay protocol.** `tunn dial` reuses the relay's existing SSH
  forwarding; the relay cannot tell it from a plain `ssh -J` caller.
- **Byte identity with the proxy path.** The bytes are the same ones OpenSSH
  would have sent via `ProxyJump`; the relay only ever forwards E2E-encrypted
  bytes.
- **This hop is always available.** A direct path (rung 1/2) only *replaces* the
  `tunn dial ↔ relay` leg; it never removes it, so the fallback needs no new code
  path on the relay.

### 7c. `tunn dial` ↔ node — LAN direct leg (Rung 1)

**No new application protocol.** `tunn dial` connects to a host candidate over
TCP and, from byte 0, that connection *is* the caller's inner SSH stream — the
same bytes the relay would carry — so the node's listener hands the socket
straight to `innerServer`.

```
tunn dial  ──TCP SYN/SYN-ACK/ACK──▶  192.168.x.y:<port>   (node direct listener)
           ──"SSH-2.0-OpenSSH_9.x\r\n"──▶                  (caller identification)
           ◀──"SSH-2.0-…\r\n" + SSH KEX ──────────────────  (innerServer)
           ───────── rest of the SSH session, byte for byte ─────────
```

- **Packets:** none of tunn's own. TCP handshake, then the SSH protocol (the
  identification line first). The node reads **no prefix** before `innerServer`.
- **A candidate "answers"** only when the TCP handshake completes *and* the node
  sends an `SSH-2.0-…\r\n` line within the timeout — a bare TCP accept from a
  wrong service is not a hit.
- **EOF:** socket close in either direction = pipe EOF (§7a); half-close passes.
- **Identity:** unchanged — OpenSSH verifies the node's host key against
  `known_hosts` and `innerServer` gates the caller by room key, so the direct leg
  adds no trust (§5d).

If a preamble is ever needed (a version byte, multiplexing), it can be added
later; **Rung 1 has none**.

### 7d. `tunn dial` ↔ node — WAN direct leg (deferred, rung 2+)

Reaching a peer behind NAT differs from LAN only in *how the path is found*
(punching, §6); the *shape* is the same — pipe the inner-SSH bytes to the node's
listener. What the WAN leg adds, and what is **deliberately not designed here**:

- **Transport becomes QUIC/UDP** — punching requires UDP and TCP cannot (§8). It
  is **node↔node only**; it never terminates on Fly, and the central relay stays
  TCP.
- **Candidate types** (srflx) and simultaneous-send signalling over the relay
  (§6).
- **Link auth** beyond LAN: a static X25519 needs an **ed25519** room key. The
  node is always ed25519 (`internal/node/sshd.go:203`) so the caller can pin it;
  the caller is ed25519-only by default (mirrors `M-wireguard.md` §4 and the
  web-device path `internal/web/web.go:263`). Non-ed25519 members stay on the
  relay (additive).

Wire format (ALPN, framing, migration) is **TBD**; §8 records why QUIC, not how.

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

**Decision:** Rung 1's LAN leg may be plain **TCP** — it needs no new protocol
(§7c). The **WAN leg (rung 2) must be QUIC/UDP**, because punching needs UDP and
TCP cannot. Unifying LAN and WAN on QUIC later is optional; the LAN TCP path is
small and can coexist (or move to QUIC) when rung 2 lands. Settled now: the WAN
direct link is UDP-based, and the central relay stays TCP.

**(B) Carrying a user's UDP traffic** (DNS, games, QUIC, mosh) is a separate
feature, unrelated to (A):

- OpenSSH `-L` is TCP-only.
- Options: a **UDP-over-stream relay** (SOCKS5 `UDP ASSOCIATE`-style, no root),
  or **L3 TUN** (`M-wireguard.md`, root). Out of scope here.

**Consequence for the relay:** the central relay stays **TCP** (DERP-style). A
relay only needs UDP if it forwards *UDP data*; signaling and fallback are fine
over TCP.

### 8a. NAT punching: `tunn dial` owns it; STUN is only a codec

There is **no "STUN component"** in tunn.sh. `tunn dial` is the connectivity
agent and punching is one of its responsibilities — not a separate thing bolted
on. STUN's *wire format* is borrowed (or a minimal subset hand-written); the
*strategy* is ours.

| Layer | Whose | What |
| --- | --- | --- |
| STUN codec | borrowed (`pion/stun`) or a minimal subset | Binding request/response, `XOR-MAPPED-ADDRESS`; optional RFC 5780 NAT-behaviour probes |
| **Punching strategy** | **ours** | gather → exchange via the directory (§5c) → simultaneous send → path validation → fallback; NAT class decides how many address/port pairs to spray |
| Transport | `quic-go` | runs over the UDP socket the puncher established |

**Interface point:** the puncher exposes the **`net.PacketConn`** it used for
STUN and probing; QUIC binds to that same socket. This seam matters more than
which STUN library we pick — get it right and the pieces stay swappable.

**Why ours, not ICE (`pion/ice`):** our directory model (`hello`/`resolve`)
does not fit ICE's signaling assumptions; the puncher must hand a socket to QUIC;
and the direct → peer-relay → center fallback is our orchestration. ICE's
role/nomination state machine would fight all three.

**Scope, explicitly:** Rung 2 covers **LAN + regular cone NATs**. Symmetric / hard
NATs degrade to the relay (§6e) — **no port prediction / birthday attacks**.

**What we then own** (the real cost): retransmission/RTO schedule, candidate
priority, races, NAT rebinding mid-punch, multiple interfaces, IPv6, mobile.
Scope it down: correctness on the common cases first, exotic ones fall back.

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
- **`tunn dial` is built in Rung 1** (§5, §7): `ProxyCommand` pipe + LAN direct leg + relay fallback.
- **Rung 1 control plane: one `hello` field + one command** (§5c): `Candidates []Candidate` on `hello` (`{type,host,port}`, ICE naming), and `ssh tunn.sh resolve <name>` returning `{"candidates":[…]}`. No separate report message — candidate changes that matter also drop the control connection and re-`hello`.
- **The relay leg is the existing SSH `direct-tcpip` path — no new relay protocol** (§7b).
- **Rung 1's LAN leg may be TCP (no new protocol)**; the WAN leg is QUIC/UDP and its wire format is deferred (§7c, §7d, §8).
- **WAN direct leg is ed25519-only by default**; other room key types keep the relay (§7d).
- **`tunn dial` is the connectivity agent; there is no STUN component.** The punching strategy is ours; STUN is a borrowed codec, and QUIC binds to the UDP socket the puncher established (§8a). Symmetric/hard NAT → relay.

## 14. Related

- `docs/M-wireguard.md` — the L3/TUN mode (root; different axis).
- `docs/BACKLOG.md` — per-link cap and relay-cost notes.
- `internal/node/{node.go,sshd.go}` — the existing dial-out + `innerServer`.
- `internal/sshconfig/sshconfig.go` — where `ProxyJump` → `ProxyCommand` flips.
- `cmd/tunn/main.go` — where `tunn dial` would be added.
- `.prod/fly.toml` — edges, anycast:22, relay:443.
