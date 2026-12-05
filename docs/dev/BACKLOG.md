# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-12-06

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-M*.md` with a real
scope and phases. Shipped plans are in [`archive/`](archive/); there is no active milestone.

---

## Node web apps from the browser

The browser relay carries **terminals only** (`StreamWeb` Noise streams to a
shell/port); it does not terminate HTTP, so a web app on a node (an ordinary
dev server) is not reachable from the browser web app. Why that is hard,
recorded so it is not re-derived:

- An app needs a **real HTTP origin** — storage, cookies and site isolation all
  hang off it — and that origin cannot be the browser app's. Same-origin means
  the node's app (which may include a terminal) can read and attack the UI's
  storage and cookies, and the two cookie jars merge. So each app needs a
  **distinct** origin, and there are only two sources: a server-side
  (sub)domain, or a client-side local proxy.
- There is no third way: a browser page cannot listen; a Service Worker cannot
  cross origins; a sandboxed iframe plus same-origin SW interception fails the
  isolation requirement (drop `allow-same-origin` and the parent's SW no longer
  controls its fetches).

So it is a **pick two** of: *zero-install browser* / *no per-app domain* /
*arbitrary web apps*.

Given "no domain + no new app", the answer is a **local helper** — the `tunn`
CLI, already present wherever SSH is:

- **`ssh -L` (the old `tunn open`)** → the browser opens
  `http://localhost:<port>`. No domain, end to end, still a secure context;
  costs: ports instead of names, and every app shares the `localhost` cookie
  jar.
- **Local SOCKS + browser proxy config, `.tunn` fake TLD** — each
  `<node>.tunn` is its own site (per-node isolation for free); `.tunn` is not
  a real domain and never touches DNS; costs a little browser proxy setup.

Both avoid server-side plaintext and need no new app. The mobile shell (below)
is this same idea on mobile (`-L` + a WebView local listener).

Zero-install **and** arbitrary apps means a domain gateway is unavoidable — a
per-app subdomain on the relay that terminates the app's HTTP — and that is
rejected: the relay would hold plaintext and stop being blind. The only
carve-out is a first-party app, which the page could render by speaking
HTTP/WebSocket over the existing Noise stream itself — a mini-proxy, not a
generic mechanism.

Recommendation: SSH stays the substrate; the browser relay stays terminal;
node web apps go through a local `-L`/SOCKS helper.

**Out of scope: becoming service discovery.** "Node reports app/port → list →
client discovers → connects → names it" is the shape of etcd / Consul / K8s
services. tunn.sh is a registry of *nodes* plus policy (`Mesh`, `Allowed`),
not of *services*; the blind relay, per-target `Allowed` and session semantics
are not a service mesh. This pull is a **brake signal, not a roadmap**. The
precedent is in the repo: the first half shipped — `hello.apps` / `caps`, the
node-side app probe listed in the TUI — and it was deliberately removed
(`5e909fc` "remove local app detection; `ssh -L` reaches any loopback port").
Once forwarding was generic, per-service detection stopped earning its keep.
Service reachability stays with the user/agent: know the port, `ssh -L` it —
no catalog, no naming layer.

---

## Local HTTP access to any room node (connect daemon)

Reaching a node's HTTP app today is a per-port `ssh -L` (`tunn open`) and then
`http://localhost:<port>` — the most-annoying gap (above). Generalize *one `-L`
per port* into **one loopback listener for the whole room**, owned by the
connect daemon already on the machine.

**Shape.** The daemon listens on a fixed high loopback port and routes by
hostname:

```
http://<port>.<node>.tunn.localhost:<daemon-port>/
```

`<port>` is the target's loopback port, `<node>` its room name; the daemon
parses `Host` (or SNI) → opens the **existing** session to that node → the node
dials `127.0.0.1:<port>` (its `forward`, already there). Upstream is the
existing `ssh -J` / `direct-tcpip` path, so the only new code is the listener +
a `Host`/SNI parser + dispatch — no relay or node change.

**No WG, no mesh, no TUN/netstack/netfilter.** It is a session-plane feature:
the daemon already holds a relay session to every node it may reach. Mesh stays
the L3 story (arbitrary protocols, subnets); this covers HTTP/HTTPS/WS for
every node, peer or not.

