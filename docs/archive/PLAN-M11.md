# PLAN — tunn.sh (M11: inter-edge splicing + the edge room cache)

> **Status: draft / planning.** M11 is **Phase 3** of
> [`M-edge-network.md`](M-edge-network.md) — the inter-edge data plane — plus
> **M9.2b**, the per-edge RAM cache of the room store that
> [`PLAN-M9.md`](PLAN-M9.md) deferred. After M10 the control plane is shared
> (store, node directory, event bus and pairing on one Redis behind
> `TUNN_REDIS_URL`), but a caller on one edge still cannot reach a node held
> by another. M11 closes that gap and puts the relay on a second machine. It
> is not multi-region and it is not graceful drain; both stay Phase 4.

**M11 in one line:** a caller on Edge A reaches a node held by Edge B through
a blind, pooled yamux splice over the private network — and every edge serves
room reads from a revisioned RAM cache, so that splice does not pay a Redis
round trip per lookup.

```
   caller ──ssh -J / wss──▶ Edge A                      Edge B ◀──yamux── node
                              │  Resolve: cache (rev-checked)  │
                              │  lease: tunn:node:<key> → B    │
                              └══ :7443 yamux over 6PN ═══════▶┘
                                 open {room, target, kind, caller}
                                 ◀── ok | offline | unsupported | denied | unavailable
                                 then raw ciphertext both ways (blind)

   Redis (one primary): tunn:room:<id> {…, rev} · tunn:rooms {id → rev}
                        tunn:node:<key> lease · tunn:events room.changed{room, rev}
```

---

## 1. Why these two belong together

**The splice is what makes the cache load-bearing.** Today every `Lookup` and
`Room` on the Redis store is a network read (M9.2 shipped it uncached). With
one machine next to its Redis that is ~1 ms and irrelevant. The splice
changes the geometry: once there is a second edge, the edge that terminates
the caller is chosen by Fly's anycast, not by where the room's node is, and
in Phase 4 it can be an ocean away from the one Redis primary. Count the
reads on one `ssh -J` today (`server.handleDirectTCPIP`): a `Lookup` for the
device check, a `Lookup` inside `Mesh.Resolve` — each `GET tunn:key:` then
`GET tunn:room:` — so four sequential round trips before the splice even reads
the lease. At a cross-region RTT of ~150 ms that is over half a second per
connection, and the browser path (`web.signIn` + `Resolve`) is the same. The
cache turns that into one revalidating `HGET`, plus one lease `GET` on a
remote splice (§5.3). It is irrelevant with
one edge and decisive with several — so it lands in the milestone that
creates the several.

**They share one mechanism.** The cache is invalidated by the `room.changed`
event M10 already publishes on `tunn:events`. PLAN-M10 §2.1 specifies that
event as `{room, rev}` with `rev` "from M9.2b"; today the payload has no
`rev` (`internal/mesh/redis.go` `meshEvent` says as much) and
`store.Room` has only `ID`, `Created`, `Members`. M9.2b introduces the
revision; the cache consumes it; the splice's far edge reconciles a live
spliced session off the same event. So the order is fixed: **revision →
cache → splice** (§6).

### 1.1 Why splice, not pin or redirect

Carried from `M-edge-network.md` §2, checked against the code:

- **SSH has no redirect.** `ssh -J` completes the outer SSH handshake with
  whichever edge the anycast flow landed on, then asks *that* server for a
  `direct-tcpip` channel (`handleDirectTCPIP`). There is no `307`/`fly-replay`
  to send it elsewhere, and a TCP connection cannot migrate between hosts.
- **Room pinning needs the room before auth.** On `:22` there is no SNI or
  Host before the SSH handshake; the edge has to authenticate the caller to
  learn the room. Pinning would also hairpin a caller and node that are both
  near each other through the room's "home" region, and couple failover to a
  room → region map.
- **The node's tunnel is pinned too.** A node's `tunn.sh` subsystem channel
  carries a yamux session (`Mesh.Serve`) to the edge that accepted it. The
  node chooses nothing; the anycast chose for it.

So the edge that holds the caller must carry the stream to the edge that
holds the node. That is the splice.

### 1.2 What is stale or unverified in the roadmap

Called out here rather than copied forward:

- **"Lua scripts make `byKey` + room write + `PUBLISH` one atomic op"** (§3,
  option A). The shipped store uses `WATCH`/`MULTI`/`EXEC`, not Lua, and the
  mesh publishes `room.changed` *after* the store commits, in a separate
  round trip (`Mesh.changed` → `redisBus.roomChanged`). An edge that crashes
  between the two leaves a committed change that no other edge hears about
  until it next resubscribes. M11-D11 closes this.
- **"Edge A evicts the stale directory entry"** on `ErrOffline` (§4 step 5).
  Edge A does not own the lease; deleting it could delete a newer
  registration's lease. Leases heal by themselves (the holder's
  epoch-checked delete, or TTL). M11-D7.
- **"Reconnect resync clears the local room cache"** (§3). With a revision
  there is nothing to clear; the edge compares revisions and refetches only
  what changed (M10-D11 already says this).
- **"Revocation mid-session" for `ssh -J`** (§5 Phase 3 test). On one edge
  today, revoking a *caller's* key does not end its live `ssh -J` session:
  `Mesh.AttachSSH` says so, and the node's `innerServer.setKeys` closes only
  web terminals of dropped keys, not inner SSH connections. What does end a
  live `ssh -J` session is revoking or closing the *target* (the node's tunnel
  is kicked). The gate tests that; M11 keeps parity (M11-D15). **Since
  M11-D30** the granting edge closes a revoked caller's live session too.
- **"The relay never sees plaintext" is enforced by `deps_test.go`.** True
  for the browser path only: `TestServerHasNoNoise` keeps Noise out of
  `cmd/tunn.sh`. For `ssh -J` the blindness is structural — the inner SSH
  keys exist only at the caller and the node. The splice keeps both
  properties without new machinery; the e2e checks it on the wire (§4).
- **Latency claims** ("nearest PoP", "~10–20 ms handshakes") are not this
  milestone's driver and are not verified: the anycast PoP is route-chosen,
  not nearest. M11's payoff is **a second machine** — a deploy or a machine
  loss no longer takes every node and caller down at once.
- **Pairing provider `memory`** (§6 table): the code names it `local`.

---

## 2. The seam and the data path

### 2.1 What exists

- `Mesh.Resolve(callerKey, host) (*Node, error)` authorizes against the store
  (`Allowed`) and returns the **local** node or `ErrOffline`.
- `Mesh.Relay(n, kind, caller, closeWrite)` opens a yamux stream on the
  node's session, writes `proto.WriteStreamHeader(kind)`, and copies both
  ways with half-close (`closeWrite` for SSH channels; none for the browser
  WebSocket).
- `redisDirectory` already writes `tunn:node:<key>` → `{edge_id, edge_addr,
  epoch, kinds}` and `tunn:edge:<id>` → `edge_addr`, and has an (unused
  outside tests) `lease(key)` read. `edge_addr` is a placeholder — the
  hostname (`server.edgeIdentity`) — "until Phase 3".

### 2.2 What M11 adds

