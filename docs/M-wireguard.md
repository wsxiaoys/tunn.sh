# M-wireguard — WireGuard Mesh as a Room Mode

Status: **draft / unscheduled** (isolated design roadmap; no milestone number
yet). Sibling to [`M-edge-network.md`](M-edge-network.md).

**In one line:** give a tunn.sh room an L3 mode over WireGuard, where a
machine's **SSH ed25519 key is its network identity** — join with
`ssh <name>@tunn.sh join | sh`, then reach peers directly, with no account, no
CA, and no new key.

```
   room "acme" — one store, one identity model (SSH pubkeys)
   ┌──────────────────────────────────────────────────────────┐
   │  members: ed25519 pubkeys (admin / node)                  │
   │  access:  session (`ssh -J`)  +  mesh (direct L3)         │
   └──────────────────────────────────────────────────────────┘
          ▲ control (dial-out)                 ▲ control
          │                                    │
      node A  ───────── WireGuard (UDP) ─────────  node B
          └── relay: coordination + DERP-style fallback ──┘
```

---

## 1. Why

Every mainstream overlay needs something *other than* your SSH key to identify
a member:

| Product | Member identity |
| --- | --- |
| Tailscale | account / SSO + control-plane device key |
| Nebula | a certificate signed by a Nebula CA (carries IP + groups) |
| Headscale | preauth key (an operator/account concept) |
| WireGuard | a raw pubkey, but no onboarding/coordination at all |

The cell "**SSH pubkey *is* the network identity**" is empty. tunn.sh already
lives in it: a room is a set of SSH pubkeys, the first `ssh tunn.sh` creates the
room, and `connect` enrolls a node — no signup, no OAuth, no console. This
document extends *that same room* with an L3 reach mode instead of inventing a
second identity system.

**Why not a second product:** it would be a Headscale/Nebula clone on their
turf — TUN/root on every node, lateral movement, ACLs, NAT traversal, cert/key
rotation — while the only new thing we'd bring (key-only onboarding) is the
part incumbents already find easy. Making it a **mode on the room** keeps one
store, one identity model, one relay, and reuses `info` / invite / the TUI.

**Non-goal (for now): governance.** `accept-routes`, subnet routers, exit
nodes, MagicDNS and a full ACL language are consequences of *being* a network;
tunn.sh is deliberately a scoped-session product. They are ceded (see §9).

---

## 2. What it is

A **mode on an existing room**, not a separate network object:

- **Two access modes, one room.** The same machine is a *session-node*
  (`ssh -J <relay> node+<name>`) and a *mesh-node* (a WireGuard peer with an
  IP), depending on the caller.
- **One identity.** Membership is still "these SSH pubkeys"; the room store is
  unchanged. Mesh adds only two things: **IPAM** (`pubkey → mesh IP`) and
  **WireGuard config distribution**.
- **The relay keeps its role.** It is already a coordination point (nodes dial
  out and hold a session). It gains a second job: a DERP-style blind fallback
  for mesh packets (see §6) — still unable to see plaintext.

---

## 3. Identity & key material

**Decision: ed25519 is required.** A mesh-enrolled key must be a plain,
file-based **`ssh-ed25519`**. RSA, ECDSA and FIDO (`sk-ed25519`) keys are
refused with a clear message (a clean break, no compatibility shims).

- **Identity = the ed25519 pubkey.** The server already stores it; membership
  and `Allowed` are unchanged.
- **Transport key = X25519, derived from the ed25519 key**
  (`crypto_sign_ed25519_sk_to_curve25519`). This is the "reuse the private
  key" path, and with ed25519 enforced it is the **only** path — no new key
  material on the node, which is the whole point.
- Rejected alternative: support arbitrary key types by generating a separate
  Curve25519 transport key bound to the identity. More robust (rotatable
  independently), but it reintroduces key management and weakens the
  "your key *is* the network" story. Keep as a fallback only if independent
  transport-key rotation becomes a requirement.

---

## 4. Enrollment

Reuses the room primitives verbatim:

```sh
# first key — creates the room, and marking it mesh-capable enables the mode
ssh mesh@tunn.sh

# enroll this machine (installs the node + a WireGuard config)
ssh mesh@tunn.sh join [--daemon] | sh

# invite another machine (M7 invite semantics: code, TTL, TUI approval)
ssh mesh@tunn.sh invite          # prints the code
ssh mesh@tunn.sh join --code 7QK2- | sh
```

`join` reuses the existing bootstrapper (`internal/server/bootstrap.go`): it
fetches the client, runs `connect`, and additionally installs the WireGuard
peer config the server hands back. No `curl | sh`, no CA, no account.

---

## 5. Addressing

The server assigns each member a **stable mesh IP** from a per-room prefix
(stored in the member record, next to the pubkey):

- a `100.64.0.0/10`-style IPv4 range, and/or a ULA `fd00::/8` range;
- a name mapping so a member is reachable as `<name>` (and optionally
  `<name>.mesh`), consistent with the room's node names.