**Why `*.localhost`.** Browsers are not the only resolver that maps it: on
macOS the system resolver returns `::1` **and** `127.0.0.1` for
`9090.nonpeer.tunn.localhost` (`getaddrinfo`), so `curl`, Go and agents work
too. `*.localhost` and `127.0.0.0/8` are both "potentially trustworthy" (W3C
Secure Contexts §3.1), so plain HTTP is already a secure context — no cert, no
CA. The fixed high port avoids taking `:80`/`:443`, which collide with local
services and need privilege.

**Bind both stacks.** `*.localhost` resolves to `::1` and `127.0.0.1`; the
listener must bind both, since Happy Eyeballs picks either.

**Caveats.**

- HTTPS: plain HTTP is already a secure context, so prefer it; `https://<name>`
  would need a certificate valid for `9090.nonpeer.tunn.localhost` (a local
  CA) — don't unless forced.
- Linux: `*.localhost` via the OS resolver depends on
  `nss-myhostname`/`systemd-resolved`; browsers handle `.localhost` themselves,
  so the browser path is the guarantee.
- Security: this is the daemon's **first listener** (it is outbound-only
  today). Once open, any local page can `fetch()` any node in the room — the
  `daemon-local-forward` boundary. Gate with a per-node open action, or a
  one-time token in the name.

Related: the section above, "Mobile access", `internal/node/daemon.go`;
loopback resolution measured 2026-11-28.

**Update 2026-12-03 — named access vs Tailscale; https only if forced.** Re-derived
and widened in the `laptop.tunn`-vs-Tailscale discussion. Design of record for the
https branch: card `t_5f961d7f` (blocked; do not start).

- **Named access is equivalent to Tailscale's named access** on every axis that
  matters here: a stable name per node; the port in the name is the service's own
  port (no mapping); plain http by default; end-to-end encryption with the relay
  seeing metadata only; automatic reconnect. **Three structural differences:**
  (a) the *scope* of the name — Tailscale's resolves OS-wide (any app, Safari,
  curl), ours only inside our own client and proxy; (b) reach — it is L3 (any
  protocol, subnet routes, exit nodes), we are loopback plus an allow-list;
  (c) it has an https switch (`serve` plus certs, which publishes machine names to
  Certificate Transparency), and we have none.
- **So local web apps are a wash, not an opportunity.** The only case with real
  volume is the **dev server** ("see it from my phone while I work on that
  machine"), and there we neither gain nor lose against Tailscale. **Investment
  level: maintenance only.** The one structural edge is the one Tailscale cannot
  have — we own the terminal, so "the dev server printed a URL, one tap in our
  browser" — and that edge **already ships**: the terminal extracts a printed URL,
  rewrites a loopback host to the node's name (`http://localhost:5173` ->
  `http://box.tunn:5173`) and offers open-in-room-Browser / external / copy
  (`flutter/lib/features/terminal/domain/terminal_url_extractor.dart` + the tap
  handler in `terminal_page.dart`; OSC 8 links win, wrapped rows are rejoined,
  trailing punctuation is trimmed). One gap: an `https://localhost:*` URL is
  rewritten to `https://<node>.tunn:*`, which has no server today (the name is
  http-only — see the https branch below). `ssh -L` stays the universal fallback: we are
  "`ssh -L` automated".
- **Measured 2026-12-03** (evidence, not guesswork): iOS `WKWebView` has no
  service workers at all (Apple, 2025-02: no supported way to enable them);
  `app.ovis.sh/sw.js` is a real service worker (network-first navigation,
  cache-first content-addressed assets, so losing it costs offline, not
  correctness); `app.t3.codes/sw.js` serves `index.html` (no service worker), and
  its bundle branches on `window.isSecureContext` before using the Clipboard API,
  falling back to a "press Ctrl+C" hint. So the secure-context loss is graceful in
  both. The one hard friction is the **host check** in modern dev servers (Vite
  `server.allowedHosts`, Next `allowedDevOrigins`), which bites the same way under
  Tailscale.
- **https stays "only if forced"**, now with the price spelled out: our own CA, a
  node-generated key pair and CSR, a short-lived leaf pushed over the existing
  control channel, TLS terminated inside the node daemon on a channel it already
  accepts (no new listener, no new port), a dumb client that only forwards bytes,
  and a web view whose trust is limited to `*.tunn` and our CA. It buys a real
  secure context and host normalization for free; it buys **no** reach, **no**
  third-party OAuth and **no** passkeys. Excluded: wildcard private keys,
  termination at the edge, system-wide trust.

---

## Mobile access

A native app shell that wraps the existing `-L` forward in a WebView; apps
themselves stay on a generic `ssh -L`, with no per-app detection. A generic
SSH client whose home screen is the room's nodes and their loopback ports.

