# PLAN — tunn.sh (M10: distribute the mesh)

> **Status: draft / planning.** M10 is **Phase 2** of
> [`M-edge-network.md`](M-edge-network.md): the live mesh — the node directory,
> the change/kick event bus, and pairing — becomes a swappable provider the
> same way M9 made the room store one. It is the **control plane** only: a
> caller still cannot *reach* a node on another edge until Phase 3 (inter-edge
> splicing). M10 alone is not HA.

**M10 in one line:** the live mesh gains a **`local`** provider (today's
in-process behavior — the default, one machine, no Redis) and a **`redis`**
provider (shared node directory + pub/sub events + distributed pairing), so a
single machine keeps running unchanged while several edges share one registry.

```
                M9 (store, durable)            M10 (mesh, live) — this plan
   store.Store  ── disk │ redis        Mesh   ── local │ redis
   rooms, keys                            node directory  (node:<key> → edge)
   revisions, byKey                        event bus       (bump/kick → pub/sub)
                                           pairing         (pair map → KV+CAS)
   ─────────────────────────────          ─────────────────────────────────
   one persistent source of truth          ephemeral, TTL'd, soft state
```

---

## 1. Why

M9 moved the **durable** state (rooms, keys) behind a provider, but everything
**live** is still per-process:

- `mesh.nodes` — the registry of online node tunnels — is an in-memory map.
- `mesh.bump()` / `Watch()` — the fanout that wakes TUIs and pushes
  `AuthorizedKeys` — is a process-local generation counter, closed and replaced
  on every change.
- `internal/pair` — pairing links and invite codes — is an in-process map.

One machine makes all three correct by accident. The moment there is more than
one edge, an admin on Edge A cannot see a node on Edge B, a revocation on Edge A
never reaches B's nodes or browsers, and a pairing link minted on A cannot be
claimed on B. M10 shares **only the routing metadata and the events**; the live
yamux sessions themselves are inherently per-edge and stay where they are.

The single-machine case must not change: the default provider is **`local`**
(in-process, no Redis), so a self-hosted or dev relay keeps zero external
dependencies — the same guarantee M9 gave the store with `disk`.

---

## 2. The switch

**One config switch, not a configuration per subsystem: `TUNN_REDIS_URL`.**
Set, the live mesh uses the shared Redis; unset, it stays entirely in-process.
Pairing, the node directory and the event bus are *consumers* of that one
switch — there is no per-subsystem provider flag or partial-config matrix.

| Consumer | Package | In-process (no Redis) | On Redis (`TUNN_REDIS_URL` set) |
| --- | --- | --- | --- |
| **Node directory** | `internal/mesh` | nodes are all local; a miss is `ErrOffline` | `node:<key>` → `{edge_id, edge_addr, epoch}` lease |
| **Event bus** | `internal/mesh` | in-process `bump()` / `Watch()` | `PUB/SUB`: `room.<id>.changed` (membership) + presence; kicks/pairing are local reactions |
| **Pairing** | `internal/pair` | in-process map | KV + native TTL + atomic CAS + `PUB/SUB` |

In code, each consumer may be an explicit **`local` / `redis` provider pair**
behind an internal interface, mirroring M9's store (`store.Store`: `Local`,
`Redis`). The code shape and the config shape are separate: the pair is chosen
only by `TUNN_REDIS_URL`, never by its own option.

**What is shared vs. per-edge.** Only *routing metadata* and *events* cross
edges. A node's actual SSH + yamux tunnel, its byte counters, and live device
sockets stay local to the edge that holds it — nothing to distribute.

**What the store already provides.** Policy is not here: `Allowed` / `CallerKeys`
read the room store (M9), not the mesh. The directory only answers "which edge
holds node X", and the bus only says "room X changed" / "kick node Y".

**Less consistency than the store, on purpose.** The store needs atomic `byKey`
and durable writes; the mesh is **ephemeral, TTL'd soft state** — a lease is a
hint with an expiry, and a lost event is repaired by a revision resync
(`M-edge-network.md` §3). This is why these consumers are simpler than the
store's, and why they can lean on a fire-and-forget bus.

### 2.1 Redis data model (every key, channel and event)

Namespace `tunn:`. The "From" column is the milestone that introduces the
entry; M9's keys are listed so the whole surface lives in one place.

