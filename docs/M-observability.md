# M-observability — Global Topology Panel & Fleet Health

Status: **draft / unscheduled** (isolated architectural roadmap; no milestone number yet)

**In one line:** split "a global network observability panel" into the two
products it conflates — fleet health goes to Prometheus/Grafana (managed on
Fly), later and optional, and the missing product view, a live global
topology of edges, nodes, streams and splices, is built by extending the
presence heartbeat each edge already writes to the control-plane Redis.

```
   Edge fra ─┐                                   ┌─> ssh tunn.sh info / admin TUI   (P0)
   Edge sin ─┤  push, every leaseRefresh (10 s)  │
   Edge nrt ─┼──────────> Redis (single primary) ┼─> live topology: web page / tunn top (P1)
   Edge sjc ─┘    tunn:edge:<id>:stats  EX 30    │
                  tunn:edge:<id>:nodes  EX 30    └─  (separate) Prometheus/Grafana (P2)
                  tunn:node:<key>       EX 30
```

---

## 1. Why

The operator wants to see **全局网络通信情况** — the network's communication
as a whole: which edges are up, which nodes each holds, how many sessions are
live, which of them cross regions, how many bytes move. Today none of that is
visible in one place:

- `internal/server` has only `log.Printf`; there are no metrics.
- `internal/web` serves `/healthz`, which answers "is this process up" for the
  load balancer and nothing else.
- Each edge counts its own work in RAM — per-node `bytesIn` / `bytesOut` /
  `streams`, plus `Mesh.splicedOut` and `Mesh.held` (`internal/mesh/mesh.go`) —
  and those counters stay on that edge (advisory, M10-D8). `info` and the TUI
  show other edges' nodes from the presence view, but no counters from them.
- Seeing the fleet today means `fly logs` across four regions.

"Observability panel" covers two different things, with different data,
consumers and right answers:

| | **Fleet operational health** | **Product topology panel** |
| --- | --- | --- |
| Question | is the service healthy, is it getting worse, page someone? | what is the network doing *right now*? |
| Data | time series: error rates, latency histograms, capacity, deploy health, SLOs | a current snapshot: edges, nodes per edge, live streams, same- vs cross-region splices, bytes |
| History | essential (weeks; rates, percentiles) | none needed — now, plus a few seconds of rate |
| Consumer | the operator, dashboards, alert rules | the operator (whole fleet), a room admin (own room) |
| Right tool | Fly's managed Prometheus/Grafana (OTel optional) | the control plane we already run |
| Build here? | **no** — configure Fly's managed stack later (P2), never a hand-built UI or backend | **yes** — P0, P1 |

The first is a solved problem; hand-building it would mean a metrics backend
and a charting UI, both worse than off-the-shelf. The second is specific to
tunn.sh and nothing off the shelf knows our edges, rooms and splices.

### Why this is not just `/healthz`

`/healthz` is a per-process liveness probe for Fly's load balancer: it says one
edge accepts HTTP. It cannot say how many nodes that edge holds, whether its
Redis heartbeat is failing, whether its splices to `sjc` are timing out, or
anything about the other three edges — and it is reachable only through the
anycast IP, which picks *one* edge. It stays as-is; the topology panel reads
from where every edge already reports.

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
  "interval":  10,                         // seconds the deltas cover
  "nodes":     3,                          // Mesh.HeldNodes()
  "streams": {
    "local":       5,                      // caller and node both on this edge
    "spliced_in":  2,                      // callers on another edge, node here
    "spliced_out": {"8e020da7611e38": 4}   // callers here, node on <edge_id>
  },
  "bytes":   {"in": 18233, "out": 940211}, // optional; Fly edge metrics cover throughput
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
- **Byte deltas are optional.** Fleet-level throughput already comes free from
  Fly's `fly_edge_data_in` / `_out` (P2), so the `bytes` field is dropped from
  the first cut. Keep it only if per-node / per-room relay bytes are wanted —
  the one thing Fly's aggregate edge metrics cannot attribute. Deltas are
  swapped out (`Swap(0)`) at the tick; a failed write loses that interval,
  which is fine for a rate display.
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
already holds, so P0/P1 need no second source. Two things it deliberately does
*not* answer:
- **History / trends / SLOs** — a snapshot store has no past. That is P2's
  separate metrics pipeline, not Redis's job.
