# PLAN — tunn.sh (M9: externalize the room store)

> **Status: draft / planning.** M9 is **Phase 1** of
> [`M-edge-network.md`](M-edge-network.md): make the room store a swappable
> provider and move production off the single-attach volume. It does **not**
> deliver HA or multi-region by itself — a second machine needs Phase 2
> (cluster directory / event bus) and Phase 3 (inter-edge splicing). See §1.

**M9 in one line:** the room store becomes an interface with a **`local`**
provider (today's behavior, still the default) and a **`redis`** provider, so
the control plane can live in one global Redis instead of a per-machine
volume — the precondition for running more than one machine.

The store has one switch — `TUNN_REDIS_URL`: **local** (`--rooms DIR`) is the
default and **redis** the shared one, mirroring M10.

```
                       internal/store  (interface)
                             ▲               ▲
             local (default) │               │ redis  (TUNN_REDIS_URL)
           room-*.json + RAM │               │  room:<id> JSON + key:<pub> index
                             │               │  + revision;  edge RAM cache
              single VPS, dev, self-host      the hosted relay, multi-edge later
```

---

## 1. Why

Today the relay's state is one process on one machine next to one volume:
rooms (`store`), the SSH host key (`/data/host_ed25519`), live node tunnels,
presence/pairing, all in one place. The **host key** already moved off the
volume (`TUNN_HOST_KEY`, shipped in PR #13). This milestone moves the **rooms**.

The real driver is operational, not latency: `fly scale count 1 --app tunn-sh #
never 2` because the volume is single-attach. Externalizing the store is what
lets a machine be replaced or joined without carrying state on a disk. It is the
**enabling** step, not the payoff: with the store externalized you still cannot
run two machines usefully — a caller landed on Edge B cannot reach a node on
Edge A without the Phase 2 directory and the Phase 3 splice. M9 is scoped to
the store seam alone.

Two invariants carry over unchanged:

- **`local` stays the default.** Self-hosters on one VPS keep zero external
  dependencies (`M-edge-network.md` §6). Redis is additive, selected by
  `TUNN_REDIS_URL`; unset means today's behavior exactly.
- **One control-plane Redis, globally, no read replicas** (decided
  2026-11-27, `M-edge-network.md` §3). Read locality is the per-edge RAM cache;
  a replica would only be read on a cache miss — the freshness-critical moment.

---

## 2. The seam

`internal/store` today is a concrete `*Store` (one JSON file per room + an
in-memory `byKey` index). M9 turns it into an interface behind **one switch**,
`TUNN_REDIS_URL`: unset, the store is `local`, the default implementation;
set, it is `redis`, the shared one. It is not a provider matrix.

| `TUNN_REDIS_URL` | Implementation | Backing | Role |
| --- | --- | --- | --- |
| unset (default) | **local** — default (`--rooms DIR`) | `room-<id>.json`; empty dir = memory only | self-host, dev, tests |
| set | **redis** — shared | `room:<id>` JSON + `key:<pub>` index; edge RAM cache | the hosted relay |

Everything above the seam — `Mesh`, the TUI, `info`, the SSH front door — keeps
calling the same methods (`Lookup`, `Room`, `CreateRoom`, `AddMember`,
`UpdateMember`, `RemoveMember`, `NameFromHost`, `CloseRoom`, …). M9 does not
touch the wire protocol, the relay path, or the ssh surface.

**What redis adds that local does not need** (this is the real work of M9.2, not
the CRUD):

- **atomic `byKey`** — one public key → at most one room, globally, enforced by
  a Lua script (never read-then-write across instances);
- a **revision** per room, so a cache can tell "my copy is stale";
- an **in-memory read-through cache** with revision tracking, and a
  **bypass-on-miss** for reads that must see a write from another instance
  (pairing read-your-writes, `M-edge-network.md` §3 case 2);
- **reconnect resync** — clear the cache and re-pull on a Redis reconnect.

Out of scope for M9 (they are Phase 2): node leases, the event bus / `PUB/SUB`
fanout, `internal/pair`, and inter-edge routing. M9 ships the durable store
seam those phases will stand on.

---

## 3. Phases

Each phase leaves the relay working and deployable, and local the default.

### M9.1 — Interface + local provider (refactor, no behavior change)
- [ ] Introduce the `store` interface; move today's code to a **local** provider
      that implements it; `Open` returns the interface.
- [ ] Update `mesh.Mesh.Store`, `server`, and `tui` to the interface.
- [ ] Preserve the in-memory mode (empty dir).
- [ ] All existing tests pass unchanged.

**Exit:** local is the only provider; no `TUNN_REDIS_URL` exists yet; no
behavior change.

> Honest caveat: with one implementation this verifies the *refactor*, not the
> interface. The shape is provisional and M9.2 is expected to reshape it —
> that is cheap in Go and the reason the seam is split from the provider.

### M9.2 — Redis provider + coherence
- [ ] `redis` provider behind `TUNN_REDIS_URL`, **uncached** (every read goes
      to Redis); `tunn:room:<id>` JSON + `tunn:key:<pub>` index; atomic `byKey`
      via `WATCH`/`MULTI` with bounded retry.
- [ ] **2-instance integration test:** two `server.Server` sharing one Redis —
      a room created on A resolves on B; a revoke on A is visible to B's next
      read; pairing read-your-writes holds.

**Exit:** local remains the default; redis passes the 2-instance test; no
regressions.

### M9.2b — Edge read cache (deferred)
- [x] Per-room revision; read-through edge cache with revision tracking and
      bypass-on-miss; reconnect resync hook. Landed as PLAN-M11 M11.1
      (revision) and M11.2 (cache).

Deferred: the cache only matters across edges; a single edge reads its Redis
directly.

### M9.3 — Migrate local → redis (explicit, reversible)
- [x] A deliberate migration path: `TUNN_REDIS_URL=… tunn.sh --migrate-to-redis
      --rooms DIR` (`store.MigrateToRedis`) reads `room-*.json`, writes redis,
      reads back and verifies, and leaves the files untouched as a fallback.
- [x] Idempotent and re-runnable (identical rooms are skipped; a room or key
      Redis already holds differently is an error, never overwritten); a
      one-shot command, never run on boot.
- [x] Run once, deliberately, during the production cutover: 3 rooms written
      then verified, and a re-run confirmed idempotency (all skipped).
- [x] **Removed afterwards** (M9.5): the flag, `store.MigrateToRedis` and its
      tests are deleted. Shipped M9 has only the `local`/`redis` switch
      (`--rooms DIR` or `TUNN_REDIS_URL`) and no migration command.

**Exit:** a server started with only `TUNN_REDIS_URL` resolves every room and
the `byKey` index.

### M9.4 — Source-of-truth guard + detach the volume
- [x] Startup guard (`docker-entrypoint.sh`): warn that `/data` is not a mount
      point only while rooms (`TUNN_REDIS_URL` unset) or the host key
      (`TUNN_HOST_KEY` unset) still live on it; `TUNN_REDIS_URL` set **and**
      `room-*.json` in the rooms dir → warn of a stale local store (Redis wins;
      migrate or remove it).
- [x] `[mounts]` removed from the operator-local `.prod/fly.toml` and deployed
      with `--yes`, which detached `tunn_data` (**kept, not destroyed** — the
      rollback path) and replaced the machine; verified `ssh tunn.sh` still
      reports room `hazy-gecko-59` and a node exec succeeds.

**Exit:** production runs with no volume; the store is the only stateful piece.

---

## 4. Open questions (lock in before/at each phase)

1. **Interface naming/shape.** Interface `Store` with `Disk` / `Redis`
   providers, or a `Provider` interface beside the current `Store`? (M9.1)
2. **Migration UX.** `tunn.sh migrate`, a startup `--migrate` flag, or a
   standalone script? It must be explicit and reversible — no implicit
   auto-migrate. (M9.3)
3. **Revision format.** Monotonic counter per room vs. store-wide; how it is
   carried to a reader that must not serve stale data. (M9.2)
4. **`pair` placement.** The edge doc puts `pair` in Phase 2 with the bus. Keep
   M9 to the durable store, or move pairing earlier? (M9 scope)
5. **Cache bypass mechanics.** What the write path uses to force a fresh read.
   (M9.2)
6. **In-memory provider.** Is `dir == ""` a third provider, or does the local
   provider keep its memory mode? (M9.1)

---

## 5. Scope

| In M9 | Not in M9 (Phase 2/3) |
| --- | --- |
| `store` interface + `local` provider | node leases / cluster directory |
| `redis` provider + coherence | `PUB/SUB` event bus / kick fanout |
| explicit local → redis migration | `internal/pair` on shared KV |
| source-of-truth guard; volume detached | inter-edge splicing; multi-region rollout |
| operator-local `.prod` volume removal | HA / rolling deploys (need Phase 2+3) |

---

## 6. Decisions (provisional — confirm during M9)

| # | Decision | Rationale |
| --- | --- | --- |
| M9-D1 | The store is **one switch** (`TUNN_REDIS_URL`) per `M-edge-network.md` §6: `local` is the default implementation and the self-host path, `redis` the shared one. | One binary, one core; the deployment differs only by that switch. |
| M9-D2 | Redis is **additive** (`TUNN_REDIS_URL`); unset = today's behavior. | Keeps single-host self-hosting intact (edge doc §6). |
| M9-D3 | Read locality is the **edge RAM cache**, not a read replica. | One primary, no replicas; a replica is only read on a cache miss. |
| M9-D4 | Migration is **explicit and reversible**, never automatic. | A silent cutover that loses a room is the one unrecoverable failure. |
| M9-D5 | M9 delivers the **store seam only**; leases, bus, and `pair` are Phase 2. | Keeps each phase deployable and testable on its own. |