The name is metadata the room already has; the IP is the only new field.

---

## 6. Data plane

**WireGuard, coordinated over the existing control channel.** Nodes already
dial out and hold a session, so the server can push peer configs and learned
endpoints **without new signaling** — no separate rendezvous protocol.

The hard part is transport, and it must be stated up front:

- **The existing relay is TCP/443 and streams bytes. WireGuard is UDP/IP.**
  It cannot carry WireGuard packets as-is.
- Two ways to move mesh packets, and v1 needs at least one:
  1. **Direct UDP** between peers (host candidates learned via the control
     channel). Fails behind symmetric NAT / CGNAT.
  2. **A DERP-style blind fallback** — relay WireGuard packets over the relay's
     TCP/443 stream (as Tailscale's DERP does). This is real new server work,
     but it is the honest price of an L3 mesh, and it keeps the relay blind
     (packets are already WireGuard-encrypted).

This is the "hard 90%" the competitive note flags. It is also why the relay
cannot simply be reused unchanged.

---

## 7. Reach

- **Members** reach each other **directly over the mesh** (WireGuard), by IP or
  name — `ssh <name>`, `curl http://<name>:8080`.
- **Non-members** (a machine with only `ssh`, not joined) reach the mesh the way
  they already do today: `ssh -J mesh@tunn.sh node+<name>`, a scoped session
  through the relay.

Both paths use the same key and the same room. This hybrid is the point: direct
L3 for people who joined, zero-install session access for those who did not.

---

## 8. Policy

**Decision: default intercommunication.** A mesh is full-reach by default
(any member ↔ any member, any port). This is the simplest possible behavior,
and it is what makes the mode feel like "my machines are on one network."

But it must be stated plainly: **enabling the mesh widens reach beyond the
per-target `Allowed`** that governs `ssh -J`. So enabling mesh should be a
**room-level toggle** (or the docs must say it means "this room is full-mesh").
Any ACL beyond that is v2 — and is exactly the governance slope we are
deliberately not climbing yet (see §1, §9).

---

## 9. Non-goals

Ceded to Tailscale/Nebula, per the competitive note: ACL language, subnet
routers, exit nodes, MagicDNS, Taildrop, Funnel, anycast/DERP maturity. tunn.sh
stays a **scoped-session** product that *offers* an L3 mode; it does not become
a network platform.

---

## 10. Decision log

| # | Decision | Rationale |
| --- | --- | --- |
| D1 | Mesh is a **mode on the room**, not a second product | Reuses store, identity, invite, TUI, relay; avoids a Headscale clone on their turf |
| D2 | **ed25519 is required**; RSA/ECDSA/FIDO refused | Enables X25519 derivation; a clean break beats supporting dead key types |
| D3 | **Transport key derived** from the ed25519 identity (reuse) | No new key material; the whole differentiator is "your key is your network" |
| D4 | **Default intercommunication**, as a room-level toggle | Simplest mesh behavior; the toggle makes the widened reach explicit |
| D5 | Non-members reach via existing `ssh -J` | Zero-install session access stays; the mesh only upgrades members |

---

## 11. Open questions (lock in before starting)

1. **UDP transport:** do we ship direct-UDP + a DERP-style TCP/443 fallback in
   v1, or start relay-only (everything through the relay) and add direct paths
   later? Relay-only is slower but far less work, and the relay stays blind.
2. **Derived vs separate transport key:** §3 picks derived; confirm we never
   need independent WG-key rotation (which would force the separate-key path).
3. **IP plan & naming:** the exact prefix, and whether `<name>.mesh` is a real
   resolver or just an `ssh`-config alias.
4. **Relay cost:** a mesh relay carries far more bytes than a shell session —
   does the "relay is the product / big data stays off it" policy still hold,
   or does mesh need a separate ingress?
5. **Relationship to `dial` ([`BACKLOG.md`](BACKLOG.md)):** the bounded
   LAN-direct `tunn dial` and this mesh both need peer discovery — do they share
   a candidate path, or stay separate?

---

## 12. Phased roadmap

Each phase leaves today's session product working and deployable.

### Phase 0 — ed25519 enforcement
Require/validate ed25519 on mesh enrollment; refuse others with a clear
message. No protocol change.

### Phase 1 — Coordination & config (no L3 yet)
Server assigns a mesh IP per enrolled node and pushes a WireGuard peer config
over the existing control channel. Verify `wg` comes up between two nodes on a
LAN; no relay change.

### Phase 2 — Blind fallback
Add the DERP-style packet relay on the existing TCP/443 path so mesh works
across symmetric NAT / CGNAT. Keep the relay plaintext-blind.

### Phase 3 — Direct paths & the room toggle
Host-candidate discovery for direct UDP; expose "mesh on" as a room toggle;
surface mesh IPs/status in `info` and the TUI.

### Phase 4 — Policy (deferred)
Only if demanded: a minimal ACL. This is the governance slope — start it
only with a concrete user.
