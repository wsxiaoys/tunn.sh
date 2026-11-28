# M-observability — Live Topology for Rooms & the Global Mesh

Status: **draft / unscheduled** (isolated architectural roadmap; no milestone number yet)

**In one line:** build the missing live view of the room and the global mesh
— which edges are up, which nodes each holds, how many streams are live and
which of them cross regions — by extending the presence heartbeat every edge
already pushes to the control-plane Redis. It is a read model over state the
control plane already keeps; nothing new is stored.

```
   Edge fra ─┐                                   ┌─> ssh tunn.sh info / admin TUI   (P0)
   Edge sin ─┤  push, every leaseRefresh (10 s)  │
   Edge nrt ─┼──────────> Redis (single primary) ┼─> live topology: web page / tunn top (P1)
   Edge sjc ─┘    tunn:edge:<id>:stats  EX 30    │
                  tunn:edge:<id>:nodes  EX 30    └── room view (own room, via the lease)
                  tunn:node:<key>       EX 30
```

Fleet health — time series, SLOs, alerting — is deliberately **out of scope**
here. It is a different product with different data (weeks of rates and
percentiles) and belongs to a separate metrics pipeline, not this panel.

---

## 1. Why

The operator wants to see **全局网络通信情况** — the mesh's communication as a
whole: which edges are up, which nodes each holds, how many sessions are
live, which of them cross regions. Today none of that is visible in one
place:

- `internal/web` serves `/healthz`, which answers "is this process up" for the
  load balancer and nothing else. It is reachable only through the anycast IP,
  which picks *one* edge.
- Each edge counts its own work in RAM — per-node `bytesIn` / `bytesOut` /
  `streams`, plus `Mesh.splicedOut` and `Mesh.held` (`internal/mesh/mesh.go`) —
  and those counters stay on that edge (advisory, M10-D8). `info` and the TUI
  show other edges' nodes from the presence view, but no counters from them.
- `internal/server` confirms activity only through `log.Printf`.
- Seeing the fleet today means `fly logs` across four regions.

The two views to build:

| | **Room view** | **Global mesh view** |
| --- | --- | --- |
| Question | what is *my* room doing right now? | what is the whole mesh doing right now? |
| Shows | my room's nodes, which edge/region each is on, live streams per node | every edge, nodes per edge, live streams, same- vs cross-region splices, rejects |
| Consumer | a room admin | the operator (whole fleet) |
| Scope gate | existing room membership (`Admin`) | a new operator identity (open question 1) |

### Why this is not just `/healthz`

`/healthz` says one edge accepts HTTP. It cannot say how many nodes that edge
holds, whether its Redis heartbeat is failing, whether its splices to `sjc` are
timing out, or anything about the other three edges. It stays as-is; the
topology view reads from where every edge already reports.

---

## 2. Architecture: Push Aggregates Into the Control Plane

### Data gravity

- **Edges are stateless and only dial out.** An edge's connections are
  outbound (to Redis, to peers over 6PN for splices) or inbound from callers
  and nodes via anycast. There is no control-plane path *into* an edge, and
  anycast cannot address a specific one. So aggregation is **push**: each edge
  reports; nothing scrapes edges.
- **The aggregation point already exists.** Every edge already refreshes
  `tunn:edge:<id>`, `tunn:edge:<id>:nodes` and its `tunn:node:<key>` leases in
  one `TxPipelined` transaction every `leaseRefresh` (10 s, `EX 30`;
  `redisDirectory.refresh` in `internal/mesh/redis.go`). The stats record is
  one more key in that same transaction.
- **Redis is the single primary in `nrt`, no read replicas** (M-edge-network
  §3). The stats are soft state with the same lifetime as the leases.

### The stats record

```
tunn:edge:<id>:stats   JSON, EX 30, written in refresh()'s TxPipelined

{
  "edge_id":   "8572626f430578",
  "region":    "fra",                      // FLY_REGION; "" off Fly
  "build":     "<sha>",
  "at":        "2026-11-28T10:00:00Z",
  "interval":  10,                         // seconds the record covers
  "nodes":     3,                          // Mesh.HeldNodes()
  "streams": {
    "local":       5,                      // caller and node both on this edge
    "spliced_in":  2,                      // callers on another edge, node here
    "spliced_out": {"8e020da7611e38": 4}   // callers here, node on <edge_id>
  },
  "rejects": {"auth": 1, "offline": 0, "unavailable": 0, "splice": 0}
}
```

- **Same- vs cross-region** falls out of `spliced_out` keyed by the peer edge
  id: the reader joins it against each peer's `region`. `spliced_out` per peer
  is also the edge list of the topology graph.
- **New counters needed:** `LiveStreams.Local` today folds callers-here and
  splices-in together, so the holding edge gains a `splicedIn` counter;
  `splicedOut` gains a per-peer breakdown; reject reasons gain counters at the
  points that already return `ErrOffline` / `ErrUnavailable` / auth failures.
  All are `atomic.Int64` alongside the existing ones.
- **Byte counters are deferred.** The topology needs counts, not throughput, so
  the first cut carries no bytes. Add per-interval deltas (swapped out with
  `Swap(0)` at the tick) only if room-level relay bytes are wanted later.