1. **Inter-edge listener** (`:7443`) bound to the edge's private address only,
   never in the public services. It has no app-layer authentication (M11-D2):
   each accepted TCP connection starts with a one-line hello
   `{version, edge}` — the protocol version, so a mixed-version roll fails
   cleanly, and the sender's edge id for logs; neither authenticates
   anything. An unknown version closes the connection. Then it is a yamux
   server session: every stream it accepts is one splice, authorized by B's
   re-check (M11-D9).
2. **Pooled dialer.** One yamux client session per peer edge, dialed lazily
   on the first splice to that edge, reused for every later one, redialed on
   failure with a short backoff. No per-stream TCP or handshake.
3. **Target, open, relay.** `Resolve` returns a target that is either the
   local `*Node` or a remote lease. A new open step turns it into a confirmed
   stream before the caller's channel is accepted:
   - local: today's path (open yamux stream, write the stream header);
   - remote: open a stream on the peer session, write
     `{room, target, kind, caller}`; Edge B checks the node is held locally,
     in that room, serves `kind`, and is still `Allowed` for `caller` in B's
     store (M11-D9); B opens the node stream, writes the stream header, and
     answers one line `ok` or `offline` / `unsupported` / `denied`, or
     `unavailable` when B cannot read its store (M11-D29).
   Only on `ok` does Edge A `nc.Accept()` the `direct-tcpip` channel or send
   the browser `ready` — so every failure maps onto the reject codes callers
   already get (`ConnectionFailed`/`Prohibited`, `CodeOffline`/
   `CodeOutdated`/`CodeDenied`). The browser path's `Serves(StreamWeb)` check
   reads the lease's `kinds`.
4. **Splice.** Edge A copies caller ↔ inter-edge stream with `Relay`'s
   existing semantics; Edge B copies inter-edge stream ↔ node stream. Neither
   parses a byte after the header line.

### 2.3 Invariants

- **Blind.** After the open header, both edges move opaque bytes: an inner
  SSH connection (keys only at caller and node) or a Noise session (the
  server links no Noise; `deps_test.go`). The inter-edge hop adds no
  decryption point because there is nothing to decrypt. The hop itself is
  not separately encrypted by tunn.sh — 6PN is WireGuard (M11-D1/D3).
- **Half-close.** yamux `Close` is a FIN. A caller's EOF (`ssh … cat <file`)
  propagates A → B → node as a write-close and the node's output still
  drains back; the node's EOF propagates the other way and `Relay`'s
  `closeWrite` + 5 s drain behaves as on one edge.
- **Backpressure.** Each hop is an `io.Copy` that blocks on a full yamux
  window, so a slow reader stalls the writer end to end; no hop buffers
  unboundedly. All splices to one peer share one TCP connection, so a bulk
  stream can delay its siblings — the same tradeoff as all of a node's
  streams sharing its one tunnel today. The yamux stream window bounds
  per-stream throughput at window/RTT (256 KB default ≈ 1.7 MB/s at 150 ms);
  the inter-edge session sets a 4 MB window as a constant (M11-D20).
- **Keepalive.** The inter-edge session enables yamux keepalive (as
  `Mesh.Serve` does at 20 s) so a dead peer is detected and its pooled
  session discarded; live splices on it end, the next splice redials.
- **Revocation of a live spliced session.** Every kick already lives where
  the session's end lives, and `room.changed` reaches both edges:
  - *target node revoked / no longer a node / room closed* → the holding edge
    B kicks the node's tunnel (`reconcileRoom`, or locally if B made the
    change) → the node stream dies → B closes its splice → A's copy ends and
    A closes the caller;
  - *caller browser revoked* → A closes the WebSocket (`AttachDevice` kill via
    `kickRevokedDevices`), and B pushes `AuthorizedKeys` so the node closes
    that Noise session too (`setKeys`);
  - *caller `ssh -J` key revoked* → unchanged from one edge: not dropped
    (§1.2, M11-D15). **Superseded by M11-D30:** A, the edge that granted the
    session, closes it.
  A torn-down splice must close both of its halves rather than wait on the
  other side's FIN. **Settled in M11.4:** hashicorp/yamux v0.1.2 needs one
  thing beyond `Close`. `Close` is only a FIN: it fails a blocked `Write`,
  but a `Read` blocked on the same stream keeps waiting for the far side's
  FIN, and there is no stream reset (the only RST is `StreamCloseTimeout`,
  5 min). So a relay tears down with `abort` = `Close` (the FIN tells the
  far side) plus a read deadline in the past (returns its own blocked
  `Read` at once) — on the caller's edge once the node's side has ended and
  the caller had `relayDrain` (5 s) to finish, at once when a caller with no
  half-close (a WebSocket) goes away, and on the holding edge the same way
  with the inter-edge stream as its caller (`internal/mesh/splice.go`;
  pinned by `TestAbortUnblocksYamuxRead`, and `TestSpliceTeardown` fails
  without it). **The caller-visible bound** has no splice timer in it: the
  node's end reaches the caller as EOF through two FINs, so it is the
  revocation's own path — the `room.changed` delivery when the change was
  made on another edge, plus the kick (the node exits on the error message;
  the holder closes its tunnel after 200 ms regardless). `relayDrain`
  bounds only resource cleanup after the caller has its EOF. Measured on
  one host by `TestSpliceRevocation`: 2–240 ms from the admin's key press
  to the end of the live `ssh -J` and browser sessions; the gate asserts
  5 s.
- **Counters stay with the holder.** Bytes and stream counts accrue on the
  node's `Node` at Edge B, as presence does (M10-D8). Edge A counts nothing
  for a node it does not hold.

---

## 3. Decisions

Every row is decided; nothing in this plan is pending. `Settled` = decided by
the user in review; `Decided` = this plan's decision, with the call delegated
by the user (2026-11-27).