- **Transport:** embedded SSH client (SwiftNIO SSH on iOS, ConnectBot
  `sshlib` on Android). The same two hops every other caller makes: SSH to
  `tunn.sh` → `direct-tcpip` to the node → inner SSH → `direct-tcpip` to
  `127.0.0.1:<app port>`, i.e. an `-L` forward carried in the app.
- **Presentation:** one phone-local loopback listener per app; the WebView
  loads `http://127.0.0.1:<port>` (secure context for free, one origin per
  app). A random `HttpOnly` gate cookie per listener keeps other phone apps
  out.
- **Discovery:** node list from `info --json` — this app is the programmatic
  consumer that justifies the read-only listing.
- **Lifecycle:** iOS suspends sockets in the background → reconnect on
  foreground, never resend a draft (a wake, not a resend).
- **Identity:** device key in Keychain / Secure Enclave or Android Keystore,
  authorized as an admin key (or a future narrower "viewer" member). Host
  keys of tunn.sh and nodes pinned.
- Secure-context-only features (web push, PWA, mic, clipboard) replaced
  natively; SOCKS inside the shell possible but not needed.
- App Store guideline 4.2: must carry real native value (key management, host
  pinning, terminal). The submitted iOS build ships an in-app demo that makes
  the terminal and the file browser reachable with no room, key or node; the
  reviewer steps live in `docs/dev/app-review-notes.md`.
- Prior art: a mobile "SSH PC" mode (phone-side SSH client +
  `direct-tcpip` + WebView).
- Open: first platform (iOS / Android), same repo or separate.

---

## Spawn a node into a room

Stand up compute on demand and have it join the room as a node — a GPU box, a
beefy builder, a throwaway test host — then let it go.

**Why.** The star-mesh shape: a cheap always-on box runs the long-lived lead
agent, while the powerful nodes are bursty and come and go. Today a node
must already exist and be enrolled by hand; this is the missing "make me a
node" step.

**It is not a new concept.** A spawned node is an ordinary node: it runs
`ssh tunn.sh connect | sh` (the existing bootstrapper), appears in
`ssh tunn.sh info`, is reached per `Allowed`, and is dispatched to like any
other. Nothing downstream — agent skill, `-J`, port forwards, web terminal —
changes. The node note ("gpu: training") is how it advertises what it is for.

**One spawn group, one LAN.** Because we control placement, a spawn group for
one room/task lands in one private network (one provider, region, VPC/subnet).
That keeps the *workload's* node-to-node traffic on the LAN — NCCL/MPI,
dataset shuffling — instead of crossing the tunn.sh relay, which is the
concrete recovery of the relay-only bandwidth cost for spawned nodes. Scope
note: this is the *workload's* data plane (e.g. `AllReduce` between workers);
tunn's own reach is a separate path and can also take the direct route — see
"Direct is caller-agnostic" below. Cross-provider groups can't share a LAN
without peering/VPN, so the guarantee implies one provider + region per group.

