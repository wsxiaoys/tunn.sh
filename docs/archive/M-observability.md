# M-observability — Live Room View

Status: **archived** (draft / unscheduled — parked 2026-11-29; no milestone number assigned)

**In one line:** give a room admin a live, room-scoped view of their room
across the mesh — each node's edge/region and how many live sessions it carries
— reusing the node lease and the room-scoped control socket the product already
has. There is **no operator concept** and no fleet-wide panel.

```
   room admin (ssh tunn.sh info / admin TUI / app.tunn.sh room page)
        │   the room's nodes: online, region/edge, live sessions
        ▼
   any edge ──reads──> Redis: tunn:node:<key> leases (room-tagged, EX 30)
        ▲                        ▲
        │  fra edge holds some ──┘  the holding edge rewrites its
        │  sin edge holds others    nodes' leases every 10 s
                                    (region / edge_id already in the lease)
```

---

## 1. Why

A room admin can already see **where** their room's nodes are, but not **how
busy** they are:

- `info` and the admin TUI already list the room's online nodes with the
  **region** of the edge holding each tunnel — filled from the node lease
  (`nodeLease.Region` → `NodeInfo.Region`, `internal/mesh/redis.go`; shown in
  `internal/server/info.go`, `internal/tui/view.go`). The edge's own id stays in
  the lease and never reaches a client (§6).
- The **browser room page is a separate deploy** (Cloudflare Pages, built by
  `make web-build` into `web/app/dist`; not in the relay binary). It carries no
  relay identity at all: the region it used to append to a node is gone
  (removed 2026-11-28, `webproto.Node`, `Home.tsx`), and the edge id was never
  sent. Because it deploys on its own, it can lag the relay — it has to be
  rebuilt and redeployed after a relay-side change, so the browser room view is
  **part of P0**, not a given.
- What is missing is a **live session count**. `mesh.NodeInfo.Streams` (an
  active relayed-session count) is filled only for nodes *this* edge holds; a
  node another edge holds comes from its lease with `Streams` zero — the
  counters stay at the holding edge. So `info` and the browser show
  nothing live for remote nodes.

A naming trap to avoid: `webproto.Node.Streams []string` is already the *kinds*
a node supports (`"web"`), not a count. The live count is the `int64`
`mesh.NodeInfo.Streams`; a wire field for it needs a different name (e.g.
`sessions`).

This is deliberately a **room-scoped** view. The fleet-wide "which edges exist,
how many streams cross regions" panel needs someone who is not a room member,
i.e. a new operator identity, which we do not want. Room membership is the only
scope.

---

## 2. Architecture: Extend the Per-Node Lease

### Data gravity

- **Edges are stateless and only dial out.** There is no control-plane path
  *into* an edge and anycast cannot address one, so a room view is assembled
  from shared state, not by querying a specific edge.
- **The shared per-node record already exists.** Every edge rewrites the
  `tunn:node:<key>` lease of each node it holds every `leaseRefresh` (10 s,
  `EX 30`) inside `redisDirectory.refresh` (`internal/mesh/redis.go`). The
  lease is room-tagged and already carries `region` / `edge_id`.
- **`Mesh.Online(roomID)` already composes the view:** the room's nodes this
  edge holds (with live counters from RAM) plus the nodes other edges hold
  (from the presence/lease view, counters zero). The room view is a display
  change over this, not a new store.

### The one addition: a live session count

Two cuts, cheapest first:

- **Cut A — display what exists.** Show `NodeInfo.Streams` in `info` and the
  TUI (and the browser room page) where it is present: the nodes *this* edge
  holds. Remote nodes keep showing `region` / `edge_id` with no count. No
  lease, protocol or hot-path change. The wart: the count is inconsistent —
  it depends on which edge the admin's request landed on (anycast).
- **Cut B — put the count in the lease.** Add the node's live `streams` to
  `leaseJSON` so every edge can show a count for every node; at most one
  `leaseRefresh` (10 s) stale. This is a small, real **reversal of the holding-edge counters**
  ("counters stay at the holding edge") and the only design decision here. It
  touches one field on the existing 10 s tick, not the hot path.

Either way the hot path is unchanged: `Node.streams` is an existing
`atomic.Int64` bumped at stream open/close; the lease write happens on the
background tick.

### Blind relay preserved

Everything added is **metadata only**: edge, region, session counts. It never
contains payload, inner SSH metadata, or anything `deps_test.go` would object
to; the counters are counts of ciphertext streams the edge already relays.

### Scoping: room membership only

| Consumer | Sees | Gate |
| --- | --- | --- |
| **Room admin** | their room's nodes: online, edge/region, live sessions | existing room membership (`Store.Lookup` → `Admin`), as `info` and the TUI do today |
| room member, non-admin | what `info` shows today, nothing more | unchanged |

No operator identity, no unauthenticated endpoint, no shared token, no
"observer" room. The room is the only scope, and the lease is read under it as
today.

---

## 3. Prior Art: How LiveKit Does It