- **Per-connection drill-down** — the aggregate and the room-tagged lease name
  rooms and nodes, not individual streams. "Who is connected to what, right
  now" would be a *live control query* (LiveKit's `RoomService` shape), not a
  bigger Redis record; if the operator wants that, it is new scope in P1.

**Blind spot: Redis is a shared failure domain.** The panel reads the same
store the edges use, so an edge that cannot reach Redis (partition) expires and
looks exactly like a crashed edge — the panel cannot tell "edge down" from
"edge can't reach Redis", and it goes dark precisely when the control plane is
unhealthy. This is accepted for P0/P1 (the panel is soft state), but two cheap
properties keep it honest: an operator on an edge still sees at least that
edge's own record from RAM (the `local` provider, no Redis), and P2's per-node
metrics surface is an independent, non-Redis path to confirm a live-but-
partitioned edge. The panel must never be the tool you diagnose Redis with.

### Hot-path discipline

| Path | Allowed | Not allowed |
| --- | --- | --- |
| relay splice / `io.Copy` (per byte, per stream) | atomic `Add` on an existing or new counter | Redis, network, locks, logging, allocation per write |
| stream open / close | atomic `Add` / `Add(-1)` | Redis write per stream |
| background tick (`refresh`, every 10 s) | `Load` / `Swap` counters, one `SET EX` in the existing pipeline | a second ticker, a second transaction |
| snapshot read (UI request) | `SCAN` + `MGET` | per-node fan-out reads |

### Blind relay preserved

The record is **metadata only**: edge, region, room-free counts, byte counts,
reject reasons — and in P1 per-room counts and splice RTT. It never contains
payload, inner SSH metadata, or anything `deps_test.go` would object to: the
relay layer still only sees ciphertext, and the counters are lengths of
ciphertext it already copies.

### Scoping: who sees what

| Consumer | Sees | Gate |
| --- | --- | --- |
| **Operator** | the whole fleet: every edge, counts, links, rejects | an SSH public key on a server-side operator list, checked by the same `sessionKey` auth every command uses |
| **Room admin** | their own room only: its nodes, which edge/region each is on, live streams and bytes per node | the existing room membership (`Store.Lookup` → `Admin`), as `info` and the TUI do today |
| room member, non-admin | what `info` shows today, nothing more | unchanged |

The fleet record has no room ids, so a room admin's view cannot be built from
it. Room-scoped counters come from the **node lease**: `leaseJSON` is already
rewritten on every refresh, so adding the node's `streams` / byte counters to
it lets any edge show a room's live numbers for nodes other edges hold —
replacing M10-D8's "counters stay at the holding edge" with "counters are at
most 10 s stale". Leases are already room-tagged and read under room scoping.

There is no panel-specific bypass: no unauthenticated HTTP endpoint, no shared
token, no "observer" room. The operator list is the only new identity concept,
and it is still an SSH key.

---

## 3. Prior Art: How LiveKit Does It

Verified against `livekit/livekit` (`config-sample.yaml`,
`pkg/telemetry/prometheus/*.go`) and the distributed / multi-region docs.

| Concern | LiveKit | Maps to |
| --- | --- | --- |
| Time series | standard Prometheus scrape on a **dedicated port** (`prometheus.port: 6789`); `room_exclude_regex` keeps loadtest/healthcheck rooms out of `livekit_room_included_total`. No hand-built time-series store. | P2 — and on Fly the scrape + store + Grafana are managed for us |
| Metric naming & cardinality | `livekit_<subsystem>_<name>` — `livekit_room_total`, `livekit_room_duration_seconds`, `livekit_participant_total`, `livekit_track_published_total`, `livekit_track_subscribed_total`, `livekit_session_join_latency_ms`, `livekit_node_packet_total`. Collectors set only `ConstLabels{node_id, node_type}`: per-room state is one aggregate counter, **never** a per-room or per-participant label. Per-entity detail stays out of Prometheus. | P2 naming; no room/stream labels |
| Cluster state | **pushed**: "each node periodically reports their stats to Redis; this enables them to be aware of the entire cluster and make routing decisions based on availability and load". The stats feed a node selector (`sort_by: sysload\|cpuload\|rooms\|clients\|tracks\|bytespersec`, `algorithm: lowest\|twochoice`, `sysload_limit`). | the same shape as `tunn:edge:<id>:stats` (§2) |
| Live topology | an **authenticated control API** — `RoomService.ListRooms` / `ListParticipants` — not the data plane, not metrics | P1 reads a snapshot behind SSH-key auth |
| Debug | a **separate port**, never the signalling port: `debug_handler_port` serves `/debug/pprof`, `/debug/goroutine`, `/debug/rooms` | never on 22/443 |
| Draining | on SIGTERM/SIGINT/SIGQUIT: serve active rooms, accept new joiners to active rooms, reject new rooms — a deployment requirement | landed (M-edge-network Phase 4) |