| Key | Type | Purpose | TTL | From |
| --- | --- | --- | --- | --- |
| `tunn:room:<id>` | string (Room JSON) | a room's members, roles, names | — | M9 |
| `tunn:key:<pub>` | string → room id | global `byKey` index (one key → one room) | — | M9 |
| `tunn:rooms` | hash `room → rev` | revision index; `HGETALL` is the **snapshot** (M10-D11) | — | M9.2b |
| `tunn:node:<key>` | string (lease JSON) | node → holding edge `{edge_id, edge_addr, epoch, kinds}` | `EX 30`, refreshed ~10s | M10 |
| `tunn:edge:<id>:nodes` | set of node keys | batch refresh + crash cleanup (M10-D9) | `EX 30` | M10 |
| `tunn:edge:<id>` | string (`edge_addr`) | edge → dial address (Phase 3 needs it) | `EX 30` | M10 |
| `tunn:pair:<secret>` | string (pair JSON) | a pending pairing / invite join, single-use | `EX 300` (an invite code `EX 600`; decided: `EX 60`) | M10 |
| `tunn:events` | pub/sub channel | one fan-out channel for the whole fleet | — | M10 |

All messages go on the single `tunn:events` channel as JSON `{type, edge, ...}`;
`edge` is the sender, so an edge ignores its own messages:

| `type` | When | Payload | Reactions (local, per edge) |
| --- | --- | --- | --- |
| `room.changed` | any store membership/access/note change | `{room, rev}` (`rev` from M9.2b) | re-push `AuthorizedKeys`; kick a revoked node/device; wake a waiting pairing; refresh the TUI |
| `node.online` | a node registers on an edge (not per renew: refresh is batched, M10-D9) | `{key, edge, epoch, lease}` (`lease` = the lease it wrote, with the node's display metadata; PLAN-M11 M11-D27) | update the presence view; TUI presence |
| `node.offline` | a node disconnects or its lease expires | `{key, edge, epoch}` | update the presence view |
| `node.kick` | a node registers (a reconnect) | `{key, edge, older_than}` | drop this edge's tunnel of `key` if its epoch is strictly older (M10-D10) |

Rules:

- **`room.changed` is the only membership event.** A node add/remove and a
  device pairing are the same shape (M10-D12); nothing is pairing-specific.
- **Membership kicks are not events.** An edge derives them from
  `room.changed` — a removed member's live session is closed locally. Only a
  reconnect's `node.kick` (a lease takeover, not membership) is sent.
- **`node.online` / `node.offline` are presence, not membership** — edge-local
  and advisory (M10-D8).
- **Resync is a query, not replay.** On (re)connect an edge `HGETALL`s
  `tunn:rooms` for store revisions and reads the directory snapshot
  (`tunn:edge:*:nodes`), then refetches only what changed; `PUB/SUB` is
  best-effort (M10-D11).
- **One Redis, one channel.** The store, directory and pairing share this Redis
  and this channel (M10-D7).

---

## 3. Phases

Each phase leaves the relay working and deployable, with the in-process path
the default.

### M10.1 — Mesh in-process path (refactor, no behavior change)
- [x] Separate today's `mesh.nodes` registry and `bump()`/`Watch()` fanout
      behind internal interfaces (`nodeDirectory`, `eventBus`) with explicit
      `local` implementations (`localDirectory`, `localBus`), so the `redis`
      ones (M10.2) slot in behind the same calls — no new configuration.
- [x] The in-process path reproduces the current single-process behavior exactly
      (a node not in the local map is `ErrOffline`; `bump` wakes local
      watchers).
- [x] No Redis; all existing tests pass.

**Exit:** one process behaves identically; the mesh's directory and bus are
behind `local` implementations of internal interfaces.

> Same caveat as M9.1: with one implementation this verifies the refactor, not
> the shape. M10.2 reshapes it against the real second caller.

### M10.2 — `redis` node directory + lease lifecycle + event bus
- [x] Node lease registration: `node:<key>` → `{edge_id, edge_addr, epoch,
      kinds}` with `EX ~30`, refreshed every ~10s, deleted on clean disconnect.
- [x] Overwrite-on-reconnect: a node reconnecting to Edge C overwrites the lease
      and publishes `node.kick {key, older_than=epoch}` so the stale edge drops
      its half-open tunnel.
- [x] Replace process-local fanout with `PUB/SUB` events, with a **revision
      resync** on subscribe/reconnect (clear local cache, re-push
      `AuthorizedKeys`). Until M9.2b adds `tunn:rooms` there is no revision
      to compare: a (re)subscribe re-asserts this edge's leases (dropping any
      a newer registration took) and re-pushes `AuthorizedKeys` to its nodes.