| # | Status | Decision | Rationale |
| --- | --- | --- | --- |
| M11-D1 | **Settled** (2026-11-27; revised: secret dropped) | **Inter-edge trust = Fly 6PN network isolation alone; edges trust each other.** No shared secret, no mTLS, no CA, no per-edge identity. Answers `M-edge-network.md` §7 Q3. | The inter-edge hop is not where user-data confidentiality comes from: the caller ↔ node stream is end-to-end encrypted and the edge is blind. Nor is a secret what authorizes a splice — authorization lives in the room, `Allowed(caller, target)`, which B re-checks per splice (M11-D9). Accepted consequence, stated once: 6PN is **org-scoped, not app-scoped**, so any machine in the org can reach `:7443`, open splice requests, probe or DoS it; a splice still fails B's re-check unless it names a room member with a grant to that node, and even then it only reaches the node's inner SSH server / Noise responder, which demands that member's private key. |
| M11-D2 | Settled (follows D1) | **The inter-edge listener has no app-layer authentication, by design.** B's `Allowed` re-check (M11-D9) is the authorization; end-to-end authentication at the node is the rest. No env var, no flag, nothing to rotate. | Accepts, from any org machine: unauthenticated reachability of `:7443`, probing, and DoS. Does not accept serving a caller without a valid grant — no splice opens unless B finds the target held, in the named room, and `Allowed` for the named caller. |
| M11-D3 | Decided | **No TLS and no app-layer auth on the inter-edge hop.** Plain TCP over 6PN. | Follows from D1/D2: 6PN is WireGuard-encrypted, and the payload is already end-to-end ciphertext. TLS here would only add a certificate story D1 decided against. |
| M11-D4 | Decided | **yamux**, already in-tree (`Mesh.Serve`, the node client), for the inter-edge session; one pooled session per peer edge. Not HTTP/2. | Same library, same half-close semantics (`Close` = FIN) the relay already relies on, so the splice is two `Relay`-shaped copies. HTTP/2 would add h2c or TLS, a different flow-control/close model, and buys nothing a byte pipe needs. |
| M11-D5 | Decided (revised 2026-11-27: address-only; consequence corrected 2026-11-27, see M11-D26) | **One setting: this edge's inter-edge address, `--edge-addr HOST:PORT`** (`TUNN_EDGE_ADDR` in the image), used verbatim to bind the listener and to advertise it as `edge_addr`; the port is explicit, not implicit. Loopback is allowed; a wildcard address is refused. **Unset ⇒ no listener, no advertised address, and a node leased to another edge is `ErrOffline`: today's M10.4 behavior.** It replaces the hostname placeholder in `server.edgeIdentity`. One platform-neutral string, set once per machine. | **Why not derive the address from the machine's own name.** Measured on the prod machine (2026-11-27), and it is worse than a missing name: `/etc/resolv.conf` holds only `nameserver fdaa::3` with **no `search` line**, so nothing is ever appended; `nslookup <hostname>` is **NXDOMAIN**, while `getent hosts <hostname>` is answered from `/etc/hosts`, which maps the bare hostname to the **container-local `172.19.5.178`** — private-looking, and unreachable by a peer. A silently wrong address is the failure this decision exists to avoid. `<hostname>.vm.<app>.internal` does resolve to the 6PN address, so a suffix-based derivation works, but it trades the suffix, a bounded retry at boot and a validation matrix (refuse multi-address, loopback, unspecified, public) for one fleet-wide value. M11 has two edges: two explicit values are cheaper than that machinery, so the derived form is deferred to Phase 4 (§7). **Also rejected:** `fly-local-6pn` from `/etc/hosts` (a platform name, and NXDOMAIN in DNS), and auto-selecting the host's ULA address (6PN is `fdaa::/16` ⊂ `fc00::/7`) — zero config, but an address chosen by magic fails silently (*superseded by M11-D26: a selection that refuses unless unambiguous does not guess*). **Operational cost, stated once:** the value is per machine, so it is injected per machine and re-applied after a machine *replacement*; ~~a routine deploy updates the machine in place and keeps it (observed v52→v53 on machine `8d3014aee52448`)~~. **Corrected 2026-11-27 (measured):** that premise is false. The v52→v53 observation predated `TUNN_EDGE_ADDR`, so it never tested a machine-level env override. On prod, `TUNN_EDGE_ADDR` set with `fly machine update --env` was **gone after the next `fly deploy`** — a deploy re-applies the app config and wipes machine-level env overrides — and the v57 process booted with `inter-edge: off`. A per-machine value therefore cannot be the mechanism; M11-D26 replaces it with one fleet-wide value a deploy cannot lose. |
| M11-D6 | Decided (M11.4: sequential, not pipelined) | The caller's edge learns the holder by **reading `tunn:node:<key>` per splice**, one `GET` after the grant's revision check (§5.3): a second round trip on the remote path only. No directory cache in v1. | Correct by construction (the lease is the truth), cheap (one `GET`). It cannot share the revision check's round trip today: the lease is keyed by the node's key, which is known only once the room names the target; collapsing the two is a Phase 4 item (`BACKLOG.md`). A lease view maintained from `node.online`/`offline` events for *routing* is not built in M11 (M11-D19); the presence view of M11-D27 is display-only and no grant reads it. |
| M11-D7 | Decided | **Stale lease / failed splice:** B answers `offline` → A re-reads the lease once and retries once if it now names a different edge or a newer epoch; otherwise `ErrOffline`. A lease naming A itself but no local node is `ErrOffline`. Dial or hello failure → `ErrOffline`, logged, peer session backed off. **A never deletes a lease it does not hold.** | Covers the common race (node just moved edges) without a loop; leases heal through the holder's epoch-checked delete or the 30 s TTL. Corrects roadmap §4 step 5. |
| M11-D8 | Decided | **Confirm before accept.** A opens and gets `ok` from B before accepting the SSH channel or sending the browser `ready`. | Errors keep today's caller-visible codes; a caller never gets an accepted channel that dies a moment later. |
| M11-D9 | Decided | **B re-checks** that the node is held locally, in the named room, serves `kind`, and that `Allowed(caller, target)` holds in B's store. | This **is** the splice's authorization (D1/D2): the listener authenticates no peer, so B decides from its own store. It also closes the staleness window — B is the edge that applies revocations to the node, so a splice A authorized from a not-yet-updated view is still refused. With the cache it costs one `HGET`: it is a grant, so it revalidates the room's revision (M11-D18). |
| M11-D10 | Decided | **Revision = per-room monotonic counter**: `Rev` on `store.Room` (`"rev"` in the room JSON) and the `tunn:rooms` hash `room → rev`, bumped in the **same** `MULTI/EXEC` as the room write. `Local` bumps it too. A room without `rev` and a missing hash entry both read as 0 — no migration. | Answers PLAN-M9 Q3: per room, not store-wide, so unrelated rooms never invalidate each other. One meaning of `Rev` in both implementations. |
| M11-D11 | Decided | **`room.changed{room, rev}` is published inside the store's commit** (`PUBLISH` queued in the same `MULTI/EXEC`), by the Redis store, not afterwards by the mesh. `CloseRoom` publishes `{room, rev, closed: true}` and `HDEL`s the hash entry. | Removes the commit-then-crash window (§1.2): a change is never committed without its event. Costs a store that knows the channel and its edge id (M11-D17). |
| M11-D12 | Decided | **Cache contract** (§5): positive entries only; *absence is a miss*; apply events compare-and-apply on `rev`; the cache is authoritative only **while subscribed**; grant decisions revalidate the revision; resync on every (re)subscribe. | Each clause is what makes one of the two named freshness cases (revocation, pairing read-your-writes) safe without a TTL. |
| M11-D13 | Decided | **M9.2b lands before the splice** (§6). | The splice's hot path and its far-edge re-check are written against the cached store; the revision is the cache's and the event's shared contract. |
| M11-D14 | Settled (M10-D5, roadmap §6) | `TUNN_REDIS_URL` unset is unchanged: `local` store, `local` mesh, no cache, no listener. | The single-host default keeps zero external dependencies. |
| M11-D15 | Decided; superseded by M11-D30 | **`ssh -J` caller revocation: parity with one edge.** A revoked caller's live `ssh -J` session survives, as it does today. Only target revocation and room close end it, and that is what the M11.4 gate tests. Making the node close inner SSH connections of keys dropped by `setKeys` is a separate node-client item (`BACKLOG.md`). | No regression against today, and it keeps the splice work out of the node protocol. |
| M11-D16 | Decided | **The two-edge e2e gate extends `e2e/redis_test.go`.** `TestRedisTwoServers` already runs two real `cmd/tunn.sh` binaries against one `miniredis.RunT(t)` through `startServer` (`TUNN_REDIS_URL`, `--addr`, `--key`, `--public`), and checks the `rooms: redis` log line, that the URL is never logged, and a revoke visible on both. The gate adds a distinct `--web-addr` and `--edge-addr 127.0.0.1:<port>` per server, and drives the real OpenSSH client, the real `tunn` node binary and `webclient`. No system Redis or container is needed. | It continues an existing harness rather than adding one, and real binaries also exercise the flags, the startup guard and process boundaries. **Why ports and not addresses:** distinct loopback IPs (`127.0.0.2`) do not bind on macOS, so different ports on `127.0.0.1` are the portable choice. **Fidelity ceilings:** (1) same IP, different ports exercises dial, hello, yamux and the splice fully, but not "the peer is on another host"; M11.5 is the first to do that. (2) miniredis is an in-process fake. It covers what M11 needs: `WATCH`/`MULTI`, pub/sub, `EXPIRE` and the lease Lua scripts, already exercised by `internal/mesh/redis_test.go` and `internal/server/redis_test.go`. Neither it nor CI can show how Upstash's proxy behaves on a dropped-but-not-disconnected subscription, which is why grants revalidate (M11-D18). |
| M11-D17 | Decided | **The Redis store publishes `room.changed`**, the layering change behind M11-D11. `store.Redis` is constructed with the event channel and its edge id, and it queues the `PUBLISH` in the same `MULTI/EXEC` as the write. `Local` has no publisher, so `local` behavior is untouched. The mesh keeps waking local watchers only. | Once there is a cache, a committed change whose event was lost leaves a **stale cache with no repair**. Resync fires only on (re)subscribe, and a crash between commit and publish does not cause one. Putting the event in the write's transaction makes the two inseparable. |
| M11-D18 | Decided | **Every grant revalidates the room revision** (§5.3): one `HGET tunn:rooms`, on A's `Resolve` and again in B's re-check (M11-D9). | Correctness beats a zero-round-trip local path. Event delivery cannot be verified where it matters: miniredis and CI can test pub/sub, but not how Upstash's proxy behaves on a dropped-but-not-disconnected subscription, where an edge would see no error and receive no events (M11-D16). Access is therefore never gated on an event having arrived. |
| M11-D19 | Decided | **No lease-view cache in M11**: the lease is read per splice (M11-D6). | It is one `GET`, on the remote path only. Revisit in Phase 4 with real measurements. |
| M11-D20 | Decided | **Inter-edge yamux stream window = 4 MB**, one named constant, set in M11.4. It is a **tunable constant, not a design decision**, like the lease TTL; tuning goes in `BACKLOG.md`. | Comfortably above yamux's 256 KB default over a cross-region RTT (window/RTT ≈ 27 MB/s at 150 ms). The node ↔ edge leg keeps the default window and can still cap a stream. |
| M11-D21 | Decided | **Initial footprint: two machines in the current region** for M11.5. Multi-region stays Phase 4. This partly answers roadmap §7 Q4: primary-region HA first, region spread deferred. | M11.5 exists to prove the splice and the HA mechanics, not latency. Another region would pull cache and window sizing into M11 and make failures harder to attribute. |
| M11-D22 | Decided (M11.2) | **The cache seam is the `Store` interface itself: `store.Cache` wraps `*store.Redis`**, and the split between the two reads is by method, not by caller. `Room(id)` is the display/reconciliation read and is served from RAM while live; `Lookup(key)` is the grant read and always revalidates (§5.3). Mutations pass through to the Redis store, which hands the cache each room it commits (its own edge's events are ignored by the mesh). `mesh.NewRedis` takes the `*store.Cache` and drives it from the one event subscription it already has: apply before `reconcileRoom`, `Unsubscribed` on a subscription error, `Resync` first on every (re)subscribe. | Every grant path §5.3 names — `Mesh.Resolve`, `web.signIn`, the SSH front door's device check, the TUI and command checks — already reads `Lookup`, and nothing grants from `Room`; so revalidation lives in one method and no caller changes. **Alternative rejected:** a separate `LookupFresh`/`Revalidate` on the interface, which would touch `Local` and every caller, and let a new grant path forget to call it. `Local` and the `local` path are untouched: no cache is built without `TUNN_REDIS_URL` (M11-D14). |
| M11-D23 | Decided (M11.3; by the user) | **A wildcard `--edge-addr` stops startup**: an empty host (`:7443`), `0.0.0.0` or `::` is refused. So is a missing, named or zero port, the implementation's corollary of M11-D5's "explicit port, advertised verbatim" (an ephemeral port cannot be advertised). | The listener is unauthenticated by design (M11-D1/D2); binding every interface would expose it far past the private network. Fail loudly, never silently. |
| M11-D24 | Decided (M11.3; by the user) | **`--edge-addr` with the `local` store (no `TUNN_REDIS_URL`) stops startup** with a message naming both. | With no shared directory there can be no peer, so a configured inter-edge address is a misconfiguration that would otherwise fail silently. Same rule as M11-D23. `TUNN_REDIS_URL` stays the only backend switch (M11-D14). |
| M11-D25 | Decided (M11.3; by the user) | **The startup log line is `inter-edge: <addr>` when listening and `inter-edge: off` when not**, in the server's indented startup block. | One greppable line that states the setting an operator injects per machine (M11-D5). |
| M11-D26 | Decided (2026-11-27, after the measured M11-D5 correction) | **`--edge-addr auto` (`TUNN_EDGE_ADDR=auto`) = this machine's own inter-edge address, resolved at boot.** Still one setting with three forms: `HOST:PORT` (verbatim, M11-D5/D23 unchanged), `auto`, and unset (no listener). `auto` resolves to the host's **single unique-local IPv6 address** (`fc00::/7`, on any interface; loopback, link-local `fe80::/10` and IPv4 are never candidates) on the constant port **7443**, i.e. `[<ula>]:7443`. **Zero candidates or more than one stops startup** with a message naming the explicit form `--edge-addr HOST:PORT`. M11-D24 applies unchanged (`auto` with the `local` store stops startup), and the M11-D25 log line prints the **resolved** address (`inter-edge: [fdaa:…]:7443`), since that is what peers see. | A deploy re-applies the app config and wipes machine-level env (M11-D5, corrected), and every machine needs its own address — so the value must be fleet-wide and the per-machine part derived at boot. Measured on prod: `eth0` carries two container-local IPv4s (`172.19.5.178/29`, `172.19.5.179/29`; private, **not** peer-reachable), one ULA `fdaa:1f:24f3:a7b:543:14f3:5d2e:2/112` (the 6PN address) and a link-local; the ULA is the only peer-reachable address, so the rule is exact there. `fc00::/7` is an IANA range, not a platform value, so the code stays platform-neutral. M11-D5 rejected ULA selection because a guess fails silently; this rule never guesses — an ambiguous host refuses and falls back to the explicit form. It also makes the derived name form (`--edge-domain`, §7) unnecessary: `auto` is the single fleet-wide value it was meant to provide, without the DNS suffix, boot retry or validation matrix. The e2e gate keeps the explicit loopback form. |
| M11-D27 | Decided (M11.5 prerequisite, PR #34) | **Cross-edge presence: each edge keeps a display-only view of the nodes other edges hold**, so `info`, the browser room snapshot and the TUI on edge A show a node held by edge B online, with its host key. The lease `tunn:node:<key>` carries the node's display metadata from its hello — `room`, `host_key`, `platform`, `shell`, `since` (with `kinds`) — and `node.online` carries the lease it wrote; `node.offline` removes the entry (epoch-ordered, so a late event never removes a newer registration). Every (re)subscribe **rebuilds** the view from the leases (one `SCAN tunn:node:*` plus one `MGET`, per resubscribe, not per view); a lost subscription or a failed rebuild **clears** it, so remote nodes read offline (fail closed, like the cache, M11-D12). `Online` merges it with the local tunnels and filters it by membership through `Room()` (M11-D22); the node's name comes from the room, never the lease. Only nodes this edge could splice to are shown: an edge without an inter-edge address keeps no view, and a lease without one is skipped (M11-D5). When a splice is answered `offline` (M11-D7) the caller's edge drops that registration from its view. | M10-D8 said "composed from events", which holds in steady state, but pub/sub has no replay: an edge that (re)starts — every rolling deploy in M11.5 — would never hear of the nodes already online elsewhere. PLAN-M10's own resync rule ("a query, not replay") is the fix, so **presence is not events-only**: it is events plus a lease read on resubscribe. No inter-edge request and no room write: the lease is routing + display metadata in Redis, a node connect is not a room change and bumps no revision, and no grant reads the view (`Resolve` still reads the lease per splice, M11-D6). **Accepted phantom:** an edge that dies without `node.offline` leaves its nodes "online" in the other edges' views until they reconnect elsewhere (a newer registration replaces the entry), the next resync, or a splice is answered `offline` — no heartbeat and no TTL on the view, because a phantom in a display view costs one click told `offline`. `local` (no `TUNN_REDIS_URL`) is unchanged: no view. |
| M11-D28 | Decided (M11.5, from the 2026-11-27 measurement) | **Keep `leaseTTL = 30s` and `leaseRefresh = 10s`.** Lower `redisTimeout` (one directory or bus operation) from 10 s to **3 s**, well below the refresh interval. | **The TTL is not the lever.** On a machine stop the caller-visible outage was ≈2 s (M11.5), bounded by the node reconnecting to the surviving edge and the load balancer choosing that edge — the dead edge's lease is replaced by the node's newer registration, not waited out. A shorter TTL adds Redis writes and shortens no window a caller can observe. The TTL's only job is bounding how long a **ghost lease** lingers when a node never comes back, and that costs a caller nothing: a dial to the dead edge fails and is answered `offline` (M11-D7). The earlier framing, "measure the stale-lease window on a machine stop and set the constant", was wrong about the lever. **Timeout:** equal to `leaseRefresh`, one slow Redis call consumed a whole refresh cycle — a third of what a 30 s TTL tolerates. **What would change our mind:** a measured caller-visible window that tracks the TTL (e.g. a node that cannot reconnect while its old lease still routes callers to a live but wrong edge), or ghost leases showing up as user-visible phantoms beyond what M11-D27 already accepts. |
| M11-D29 | Decided (2026-11-27, from the Redis-outage probe) | **A store read that fails is reported as unavailable, never as an answer about the key or room.** `Store.Lookup`/`Room` return `(…, ok, err)`: `ok == false, err == nil` is "not found", an `err` wraps `store.ErrUnavailable` ("the room directory is unavailable; try again shortly"; the Redis detail stays in the log). Every surface keeps failing closed but says so: `ssh -J` rejects `ConnectionFailed` (not `Prohibited`), the browser gets `CodeUnavailable` (not `denied`/`revoked`), `info` and the front door print the message, the TUI keeps its view with nodes offline (not "room closed"), B answers a splice `unavailable`. A node connecting during an outage gets a closed tunnel and no error message, and a reconcile that cannot read the room kicks nothing. The cache never turns a failed read into a hit or a miss (M11-D18). | Measured with Redis stopped mid-session (e2e `TestSpliceRedisOutage`): the live spliced session kept flowing; new grants were refused in ~0.5–1.1 s — but as `permission denied`, `not paired with a room`, `not in a room`, and an open browser was told `revoked` (its page offers to forget the key). Worse, by code reading: a node (re)connecting was told it is not a node, and a reconcile during an error kicked nodes with "room closed" — both are refusals that stop a daemon for good (exit 3). Recovery needed no restart (~60 ms to the next splice). Mixed-version roll: an older A reads `unavailable` as an unknown result, i.e. a failed splice, `offline` — still no grant. |
| M11-D30 | Decided (2026-11-27, closes the BACKLOG gap M11-D15 left) | **A revoked caller's live `ssh -J` session is closed by the edge that granted it.** `internal/server` keeps a registry of the live caller sessions it granted (room → caller key → the channel and its node stream), filled in `handleDirectTCPIP` after the confirm-before-accept (M11-D8) and emptied when the relay ends; it covers `-J`, `-L` and `tunn.sh open`. On every change to a room this edge learns of — its own change once committed, another edge's `room.changed` once applied to the cache, and every resync (all rooms) — it **re-runs the predicate that admitted each session**: `Lookup(caller)` still finds the caller, a non-device member of the same room, and `Allowed(caller, target)` still holds on the node, by key. When the answer changed it closes the channel and logs `ssh -J: revoked caller <fingerprint> in room <id>: closing session`, exactly once per session (the close is flag-guarded, as the event path and the sweep may both reach it). **The event path is immediate; a sweep is the bound.** The registry snapshots its sessions before it reads the store, so a session granted on a read from just before a revocation and registered just after that revocation's notification took its snapshot misses that notification. A sweep therefore re-runs the same check over every session every `callerSweepInterval` = 5 s (`internal/server`), so **no live session outlives its revocation by more than one sweep interval**, whatever the interleaving. One rule covers the caller revoked, the caller downgraded, the target no longer reachable to it, and the room closed. **A store read that fails closes nothing** (M11-D29), on the event path or the sweep: an outage is no answer about the caller, so the session is kept. The caller sees `Connection to … closed by remote host.`, like a network drop; it is not told why. **No node change and no new inter-edge protocol:** the mesh exposes `Mesh.OnRoomChanged`, a hook the server registers, and learns nothing of SSH channels. | The grant happened at the edge, which terminates the caller's outer SSH channel, so the edge enforces its revocation; the node is not involved and the relay stays blind (the payload is the end-to-end encrypted inner session, so closing the channel is all the edge can do). The node-side alternative (BACKLOG, `setKeys` closing inner connections) needed a client release through self-upgrade and still would not cover a session the node never re-keys. Re-running the admitting predicate, rather than matching revocation events, cannot drift from what admits a session. Measured (e2e `TestSpliceCallerRevocation`, one host): the session ends 5–250 ms after the admin's key press, on A spliced to B and revoked on B, on B revoked on B, and on A revoked on A; an unrelated member's and the admin's sessions keep echoing; a new connect is refused `administratively prohibited`. `TestSpliceCallerOutageKeepsSessions`: with Redis stopped for over two sweep intervals (≈11 s), callers on both edges keep echoing, each edge logs re-checks that could not read the store and kept the sessions, and the callers still echo after Redis returns. The concurrent-grant race is not deterministically reproducible end to end and has not been reproduced. What is tested is the bound: `internal/server` `TestCallerSessionsSweepClosesWithoutNotification` revokes a caller with no notification delivered at all and the sweep closes it within one (injected) interval. The 5 s interval equals the 5 s bound the e2e holds the event path to; its cost is one revision read per distinct live caller per interval. Deferred: a node-side `SSH_MSG_DISCONNECT` that tells the caller why (`BACKLOG.md`). |

---

## 4. Phases

Each phase is one PR that leaves prod working and deployable on the single
machine until M11.5.

### M11.1 — Room revision + transactional `room.changed` (store)
- [x] `Rev uint64` on `store.Room` (`json:"rev"`); every mutation in `Local`
      and `Redis` increments it.
- [x] Redis: each commit also `HSET tunn:rooms <id> <rev>` and
      `PUBLISH tunn:events {type: room.changed, edge, room, rev}` in the same
      `MULTI/EXEC`; `CloseRoom` `HDEL`s and publishes `closed: true`
      (M11-D10/D11). The mesh's `redisBus.roomChanged` stops publishing
      (local watchers are still woken).
- [x] `meshEvent` carries `Rev`/`Closed`; the M10.2 resync now has revisions
      to compare (still reconciling every held room; the cache arrives next).
- [x] Tests: rev increments per mutation in both implementations; a
      `WATCH`-conflict retry does not double-bump; the event and the write
      are in one `EXEC` (miniredis); a room JSON without `rev` reads as 0.

**Exit:** behavior unchanged on one machine; every committed change has a
revision and exactly one event.

### M11.2 — Edge RAM cache (M9.2b, specified in §5)
- [x] Read-through, revision-tracked cache in front of the Redis store;
      events applied compare-and-apply; resync on (re)subscribe; read-through
      while unsubscribed; bounds per §5.5. (`store.Cache`, M11-D22.)
- [x] Grant paths revalidate (§5.3): `Mesh.Resolve`, `web.signIn`, the SSH
      front door's device check, and the TUI/command `Lookup`s — all of them
      read `Lookup`, which is the revalidating read.
- [x] **2-instance test** (§5.6): `store.TestCacheTwoInstances`; the
      cache's RAM service is pinned by counting the Redis commands each read
      sends and by corrupting the room in Redis behind a live cache
      (`TestCacheServesReadsFromRAM`); the mesh wiring by
      `TestRedisRoomChangedReachesPeerEdge` and
      `TestRedisResubscribeResyncsRoomCache`.

**Exit:** a single edge serves room reads from RAM; the 2-instance test
passes; with `TUNN_REDIS_URL` unset nothing changes.

### M11.3 — Inter-edge listener, hello and pooled dialer (inert)
- [x] The edge address (M11-D5): `--edge-addr HOST:PORT`, bound and
      advertised verbatim. The entrypoint maps `TUNN_EDGE_ADDR` to the flag;
      it is not required. The startup log names `inter-edge: <addr>` or
      `off` (M11-D25); with the `local` store it stops startup (M11-D24).
- [x] Because the listener is unauthenticated by design (M11-D2), it **binds
      only the address it was given and never a wildcard** — a wildcard bind
      stops startup (M11-D23), and there is no entry in the public services.
- [x] Listener + hello (`version`, `edge`; informational, not
      authentication), yamux server; pooled yamux client per peer with
      keepalive and backoff (`internal/interedge`; streams opened on the
      listener are closed at once until M11.4).
- [x] Nothing opens a splice yet: `Resolve` is unchanged.
- [x] Unit tests (`internal/interedge`, `internal/server/interedge_test.go`,
      `TestRedisEdgeWithoutAddressAdvertisesNone`), plus the real transport
      between two in-process servers (`TestInterEdgeTwoServers`: hello, the
      peer's edge id, a reused pooled session) and the flag and log line in
      `e2e/redis_test.go`:
  - the listener binds and the lease advertises exactly the given address,
    loopback included; a wildcard address stops startup;
  - unset means no listener and no advertised address;
  - an unknown hello version is refused; a dropped peer is redialed.
- [ ] Operator step (operator-local config, not the repo): set
      `TUNN_EDGE_ADDR=auto` once in the app config (M11-D26). *(Was: set it
      per machine to that machine's private `address:7443`; a `fly deploy`
      wipes machine-level env, so that value was lost on the next deploy —
      M11-D5, corrected.)*
- [ ] Prod: the one machine listens on 6PN and dials no one.

**Exit:** deployable on one machine with the listener up and unused.

### M11.4 — The splice
- [x] `Resolve` returns a local-or-remote target; the confirm-before-accept
      open (M11-D8); B's handler with its re-check (M11-D9); retry-once on a
      stale lease (M11-D7); the 4 MB inter-edge window (M11-D20).
      (`mesh.Target`, `Mesh.Open`, `Mesh.ServeSplice`, `interedge.Open`;
      `TestSpliceStaleLease`, `TestSpliceRecheckRevalidatesRevision`.)
- [x] `handleDirectTCPIP` and `web.stream` use the target; error mapping is
      unchanged for callers.
- [x] **E2E gate — two real edges on one Redis**, node on B, caller on A
      (harness: `e2e/redis_test.go` extended, M11-D16), for **both** `ssh -J` (OpenSSH client, the real `tunn`
      node binary) **and** the browser Noise terminal (`webclient`):
  (`e2e/splice_test.go`; edge A reads Redis through a proxy that points
  it at a tap in front of B's listener, so the inter-edge TCP stream is
  recorded and its yamux streams counted):
  - [x] *works:* a command round-trips on each path, and a `-L` forward
        (`TestSpliceGate/works`);
  - [x] *end-to-end encrypted:* the inner SSH host key the caller pins is the
        node's, and a random marker typed into the session never appears in a
        tap of the inter-edge TCP stream (both paths)
        (`TestSpliceGate/end-to-end_encrypted`; the tap does see the splice's
        open line in the clear, so it is on the path);
  - [x] *half-close:* `ssh … 'cat >/tmp/x; wc -c </tmp/x'` with stdin closed
        returns the full count; the node's EOF ends the caller cleanly
        (`TestSpliceGate/half-close`; the transport-level FIN across both
        edges by `TestSpliceRelaysWithHalfClose`);
  - [x] *revocation mid-session:* removing the target node (made on A, and
        again on B) ends a live `ssh -J` and a live browser terminal within a
        bound; removing the browser device ends its live terminal; closing
        the room ends both (`TestSpliceRevocation`, through each edge's admin
        TUI, bound 5 s);
  - [x] *failure:* lease names B, B's node just left → caller gets
        `offline`, not a hang; B killed → `offline` until the node
        reconnects to A, then the same command succeeds through the local
        fast path (`TestSpliceFailure`).
- [x] The local fast path (`Edge A == Edge B`) has no inter-edge hop
      (asserted: no stream on the listener — `TestSpliceGate/local_fast_path`
      and `TestSpliceFailure` count the tap's yamux streams and both edges'
      splice log lines; `TestSpliceLocalFastPathHasNoHop`).

**Exit:** the gate passes; one machine in prod behaves exactly as before (all
nodes are local).

### M11.5 — Second edge in prod + lease TTL
- [x] Prerequisite: **cross-edge presence** (M11-D27, PR #34) — a node held
      by one machine shows online, with its host key, in `info` and the
      browser on the other. Each edge logs `mesh: presence: N node(s) held by
      other edges` on every (re)subscribe.
- [x] Scale to **two machines in the current region** — the first time the
      distributed machinery runs in prod. Validate from logs that both
      directions splice (anycast picks the machine per connection, so a few
      connects hit each case) for `ssh -J` and the browser.
      **Measured 2026-11-27** (machines `8d3014aee52448`, `8d96660a327998`;
      room `hazy-gecko-59`, nodes `laptop`, `tinybox`): `ssh -J` 40/40
      connects ok; 41 `splice to` on one edge matched by 41 `splice from` on
      the other, plus the reverse direction, all `ok`. Browser: a cross-edge
      `web` terminal was confirmed live — at 12:55:49 the page on
      `8d3014aee52448` opened one for `laptop`, held by `8d96660a327998`
      (`splice to … web tunn.sh+laptop: ok` at the dialer, `splice from … web
      laptop: ok` at the holder), 11 s after the observer marked that minute,
      and the same pair appears at 12:53:16.
- [x] A rolling deploy and a machine stop: nodes on the stopped machine
      reconnect to the other within their backoff; callers on the survivor are
      unaffected. **Measured 2026-11-27:** rolling deploy (v61), 90 connects
      sampled every 2 s → 89 ok, 1 fail (a fast `stdio forwarding failed`:
      the connection in flight when its own machine restarted), recovered
      within one sample. During the deploy a dialer's edge answered `offline`
      immediately (`splice to edge …: ssh tunn.sh+laptop: offline`) rather
      than hanging, so M11-D7 holds. Machine stop of the machine holding
      `laptop` (`fly machine stop`, 12:45:56): the caller saw **≈2 s** —
      `12:45:57 Connection closed by … port 22` (rc 255, a fast error, not a
      hang), then `12:45:59 ok`; the node re-registered on the survivor,
      which served it. The node *not* on the stopped machine stayed reachable
      in 43 of 44 samples. **Unresolved:** the one miss was an 8 s
      client-side timeout (rc 124) that nothing on our side explains. An
      earlier guess (the Fly proxy still routing it to the stopped machine)
      is unsupported: a similar client-side break seen later was a
      concurrent `fly deploy` restarting machines at that moment.
- [x] **Lease TTL/refresh tuning** (`EX 30` / 10 s, PLAN-M10 §5 follow-up):
      measured and settled — **kept at 30 s / 10 s** (M11-D28). The caller's
      window is not a function of the TTL. `redisTimeout` lowered from 10 s
      to 3 s so a slow Redis call no longer consumes a whole refresh cycle;
      the retry policy stays in `docs/BACKLOG.md`.

**Verified by hand** (prod, 2026-11-27, v62, same two machines):

- **The inter-edge listener is 6PN-only** (M11-D1/D2 premise holds). From
  an off-platform host (the `tinybox` node, California) `tunn.sh:22`
  answers `SSH-2.0-tunn.sh`; `tunn.sh:7443` and a control port `7444` give
  no reply within 4 s. From inside 6PN (edge A's console → edge B's
  `[fdaa:…]:7443`) the port is reachable. **A bare `connect()` proves
  nothing:** Fly's edge completes the TCP handshake on any port of the
  app's IP, so a probe must send data and read a line.
- **Established sessions tear down cleanly, no hangs** — the first
  evidence that M11-D7/D8's "answer `offline`, never hang" holds for live
  streams, not just new connects. On live `ssh tunn.sh+<node>` sessions:
  the session's own edge stopped → ≈2 s, `client_loop: send disconnect:
  Broken pipe`, rc 255; the holder edge stopped (4 concurrent, 13:15:24)
  → all four ended at 13:15:26, `Connection to tunn.sh+laptop closed by
  remote host.`; the node's tunnel restarted with the holder alive
  (`systemctl --user restart tunn.service`, 13:18:57) → all four ended at
  13:19:01 (≈4 s), rc 255, and the node re-registered and took new
  connects within ≈3 s. None of this covers an edge that hangs rather than
  stops, or a network partition.
- **Data path:** 2 MiB → SHA-256 byte-identical; 12 parallel connects →
  all rc 0; a PTY allocated (24×80) and 20 000 lines passed intact.
- **The splice adds no measurable overhead.** 3 MiB took 6–8 s
  (≈0.4–0.5 MB/s) both spliced (runs 1–4) and on the local fast path (runs
  5–6), classified from the `splice to`/`splice from` log lines; the times
  are indistinguishable. The figure is RTT × the nested SSH window — the
  node was the measuring host, so each byte crossed the Pacific twice — so
  it is not an edge throughput number (see `docs/BACKLOG.md`).

**M11-D30 verified by hand** (prod, 2026-11-27, v64, same two machines).
Method, reusable: authorize a temporary caller key as an ssh device from
the admin TUI, open a live `ssh -J` session with it to a node, then revoke
the key in the TUI — the revoke is also the cleanup, so no member is left
behind.

- **The live session ended 0.189 s after the key press.** The granting
  edge (`8d3014aee52448`) logged `ssh -J: revoked caller … closing
  session` **exactly once**.
- **A new connect with the revoked key was refused**
  (`administratively prohibited`).
- **An unrelated live session kept running** across the revocation.
- **The room's member list afterwards equals the list before it.**
- **Scope: the local-grant path, in the deployed build.** The session was
  granted locally on that edge (no splice line in the logs). Not verified
  in prod: the three placements, including the cross-edge cases, are
  covered by e2e only (`TestSpliceCallerRevocation`); the 5 s sweep bound
  only by the unit test, as the event path cannot be suppressed in prod;
  and "a store outage closes nothing" only by
  `TestSpliceCallerOutageKeepsSessions`, as prod Redis was never stopped.

**Exit:** prod runs two edges; HA in the narrow sense — losing one machine
loses only the sessions it held. Multi-region and drain remain Phase 4.

---

## 5. M9.2b — the edge room cache

### 5.1 What is cached

Rooms, by id, each at a revision: the decoded `store.Room` (with `Rev`). A
**derived** key → room index is built from the cached rooms' members — never
cached from `tunn:key:` reads on its own — so the index cannot disagree with
the rooms it points into. Leases, pairing links and presence are not cached
(they are already edge-local or short-lived).

### 5.2 Revision contract

- `Room.Rev` is the room's revision; `tunn:rooms[id]` mirrors it; both move
  in the same `EXEC` as the write and its `room.changed{room, rev}` (M11-D10,
  M11-D11).
- **Compare-and-apply.** An event or a read for room R at revision r replaces
  the cached copy only if r > cached rev. An event with a higher rev than the
  cache holds evicts (or refetches) R; an older or equal one is ignored, so
  reordering and an edge's own echo are harmless. `closed: true` evicts R
  and its keys.
- **The writer's own cache** applies the room it just committed at its new
  revision, so an edge reads its own writes without waiting for its echo.
- **An event evicts; the next read refetches.** The event handler sends no
  Redis command, and `reconcileRoom`, which runs right after it, is that
  next read.
- **A read through that raced an event does not warm.** The cache counts
  every change to its contents; a read through warms only if the count did
  not move while it read, so a room read just before a newer event is
  applied cannot be cached after it.
- **A room at revision 0** (stored before M11.1, never changed since) is
  read through and **not cached**: its missing `tunn:rooms` entry looks the
  same as a closed room's, so revalidation could not tell the two apart. Its
  next change gives it a revision and it is cached from then on.

### 5.3 Freshness-critical paths

The cache is safe for display and reconciliation as it stands. Two paths need
more, and they are the two the roadmap names:

1. **Pairing read-your-writes** (roadmap §3 case 2). The approving edge adds
   the device and commits; the claiming edge learns the decision from the
   pairing link (M10.3) and immediately `Lookup`s the new key
   (`web.signIn1`). This is safe **structurally**, without a special call:
   - no negative caching — an unknown key is always read through
     (`GET tunn:key:` → room), then warmed;
   - *absence is a miss* — if the key resolves to a cached room that lacks
     the member, the cached room is stale by definition; read it through.
   The 2-instance test pins this with the claiming edge holding the room
   cached from before the approval.
2. **Revocation** (roadmap §3 case 3). A revoked key must not be granted new
   access. Live sessions are handled by events (§2.3). New grants —
   `Mesh.Resolve`, `web.signIn`, the front door's device check, and TUI/
   command `Lookup`s — **revalidate**: `HGET tunn:rooms <id>` and compare to
   the cached rev; on mismatch, read through. Revalidation is kept rather
   than relying on events alone (M11-D18).

   **Round trips on a splice (as built in M11.4).** The local fast path pays
   the one `HGET`. A remote splice pays it, then one `GET tunn:node:<key>`
   to find the holder — **sequential**, not pipelined: the lease is keyed by
   the node's key, and that key is known only once the (cached) room has
   named the target, inside `Lookup`'s revalidation. B's re-check is a grant
   too, so it pays its own `HGET` (M11-D9, M11-D18). With Redis in the same
   region (M11.5, ≈1 ms) none of this is measurable. Collapsing A's two
   into one pipeline belongs with the Phase 4 cross-region control plane,
   where one round trip first matters; it would have the store learn about
   lease keys and blur the `Room`/`Lookup` split (M11-D22), so it is a
   `BACKLOG.md` item, not part of the splice.

### 5.4 Invalidation and resync

- `room.changed{room, rev, closed}` from `tunn:events` is applied to the
  cache **before** the existing reaction (`reconcileRoom`), so the
  reconciliation reads the new room.
- The cache is **authoritative only while the subscription is up.** From a
  subscription error until the next resync completes, every read goes
  through to Redis (and warms nothing stale).
- On every (re)subscribe — the `onResync` hook M10.2 already has — the edge
  reads `HMGET tunn:rooms <cached ids…>` and refetches or evicts every room
  whose revision moved. Only cached rooms are compared, so resync scales with
  the cache, not the fleet. (M10-D11 says `HGETALL`; with a bounded cache
  `HMGET` is the same idea, cheaper.) The refetch is one pipeline: two
  round trips in all, then the cache is live. If either fails, the cache is
  emptied and made live anyway: an empty cache is trivially current, the
  events from then on keep it so, and staying out of service until the next
  resubscribe would make every read a read through for no gain.
- "Every read goes through" includes `Lookup`: while not live it skips the
  cache entirely, rather than relying on revalidation alone.

### 5.5 Bounds

- **Size:** an LRU capped at a constant number of rooms, `cacheMaxRooms` =
  1024 (the whole store is a few rooms today; the cap is a memory guard, not
  a tuning knob).
- **Eviction:** LRU on cap; on `closed`; on a revision that moved.
- **TTL:** none. Freshness comes from events, resync and grant revalidation;
  a TTL would add a staleness window by another name.

### 5.6 The 2-instance test

Two Redis stores (A, B) with caches, on one miniredis, wired to their buses:

- created on A → resolves on B (miss → read-through → warm);
- member revoked on A → B denies the next grant **even with B's event
  delivery suppressed** (revalidation), and B's cache holds the new rev once
  the event is delivered;
- events delivered out of order (rev 5 then 4) leave rev 5;
- pairing read-your-writes with B's cached room predating the approval;
- B's subscription dropped while A writes → B reads through meanwhile, and
  resync on resubscribe refetches exactly the changed rooms;
- `CloseRoom` on A evicts on B and frees its keys.

---

## 6. Ordering and sequencing

1. **M11.1 → M11.2 (revision, then cache) first.** They are inert on one
   machine, testable with the 2-instance harness M9/M10 already use, and
   they settle the event contract the splice reconciles against. The cache
   is not strictly required for a second machine *in the same region* as
   Redis — reads stay ~1 ms — but it is required before Phase 4 puts an edge
   far from the primary, and building the splice on the uncached store would
   mean writing its hot path twice.
2. **M11.3 → M11.4 (listener, then splice)** — each deployable on one
   machine, where every node is local and the splice never runs.
3. **M11.5 is the single-machine → two-edge transition**, and the first time
   anything distributed runs in prod. It cannot come earlier: with one
   machine nothing splices, so prod cannot validate the splice; with two
   machines and no splice, half the callers could not reach half the nodes.
   M11.4's e2e is the gate that makes M11.5 safe. Same region only;
   footprint beyond that is Phase 4 (M11-D21; roadmap §7 Q4).

---

## 7. Non-goals and consequences

| In M11 | Not in M11 |
| --- | --- |
| room revision, transactional `room.changed` | multi-region rollout (Phase 4) |
| per-edge room cache (M9.2b) | graceful drain on `SIGTERM` (Phase 4) |
| inter-edge listener, hello, pooled yamux | `region`/`edge_id` in `NodeInfo` (Phase 4) |
| cross-edge splice for `ssh -J` and browser | mTLS / CA / per-edge identity (M11-D1) |
| two edges in one region; lease-TTL tuning | a lease/directory cache (M11-D19) |
| | ~~closing live `ssh -J` sessions on caller revocation~~ — landed after M11, at the granting edge (M11-D30) |
| | an inter-edge transport for networks without private isolation (TLS/auth on the hop) |
| | a derived name-based edge address (`--edge-domain`): not needed, `--edge-addr auto` is the fleet-wide value (M11-D26) |

**Consequence of M11-D1: multi-edge depends on a private network for now
(Fly 6PN in the hosted deployment).** This is a **deployment** dependency, not
a code one. The trust model is the private network alone, with `Allowed`
re-checked by the holding edge as the authorization. The **code stays
platform-neutral**: the address is `--edge-addr` (M11-D5), and no platform
variable is read. Another provider needs that machine's private address and
nothing else — configuration, not a fork. This does not
touch the
single-host story in roadmap §6: with `TUNN_REDIS_URL` unset the relay is the
`local` store and mesh exactly as today — no listener, no cache —
and a single machine on Redis without `--edge-addr` behaves as M10.4.

---

## 8. Open questions — resolved

None remain. The questions raised in review were delegated and are decided
in §3: `ssh -J` caller revocation (M11-D15), the e2e harness (M11-D16), who
publishes `room.changed` (M11-D17), grant revalidation (M11-D18), the
lease-view cache (M11-D19), the inter-edge window (M11-D20) and the initial
footprint (M11-D21).
