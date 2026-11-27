# M-wireguard — WireGuard Mesh as a Room Mode

Status: **draft / unscheduled** (isolated design roadmap; no milestone number
yet). Sibling to [`M-edge-network.md`](M-edge-network.md).

**In one line:** give a tunn.sh room an optional L3 mode over WireGuard — a
machine's **SSH ed25519 key is its network identity**, so root machines
connect with `ssh mesh@tunn.sh connect | sudo sh` and then reach peers at their
mesh IP,
with no account, no CA, and no new key.

```
   room "acme" — one store, one identity model (SSH pubkeys)
   ┌──────────────────────────────────────────────────────────┐
   │  members: ed25519 pubkeys (admin / node)                  │
   │  access:  session (`ssh -J`)  +  mesh (L3, root)          │
   └──────────────────────────────────────────────────────────┘
          ▲ control (dial-out)                 ▲ control
          │                                    │
    node A ────────── WireGuard ──────────────  node B
          └── relay: coordination + blind forwarding ──┘
```

---

## 1. Why

Every mainstream overlay identifies a member with something *other than* your
SSH key:

| Product | Member identity |
| --- | --- |
| Tailscale | account / SSO + control-plane device key |
| Nebula | a certificate signed by a Nebula CA (carries IP + groups) |
| Headscale | preauth key (an operator/account concept) |
| WireGuard | a raw pubkey, but no onboarding/coordination at all |

The cell "**SSH pubkey *is* the network identity**" is empty. tunn.sh already
lives in it: a room is a set of SSH pubkeys, the first `ssh tunn.sh` creates the
room, and `connect` enrolls a node — no signup, no OAuth, no console. This
document extends *that same room* with an L3 reach mode.

**Reuse decision — build the client (option A), not Tailscale's.** The
alternatives were:

- **B — reuse stock `tailscaled`** (point it at a Headscale-like control
  server): gets Tailscale's whole data plane for free, but forces us to
  implement and *track* Tailscale's private control protocol, depends on a
  competitor's client, and re-imports TUN/root + the full network/governance
  surface. It abandons tunn's assets (tiny client, session model, `ssh -J`,
  blind relay, embeddability). This is "become Tailscale", not "a room mode".