- [x] **2-instance integration test:** two meshes on one Redis — a node
      registered on A is visible in B's directory; a revoke on A reaches B.

**Exit:** the in-process path stays the default; the Redis path passes the
2-instance test.

### M10.3 — Pairing on the shared Redis
- [x] Pairing follows the same switch: with `TUNN_REDIS_URL` set it uses
      `pair:<secret>` in Redis; without it, the existing in-process map
      (unchanged). It may be a `local`/`redis` pair in code; no separate
      configuration. (`internal/pair` has a `linkStore` seam with
      `localLinks` and `redisLinks`; `pair.NewRedis` is wired to the switch
      in M10.4.)
- [x] `pair:<secret>`: 5-minute TTL, **atomic CAS** on claim, and an approval
      that rides the room-change event (M10-D12) — the claiming edge re-checks
      and reads the revisioned store, never a stale rejection. A link keeps
      its own TTL (a pairing link `EX 300`, an invite code `EX 600`); claim
      and decision are WATCH/MULTI compare-and-sets; the decision is written
      into the link, which stays readable for 1 minute so the claimer can
      collect it. The claimer re-reads its link whenever the mesh's change
      feed fires (an approval adds a member: `room.changed`) and every 500ms
      (a deny/cancel changes no room; pub/sub is best-effort).
- [x] 2-instance test: mint on A, claim on B, approve on A, browser resolves.

**Exit:** pairing works across instances; the in-process path is unchanged.

### M10.4 — Switch wiring + rollout
- [x] Everything (store, directory, bus, pairing) follows the one
      `TUNN_REDIS_URL` switch; a startup guard refuses a partial config.
      `server.New` builds all three from one place on one shared Redis
      client, so a partial config cannot arise; an unreachable Redis fails
      startup (ping), `--rooms` + `TUNN_REDIS_URL` is still refused, and the
      startup log names the choice (`store, mesh, pairing: redis (edge <id>)`
      or `local`). The edge id is the hostname plus a random suffix; its
      dial address is a placeholder (the hostname) until Phase 3.
- [ ] Deploy the single machine with Redis-backed mesh; verify behavior is
      identical to in-process (room survives, nodes online, TUI live updates,
      pairing). Do **not** scale to two machines yet — that needs Phase 3.

**Exit:** production runs the mesh on Redis with no user-visible change.

---

## 4. Questions (resolved in review)

All of §4 was settled in review on 2026-11-27:

- **One Redis, one switch.** Store (M9), directory/bus, and pairing all use the
  **same** Redis via a single `TUNN_REDIS_URL`; a partial config is refused by
  the startup guard. (→ M10-D7)
- **Presence is edge-local and pub/sub-driven.** An edge tracks the nodes it
  holds in RAM, exactly like its room cache; presence is never *queried* across
  edges — each edge publishes its presence changes and a viewer composes the
  union from events. Byte counters stay local/advisory. (→ M10-D8)
- **Directory granularity.** `node:<key>` lease keys give the O(1) lookup; an
  `edge:<id>:nodes` set mirrors them for batch refresh and crash cleanup.
  (→ M10-D9)
- **Epoch.** Registration timestamp (`UnixNano`) with a random tiebreak; a kick
  only removes a **strictly older** lease. (→ M10-D10)

- **Bus delivery & resync.** A single event channel; a `tunn:rooms` hash
  (`room → rev`) is the **snapshot** — `HGETALL` reads every room's revision in
  one command, no `SCAN`. Events are best-effort and only *trigger*
  reconciliation; on (re)connect an edge `HGETALL`s the hash, compares to its
  local revs, and refetches only what changed. (→ M10-D11)
- **Pairing wakeup is an ordinary room change.** An approval adds a device
  member — the *same* `room.<id>.changed` event as a node add/remove. The
  claiming edge re-checks its pending pairings; there is no pairing-specific
  event. (→ M10-D12)
