# M-edge-network — Multi-Host Global Edge Network

Status: **complete** (2026-11-28). Phases 0–4 shipped — Phase 1 as M9, Phase 2
as M10, Phase 3 as PLAN-M11, Phase 4 as the four-region rollout below. There is
no Phase 5: P2P was dropped. Archived as the record; the text below is the
roadmap as it was planned, annotated with what landed.

**In one line:** run stateless `tunn.sh` instances across multiple global
regions behind a single static Anycast IP, terminating nodes and callers at
their nearest edge and blindly splicing cross-edge streams over a private
backbone.

```
                         tunn.sh (single static Anycast IP)
                                 ┌───────┴───────┐
                                 ▼               ▼
   caller (NYC) ──SSH/WSS──> Edge A (iad) ═══ Edge B (nrt) <──yamux── node (Tokyo)
                                 │    private mesh     │
                                 │    (6PN / mTLS)     │
                                 └────── control ──────┘
                                    (shared store + bus)

   • Same region (Edge A == Edge B): local yamux stream, zero backbone hop.
   • Cross region (Edge A != Edge B): Edge A blindly splices ciphertext to Edge B.
```

---

## 1. Why

Today `tunn.sh` is pinned to **one machine and one single-attach volume** (the
reference deployment). Scaling past one machine breaks `ssh -J` and
`relay.tunn.sh` because Fly's anycast edge routes each TCP connection
independently, while five pieces of state live locally on that one host:

1. **SSH host key (`host_ed25519` on `/data`)** — every edge must present the
   exact same host key so clients never hit `known_hosts` mismatches.
2. **Durable room store (`internal/store`, `room-*.json`)** — rooms, members,
   roles (`Node`/`Reachable`/`Admin`/`Device`), and the global `byKey`
   uniqueness invariant (one public key → at most one room).
3. **Live node tunnels (`internal/mesh.nodes`)** — each node's outbound SSH +
   yamux session is a stateful TCP connection pinned to the edge that accepted it.
4. **Live presence & change fanout (`mesh.watch`, `mesh.devices`, `mesh.ssh`,
   `mesh.seen`)** — TUI/browser live updates, pushing `AuthorizedKeys` to nodes,
   and kicking revoked nodes/devices.
5. **Ephemeral pairing handshakes (`internal/pair`)** — an admin TUI on Edge A
   creates a 5-minute secret; a browser may claim it on Edge B via
   `relay.tunn.sh`, and Edge A must approve/deny it.

Moving to a global edge network unlocks:

- **Low latency everywhere:** nodes and callers terminate TCP/SSH/TLS at their
  nearest PoP; same-region caller ↔ node traffic never leaves the region.
- **Zero-downtime deploys & HA:** removing the single-attach volume allows
  rolling deploys and automatic failover when a machine or region degrades.
- **Zero UX change:** `ssh tunn.sh`, `ssh tunn.sh+<name>`, and
  `https://app.tunn.sh` keep working with a single static Anycast IP and zero
  DNS changes as regions are added or removed.

What stays unchanged:

- **Blind relay.** Inner SSH and browser Noise-NK sessions remain end-to-end
  encrypted. Edges never decrypt payloads; cross-edge splicing copies raw
  ciphertext.
- **Single-binary self-hosting.** Running `tunn.sh` on one VPS with local JSON
  files and zero external dependencies must remain supported (§6).

---

## 2. Architecture: Anycast Edge Mesh

### Why edge-to-edge splicing (instead of room-pinning or redirects)

Two independent TCP connections cannot be migrated across hosts:

1. **Node → Edge B** (long-lived outbound SSH + yamux tunnel).
2. **Caller → Edge A** (`ssh tunn.sh+<name>` or browser WebSocket).

Unlike HTTP (`307 Redirect` / `fly-replay`), **SSH has no redirect mechanism**.
Once `openssh` completes the outer SSH handshake with Edge A and requests
`direct-tcpip` for `<name>`, Edge A must serve that stream itself.

Earlier notes ([`PLAN-M2.md`](PLAN-M2.md) §8) mentioned a
*room-aware router*, which is less attractive here:

- On port 22 there is no Host/SNI header before SSH auth — an edge already has
  to terminate the outer SSH handshake just to learn the caller's public key
  and room.
- Pinning a room to one region forces a Tokyo caller + Tokyo node in a US-homed
  room to hairpin across the ocean, and complicates failover.