- **Cost:** one `SET … EX 30` per edge per 10 s, inside an existing
  transaction — no extra round trip; ~8.6k commands/day per edge.

### Reading: the global snapshot

```
            reader (any edge, on request or on its own tick)
                 │  SCAN tunn:edge:*:stats   (≤ tens of keys)
                 │  MGET …                   (one round trip)
                 ▼
   snapshot = { edges: [stats…],  nodes: from tunn:edge:<id>:nodes,
                links: spliced_out[peer] joined on region }
```

- **Eventually consistent, crash-tolerant.** A snapshot is at most one
  `leaseRefresh` stale. An edge that dies stops refreshing; its stats, node set
  and leases expire together after 30 s. No new consistency machinery, no
  cleanup path, nothing to reconcile.
- **Edges hold no global state.** The snapshot is computed on read and
  discarded; there is no aggregator process.
- The read is a handful of commands per view refresh, not per stream.

**Redis is the single input for the panel — and this is its boundary.** The
panel is "now, aggregate, metadata", which is exactly what the control plane
already holds, so no second source is needed. Two things it deliberately does
*not* answer:

- **History / trends** — a snapshot store has no past. That is a metrics
  pipeline's job, out of scope here.
- **Per-connection drill-down** — the aggregate and the room-tagged lease name
  rooms and nodes, not individual streams. "Who is connected to what, right
  now" would be a *live control query* (LiveKit's `RoomService` shape), not a
  bigger Redis record; if the operator wants that, it is new scope.

**Blind spot: Redis is a shared failure domain.** The panel reads the same
store the edges use, so an edge that cannot reach Redis (partition) expires and
looks exactly like a crashed edge — the panel cannot tell "edge down" from
"edge can't reach Redis", and it goes dark precisely when the control plane is
unhealthy. This is accepted (the panel is soft state): an operator on an edge
still sees at least that edge's own record from RAM (the `local` provider, no
Redis). The panel must never be the tool you diagnose Redis with.

### Hot-path discipline

| Path | Allowed | Not allowed |
| --- | --- | --- |
| relay splice / `io.Copy` (per byte, per stream) | atomic `Add` on an existing or new counter | Redis, network, locks, logging, allocation per write |
| stream open / close | atomic `Add` / `Add(-1)` | Redis write per stream |
| background tick (`refresh`, every 10 s) | `Load` / `Swap` counters, one `SET EX` in the existing pipeline | a second ticker, a second transaction |
| snapshot read (UI request) | `SCAN` + `MGET` | per-node fan-out reads |

### Blind relay preserved

The record is **metadata only**: edge, region, room-free counts, reject reasons
— and in P1 per-room counts and splice RTT. It never contains payload, inner
SSH metadata, or anything `deps_test.go` would object to: the relay layer still
only sees ciphertext, and the counters are lengths of ciphertext it already
copies.

### Scoping: who sees what

| Consumer | Sees | Gate |
| --- | --- | --- |
| **Operator** | the whole mesh: every edge, counts, links, rejects | an SSH public key on a server-side operator list, checked by the same `sessionKey` auth every command uses |
| **Room admin** | their own room only: its nodes, which edge/region each is on, live streams per node | the existing room membership (`Store.Lookup` → `Admin`), as `info` and the TUI do today |
| room member, non-admin | what `info` shows today, nothing more | unchanged |

The fleet record has no room ids, so a room admin's view cannot be built from
it. Room-scoped counters come from the **node lease**: `leaseJSON` is already
rewritten on every refresh, so adding the node's live `streams` to it lets any
edge show a room's live numbers for nodes other edges hold — replacing
M10-D8's "counters stay at the holding edge" with "counters are at most 10 s
stale". Leases are already room-tagged and read under room scoping.

There is no panel-specific bypass: no unauthenticated HTTP endpoint, no shared
token, no "observer" room. The operator list is the only new identity concept,
and it is still an SSH key.

---

## 3. Prior Art: How LiveKit Does It

Verified against `livekit/livekit` (`config-sample.yaml`) and the distributed /
multi-region docs.

| Concern | LiveKit | Maps to |
| --- | --- | --- |
| Cluster state | **pushed**: "each node periodically reports their stats to Redis; this enables them to be aware of the entire cluster and make routing decisions based on availability and load". The stats feed a node selector (`sort_by: sysload\|cpuload\|rooms\|clients\|tracks\|bytespersec`, `algorithm: lowest\|twochoice`, `sysload_limit`). | the same shape as `tunn:edge:<id>:stats` (§2) |
| Live topology | an **authenticated control API** — `RoomService.ListRooms` / `ListParticipants` — not the data plane | P0/P1 read a snapshot behind SSH-key auth |
| Debug | a **separate port**, never the signalling port: `debug_handler_port` serves `/debug/pprof`, `/debug/goroutine`, `/debug/rooms` | never on 22/443 |
| Draining | on SIGTERM/SIGINT/SIGQUIT: serve active rooms, accept new joiners to active rooms, reject new rooms — a deployment requirement | landed (M-edge-network Phase 4) |