- **One config switch, explicit providers in code.** `TUNN_REDIS_URL`
  set/unset is the only switch; the code may name the in-process path `local`
  and the shared one `redis`, as M9's store does. (→ M10-D13)

---

## 5. Scope

| In M10 | Not in M10 (Phase 3/4) |
| --- | --- |
| node directory seam + `local` provider | inter-edge stream splicing (`:7443`) |
| `redis` leases + epoch + kick | cross-edge caller → node data path |
| pub/sub event bus + revision resync | multi-region rollout |
| distributed pairing (on the shared Redis) | HA / rolling deploys (need splicing) |
| 2-instance integration tests | per-region presence/byte aggregation |

**Follow-up (backlog, not M10).** The lease TTL/refresh pair (`EX 30`, refresh
~10s) is a constant, not a design decision — tune it once a second edge exists
and failover latency is actually observable. Because the refresh is batched per
edge (M10-D9), `EX 20`/10s halves the stale window for essentially no extra
cost; the tradeoff is more false expiries during a Redis latency blip. File an
entry in `docs/BACKLOG.md` when M10 lands (user, 2026-11-27).

---

## 6. Decisions (provisional — confirm during M10)

| # | Decision | Rationale |
| --- | --- | --- |
| M10-D1 | **One config switch (`TUNN_REDIS_URL`), not a configuration per subsystem.** Set ⇒ the live mesh (directory, bus, pairing) uses the shared Redis; unset ⇒ in-process. The implementation may be an explicit `local`/`redis` provider pair, mirroring M9's store. | One operational toggle; a per-subsystem configuration matrix is surface without a user. Code shape and config shape are separate concerns. |
| M10-D2 | Only **routing metadata and events** are shared; live tunnels stay per-edge. | A yamux session cannot be migrated; there is nothing to distribute. |
| M10-D3 | Leases are **soft state** (TTL + epoch overwrite), never durable truth. | Losing an edge loses its leases; the node re-registers on reconnect. |
| M10-D4 | Events are **best-effort with revision resync**, not exactly-once. | `PUB/SUB` is fire-and-forget; correctness comes from re-pulling on reconnect. |
| M10-D5 | **Single machine / no Redis stays the default** and must remain Redis-free. | Same guarantee M9 gives the store; self-host and dev keep zero deps. |
| M10-D6 | M10 is the **control plane only**; data-plane splicing is Phase 3. | Keeps each phase deployable and testable; M10 is not HA by itself. |
| M10-D7 | **One Redis, one `TUNN_REDIS_URL`** governs the store, the directory/bus, and pairing; a partial config is refused. | One operational dependency; a half-clustered relay is a foot-gun. |
| M10-D8 | Presence is **edge-local RAM, kept via pub/sub** — never queried across edges; the view is composed from events. Counters stay advisory. *Refined by PLAN-M11 M11-D27:* events alone cannot seed the view (no replay), so it is also rebuilt from the leases on every (re)subscribe, as the resync rule below prescribes; the leases carry the display metadata. | Presence is soft state like the room cache; a cross-edge query would be a new consistency problem for no gain. |
| M10-D9 | `node:<key>` lease keys **+** an `edge:<id>:nodes` set for batch refresh/cleanup. | O(1) lookup on the hot path; bounded heartbeat commands per edge. |
| M10-D10 | Epoch = registration `UnixNano` + random tiebreak; kick removes only a strictly-older lease. | A reconnect is strictly later in wall-clock; ties are broken without a global counter. |
| M10-D11 | One event channel; a `tunn:rooms` (`room → rev`) hash is the snapshot, read with `HGETALL`; `PUB/SUB` is best-effort and reconnect reconciles against the hash. | Gives resync a cheap O(rooms) full-snapshot query without `SCAN`; the hash is the revision source. |
| M10-D12 | A pairing approval is an **ordinary room change** (member added); there is no pairing-specific event. Kicks and wakeups are reactions to `room.<id>.changed`, computed locally. | One membership event covers node add/remove and device pairing; nothing pairing-specific, matching how `bump()` already works. |
| M10-D13 | `TUNN_REDIS_URL` set/unset is the **only** switch, and pairing is a consumer of it like any other; there is no provider-selection option. In code, the in-process path is named `local` and the shared one `redis`. | Removes a configuration taxonomy nobody uses while keeping an honest seam; matches M10-D7. |