Instead, an **Anycast Edge Mesh** (similar in spirit to ngrok's global edge /
Cloudflare Tunnel, and related to Tailscale DERP's blind-relay model) makes
every edge identical and stateless:

- **Local fast handshakes:** TCP + SSH key exchange (multiple RTTs) complete
  with the nearest edge (~10–20ms instead of ~200ms).
- **Pre-warmed backbone:** Edge A ↔ Edge B maintain pooled, multiplexed
  internal connections (no extra TCP/TLS handshake per stream).
- **Local fast path:** when caller and node are on the same edge
  (`Edge A == Edge B`), traffic stays 100% local.
- **Simple failure model:** if Edge B crashes, live streams through it drop and
  `internal/node`'s reconnect loop dials a healthy edge in ~1s.

### Fly.io fit

Fly.io already provides the networking primitives this design needs:

- **BGP Anycast** on a single static IPv4 + IPv6 for both raw TCP port 22 and
  TLS port 443 (17 compute regions globally; starting with 3–5 hubs such as
  `nrt`, `sin`, `sjc`, `iad`, `fra` covers most traffic).
- **6PN private WireGuard mesh** (`<machine-id>.vm.<app>.internal`), giving
  edges direct, encrypted private IPv6 connectivity over Fly's backbone with
  zero manual tunnel setup.

*(Outside Fly.io, the same architecture works over GeoDNS/BGP Anycast +
WireGuard or mTLS between edges.)*

---

## 3. Control Plane: Distributing Room & Routing State

There are **two distinct kinds of distributed state** with different consistency
and latency requirements:

| Kind | Examples | Access Pattern | Consistency Need |
| --- | --- | --- | --- |
| **Durable room state** (`internal/store`) | rooms, members, keys, roles, names | tiny dataset (KB–MB), rare writes, frequent reads on every auth/`Resolve` | strong on writes (`byKey` uniqueness, revocations); CDN-like local cached reads on edges |
| **Ephemeral routing & control** (`internal/mesh`, `internal/pair`) | `node_key → edge_id` leases, pairing tokens, live room change / kick events | frequent heartbeats/connects, soft state (expires on edge crash) | fast push propagation (<200ms), TTL expiry, atomic CAS on pairing claim |

### Backing-store choice: Fly Redis (Upstash on Fly)

Assumed control-plane backend: **Fly Redis** (`fly redis`, managed by Upstash
over Fly 6PN), speaking standard Redis protocol so self-hosted Redis/Valkey
remains a drop-in swap via `TUNN_REDIS_URL` if ever needed.

| Option | Durable Store | Ephemeral Routing & Pub/Sub | Pros | Cons |
| --- | --- | --- | --- | --- |
| **A. Fly Redis / Upstash *(assumed)*** | `room:<id>` JSON + `key:<pub>` index + Lua scripts + edge RAM cache | `node:` / `pair:` keys with native TTL + `PUB/SUB` | Single managed system over 6PN; multi-AZ durability with zero backup ops; Lua scripts make `byKey` + room write + `PUBLISH` one atomic op | Fixed 250MB starts at $10/mo (+$5/mo per read region); PAYG ($0.20/100k cmds) requires batched heartbeats & tuned keepalives; `PUB/SUB` drops on disconnect; no SQL |
| **B. Postgres + NATS/Redis** | Primary Postgres + edge RAM cache | NATS KV / Redis + pub/sub | Boring ACID (`UNIQUE(key)`), trivial backups, scales cleanly to future ACLs/audit | Two external systems to operate |
| **C. NATS JetStream only** | JetStream KV (`rooms`, `keys`) | JetStream KV (`nodes`, `pair`) + native pub/sub | Single Go-native system; watches map 1:1 to `mesh.Watch()` | No SQL; manual migrations/queries |
| **D. Replicated SQLite (Turso/LiteFS) + NATS** | Local SQLite read replicas per edge | NATS KV + pub/sub | 0ms reads even on cold cache misses | Async read-after-write lag requires LSN/watermark handling |
| **E. Pure Postgres** | Postgres tables + edge RAM cache | `UNLOGGED` lease tables + `LISTEN/NOTIFY` | Single boring dependency; fine up to ~10–20 edges | 8KB `NOTIFY` limit; reconnect resync & heartbeat write load |

**Fly Redis design notes:**
- **Single control-plane Redis (decided).** One primary region serves the whole
  edge network, and there are **no read replicas**. Read locality comes from
  each edge's RAM cache (above), so a single primary is sufficient: a replica
  would only be read on a cache miss — exactly the moment freshness matters
  most (revocation, pairing read-your-writes) — while costing +$5/mo per
  region. Revisit only if the room store outgrows a full per-edge cache.
  This is the one stateful component; edges stay stateless.
- **Plan & cost control:** start on **Fixed 250MB** ($10/mo, predictable flat
  billing, no eviction surprises) or **Pay-as-you-go** with a budget cap. The
  tier is the only Redis choice left open.
- **Batched heartbeats & keepalives:** refresh leases per edge (e.g.
  `edge:<edge_id>:nodes` with `EX 30`) rather than 1 command per node every
  10s, and tune client `PING` keepalive intervals so idle command volume stays
  minimal.
- **Reconnect resync:** because Redis `PUB/SUB` is fire-and-forget and Upstash
  may occasionally reset long-lived proxy connections, an edge clears its local
  room cache and re-syncs `AuthorizedKeys` for local nodes on every reconnect.
- **Drop-in portability:** if self-hosting Valkey/Redis later (`~$3/mo` on Fly
  with `maxmemory-policy noeviction` + `appendonly yes` + `appendfsync always`),
  only `TUNN_REDIS_URL` changes.

### Consistency edge cases to handle explicitly

1. **Global `byKey` uniqueness:** must be enforced atomically at the backing
   store (`UNIQUE` index in SQL or atomic `Create` in KV), never by
   read-then-write in edge memory.
2. **Read-your-own-writes on pairing (`internal/web`):** admin approves a
   browser on Edge A → writes device key → wakes browser on Edge B → Edge B
   immediately calls `Store.Lookup(key)`. The approval event must carry the new
   room revision (or Edge B must bypass cache on miss) so Edge B never rejects
   a freshly paired browser.
3. **Immediate revocations:** revoking a node or device on Edge A must publish
   an event immediately so Edge B pushes updated `AuthorizedKeys` to nodes and
   Edge C closes live browser WebSockets (never waiting on a cache TTL).
4. **Duplicate logins & edge crash failover:** each node registration carries a
   monotonic `epoch` (timestamp/UUID).
   - If a node reconnects to Edge C while Edge B still holds a half-open socket,
     Edge C overwrites the lease and publishes `node.kick(key, older_than=epoch)`
     so Edge B drops the stale tunnel.
   - If Edge B hard-crashes, its leases expire after TTL (~30s), but when the
     node reconnects to Edge C ~1s later, Edge C immediately overwrites the
     lease so callers find it without waiting for TTL expiry.

---

## 4. Data Plane: Inter-Edge Blind Stream Splicing

Each edge runs an internal listener (e.g., `:7443`) reachable only over the
private mesh (Fly 6PN WireGuard, or mTLS with a shared cluster CA/secret).

### Stream flow

1. Caller connects to Edge A (`ssh tunn.sh+<name>` or `relay.tunn.sh`
   `/stream?node=<name>`).
2. Edge A runs `mesh.Resolve(callerKey, host)` using its local store/cache to
   authorize `Allowed(caller, target)`.
3. **Local fast path:** if `target.Key` is in Edge A's local `m.nodes`, open a
   local yamux stream as today.
4. **Remote path:** look up `target.Key → {edge_id, edge_addr}` in the cluster
   directory.
   - Dial (or reuse a pooled) multiplexed connection to `edge_addr` (e.g., yamux
     over TLS or HTTP/2).
   - Send a small stream-open header: `{room, target_key, kind}` (`"ssh"` or
     `"web"`).
   - Edge B verifies `target_key` is online locally and serves `kind`, opens a
     yamux stream to the node, writes `proto.WriteStreamHeader(st, kind)`, and
     responds `OK` (or `ErrOffline` / `ErrUnsupported`).
   - Edge A and Edge B splice bytes blindly (`io.Copy` + half-close semantics,
     matching existing `mesh.Relay`).
5. **Stale lease handling:** if Edge B replies `ErrOffline` (node just
   disconnected), Edge A evicts the stale directory entry and returns
   `ErrOffline` cleanly.

This works identically for both `proto.StreamSSH` and `proto.StreamWeb`, and
preserves the `deps_test.go` invariant that the relay/edge layer never sees
plaintext.

---

## 5. Phased Roadmap

Each phase leaves `tunn.sh` working and deployable.

### Phase 0: Stateless Edge Prep (Still 1 Host)
- ✅ **Landed:** load `host_ed25519` from an env var / secret
  (`TUNN_HOST_KEY`) in addition to `--key <file>`, so machines can boot with
  the same SSH host key without a local volume.
- Define narrow interfaces around `internal/store`, `internal/pair`, and the
  cluster-facing seams of `internal/mesh` (node directory, event bus, remote
  stream opener).
- Verify all existing tests pass against the default local implementations.

### Phase 1: Externalize Durable State (`internal/store`)

*(planned in [`PLAN-M9.md`](PLAN-M9.md).)*

- Implement the distributed `Store` backend (per chosen option in §3) with
  atomic `byKey` uniqueness, `CreateRoom`, `NameFromHost`, and member
  mutations.
- Add an in-memory read-through cache with revision tracking.
- Remove the `/data` volume dependency from the deployment config once migrated.

### Phase 2: Cluster Directory, Event Bus & Distributed Pairing

*(planned in [`PLAN-M10.md`](PLAN-M10.md).)*

- Implement node lease registration (`edge_id`, `edge_addr`, `epoch`, metadata,
  TTL ~30s refreshed every ~10s, deleted on clean disconnect).
- Replace process-local `mesh.bump()` / `Sync` fanout with pub/sub events
  (`room.<id>.changed`, `node.<key>.kick`, `device.<key>.kick`) subscribed per
  active room on each edge.
- Move `internal/pair` links to the shared KV + pub/sub (5-min TTL, atomic CAS
  claim, revision-aware approval wakeup).
- Add multi-instance in-process integration tests (2+ `server.Server` instances
  sharing the cluster backend).

### Phase 3: Inter-Edge Data Plane
- Implement the internal `:7443` inter-edge listener and pooled mux dialer
  (yamux or HTTP/2 over private mesh / mTLS).
- Wire `mesh.Relay` to take the local fast path or splice remotely transparently.
- E2E test: node connected to Edge B, caller (`ssh -J` and browser Noise
  terminal) connected to Edge A, verifying E2E encryption, half-close, and
  revocation mid-session.

### Phase 4: Multi-Region Rollout & Operations

**Rolled out 2026-11-27: four regions, one machine each — `fra`, `sin`, `nrt`,
`sjc`** (answering §7-Q4 below). Why these four: `sin` is the operator's own
**egress PoP** (a mainland-China laptop behind a Singapore VPN), `sjc` sits next
to the California node `tinybox`, `nrt` is kept so one edge still has the
control plane (the single Redis primary) locally, and `fra` covers Europe,
which had nothing.

- **Rollout mechanics:** `fly machine clone <nrt machine id> --region <r>` for
  the new regions, plus `fly scale count 1 --region nrt` — **no `fly deploy`**.
  Every machine kept the same image digest, `stop_config {timeout 30s, signal
  SIGTERM}` and the fleet-wide `TUNN_EDGE_ADDR=auto`, each resolving its **own**
  6PN: four distinct `inter-edge:` addresses. Room and node leases were
  untouched throughout.
- **Zero volumes achieved:** the `tunn_data` volume (1 GB, `nrt`, unattached
  since the Redis cutover) was destroyed; the app has no volumes.
- **Measured: Fly routes a connection to the nearest region, not a fixed one.**
  Driving `ssh tunn.sh+tinybox` from the Singapore-routed laptop, the `sin` edge
  served **10/10** connects (`fra`/`nrt` logged none) and spliced to `sjc`, which
  held `tinybox`'s tunnel; the laptop's own node tunnel landed on `sin`. The
  anycast PoP is BGP-chosen; the *machine* is nearest-region.
- **Measured failure, and the reason the retry work exists:** 1 connect in ~12
  failed — the holding edge (`sjc`) ran the splice re-check `Store.Lookup`
  against the `nrt` Redis, got `(i/o timeout)`, and answered `unavailable`, so
  the caller saw `channel 0: open failed: connect failed: the room directory is
  unavailable; try again shortly`. That is fail-closed and honest (M11-D29) but
  a hard user-visible failure. **Fixed** by a bounded retry of the read
  (PR #44, `readWithRetry` in `internal/store/redis.go`): every store read
  (`Redis.Lookup`, `Redis.Room`, `Cache.currentRev`) gets 3 attempts with
  growing per-attempt budgets (1 s, 2 s, 3 s) and jittered waits between
  them, retrying only a Redis that did not answer, never a miss or an error
  reply; the boot `Ping` uses it too (PR #47). It stays fail-closed
  (M11-D29): a Redis silent through all three attempts still answers
  `unavailable`, now at ~6.5 s instead of 10 s. Details in
  [`BACKLOG.md`](../BACKLOG.md#redis-control-plane-retry-policy-plan-m11-follow-up).
- **Multi-region is not a speed-up for the operator's own pair.** Singapore-VPN
  ↔ California measured **no change** (about 3.2–3.4 s per connect before and
  after), because `nrt` already sits near the great circle. The honest wins are
  pairs whose relay is off-path today (Europe↔Europe, US↔US), local handshakes,
  and region-level resilience.
- Graceful drain on `SIGTERM`: stop accepting new connections, close node
  tunnels cleanly so nodes auto-reconnect to a healthy edge within ~1s.
  **Landed:** listeners close, live streams (on held nodes, and caller streams
  spliced out to other edges) keep running up to 8 s, exit as soon as none is
  left (an idle edge in ~55 ms); a node is back through another edge ~1.1 s
  after. See `internal/server/drain.go` and e2e `TestDrain*`.
- Surface `region` / `edge_id` in `NodeInfo` (`info` / TUI / `app.tunn.sh`).
  **Done:** they name the edge **holding the node's tunnel** (where the node is
  homed, not where the machine is). The region is derived at boot —
  `TUNN_EDGE_REGION`, else Fly's own `FLY_REGION`, else none (self-hosted:
  nothing shown) — so prod needs no config; it rides in the node lease
  (`"region"`), so every edge shows the holder's. `info` ends the node's line
  with `· <region>`; the TUI detail shows region and edge id; the web node list
  shows the region with the edge id as a tooltip. Each is omitted when the
  region is empty.
- **Decided: `internal/web`'s pairing rate limiter stays per-edge**
  (`internal/web/util.go`; `newLimiter(10, time.Minute)` = 10 pairing claims
  per IP per minute, per edge). The limiter is flood control, not the auth
  boundary: an invite code is `pair.codeLen = 10` Crockford base32 characters
  = **50 bits** with a 5-minute TTL, so four edges multiplying the budget by 4
  changes nothing about guessing. A shared counter would add a Redis round trip
  and a new failure mode to the onboarding path, and the `local` (single-host)
  store would still need the in-memory implementation.

---

## 6. Keeping Single-Host Self-Hosting Intact (Provider Abstraction)

Single-node and multi-region cluster run the **exact same binary and core
logic** (`internal/server`, `internal/web`, `internal/tui`, `internal/node`).
`TUNN_HOST_KEY` (or `--key <file>`) works identically in both modes.

The entire difference between single-node and cluster is isolated behind
**three swappable providers**:

| Seam | Single-Node Provider (default) | Cluster Provider (`TUNN_REDIS_URL`) |
| --- | --- | --- |
| **Room Store** (`internal/store`) | `local` (`room-*.json`) | `redis` (JSON + `key:` index + Lua + RAM cache) |
| **Pairing** (`internal/pair`) | `memory` (in-process map) | `redis` (`EX 300` + Lua CAS + `PUB/SUB`) |
| **Mesh Cluster** (`internal/mesh`) | `local` (no-op directory/bus; if not in local `m.nodes` → `ErrOffline`) | `redis` (node directory + `PUB/SUB` events) + inter-edge `:7443` stream dialer/listener |

Benefits of this split:
- Self-hosters on one VPS keep zero external dependencies (default `local` +
  `memory` + `local`).
- Each provider can be implemented, tested, and rolled out independently
  (Phase 1 swaps only `store` to `redis` while `pair` and `mesh` remain local).
- Startup wiring (`cmd/tunn.sh`) simply selects the provider set from flags/env.

---

## 7. Open Questions (Lock In Before Starting)

1. **Fly Redis tier (§3):** Fixed 250MB ($10/mo flat) vs. Pay-as-you-go with a
   budget cap. *Read regions are decided against* — one primary, no replicas
   (§3).
2. **Presence & byte counters:** *Settled* — presence is edge-local and
   event-driven, rebuilt from the leases on (re)subscribe; byte counters stay
   local and advisory ([`PLAN-M10.md`](PLAN-M10.md) M10-D8,
   [`PLAN-M11.md`](PLAN-M11.md) M11-D27).
3. **Inter-edge auth:** *Answered (2026-11-27)* — Fly 6PN network isolation
   alone, **without** a shared secret; edges trust the network, no mTLS. A
   splice is authorized by the room (`Allowed`, re-checked by the holding
   edge), not by the hop; 6PN is org-scoped, so any org machine can reach the
   listener. Multi-edge is Fly-dependent for now. See
   [`PLAN-M11.md`](PLAN-M11.md) M11-D1/D2.
4. **Initial region footprint:** *Answered (2026-11-27)* — **four regions, one
   machine each: `fra`, `sin`, `nrt`, `sjc`**, rolled out 2026-11-27. `sin` is
   the operator's own egress PoP (a mainland-China laptop behind a Singapore
   VPN), `sjc` sits next to the California node `tinybox`, `nrt` is kept so one
   edge still has the control plane (the single Redis primary) locally, and
   `fra` covers Europe, which had nothing. See Phase 4.