**The honest contrast:** OSS LiveKit exposes live room state through the
RoomService control API, but it does **not** ship a first-class global live map
— that is a LiveKit Cloud product feature. So the global mesh view here is
genuine product work, not a port of the OSS prior art; what we take from it is
the shape: push stats to Redis, read topology through an authenticated API.

---

## 4. Phased Roadmap

Each phase ships on its own and is useful without the next.

### P0: stats in the heartbeat, shown in `info` / the TUI
- Add `splicedIn`, per-peer `splicedOut`, reject counters, and the
  `tunn:edge:<id>:stats` write inside `redisDirectory.refresh`.
- Add `Mesh.FleetSnapshot()` (`SCAN` + `MGET`); the `local` provider returns
  this edge's own record from RAM, so the single-binary path gets a one-edge
  view with no Redis.
- Operator: a network section in `ssh tunn.sh info` and the admin TUI — edges
  by region, nodes held, live streams (local / spliced in / out), rejects.
- Room admin: per-node edge/region and live streams via the lease (also
  closes M-edge-network Phase 4's "surface `region` / `edge_id` in
  `NodeInfo`").
- Answers: how many edges, how many nodes each, how many live streams, how
  many cross regions.

### P1: live global topology view
- Render the snapshot as a read-only graph: edges (grouped by region), nodes on
  each, rooms, splice links weighted by stream count.
- Drive refresh from the **in-process** event bus: `Mesh.Watch()`
  (`internal/mesh/events.go`) wakes UIs on `node.online` / `node.offline` /
  `room.changed`, which reach the edge over Redis pub/sub on `tunn:events`
  (`redisBus`). It is the local seam, not Redis itself, but Redis is what
  feeds it — the same Redis as the stats keys. Note `refresh()` renews leases
  **without** publishing, so the stats tick must call the mesh's `publish()`
  explicitly to wake the panel every 10 s; node moves stay instant.
- Surface: either `tunn top` (a TUI over `ssh tunn.sh`) or a web page. The
  web page reuses the existing control WebSocket (`webproto.PathControl`)
  only for the **room-scoped** view that socket is already authenticated for:
  `signIn` is a room device and `RoomView` is that room's nodes. The
  **fleet-wide operator** view does not fit that identity model — it needs the
  operator key (open question 1) on its own authenticated channel/message
  type, never a public endpoint.
- Optional additions to the record: per-peer splice dial RTT (the inter-edge
  pool already times dials), per-room stream counts for the operator view.
- No history, no alerting. A short in-memory window for sparklines at most.

---

## 5. Decisions

| Question | Choice | Why not the alternative |
| --- | --- | --- |
| Aggregation direction | edges push to Redis | pull needs an inbound path to a specific edge; anycast can't address one, and there is no control-plane listener |
| Aggregation store | existing control-plane Redis | a new store or aggregator process adds a stateful component for soft data that already fits the lease model |
| Write cadence | inside the existing 10 s lease transaction | a separate ticker doubles round trips and can disagree with the leases about which edges are alive |
| Crash handling | TTL expiry (30 s), same as leases | explicit deregistration can't run when an edge dies |
| Byte counters | deferred | the topology needs counts, not throughput; add per-interval deltas only if room-level bytes are wanted |
| Room-scoped counters | in the node lease | room ids in the fleet record would leak cross-room data to anyone reading it |
| Live updates | in-process event bus (fed by Redis pub/sub) + the control WebSocket for the room view; a separate operator channel for the mesh view | SSE or a new public endpoint is a second auth surface |
| Fleet health | out of scope | a different product (time series, SLOs, alerting) with a separate pipeline |

---

## 6. What We Will NOT Do

- **No pull-scraping edges.** The panel reads the Redis snapshot and never
  scrapes a specific edge; no inbound control-plane listener, no fan-out RPC.
- **No metrics call on the hot path.** The splice path does atomic increments
  only; nothing per byte or per stream touches Redis or the network.
- **No mandatory Redis for the single-binary path.** The room/mesh view
  degrades to this edge's own record from RAM.
- **No payload inspection.** Metadata only; the blind-relay invariant and
  `deps_test.go` stand.
- **No panel that bypasses key scoping.** Operator access is an SSH key;
  room admins see their room; no token, no public dashboard.
- **No fleet-health tooling** (metrics, time series, dashboards, alerting) in
  this panel — that is a separate product.
- **No observability on the data-path listeners.** Debug never shares the
  SSH/443 ports.
- **No new consistency machinery.** The snapshot is eventually consistent by
  design; no aggregator, no reconciliation.

---

## 7. Open Questions

1. **Operator list source:** an env/secret (`TUNN_OPERATOR_KEYS`) in
   `.prod/fly.toml`, or a Redis set. Env is simpler and survives a Redis
   outage; a deploy wipes machine-level env, so it must be fleet-wide
   `[env]` or a secret.
2. **P1 surface:** `tunn top` over SSH first (no web work, works on a phone
   terminal), or the web page first (a graph reads better than a table).
3. **Reject taxonomy:** which reasons are worth a counter on day one beyond
   auth / offline / unavailable / splice failure.