**The honest contrast:** OSS LiveKit ships `/metrics` + Grafana + the
RoomService API. It does **not** ship a first-class global live map — that is
a LiveKit Cloud product feature. So P1 is genuine product work, not a port of
the OSS prior art; what we take from it is the shape (push stats to Redis,
read topology through an authenticated API, keep Prometheus aggregate).

One difference: LiveKit's edges are individually addressable, so a self-hosted
scrape works. Ours sit behind one anycast IP and are reachable individually
only on 6PN — but on Fly that does not matter: Fly's managed Prometheus
scrapes each Machine's `[metrics]` port from inside, and the built-in
`fly_edge_*` / `fly_instance_*` series need no endpoint at all. The topology
panel still never scrapes; the P2 metrics pipeline is platform-side only (Fly
collects the built-ins, and scrapes a Machine's `[metrics]` port if one is ever
added).

### Best-practice checklist

- **Golden signals / RED per subsystem** (SSH accept, web control, splice,
  Redis: rate, errors, duration) and **USE for resources** (CPU, memory, fds,
  goroutines, inter-edge pool: utilization, saturation, errors).
- **Separate the metrics pipeline from the live topology.** Prometheus answers
  "is it getting worse"; the snapshot answers "what is happening now".
- **Bounded cardinality.** The only custom per-instance label is `edge_id`
  (Fly adds `region` / `host` / `instance` itself) plus reason enums —
  aggregate everything else; never label by room, node, key or stream.
- **Observability off the data path.** Metrics/debug on their own port or
  interface (6PN), never the SSH/443 listeners.