- **A — build the client (`wireguard-go`)**: the costly part of B is *protocol
  compatibility*, and A deletes it entirely because **we own both ends** — client
  and server — so there is no foreign protocol to reverse. The coordination
  plane already exists (the room + the node's dial-out session), so only the
  data plane is new, and it can be staged (relay-only first).

A also keeps the moat: the room stays the identity model.

**Non-goal (for now): governance.** `accept-routes`, subnet routers, exit
nodes, MagicDNS and a full ACL language are consequences of *being* a network;
tunn.sh is deliberately a scoped-session product. They are ceded (see §11).

---

## 2. What it is

A **mode on an existing room**, not a separate network object:

- **Two access modes, one room.** The same machine is a *session-node*
  (`ssh -J tunn.sh node+<name>`) and, if it is a mesh peer, a *mesh-node* (a
  WireGuard peer with an IP), depending on the caller.
- **One identity.** Membership is still "these SSH pubkeys"; the room store is
  unchanged. Mesh adds only **IPAM** (`pubkey → mesh IP`) and **WireGuard config
  distribution**.
- **The relay keeps its role and gains one.** It is already the coordination
  point (nodes dial out and hold a session); it becomes the blind fallback for
  mesh packets too (§8).

---

## 3. The two modes (the core simplification)

There is **no userspace-netstack mode**. It was considered and dropped:

- A userspace WireGuard stack (`tun/netstack`, gVisor) only exists to fake a
  transparent subnet *without* root — but it is **not transparent**: it needs a
  SOCKS proxy for outbound and a listener for inbound, and only the embedding Go
  process can dial it directly. It buys neither transparency nor simplicity, and
  pulls in gVisor (a large dependency that breaks the tiny-client asset).
- Any node that is genuinely *on* the mesh needs either a **kernel TUN** or a
  userspace stack. Drop the userspace stack and only one path remains.

So there are exactly two modes:

| Mode | How | Capability |
| --- | --- | --- |
| **Non-root ("plain")** | the existing SSH session — `ssh -J`, `-L`, the agent skill | today's full reach to a node; **no mesh membership** |
| **Root ("transparent")** | **kernel TUN + WireGuard** | a real interface and mesh IP; any app, any port, no proxy |

Consequences that must be stated:

- **Mesh peer membership is root-only.** A non-root machine is still reachable
  (`ssh -J <relay> node+<name>`) but is not itself a mesh node.
- **Unprivileged containers / sandboxes cannot be mesh peers** — they use the
  session path. (This is the deliberate trade for dropping userspace.)
- **Mobile** lands in the non-root app-shell path (embedded `-L` + WebView), so
  it needs neither VPN permission nor a userspace stack.

Compilation consequence: `wireguard-go`'s core (`device`/`conn`/`tun`) is linked
only into the root path; the plain path adds nothing.

---

## 4. Identity & key material

**ed25519 is required.** A mesh-enrolled key must be a plain, file-based
**`ssh-ed25519`**. RSA, ECDSA and FIDO (`sk-ed25519`) keys are refused with a
clear message (a clean break, no compatibility shims).

- **Identity = the ed25519 pubkey.** The server already stores it; membership
  and `Allowed` are unchanged.
- **Transport key = X25519, derived from the ed25519 key**
  (`crypto_sign_ed25519_sk_to_curve25519`). This is the "reuse the private key"
  path; with ed25519 enforced it is the only path — no new key material on the
  node, which is the whole point.
- Rejected alternative: a separate, independently rotatable transport key
  (more robust, but it reintroduces key management and weakens "your key *is*
  the network"). Keep only if independent WG-key rotation becomes a requirement.

---

## 5. Enrollment

Reuses the room primitives. The room and TUI stay the existing `ssh tunn.sh`;
**the only new entry point is `mesh@tunn.sh`, for the root mesh-host steps**,
piped to `sudo sh`:

```sh
# the room and TUI are unchanged — the same `ssh tunn.sh` as today
ssh tunn.sh

# enroll this machine as a mesh peer — the only root step, and the only
# command that uses the new `mesh@tunn.sh` entry point
ssh mesh@tunn.sh connect [--daemon] | sudo sh

# invite another machine (M7 invite semantics: code, TTL, TUI approval)
ssh tunn.sh invite                          # prints the code
ssh mesh@tunn.sh connect --code 7QK2- | sudo sh
```

`ssh tunn.sh` (the TUI), `info`, `invite`, `connect` and the non-member session
path do **not** need root and are unchanged. `connect` refuses a non-root / no-TUN
host with a clear message (§6c).

**One invite, both kinds of join.** The `--code` invite is a *room/member*
primitive — it authorizes a key, not a mechanism — so the same code onboards
either kind: a plain **session node** (`ssh tunn.sh connect --code 7QK2- | sh`,
no root) or a **mesh peer** (`ssh mesh@tunn.sh connect --code 7QK2- | sudo sh`).
The invited side chooses which by which command it runs.

---

## 6. Usage (worked examples)

Only the mesh-host steps use the `mesh@tunn.sh` entry and `sudo`. Every existing
`ssh tunn.sh` command — TUI, `info`, `invite`, `connect`, `ssh -J` — is
**unchanged**.

### a. Create the room — normal user (unchanged from today)

**Room creation is exactly today's behavior; there is nothing mesh-specific and
no separate "create mesh" step.** A room simply gains an L3 mode once it has mesh
peers; the toggle in §10 is a room *setting*, not a creation step.

```sh
$ ssh tunn.sh
mesh — your machines, one private network. No account.

  this is a new key → created room "acme" (you are admin)
  [1] nodes   [2] mesh   [3] settings
```

### b. Connect a machine as a mesh peer — root

```sh
$ ssh mesh@tunn.sh connect | sudo sh
mesh: identity ssh-ed25519 AAAAC3NzaC1lZDI1NTE5… (~/.ssh/id_ed25519)
mesh: assigned 100.64.0.2
mesh: writing /etc/wireguard/tunn-mesh.conf, enabling tunn-mesh.service
mesh: connected (relay)   peers: 1
```

Autostart across reboots:

```sh
$ ssh mesh@tunn.sh connect --daemon | sudo sh
```

### c. A non-root machine — refused, stays on the session path

```sh
$ ssh mesh@tunn.sh connect | sh
mesh: a mesh peer needs root (kernel TUN); not installing.
mesh: use the session path instead:  ssh -J tunn.sh node+<name>
```

(It can still be a plain *session* node without root, exactly as today:
`ssh tunn.sh connect --daemon | sh`.)

### d. Invite another machine — code from the TUI, approval in the TUI

```sh
$ ssh tunn.sh invite
  code 7QK2-9F3A   (5 min, single-use)
  on the box:   ssh mesh@tunn.sh connect --code 7QK2-9F3A | sudo sh
  press y in the TUI to approve the pending key
```

### e. Day to day on a peer

```sh
$ ip -brief addr show tunn-mesh
tunn-mesh   UP   100.64.0.2/10

$ ssh gpu-01                 # peer reach over the mesh
$ ssh gpu-01.mesh
$ curl -s http://gpu-01:8080/health

$ sudo wg show tunn-mesh
interface: tunn-mesh
  peer: <gpu-01 key>
    endpoint: relay (v1)                    # v2: a direct endpoint when reachable
    latest handshake: 12 seconds ago
    transfer: 1.2 MiB received, 640 KiB sent
```

### f. Day to day from a non-peer (only `ssh`, no install)

```sh
$ ssh -J tunn.sh node+gpu-01               # scoped session through the relay
```

### g. Admin / status

```sh
$ ssh tunn.sh info
  NAME     IP           STATUS   NOTE
  laptop   100.64.0.2   online   dev
  gpu-01   100.64.0.3   online   gpu: training

# mesh status/toggle live in the room TUI (no sudo; the same `ssh tunn.sh`)
$ ssh tunn.sh            # [2] mesh → peers, relay/direct; enable/disable the room
```

### h. Disconnect / uninstall

```sh
$ ssh mesh@tunn.sh disconnect | sudo sh
# or, locally:
$ sudo tunn-mesh disconnect
```

---

## 7. Addressing

The server assigns each peer a **stable mesh IP** from a per-room prefix
(stored in the member record, next to the pubkey):

- a `100.64.0.0/10`-style IPv4 range, and/or a ULA `fd00::/8` range;
- a name mapping so a peer is reachable as `<name>` (and optionally
  `<name>.mesh`), consistent with the room's node names.

The name is metadata the room already has; the IP is the only new field.

---

## 8. Data plane

**WireGuard, coordinated over the existing control channel.** Nodes already
dial out and hold a session, so the server can push peer configs and learned
endpoints **without new signaling** — no separate rendezvous protocol.

### v1: relay-only

All mesh packets go through the relay; there is **no direct path in v1**.

- The carrier is a **reliable stream on TCP/443** — the same class as the
  existing SSH channel. WireGuard's encrypted packets are framed onto a stream
  and the relay forwards them **node ↔ node** (a new relay mode; today it is
  caller → node). The relay stays blind: it only ever sees WireGuard ciphertext.
- This is exactly the **DERP model**, and the relay can be built on
  `tailscale.com/derp` (BSD-3, self-contained) rather than written from scratch.
- It is **not** "IP over SSH": the relay forwards opaque WireGuard packets, not
  IP, and never decrypts them. Precisely: *an overlay subnet whose data plane is
  WireGuard-over-TCP, blind-forwarded by the relay.*

**Why relay-only is enough:** when there is no direct path (cross-network,
symmetric NAT/CGNAT), two peers *necessarily* meet at the relay — connectivity
never depends on a direct path. Direct paths are a pure optimization, so v1
leaves them out.

Two costs to own:

- **TCP-over-TCP.** WireGuard assumes UDP loss semantics; tunnelling it over a
  reliable stream causes head-of-line blocking and congestion-control contention.
  Fine for interactive shells / agent exec; **poor for bulk transfer.**
- **The relay now carries machine-to-machine bytes.** Shell traffic is
  kilobytes; a mesh moves real data. This **breaks the "big data never crosses
  tunn.sh" policy** ([`archive/PLAN-M1.md`](archive/PLAN-M1.md) D11) and changes
  the cost model. Decide explicitly whether to accept it or give the mesh a
  separate ingress (§13).

### v2 (deferred): direct paths

Host-candidate discovery so peers that *can* reach each other (same LAN, public
IPs, successful punch) bypass the relay — lower latency, no relay bandwidth,
native UDP. Deferred; v1 stands on its own. Pairs with the bounded
LAN-direct `tunn dial` idea in [`BACKLOG.md`](BACKLOG.md).

### Why no UDP — anywhere

The relay never needs UDP, at any stage:

- **v1 relay-only** is WireGuard-over-TCP — the same model as Tailscale's DERP
  (WireGuard packets inside a TCP/TLS/HTTPS stream). On the node, `wireguard-go`'s
  `conn.Bind` is backed by the relay stream (the DERP-only mode of
  `magicsock`), **not** a UDP socket. The node opens no UDP; the relay touches no
  UDP.
- **v2 direct paths** use UDP only **between two peers** (their own networks);
  the relay still only signals, over the existing TCP/SSH control channel. Our
  infrastructure never handles UDP at any stage.
- **Fly.io UDP is unnecessary.** It works, but costs: a dedicated public IPv4
  ($2/mo), binding `fly-global-services` with identical internal/external port,
  no public IPv6; and a machine change drops every in-flight flow. Anycast —
  Fly's headline — buys nothing for a relay, which wants a *stable rendezvous
  point*, not proximity.

This is a statement about **our** transport, not a removal of the TCP-over-TCP
caveat above: WG-over-TCP is, for inner-TCP flows (ssh/HTTP), genuine
TCP-over-TCP, and that cost stays. "No UDP" and "TCP-over-TCP applies" are both
true — the first is why the relay can live on Fly's TCP edge; the second is the
price of the TCP/443-everywhere property.

---

## 9. Reach — peers and non-peers

A room has two kinds of member: **peers** (root, on the mesh) and **non-peers**
(everything else — session nodes, devices, plain callers). Every combination is
reachable; only peer ↔ peer takes the L3 path.

| From ↓ / To → | peer | non-peer |
| --- | --- | --- |
| **peer** | direct over the mesh (WireGuard, any port) | **falls back to the session path** — `ssh -J tunn.sh node+<name>` |
| **non-peer** | the session path — `ssh -J tunn.sh node+<name>` | the session path — `ssh -J tunn.sh node+<name>` |

The rule: **the L3 path exists only between two peers.** The moment either end
lacks the mesh, the two meet at the relay as an ordinary scoped session — and a
peer is always *also* a session node, so it can still be reached that way.

Both paths use the same key and the same room: a peer is not a different
*identity*, just a host that additionally carries a WireGuard interface. Zero-
install session access stays for everyone.

---

## 10. Policy

**Default intercommunication.** A mesh is full-reach by default (any peer ↔ any
peer, any port) — the simplest behavior, and what makes the mode feel like "my
machines are on one network."

It must be stated plainly: **enabling the mesh widens reach beyond the
per-target `Allowed`** that governs `ssh -J`. So enabling mesh is a
**room-level toggle** (in the `ssh tunn.sh` TUI), or the docs must say it means
"this room is full-mesh". Any ACL beyond that is v2 — the governance slope we
are deliberately not climbing yet (§1, §11).

---

## 11. Non-goals

Ceded to Tailscale/Nebula: an ACL language, subnet routers, exit nodes,
MagicDNS, Taildrop, Funnel, anycast/DERP maturity. tunn.sh stays a
**scoped-session** product that *offers* an L3 mode; it does not become a
network platform.

---

## 12. Decision log

| # | Decision | Rationale |
| --- | --- | --- |
| D1 | Build the client (`wireguard-go`); **do not reuse `tailscaled`** | A deletes the protocol-compatibility tax; the room stays the identity |
| D2 | Mesh is a **mode on the room**, not a second product | Reuses store, identity, invite, TUI, relay |
| D3 | **No userspace netstack.** Two modes only: non-root SSH / root kernel TUN | Userspace was neither transparent nor simple; root is the price of a real peer |
| D4 | **v1 is relay-only** (DERP-style blind forwarding) | Cross-network peers meet at the relay anyway; direct paths are an optimization |
| D5 | **ed25519 required**; X25519 derived from it | Enables derivation; a clean break beats dead key types |
| D6 | **Default intercommunication**, as a room toggle | Simplest behavior; the toggle makes the widened reach explicit |

---

## 13. Open questions (lock in before starting)

1. **Relay implementation:** reuse `tailscale.com/derp`, or write a minimal
   stream relay? (Derp is battle-tested but carries its own protocol surface.)
2. **Relay cost / D11:** does the relay absorb machine-to-machine bytes, or does
   the mesh need a separate ingress? This is the one decision relay-only forces.
3. **IP plan & naming:** the exact prefix, and whether `<name>.mesh` is a real
   resolver or just an `ssh`-config alias.
4. **Toggle semantics:** "mesh on" per room — what exactly does the toggle
   enable, and how is it surfaced in `info` / the TUI?
5. **Relationship to `dial`:** the bounded LAN-direct `tunn dial` and this mesh
   both need peer discovery — share one candidate path, or keep them separate?

---

## 14. Phased roadmap

Each phase leaves today's session product working and deployable.

### Phase 0 — ed25519 enforcement
Require/validate ed25519 on mesh enrollment; refuse others with a clear message.
No protocol change.

### Phase 1 — Coordination & config (no L3 yet)
Server assigns a mesh IP per peer and pushes a WireGuard peer config over the
existing control channel. Verify `wg` comes up between two known-good hosts.

### Phase 2 — Root mesh on one host-pair
Kernel TUN + WireGuard on two machines; bring the interface up, assign mesh IPs,
confirm peer reach. Gate `connect` on root/TUN availability.

### Phase 3 — Relay-only forwarding (the v1 product)
Blind node ↔ node WireGuard forwarding over the relay (DERP-style). Mesh works
across symmetric NAT/CGNAT with no direct path. Surface mesh IPs/status in
`info` and the TUI; expose the room toggle.

### Phase 4 (deferred) — Direct paths & policy
Host-candidate discovery for direct UDP; then, only with a concrete user, a
minimal ACL (the governance slope).