Verified against `livekit/livekit` (`config-sample.yaml`) and the distributed /
multi-region docs.

| Concern | LiveKit | Maps to |
| --- | --- | --- |
| Cluster state | **pushed**: "each node periodically reports their stats to Redis; this enables them to be aware of the entire cluster". | the node lease, rewritten every 10 s (§2) |
| Live state | an **authenticated control API** — `RoomService.ListRooms` / `ListParticipants` — not the data plane | the room view is read behind room auth |
| Debug | a **separate port**, never the signalling port (`debug_handler_port`) | never on 22/443 |

OSS LiveKit exposes live room state through the RoomService control API and does
**not** ship a global live map (that is a Cloud feature) — which matches this
doc's room-only scope.

---

## 4. Phased Roadmap

Each phase ships on its own.

### P0: show the edge region on the room view (info / TUI)
- `info` and the TUI show the region of the edge holding each node's tunnel.
  **The edge id is never sent to a client** (decided 2026-11-28, §5), and the
  **browser room page carries no relay identity either** — the region it used to
  append to the node list was dropped the same day (`webproto.Node`,
  `Home.tsx`), so a member cannot count our relays per region from the page. A
  web-app change still needs the app rebuilt and redeployed (`make web-build` →
  `app.tunn.sh`), a separate deploy from the relay.
- Display `NodeInfo.Streams` for the nodes the serving edge holds.
- No lease, protocol or hot-path change. Useful immediately, with the
  anycast-dependent inconsistency of Cut A.

### P1: make the count available for remote nodes (Cut B) and push it live
- Add the node's live `streams` to the lease (`leaseJSON`) so every edge shows
  a count for every node — the reversal, ≤10 s stale.
- Surface it in the **browser room page** over the existing room-scoped control
  WebSocket (`webproto.PathControl`, `TypeRoom` snapshots driven by
  `Mesh.Watch()`). The room view is exactly what that socket is authenticated
  for (`signIn` is a room device), so no new endpoint and no new identity.
- Note `refresh()` renews leases **without** the mesh publishing, so if a live
  push is wanted, the tick must explicitly wake the bus; otherwise the page's
  existing 10 s cadence is enough.

### Deferred
- Per-node byte rates (the counts are enough for a room view).
- Any fleet-wide / mesh-topology view — it has no consumer without an operator
  identity, which is out of scope.

### Removed: the room topology view (built and dropped 2026-11-28)
A TUI tab and a web route drew the room's edges (grouped by region) with the
nodes under each. It went away in the same change as the edge id: it made our
relay footprint legible, and with no per-peer splice counter it could only ever
draw a star — every node hanging off the edge holding it, with nothing between
edges. Revisit only with a real per-peer counter *and* an answer to the
identity question.

---

## 5. Decisions

| Question | Choice | Why not the alternative |
| --- | --- | --- |
| Scope | room view only | a fleet view needs a non-room identity we are not adding |
| Data source | the room-tagged node lease | a fleet-level record leaks room ids and has no consumer here |
| Count locality (P1) | put the live count in the lease (Cut B) | keeping counters at the holding edge makes the count depend on which edge served the request |
| Write cadence | inside the existing 10 s lease transaction | a separate ticker doubles round trips and can disagree with the leases |
| Live updates | existing room-scoped control WebSocket (`PathControl`) | SSE or a new endpoint is a second auth surface |
| Bytes | deferred | a room view needs session counts, not throughput |
| Relay identity | the admin views (`info`, TUI) show the **region** holding a node; no relay identity (region or edge id) reaches the browser | the edge id names our relay machine, and either on the page would let a member count how many relays run in a region |

---

## 6. What We Will NOT Do

- **No operator concept and no fleet-wide panel.** Room membership is the only
  scope; no `TUNN_OPERATOR_KEYS`, no cross-room view.
- **No pull-scraping edges.** The view is composed from the lease; no inbound
  control-plane listener, no fan-out RPC.
- **No counter work on the hot path.** Streams are already counted with an
  atomic increment; the lease is written on the background tick only.
- **No payload inspection.** Metadata only; the blind-relay invariant and
  `deps_test.go` stand.
- **No panel that bypasses room scoping.** Room admins see their room; no
  token, no public dashboard.
- **No fleet-health tooling** (metrics, time series, alerting) here.
- **No relay identity to clients.** The admin views (`info`, the TUI) show the
  region of the edge holding a node's tunnel; the browser carries no relay
  identity at all. The edge's own id (`hostname-<random>`) stays in the
  lease, the splice path and our logs. A client that could tell edges apart
  could count our relays per region.

---

## 7. Open Questions

1. **Count locality (P0 → P1):** ship Cut A first (local counts only, cheap and
   honest) and add Cut B, or go straight to the lease extension? Cut B reverses
   the holding-edge counters; `M-edge-network.md` §7.2 currently marks the old
   behaviour *Settled*.
2. **P1 surface:** the browser room page (reuse the existing control socket),
   or the admin TUI as well.
