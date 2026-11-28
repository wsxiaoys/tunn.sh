# census

An operator-only, **read-only** view of the tunn.sh Redis keyspace.

Nothing client-facing may show fleet state: a room member sees their room, never
the fleet, and the edge id never reaches a client. So this tool reads Redis
directly, on the operator's own machine, and renders what the store actually
holds — rooms, live node leases, edges, pending pairing claims, and the
inconsistencies between them.

It is **never deployed**. It is not in the image, not served publicly, and not
referenced by the server. Do not build it into anything that ships.

## Redis layout

The whole spec. Prefixes live unexported in `internal/store`, `internal/mesh`
and `internal/pair`; `census.go` repeats them with the source named.

| Key | Type | Meaning |
| --- | --- | --- |
| `tunn:rooms` | hash | room id → revision. The complete room index (`HLEN` = room total). |
| `tunn:room:<id>` | string | the room JSON (`store.Room`): id, created, rev, members. |
| `tunn:key:<pubkey>` | string | pubkey → room id index. |
| `tunn:node:<pubkey>` | string | a node lease, TTL 30 s (`mesh.leaseTTL`). A lease existing = the node is online. |
| `tunn:edge:<edgeID>` | string | that edge's inter-edge address, TTL 30 s. |
| `tunn:edge:<edgeID>:nodes` | set | the node keys the edge holds, TTL 30 s. |
| `tunn:pair:<secret>` | string | a pending browser/invite claim, short TTL. |
| `tunn:events` | pub/sub | room-rev change events (`store.RedisEvents`). |

A `SCAN tunn:edge:*` matches both `tunn:edge:<id>` and `tunn:edge:<id>:nodes`;
census splits the `:nodes` suffix off before it counts an edge.

Public keys are **never exposed**: the JSON carries the SHA256 fingerprint
(`ssh.FingerprintSHA256`) and the member name, never the key.

## Read-only

Every command census issues passes an allowlist (`guard.go`), implemented as a
go-redis `Hook` installed on the one client it uses — so there is no code path
that bypasses it. Anything else is refused before it reaches Redis.

```
SCAN  GET  MGET  HGET  HMGET  HGETALL  HLEN  EXISTS  TYPE
TTL  PTTL  SCARD  SMEMBERS  INFO  PING  SUBSCRIBE  UNSUBSCRIBE
```

`SUBSCRIBE`/`UNSUBSCRIBE` are allowed only for the events channel. The driver's
connection handshake (`HELLO`, and a legacy `AUTH`/`SELECT` when the URL sets
credentials or a database) is admitted so a reconnect survives; those touch no
key. There is **no `KEYS`**: listings are always `SCAN`, so a large keyspace is
never blocked and a write is impossible.

The unit tests assert that `SET`, `DEL`, `FLUSHALL`, `HSET` and `EVAL` are all
refused, and that a refused command never reaches Redis.

## Run

```sh
CENSUS_REDIS_URL=redis://127.0.0.1:16379 make census
# or
CENSUS_REDIS_URL=redis://127.0.0.1:16379 go run ./web/census
```

- `CENSUS_REDIS_URL` — **required**. The Redis URL (carries the password). It is
  never logged in full (only `scheme://host` is) and never sent to the browser.
- `CENSUS_ADDR` — listen address, default `127.0.0.1:8787`. Localhost by
  default; the page is not reachable from the network unless you say so.

Then open <http://127.0.0.1:8787>. The page auto-refreshes every ~5 s, counts
each node's lease TTL down client-side, and greys a row as it nears expiry.

## Reaching Redis

The Redis endpoint is private, so reach it over the platform's ssh channel
rather than the VPN. Two recipes, both with placeholders:

**Primary — ride the ssh channel (no VPN).** On the operator's machine:

```sh
socat TCP-LISTEN:16379,fork,reuseaddr EXEC:'fly ssh console -a <app> -C "socat - TCP:<redis-host>:6379"'
```

then point census at the local end:

```sh
CENSUS_REDIS_URL=redis://127.0.0.1:16379 make census
```

**Alternative — the platform's own proxy:**

```sh
fly redis proxy <name>
```

which prints a local URL to use as `CENSUS_REDIS_URL`.

## Non-goals

- **Per-node session counts** live only on the edge that holds the node
  (`NodeInfo.Streams`); they are not in Redis.
- **Rate-limit counters** are in-process on each edge; they are not in Redis.
- **Terminal content** is never in Redis.
- No writes, ever — this tool cannot change fleet state.
