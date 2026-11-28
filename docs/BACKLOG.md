# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-11-28

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-M*.md` with a real
scope and phases. Shipped plans are in [`archive/`](archive/); there is no active milestone.

---

## Node web apps from the browser

The browser relay carries **terminals only** (`StreamWeb` Noise streams to a
shell/port); it does not terminate HTTP, so a web app on a node (Ovis, a dev
server) is not reachable from `app.tunn.sh`. Why that is hard, recorded so it
is not re-derived:

- An app needs a **real HTTP origin** — storage, cookies and site isolation all
  hang off it — and that origin cannot be `app.tunn.sh`'s. Same-origin means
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
carve-out is a first-party app (Ovis), which the page could render by speaking
HTTP/WebSocket over the existing Noise stream itself — a mini-proxy, not a
generic mechanism.

Recommendation: SSH stays the substrate; the browser relay stays terminal;
node web apps go through a local `-L`/SOCKS helper.

**Out of scope: becoming service discovery.** "Node reports app/port → list →
client discovers → connects → names it" is the shape of etcd / Consul / K8s
services. tunn.sh is a registry of *nodes* plus policy (`Mesh`, `Allowed`),
not of *services*; the blind relay, per-target `Allowed` and session semantics
are not a service mesh. This pull is a **brake signal, not a roadmap**. The
precedent is in the repo: M3 built the first half — `hello.apps` / `caps`, the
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
  foreground, never resend a draft (Ovis's `SshTunnel.wake` behaviour).
- **Identity:** device key in Keychain / Secure Enclave or Android Keystore,
  authorized as an admin key (or a future narrower "viewer" member). Host
  keys of tunn.sh and nodes pinned.
- Secure-context-only features (web push, PWA, mic, clipboard) replaced
  natively; SOCKS inside the shell possible but not needed.
- App Store guideline 4.2: must carry real native value (key management, host
  pinning, terminal).
- Prior art: Ovis's mobile "SSH PC" mode (phone-side SSH client +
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
`ssh tunn.sh connect --daemon | sh` (the existing bootstrapper), appears in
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
2. **Enrollment token (→ [`archive/PLAN-M7.md`](archive/PLAN-M7.md), shipped).**
   This is the browser *pairing* flow, for a node: an admin mints a
   room-scoped, single-use, short-TTL code; the box runs `connect --code …`,
   files a pending join and waits; the admin approves the key in the TUI.
   Node-only, so a leaked code can't take over a room. M7 shipped this as a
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

**Open questions.** Provider abstraction (Fly / Hetzner / AWS / GCP); instance
types incl. GPUs; ephemeral-only or also persistent; cost visibility; whether
the room records the spawn as an event.

---

## A room-level first-party app (kanban@tunn.sh first)

The one carve-out in "Node web apps from the browser" is a **first-party app** —
Ovis, rendered by our own page speaking HTTP/WebSocket over the existing Noise
stream: a mini-proxy, not a generic mechanism. That carve-out is **node-level**
today — the app runs on a node and the page renders it. This idea is the same
carve-out one level up: a first-party app whose scope is the **room**.

The case: a **kanban** that every member of the room works — one board, one
address, state that belongs to the room. `kanban@tunn.sh` names exactly that.

**Why not lower.** A node app is reached per port and dies with its node; rooms
spawn and discard nodes (above), so a board cannot be a node app, and it is shared
by the members rather than owned by a box. A front-door command (`connect` /
`info` / `download` / `ssh-config`) is the relay talking *about* the room, not the
room running something.

**Why first-party is what makes it cheap.** The blocker recorded above is origin
isolation: an arbitrary node app cannot be rendered by `app.tunn.sh`'s page
(cookies, storage, a terminal — same origin), which is why third-party apps would
need a domain gateway, and that is rejected because it un-blinds the relay. A
first-party app is not third-party content: our page rendering our app needs no
new origin, no per-app subdomain, no gateway, and the same-origin objection does
not arise. What it does need is **state** somewhere — the carve-out so far covers
*transport* (the mini-proxy over the Noise stream), and this app is the first to
need the carve-out to cover storage as well.

**Carrier.** The room page renders it and the room control socket
(`/v1/control`) pushes it — no new endpoint, no new auth, live for every member.
Its state must not ride the room record: `Room` is one CAS-rewritten blob behind
the mesh cache, so a card write that bumped its rev would make every edge refetch
the whole room — it wants its own key and its own `room.changed`-shaped fan-out.

**The step to take on purpose.** This would be the first **application data** the
relay owns: today the registry is keys, names, notes and policy, and card *text*
is content. The blind-relay invariant is about session payload, not the registry,
so `deps_test.go` would not object — but "the relay holds the room's work items"
is a new class of thing for it to hold, and that is the real decision here.

**What it is not.** Not service discovery — no node advertises a port to be
catalogued. And not a member with a key: it should not enter the member list and
the rev / `UniqueName` machinery as a fake member.

**What would say not yet.** One operator's agent on one box is served by a local
board; the trigger is a room actually sharing one — a second agent in the room, or
a room two people work.

**Open questions.** Whether room-level first-party *state* belongs in the relay at
all, or only the render does (the board living on the room's designated node, with
the page as a client of it); the card model (id, title, body, status, owner,
updated); write policy (any member, or admin-only); retention of done cards; and
notification — poll on the control socket, or a real push to members' agents.

Related: the first-party carve-out and "Local HTTP access to any room node" above;
`docs/M-observability.md` P1; `internal/store/store.go` (`Room`, `Member`,
`Access`) and `internal/store/redis.go` (`commitRoom`, `room.changed`);
`internal/webproto/webproto.go` (`PathControl`); `internal/server/server.go`
(`handleSession`).

---

## Lease TTL / refresh tuning (M-edge-network M10 follow-up)

A node's presence in the mesh is a lease, `tunn:node:<key>`, with `EX 30`
refreshed every ~10s by the edge that holds the node. The refresh is batched
over `tunn:edge:<id>:nodes`, so it costs O(edges) commands, not O(nodes) —
which is why a shorter TTL is affordable. A clean disconnect deletes the lease
immediately; the TTL only covers a crash or partition, and 30s tolerates three
missed beats.

The pair is a **constant, not a design decision** (`PLAN-M10` §5).
**Measured and settled in `PLAN-M11` M11.5 (2026-11-27, M11-D28): kept at
`EX 30` / 10s.** Stopping the prod machine that held a node gave a
caller-visible outage of **≈2 s** (one fast `Connection closed`, then `ok`):
the node reconnected to the surviving edge, its newer registration replaced
the dead edge's lease, and the load balancer sent callers to the survivor. The
window is bounded by the node's reconnect and the load balancer, **not by the
TTL**. The earlier plan here — "`EX 20` halves the stale window; measure the
window on a machine stop and set the constant" — was wrong about the lever:
shortening the TTL adds Redis writes and shortens nothing a caller can observe.
The TTL only bounds how long a *ghost* lease lingers when a node never comes
back, and that costs a caller nothing: a dial to the dead edge fails and is
answered `offline` (M11-D7).

What would change our mind: a measured caller-visible window that tracks the
TTL, for example a node unable to reconnect while its old lease still routes
callers to a live but wrong edge; or ghost leases surfacing as user-visible
phantoms beyond the display-only phantom M11-D27 already accepts. Not a task
until one of those is observed.

Related: `docs/archive/PLAN-M10.md` §5, `docs/archive/PLAN-M11.md` M11.5.

---

## Sign the tunn client (stable macOS identity) — implemented 2026-11-28

The client installs at one stable path (`$cache/tunn`), but was only
linker-signed ad-hoc (`codesign -dvv`: `Identifier=a.out`,
`TeamIdentifier=not set`), so its code identity (cdhash) changed on every build
and macOS's TCC could drop folder access across an upgrade. Done:
`make sign-clients` (via `scripts/sign-clients.sh`) gives `tunn-darwin-arm64` a
**Developer ID Application** signature (stable `sh.tunn.client` identifier +
Team ID, hardened runtime) using `rcodesign`, off-Mac, and the image is now
package-only — `Dockerfile` copies the signed client straight from `dist/`, so
no injection step is needed. The certificate stays operator-local.

**Notarization is not needed**: the client is delivered over SSH (a shell
redirect to `$cache/tunn`, so no `com.apple.quarantine`), and TCC's
folder-access identity comes from the Developer ID signature alone. Revisit
only if the client ever ships through a browser download, a `.pkg` or AirDrop.

Related: `internal/server/bootstrap.go` (the install block).

---

## Inter-edge stream window tuning (PLAN-M11 follow-up)

The inter-edge yamux session uses a 4 MB stream window (`PLAN-M11`
M11-D20), against yamux's 256 KB default. A stream's throughput is bounded at
window/RTT, so 4 MB allows about 27 MB/s at 150 ms. This is a **constant,
not a design decision**: tune it once Phase 4 puts edges in different regions
and cross-region throughput can be measured. The node ↔ edge leg keeps the
default window, so it can still cap a spliced stream before the inter-edge
hop does. Raising that one is a node-client change.

Related: `docs/archive/PLAN-M11.md` M11-D20, §2.3 (backpressure).

---

## Single-session bulk throughput over `ssh -J` (if we ever care)

Measured on prod 2026-11-27 (v62): 3 MiB through `ssh tunn.sh+<node>` took
6–8 s, about 0.4–0.5 MB/s. The splice is **not** the cause: runs classified
from the `splice to`/`splice from` log lines took the same time spliced and on
the local fast path. The figure is RTT × the nested SSH channel window — the
node was also the measuring host, so each byte crossed the Pacific twice. If
bulk copies through tunn.sh ever matter, the levers are the node ↔ edge and
nested-SSH windows, not the inter-edge hop. Trigger: a user complaint about
`scp`/`rsync` speed through a node.

Related: `docs/archive/PLAN-M11.md` M11.5 (verified by hand), M11-D20.

---

## Edge load test and a published capacity table (PLAN-M11 follow-up)

The repo has functional e2e but no load test, so "is a cheap CPU enough for an
edge" is answered by argument, not measurement. LiveKit ships `lk load-test` and
publishes a table — pubs/subs, bytes/s in *and* out, packets/s, CPU% — measured
on a named reference instance, with the practical notes that the load generator
must run on a separate machine and needs `ulimit -n 65535`. Absorb the shape: a
load harness (real node binaries and many callers against one edge, or the
existing miniredis two-instance harness) plus a measured table of our own —
tunnels held, concurrent spliced sessions, MB/s, packets/s, CPU%, RSS — on a
named instance size. Trigger: M11.5, which already stands up the second machine
and tunes the lease TTL. Packets/s matters to us more than bytes/s: our cost is
syscalls, not parsing.

Related: `docs/archive/PLAN-M11.md` M11.5.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
benchmarks <https://docs.livekit.io/transport/self-hosting/benchmark/>.

**Landed locally (2026-11-28):** `e2e/loadtest` + `e2e/loadgen` behind `make
loadtest` stand up one edge on miniredis, connect real node binaries, and ramp a
separate generator process; the per-connection cost profile is in
`docs/loadtest.md`.

**Landed on Fly (2026-11-28):** the same harness in its remote shape
(`e2e/loadtest --redis --server`) on a second Machine, `scripts/loadtest-fly/`
for the generator image and the edge-side `/proc` sampler, one ramp per config in
`.prod/fly.load*.toml`. The table — `shared-cpu-1x` / 256 MB, tunnels held,
sessions, MB/s, packets/s, CPU%, RSS — is in `docs/loadtest.md`, with what sets
it: the instance's 6.25 %-of-a-core CPU quota, not the relay. Both apps and the
scratch Redis were destroyed after the run.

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

Related: `docs/archive/M-edge-network.md` §4; `docs/archive/PLAN-M11.md` §1.1.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
distributed <https://docs.livekit.io/transport/self-hosting/distributed/>.

---

## A draining edge refuses new connections instead of rerouting them (Phase 4 follow-up)

Measured in prod (v65, 2026-11-27): about 5 s into `8d3014aee52448`'s drain,
two new `ssh -J` connects both failed in about 0.25 s with `Connection closed
by …`, and Fly's proxy logged `instance refused connection … 0.0.0.0:2222`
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
at drain start and see whether Fly takes the machine out of routing sooner.
Today's checks run every 15 s, and we do not know how quickly the proxy acts
on check state. Trigger: a user-visible complaint about refused connects
during deploys, or a deploy cadence that makes drains with live sessions
common.

Related: `docs/archive/M-edge-network.md` Phase 4 (graceful drain);
`internal/server/drain.go`.

---

## Ports and firewall reference (PLAN-M11 follow-up)

Our ports are scattered: `:22` (raw SSH) and the relay's `:443`/`:8080` in the
operator runbook (`.prod/DEPLOY.md`), the SSH-over-443 path in
`docs/archive/M-ssh-443.md`, and the inter-edge `:7443` only in `docs/archive/PLAN-M11.md`
(M11-D5) and `docs/archive/M-edge-network.md`. There is no single list, and the runbook
says nothing about firewall rules. LiveKit keeps a dedicated page of required
ports and suggested firewall rules. Worth one table once the inter-edge listener
is real.

Probing pitfall for that table: on Fly, the edge completes the TCP handshake
on **any** port of the app's IP, so a bare `connect()` success does not mean a
port is exposed. Send data and read a line. Measured 2026-11-27: off-platform,
`:22` answers `SSH-2.0-tunn.sh` while `:7443` gives no reply in 4 s; from 6PN,
`:7443` is reachable.

Related: `docs/archive/PLAN-M11.md` M11-D5; `.prod/DEPLOY.md`.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
ports and firewall <https://docs.livekit.io/transport/self-hosting/ports-firewall/>.

---

## Redis control-plane retry policy (PLAN-M11 follow-up)

**The read path is done.** Every store read (`Redis.Lookup`, `Redis.Room`,
`Cache.currentRev`) and the boot `Ping` go through `readWithRetry`
(`internal/store/redis.go`, PR #44 and PR #47): 3 attempts with growing
per-attempt budgets (1 s, 2 s, 3 s) and fully jittered waits between them,
retrying only a Redis that did not answer. `store.ConnectRedis` sets the
go-redis bounds explicitly (`ContextTimeoutEnabled`, 5 s read/write, 3 library
retries). Tests: `internal/mesh` `TestRedisStoreRead*`, `internal/store`
`TestConnectRedisSilentConns`.

**The background cadence is done too** (this card). `internal/redisretry` is
the one place the operation bound and the retry shape live. `Timeout` (10 s) is
the single operation bound the store, the mesh and pair share — the mesh's old
3 s and the store's and pair's 10 s collapsed into one (a blocked read gives up
at it, `TestRedisBlockedReadBoundedByContext`). `Policy` is LiveKit's shape: a
wait before each attempt, fully jittered below a cap that doubles from `Min` to
`Max`, over a total `Window` past which the run gives up; `Jitter` spreads a
cadence that is otherwise healthy so edges do not refresh and poll on the same
tick. The lease refresh (`refreshPolicy`), the event resubscribe
(`resubscribePolicy`) and the pair poll all back off with that policy, so edges
that fail in the same instant do not retry on the same schedule
(`internal/redisretry` `TestTwoEdgesDoNotRetryTogether`). A failed refresh is
its own state, not a silent slide to expiry: the directory records the run of
failures (`redisDirectory.refreshState`) and logs its start, and a run that
reaches the window is logged as the edge losing its leases
(`TestRedisRefreshFailureIsObservable`).

Also open:

- Lockstep was the reason for the jitter; with one bound (`redisretry.Timeout`)
  the mesh's worst-case stalled operation grew from 3 s to 10 s, still a
  fraction of the 30 s lease TTL but a smaller margin than before. Revisit if a
  stalled mesh call is ever seen to cost a lease.
- Lowering the *incidence* of dead pooled connections (a `ConnMaxIdleTime` or
  TCP-keepalive reaper). A dead pooled connection is only detected after the
  5 s `ReadTimeout`; the read retry shortens that blip, it does not prevent it.
- While the store cannot be read, a revocation cannot be enforced: the
  caller-session re-check keeps sessions through an outage (M11-D29, correct
  and fail-closed). Seen in prod (v65, 2026-11-27) mid-drain as `ssh -J:
  re-check: the room directory is unavailable; try again shortly (i/o
  timeout): keeping 1 session(s)`; why that read timed out while the machine
  was stopping was not investigated.

Related: `internal/mesh/redis.go`, `internal/pair/redis.go`,
`internal/store/redis.go`; `docs/archive/PLAN-M10.md` §5.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
distributed <https://docs.livekit.io/transport/self-hosting/distributed/>; server
config sample <https://github.com/livekit/livekit/blob/master/config-sample.yaml>;
retry code in `livekit/livekit` `pkg/config/config.go` (defaults),
`pkg/routing/signal.go` (relay write loop), `pkg/service/rtcservice.go` (join
attempts).

---

## Boot Redis budget (PLAN-M11 / Phase 4 follow-up)

On 2026-11-28 `nrt` exited at boot twice in a row with `startup: redis: read
tcp […]:57564->[fdaa:1f:24f3:0:1::4]:6379: i/o timeout`, on an image whose
`store.ConnectRedis` already retries its `Ping` through `readWithRetry`; Fly
restarted it and it was healthy about 4 s later. The suspicion was that a
connection-level stall escaped the 1/2/3 s attempt budgets and hit the 5 s
socket timeout. Measured, it does not: a proxy that accepts and never sends a
byte (`TestConnectRedisSilentConns`, `internal/store`) shows the handshake
read is bounded by each attempt's budget. Redis silent on the first fresh
connection → connected at ~1.1 s (2 connections); on the first two → ~3.1 s
(3); on all three → exit at ~6.6 s (3) with the prod error string. go-redis
sets the socket deadline to the earlier of the context's and `ReadTimeout`, so
an attempt budget's expiry reads as a `net` `i/o timeout` too. So `nrt` saw
Redis silent for ~6.5 s on three fresh connections, on each of two boots.
Suspected cause: a rolling deploy reconnecting every edge at once.

Option: give the boot its own, longer budget (its own constant, not
`redisTimeout`), e.g. per-attempt 1/2/3/4/5 s, ≈ 16 s worst case, so a boot
rides out a longer silence. Declined for now: exiting fast and letting the
platform restart the machine already recovered `nrt` in seconds, and a wider
window only makes the exit on a real outage slower. Trigger: boots failing
often enough that the restart loop itself costs more than a longer wait.

Related: `internal/store/redis.go` (`ConnectRedis`, `readWithRetry`); the
retry-policy entry above.

---

## Splice write path: flush interval and per-kind buffers (PLAN-M11 follow-up)

LiveKit's config names two bounds we leave implicit: a write-coalescing window
(`batch_io` — flush when the queue reaches `batch_size` or `max_flush_interval`
elapses) and a per-stream packet buffer (`packet_buffer_size_video` /
`packet_buffer_size_audio`), i.e. video and audio do not share one number. Our
equivalents are a single `4 MB` inter-edge window constant (`PLAN-M11` M11-D20)
and whatever the copy path does per write. Absorb: size the window per stream
kind — a terminal stream and a bulk stream do not want the same buffer — and
consider an explicit small flush/coalescing window if the splice turns out to
trade syscalls for latency. Trigger: M11.4, when the splice exists and can be
measured.

Related: `docs/archive/PLAN-M11.md` M11-D20, §2.3.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
server config sample <https://github.com/livekit/livekit/blob/master/config-sample.yaml>.

---

## One round trip for a remote splice's grant and lease (Phase 4)

A remote splice reads Redis twice on the caller's edge, in sequence: the
grant's `HGET tunn:rooms <id>` revalidation (M11-D18, inside
`store.Cache.Lookup`), then `GET tunn:node:<key>` to find the holding edge
(M11-D6). They cannot share a pipeline today because the lease is keyed by
the node's key, which is known only once the cached room has named the
target. With Redis in the edges' region (M11.5, ≈1 ms) this is not
measurable; it becomes one cross-region RTT per connection once Phase 4 puts
an edge far from the primary. Collapsing them means the store learns about
lease keys (or the mesh about the cache's revalidation), which blurs the
`Room`/`Lookup` split M11-D22 settled — so it belongs with the Phase 4
cross-region control-plane design, not bolted onto the splice. Trigger: the
first edge in another region than the Redis primary.

Related: `docs/archive/PLAN-M11.md` §5.3, M11-D6, M11-D18, M11-D22.

---

## Presence phantoms after an edge dies (PLAN-M11 follow-up)

Every edge keeps a display-only presence view of the nodes the other edges
hold (`docs/archive/PLAN-M11.md` M11-D27), rebuilt from the leases on every
(re)subscribe. An edge that dies without publishing `node.offline` leaves its
nodes "online" in `info` and the browser snapshot on the other edges until
they reconnect, the next resync, or a splice to them is answered `offline`
(M11-D7). The phantom is accepted: no grant reads the view. Trigger: phantoms
observed lingering in practice; the cheap fix then is a resync on a timer, not
a heartbeat.

Related: `docs/archive/PLAN-M10.md` M10-D8, `docs/archive/PLAN-M11.md` M11-D27,
`internal/mesh/redis.go` (presence view), `internal/mesh/mesh.go` `Online`.

---

## Per-machine Fly env does not survive a deploy (operational pitfall)

A machine-level env override (`fly machine update --env K=V`) is **wiped by the
next `fly deploy`**: a deploy re-applies the app config to every machine.
Measured on prod 2026-11-27: `TUNN_EDGE_ADDR` set that way was gone after the
deploy, and the v57 process booted with `inter-edge: off`. The earlier
"deploy keeps it" observation (v52→v53) predated the setting and never tested
this. Rule: anything machine-specific must be either **derivable at boot**
from one fleet-wide value, or **re-applied after every deploy** — never set
once per machine and assumed to stick. Today's resolution for the inter-edge
address is the former: `TUNN_EDGE_ADDR=auto` resolves the host's single ULA
(`fc00::/7`) on `:7443` and refuses when ambiguous. Trigger: the next
per-machine setting anyone proposes.

Related: `docs/archive/PLAN-M11.md` M11-D5 (corrected), M11-D26;
`internal/interedge` `ResolveAddr`.

---

## Dropped ideas

Considered and consciously not done. Kept so they are not re-derived — each
carries why it was dropped and what would revive it.

### Tell a revoked caller why its session closed (node client) — dropped 2026-11-28

Revoking a caller's key closes its live `ssh -J` / `-L` / `tunn.sh open` session
at the edge that granted it (`docs/archive/PLAN-M11.md` M11-D30), and the caller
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