**Skill consistency — bounded LAN-direct.** The agent skill must stay
one interface: `ssh tunn.sh+<name>` for every node, spawned or not. So the
same-LAN advantage is not exposed by giving the skill a second mechanism (e.g.
ssh the spawn group's private IP); it goes into the transport, transparently:
`Host tunn.sh+*` → `ProxyCommand tunn dial`, which races the LAN candidate against
the warm relay and falls back. LAN-direct here means exactly three pieces — a
node-side TCP listener, the candidate report, and the host-key pin — with **no
mDNS, no STUN, no punch, no QUIC**, used only where spawn
*guarantees* the same LAN. The agent's artifact/dataset traffic to a spawned
group then stays on the LAN instead of the relay, with no change to how the
agent addresses nodes.

**Direct is caller-agnostic.** The dialer lives wherever an ssh caller lives,
and `Allowed(caller, target)` does not care what kind of caller it is — so
node→node and admin→node use the identical path. A node installs the same
`tunn.sh+*` block on `tunn connect` (`sshconfig.go`), so `ssh tunn.sh+<peer>` from a
node goes through the same `tunn dial`. The only path that stays relayed is
the browser/web terminal: it is Noise over the WebSocket, not ssh, so there is
no ProxyCommand to replace (and device keys are rejected on direct-tcpip by
design).

**Enrollment is the crux.** Nodes enroll by having their key added as a node
member *before* they connect; there is no self-service join. Two shapes:

1. **Spawner pre-authorizes (MVP).** The operator generates a fresh keypair,
   adds its public key as a node member via the existing store API, injects
   the private key with cloud-init, and the box runs the normal bootstrapper.
   No new server primitive.
2. **Enrollment token (shipped).**
   This is the browser *pairing* flow, for a node: an admin mints a
   room-scoped, single-use, short-TTL code; the box runs `connect --code …`,
   files a pending join and waits; the admin approves the key in the TUI.
   Node-only, so a leaked code can't take over a room. It shipped as a
   standalone milestone (useful without spawning); this section keeps only the
   spawn-specific parts.

**Where the control lives.** Start client-side: the operator's TUI/web calls
the provider API with their own credentials (the server holds no cloud
secrets) and only *enrolls* the result. A server-side spawner is a product
decision, not a protocol one.

**Lifecycle is the hard part.** Ephemeral by default: a TTL and idle timeout,
with teardown that still fires when the control plane is down (a
self-destruct timer inside the box, in addition to the spawner reaping
provider-tagged instances). Orphans are the failure mode to design against.

**Safety.** Admin-only. Spend caps, provider tags carrying the room, and no
way for an ordinary member — or the agent — to spawn. An agent *requesting* a
spawn (a note/request the operator approves) is a much later step; auto-spawn
by an agent is not this idea.

**Open questions.** Provider abstraction (other cloud VM providers); instance
types incl. GPUs; ephemeral-only or also persistent; cost visibility; whether
the room records the spawn as an event.

---

## Lease TTL / refresh tuning (M-edge-network follow-up)

A node's presence in the mesh is a lease, `tunn:node:<key>`, with `EX 30`
refreshed every ~10s by the edge that holds the node. The refresh is batched
over `tunn:edge:<id>:nodes`, so it costs O(edges) commands, not O(nodes) —
which is why a shorter TTL is affordable. A clean disconnect deletes the lease
immediately; the TTL only covers a crash or partition, and 30s tolerates three
missed beats.

The pair is a **constant, not a design decision**, and it is settled —
**kept at `EX 30` / 10s.** Stopping the machine that held a node gave a
caller-visible outage of **≈2 s** (one fast `Connection closed`, then `ok`):
the node reconnected to the surviving edge, its newer registration replaced
the dead edge's lease, and the load balancer sent callers to the survivor. The
window is bounded by the node's reconnect and the load balancer, **not by the
TTL**. The earlier plan here — "`EX 20` halves the stale window; measure the
window on a machine stop and set the constant" — was wrong about the lever:
shortening the TTL adds Redis writes and shortens nothing a caller can observe.
The TTL only bounds how long a *ghost* lease lingers when a node never comes
back, and that costs a caller nothing: a dial to the dead edge fails and is
answered `offline`.

What would change our mind: a measured caller-visible window that tracks the
TTL, for example a node unable to reconnect while its old lease still routes
callers to a live but wrong edge; or ghost leases surfacing as user-visible
phantoms beyond the display-only phantom already accepted. Not a task
until one of those is observed.

Related: `docs/dev/loadtest.md`.

---

## Inter-edge stream window tuning

The inter-edge yamux session uses a 4 MB stream window,
against yamux's 256 KB default. A stream's throughput is bounded at
window/RTT, so 4 MB allows about 27 MB/s at 150 ms. This is a **constant,
not a design decision**: tune it once Phase 4 puts edges in different regions
and cross-region throughput can be measured. The node ↔ edge leg keeps the
default window, so it can still cap a spliced stream before the inter-edge
hop does. Raising that one is a node-client change.

Related: `internal/interedge/interedge.go` (`streamWindow`).

---

## Single-session bulk throughput over `ssh -J` (if we ever care)

Measured end to end: 3 MiB through `ssh tunn.sh+<node>` took
6–8 s, about 0.4–0.5 MB/s. The splice is **not** the cause: runs classified
from the `splice to`/`splice from` log lines took the same time spliced and on
the local fast path. The figure is RTT × the nested SSH channel window — the
node was also the measuring host, so each byte crossed the Pacific twice. If
bulk copies through tunn.sh ever matter, the levers are the node ↔ edge and
nested-SSH windows, not the inter-edge hop. Trigger: a user complaint about
`scp`/`rsync` speed through a node.

Related: `docs/dev/loadtest.md`.

---

## Placement policy: prefer the edge that already holds the target (Phase 4)

LiveKit's nodes report stats to Redis and a node selector picks where a room
lives: `utilization < sysload_limit`, then the region nearest the signaling
instance, then random — the region itself chosen by geo/latency-aware DNS. Ours
is decided by BGP anycast, which knows neither load nor where the target already
is, so a caller can land on an edge that does not hold their node. Worth a
placement policy once there is a choice: prefer an edge that already holds the
target, then the least loaded edge in the caller's region. Trigger: Phase 4,
when there is more than one edge to choose between.

Related: `docs/dev/archive/M-edge-network.md` §4.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
distributed <https://docs.livekit.io/transport/self-hosting/distributed/>.

---

## A draining edge refuses new connections instead of rerouting them (Phase 4 follow-up)

Measured: about 5 s into a machine's drain,
two new `ssh -J` connects both failed in about 0.25 s with `Connection closed
by …`, and the edge proxy logged `instance refused connection … 0.0.0.0:2222`
twice for that machine. The load balancer keeps sending new connections to a
machine that is still `started`, and it did not retry them on the sibling.
(A connect about 1 s into the same drain succeeded; it logged no splice line,
so it most likely landed on the other machine — inferred, not shown.)

A fast refusal is the better of the two failure modes: the client retries and
lands on the healthy machine, instead of being handed a session that dies at
the bound. The window is only as long as the drain — 152 ms when idle — so the
common deploy case is invisible; it shows only when live sessions hold the
drain toward its 8 s bound.

Possible improvement, **to be measured, not assumed**: fail the health check
at drain start and see whether the proxy takes the machine out of routing
sooner. Today's checks run every 15 s, and we do not know how quickly the proxy
acts on check state. Trigger: a user-visible complaint about refused connects
during deploys, or a deploy cadence that makes drains with live sessions
common.

Related: `docs/dev/archive/M-edge-network.md` Phase 4 (graceful drain);
`internal/server/drain.go`.

---

## Ports and firewall reference

Our ports are scattered: `:22` (raw SSH) and the relay's `:443`/`:8080` in the
operator runbook, the SSH-over-443 path in
`docs/dev/archive/M-ssh-443.md`, and the inter-edge `:7443` only in
`docs/dev/archive/M-edge-network.md`. There is no single list, and the runbook
says nothing about firewall rules. LiveKit keeps a dedicated page of required
ports and suggested firewall rules. Worth one table once the inter-edge listener
is real.

Probing pitfall for that table: the edge completes the TCP handshake
on **any** port of the app's IP, so a bare `connect()` success does not mean a
port is exposed. Send data and read a line. Measured: off-platform,
`:22` answers `SSH-2.0-tunn.sh` while `:7443` gives no reply in 4 s; from the
private mesh, `:7443` is reachable.

Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
ports and firewall <https://docs.livekit.io/transport/self-hosting/ports-firewall/>.

---

## Redis control-plane retry policy

**Done — both halves.** Every store read (`Redis.Lookup`, `Redis.Room`,
`Cache.currentRev`) and the boot `Ping` go through `readWithRetry`: 3 attempts
with growing per-attempt budgets (1/2/3 s) and fully jittered waits, retrying
only a Redis that did not answer (`internal/store/redis.go`;
`TestRedisStoreRead*`, `TestConnectRedisSilentConns`). The background cadence —
lease refresh, event resubscribe, pair poll — backs off with the one
`internal/redisretry` `Timeout` (10 s) and one `Policy` (a wait before each
attempt, fully jittered below a cap doubling from `Min` to `Max` over a
`Window`), so edges that fail in the same instant do not retry in lockstep
(`TestTwoEdgesDoNotRetryTogether`); a failed refresh is its own observable
state, not a silent slide to expiry (`redisDirectory.refreshState`).

**Still open:**

- With one bound (`redisretry.Timeout`, 10 s) the mesh's worst-case stalled
  operation grew from 3 s to 10 s — still a fraction of the 30 s lease TTL but
  a smaller margin than before. Revisit if a stalled mesh call is ever seen to
  cost a lease.
- While the store cannot be read, a revocation cannot be enforced: the
  caller-session re-check keeps sessions through an outage (correct and
  fail-closed). Seen mid-drain as `ssh -J: re-check:
  the room directory is unavailable … keeping 1 session(s)`.

Related: `internal/mesh/redis.go`, `internal/pair/redis.go`,
`internal/store/redis.go`, `internal/redisretry`.

---

## Boot Redis budget (Phase 4 follow-up)

An edge once exited at boot twice in a row with `startup: redis: read
tcp […]: i/o timeout`, on an image whose
`store.ConnectRedis` already retries its `Ping` through `readWithRetry`; the
platform restarted it and it was healthy about 4 s later. The suspicion was that a
connection-level stall escaped the 1/2/3 s attempt budgets and hit the 5 s
socket timeout. Measured, it does not: a proxy that accepts and never sends a
byte (`TestConnectRedisSilentConns`, `internal/store`) shows the handshake
read is bounded by each attempt's budget. Redis silent on the first fresh
connection → connected at ~1.1 s (2 connections); on the first two → ~3.1 s
(3); on all three → exit at ~6.6 s (3) with the production error string. go-redis
sets the socket deadline to the earlier of the context's and `ReadTimeout`, so
an attempt budget's expiry reads as a `net` `i/o timeout` too. So that edge saw
Redis silent for ~6.5 s on three fresh connections, on each of two boots.
Suspected cause: a rolling deploy reconnecting every edge at once.

Option: give the boot its own, longer budget (its own constant, not
`redisTimeout`), e.g. per-attempt 1/2/3/4/5 s, ≈ 16 s worst case, so a boot
rides out a longer silence. Declined for now: exiting fast and letting the
platform restart the machine already recovered it in seconds, and a wider
window only makes the exit on a real outage slower. Trigger: boots failing
often enough that the restart loop itself costs more than a longer wait.

Related: `internal/store/redis.go` (`ConnectRedis`, `readWithRetry`); the
retry-policy entry above.

---

## Splice write path: flush interval and per-kind buffers

LiveKit's config names two bounds we leave implicit: a write-coalescing window
(`batch_io` — flush when the queue reaches `batch_size` or `max_flush_interval`
elapses) and a per-stream packet buffer (`packet_buffer_size_video` /
`packet_buffer_size_audio`), i.e. video and audio do not share one number. Our
equivalents are a single `4 MB` inter-edge window constant
and whatever the copy path does per write. Absorb: size the window per stream
kind — a terminal stream and a bulk stream do not want the same buffer — and
consider an explicit small flush/coalescing window if the splice turns out to
trade syscalls for latency. Trigger: once the splice exists and can be
measured.

Related: `internal/interedge/interedge.go` (`streamWindow`).
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
server config sample <https://github.com/livekit/livekit/blob/master/config-sample.yaml>.

---

## One round trip for a remote splice's grant and lease (Phase 4) — resolved

A remote splice used to read Redis twice on the caller's edge, in sequence: the
grant's `HGET tunn:rooms <id>` revalidation (inside `store.Cache.Lookup`), then
`GET tunn:node:<key>` to find the holding edge. Both are gone from the warm
path: `Lookup` serves a hit from RAM while the cache is live, and
`redisDirectory.holder` serves the holder from the live presence view, so a
warm cross-region splice pays no grant or lease round trip at all and the
pipelining question is moot.

What replaced the synchronous revalidation is a bounded pubsub
eventual-consistency contract: a revocation, downgrade or close made on another
edge is seen once its `room.changed` is applied (≈100 ms cross-region), and the
live sessions of the affected key are torn down by the mesh's own reconcile,
from the same event. A silently blackholed Redis is bounded by the
subscription's PING watchdog (`pubsubPingInterval` / `pubsubPingTimeout`): the
unanswered PING takes the cache out of service within seconds, after which
every read goes through to Redis and fails closed.

Related: `internal/store/cache.go`, `internal/mesh/redis.go`,
`internal/mesh/redis_bus.go`, `internal/mesh/redis_lease.go`.

---

## Presence phantoms after an edge dies

Every edge keeps a presence view of the nodes the other edges
hold, rebuilt from the leases on every
(re)subscribe. An edge that dies without publishing `node.offline` leaves its
nodes "online" in `info` and the browser snapshot on the other edges until
they reconnect, the next resync, or a splice to them is answered `offline`
The phantom is accepted: a grant reads the view for the holder
(`redisDirectory.holder`) while it is live, so a phantom splice is attempted
and answered `offline`, which forgets the entry and falls back to the lease.
Each edge also rebuilds the
view from the live leases on a timer (`presenceResyncInterval`, default 60 s),
so a dead edge's nodes stop being shown once their leases expire — the timer,
not a heartbeat.

Related: `internal/mesh/redis.go` (presence view), `internal/mesh/mesh.go` `Online`.

---

## Per-machine env does not survive a deploy (operational pitfall)

A machine-level env override (set on a single machine rather than in the app
config) is **wiped by the next deploy**: a deploy re-applies the app config to
every machine. Measured: `TUNN_EDGE_ADDR` set that way was gone after the
deploy, and the process booted with `inter-edge: off`. The earlier
"deploy keeps it" observation predated the setting and never tested
this. Rule: anything machine-specific must be either **derivable at boot**
from one fleet-wide value, or **re-applied after every deploy** — never set
once per machine and assumed to stick. Today's resolution for the inter-edge
address is the former: `TUNN_EDGE_ADDR=auto` resolves the host's single ULA
(`fc00::/7`) on `:7443` and refuses when ambiguous. Trigger: the next
per-machine setting anyone proposes.

Related: `internal/interedge` `ResolveAddr`.

---

## Open questions: server-API muxers (`herdr-core` / `rex`), ADE/ACP, self-hosting

Recorded 2026-12-04 from a design discussion. **Nothing in this section is settled** — it
records the open questions with the current leaning and the evidence behind it, so a later
pass starts from the argument rather than re-deriving it.

Leaning (mzh, 2026-12-04; a leaning, not a decision): tunn.sh goes **TUI-first** — it owns
reach/resume (`tunn.sh+<node>`), the attach loop, and node-side agent metadata (`OSC 7501` +
local harness/transcript resolution), while process persistence and layout stay with the
host's session manager. Two things stay explicitly **open**: (a) whether tunn.sh should ever
own sessions itself (a session supervisor holding the process, vs. renting a muxer), and
(b) how much of the ADE/ACP world is a backend to integrate versus a competitor to sit
beside. "Don't build a full muxer" (panes, split layout, terminal emulation/reflow) is a
hypothesis to test, not a settled rule.

Newer runtimes split the server/API from the UI, which separates listing from interactive
attach — that split is the concrete thing to reason about:

- **`herdr-core` (`hc`):** A separate runtime from the `herdr` TUI (agents/sessions are not
  shared, by design; whether the TUI moves onto core is still *open upstream*). Its model is
  flat (`machine/terminal`; no workspaces/tabs/panes) and status is `OSC 7501` only. Unlike
  `rex`, `hc` already ships an interactive PTY attach command (`hc attach <id>`, with
  `--history` / `--observe`), so a first cut needs no new protocol client — `hc ls --json` +
  `hc attach` fits the existing `herdrAttach` loop (cost: `ctrl+\` detach, a fork per tab
  switch, polling for status). A `protoSource` over `hc connect` OpenRPC
  (`terminal.attach` framed stream + `events.subscribe`) would remove those, at the price of
  a pinned, probed (`hc schema`) dependency while the API is `0.x` preview.
- **`rex` (Superlogical):** Keeps a `session → window → block` hierarchy (its core does have
  the levels; `hc` does not), but CLI `rex attach` is print-only (`attachable: false` in
  `internal/node/muxer.go`). Listing works via CLI (`--json`); interactive attach needs a
  `protoSource` speaking its revision-negotiated server API and `data.connect` WebSocket
  (`rex.data.terminal.v1`) — unless upstream adds an interactive CLI attach.
- **ADE / ACP-first tools** (Paseo, T3 Code, Orca, and the vendors' own apps): they spawn and
  own agent threads rather than attachable terminals, and mostly expose CLI list commands
  (`paseo agent ls`, `t3 thread list`, `orca worktree list`) but no terminal to attach. If
  surfaced at all, treat them as read-only list/attention sources, not muxer providers — but
  whether that is the right call is **open**.

Candidate boundaries **if** integration happens (proposed, not decided):

- **`Tab` stays the sole client-visible unit** (one attachable unit: tmux/zellij tab, herdr
  pane, hc terminal, rex block); vendor layout trees and split geometries are not mirrored.
- **Agent conversation/status stays independent of the muxer provider** (node-side `OSC 7501`
  / protocol status + local transcript resolution); neither `hc` nor `rex` exposes ACP-level
  structured turns, so that layer has to be a node-side concern either way.

Trigger: revisit when `herdr-core` adoption or an ADE's API warrants it; `hc` can go in as
`hc ls` + `hc attach` on the existing loop, a `protoSource` only if `rex` (or `hc connect`
streaming) needs it.

Related: `internal/node/muxer.go`, `internal/node/herdr_attach.go`,
`internal/node/session.go`, `internal/node/state.go`, `internal/node/osc7501.go`.

---

## Technical debt backlog (2026-12-06 triage)

Deferred items from the December 2026 codebase-wide technical debt review — worth doing, not urgent:

- **Split monolithic high-churn packages and Flutter god widgets**: `internal/node` (10.5k+ LOC; `session.go`, `node.go`) and `internal/dial` (9.3k LOC; `race.go` vs `relayfirst.go`, dual CLI/embedded relay & signal stacks); Flutter `browser_page.dart` (3.3k LOC), `terminal_keyboard_bar.dart` (1.5k), `terminal_session_controller.dart` (1.2k), `theme_sheet.dart` (1.1k), `terminal_files_panel.dart` (1.1k), `room_shell.dart` (800).
- **Consolidate Go ↔ Dart FFI symbol exports and loader**: Derive `tunn-exports.txt`, `build_tunn_dial_ios.sh`, `release-ios.sh`, and Xcode `-Wl,-u` flags from a single source of truth; merge duplicated dylib-loading boilerplate in `TunnDialLibrary` and `TunnSocksLibrary`; evaluate `ffigen` / Dart DL ABI verification for `cmd/libtunn/dart_dl.go`.
- **Unify Go/Dart protocol codecs & agent crypto**: Move `RoomAgentsBlob` unsealing/validation into `cmd/libtunn` (dropping `room_agents_codec.dart` and the `pinenacl` dependency) or add shared cross-language golden JSON contract tests for `RoomInfo`, `TermState`, `NetcheckResult`, and `PingResult`.
- **Replace timing-coupled Go tests and package-global seams**: Reduce the ~150 `time.Sleep` calls across Go tests in favor of condition-polling / channel signals, inject dependencies via struct options instead of mutating package globals in `internal/node/node.go` and `internal/dial/signalproxy.go`, and enable `t.Parallel()`.
- **Fix macOS-local Go unit test portability**: Resolve the 5 macOS-only test failures (`internal/dial/sync_test.go` `/var` vs `/private/var` symlink, `internal/node` `TestStartDetachedRunsInItsOwnSession` and `TestPtySSHTTY`).
- **Structured server logging & basic metrics**: Migrate `cmd/tunn.sh`, `internal/server`, `internal/mesh`, and `internal/edgehttp` from `log.Printf` to stdlib `log/slog`, and expose basic runtime/splice/cache metrics via `expvar` or `/metrics`.
- **Flutter package metadata & third-party fork hygiene**: Rename `pubspec.yaml` package from `conduit` and update its description, document/upstream `dartssh2_conduit` and `conduit_vt` fork deltas, remove the private `markdown_engine_flutter/src/built_in_mermaid.dart` import when exported upstream, and parameterize `GOARCH` in `flutter/tool/build_tunn_dial.sh`.
- **Theme palette file & Flutter `material_ui` migration**: Split `flutter/lib/core/theme/app_palette.dart` (1.5k LOC) if palette churn grows, and migrate `package:flutter/material.dart` imports to `package:material_ui/material_ui.dart` once the ecosystem stabilizes.

---

## Dropped ideas

Considered and consciously not done. Kept so they are not re-derived — each
carries why it was dropped and what would revive it.

### Tell a revoked caller why its session closed (node client) — dropped 2026-11-28

Revoking a caller's key closes its live `ssh -J` / `-L` / `tunn.sh open` session
at the edge that granted it, and the caller
sees only `Connection to … closed by remote host.` — like a network drop. A
node-side `SSH_MSG_DISCONNECT` with a reason ("key revoked") would say why.
**Dropped:** every option that meets the goal costs more than the diagnostic is
worth.

- **No public API.** `golang.org/x/crypto/ssh` exposes no way to send
  `SSH_MSG_DISCONNECT` on an established connection: `(*ServerConn)` offers only
  the `Conn` interface, and `disconnectMsg` / `mux.sendMessage` /
  `transport.writePacket` are unexported, with the TODO still open
  (`connection.go:72-74`). Verified absent in v0.57.0 and v0.59.0. Delivering it
  needs a fork of the package or vendoring it (~20k lines); `//go:linkname` is
  blocked by Go 1.23+ `-checklinkname` and is unreviewable anyway.
- **The granting edge races it anyway.** On revocation the edge closes the
  caller's channel first — `internal/server/server.go:689`
  (`go func(){ ch.Close(); stream.Close() }()`). Edge and node react to the same
  `room.changed` in different processes, so the node's packet cannot reliably
  reach the client first; a reliable reason needs the edge changed too, beyond a
  node-only scope.

Revival trigger: if upstream lands the proposed `Disconnect` method on `Conn`,
this becomes a routine node change. A zero-cost alternative covering the
`tunn.sh open` client (not the bare `ssh -J`) — print a hint when the remote
closes the connection — was left undone with it.