- **SLOs and alerts first; dashboards only for panels that answer a question**
  someone actually asks.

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
- Room admin: per-node edge/region and live counters via the lease (also
  closes M-edge-network Phase 4's "surface `region` / `edge_id` in
  `NodeInfo`").
- Answers: how many edges, how many nodes each, how many live streams, how
  many cross regions.

### P1: live global topology view
- Render the snapshot as a read-only graph: edges (grouped by region), nodes on
  each, rooms, splice links weighted by stream count (bytes come from Fly's
  edge metrics, not the snapshot).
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
  `signIn` is a room device and `RoomView` is that room's nodes. A
  **fleet-wide operator** view does not fit that identity model — it needs the
  operator key (open question 1) on its own authenticated channel/message
  type, never a public endpoint.
- Optional additions to the record: per-peer splice dial RTT (the inter-edge
  pool already times dials), per-room stream counts for the operator view.
- No history, no alerting. A short in-memory window for sparklines at most.

### P2: fleet health — use Fly's built-ins first (no code)

Fleet health for the first cut is **entirely Fly's managed stack**; we build
nothing (verified, `fly.io/docs/monitoring/metrics/`):

- **Managed Prometheus + Grafana, free.** Fly stores a managed
  VictoriaMetrics-backed Prometheus (`https://api.fly.io/prometheus/<org>/`,
  ~15 d retention) and ships Grafana with dashboards at `fly-metrics.net`.
  Every Machine already publishes `fly_edge_*` (`data_in` / `data_out` bytes,
  `tcp_connects` / `disconnects`, `tls_handshake_*`, `http_response_time`, by
  `region` / `host`), `fly_app_*`, `fly_instance_*` (CPU / memory / load / disk
  / net / fd) and `fly_instance_exit_oom`. Resource/USE and per-edge network
  throughput are already there — **configure and read them, re-instrument
  nothing.**
- **Alerting is the one thing Fly does not provide** — there is no built-in
  alerting, so run Grafana alerts against the Fly Prometheus endpoint (or
  federate into our own Prometheus + Alertmanager). Logs are already handled:
  stdout → Vector → NATS, `fly logs` / Logs API / 7-day Grafana log search.
- **No custom metrics endpoint in the first cut.** App-level RED (connects by
  kind, rejects by reason, splice dial latency, Redis latency/errors, drain
  duration) is deferred: add it only when a question Fly's built-ins cannot
  answer actually appears. When it does, it is a plain Prometheus text endpoint
  that Fly scrapes via `[metrics] port = …` — **never an OTel SDK or collector**
  — no-op by default so the single-binary / non-Fly path is unaffected.
- When that endpoint arrives, respect Fly's limits: a 16 MB scrape-response
  cap; high-cardinality custom metrics may be dropped; Fly auto-adds `app` /
  `region` / `host` / `instance` and **overwrites same-named custom labels**, so
  name ours `edge_id`, never `region`. Names would be `tunn_<subsystem>_<name>`,
  the only per-instance label `edge_id` (cf. LiveKit's
  `ConstLabels{node_id, node_type}`); per-room / per-stream detail stays in the
  topology snapshot.

**Corollary:** `fly_edge_data_in` / `_out` already give each edge's byte
throughput, so P0's `stats` record drops its own byte counters (kept optional)
and focuses on what Fly cannot see — live streams, splices, node counts.

---

## 5. Decisions

| Question | Choice | Why not the alternative |
| --- | --- | --- |
| Aggregation direction | edges push to Redis | pull needs an inbound path to a specific edge; anycast can't address one, and there is no control-plane listener |
| Aggregation store | existing control-plane Redis | a new store or aggregator process adds a stateful component for soft data that already fits the lease model |
| Write cadence | inside the existing 10 s lease transaction | a separate ticker doubles round trips and can disagree with the leases about which edges are alive |
| Crash handling | TTL expiry (30 s), same as leases | explicit deregistration can't run when an edge dies |
| Byte counters | per-interval deltas | cumulative counters need per-boot epochs to diff across restarts; the panel only needs rates |
| Room-scoped counters | in the node lease | room ids in the fleet record would leak cross-room data to anyone reading it |
| Live updates | in-process event bus (fed by Redis pub/sub) + the control WebSocket for the room view; a separate operator channel for the fleet view | SSE or a new public endpoint is a second auth surface |
| Fleet health | Fly's built-in metrics + managed Grafana, first; custom `tunn_*` endpoint deferred | a hand-built time-series backend and UI, or an OTel SDK with no consumer |
| Metric labels | `edge_id`, `region`, reason enums only | per-room/stream labels explode cardinality and leak room data into the metrics pipeline |

---

## 6. What We Will NOT Do

- **No pull-scraping edges *for the panel*.** The topology panel reads the
  Redis snapshot and never scrapes a specific edge; no inbound control-plane
  listener, no fan-out RPC. (P2 is separate: Fly's managed Prometheus scrapes
  the app's `[metrics]` port on its own, never 22/443.)
- **No metrics call on the hot path.** The splice path does atomic increments
  only; nothing per byte or per stream touches Redis, the network, or an
  exporter.
- **No mandatory Prometheus / OTel / Redis for the single-binary path.**
  Metrics are a no-op by default; the topology view degrades to this edge.
- **No custom metrics endpoint in the first cut.** Fleet health is Fly's
  built-in metrics read through managed Grafana; a `tunn_*` Prometheus endpoint
  is added only if a question Fly cannot answer actually appears.
- **No OTel SDK / collector / tracing.** If a custom endpoint is ever added it
  is plain Prometheus text; OTel is a future option, not a dependency.
- **No payload inspection.** Metadata only; the blind-relay invariant and
  `deps_test.go` stand.
- **No panel that bypasses key scoping.** Operator access is an SSH key;
  room admins see their room; no token, no public dashboard.
- **No hand-built metrics backend or charting UI**, and no history or alerting
  in the topology panel.
- **No observability on the data-path listeners.** Metrics and debug never
  share the SSH/443 ports.
- **No high-cardinality labels** (room, node, key, stream) in metrics.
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
