# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-11-27

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-M*.md` with a real
scope and phases. Shipped plans are in [`archive/`](archive/); there is no active milestone.
[`M-edge-network.md`](M-edge-network.md) is a draft, unscheduled roadmap.

---

## P2P / NAT traversal — dropped

Considered at length, dropped 2026-11-26. The design (a `tunn dial`
ProxyCommand racing LAN/host candidates and punched QUIC paths against the
relay) held together, but nothing justified shipping it:

- The relay is the product: TCP/443, no UDP dependency, blind to content, and
  already the fallback for every hard NAT. Direct paths only bought
  latency/bandwidth for pairs that are not on the same LAN.
- That price was high — STUN + signaling + hole punching + QUIC (a `quic-go`
  dependency in the deliberately tiny client) — while symmetric NAT / CGNAT
  stay relayed anyway.
- The two things that made Tailscale feel better are out of scope by design:
  connection durability (the muxer — herdr/tmux — owns session state, so a
  dropped connection just reattaches) and the L3 fabric (tunn.sh carries
  authed sessions, not a network).
- Dropped with it: the LAN-direct increment (a node-side `net.Listen` plus a
  candidate / host-key report). It only helped co-located machines — not the
  star-mesh target case, where the agent box and the worker are remote and
  everything crosses the relay regardless. *Partly revived, scoped, for
  spawned same-LAN groups — see "Spawn a node into a room" below.*

Net: remote pairs stay relay-latency/bandwidth-bound and the relay is a
single point of failure — acceptable for the targeted workloads (interactive
shells, agent exec, port forwards).

---

## Local apps — dropped

Dropped 2026-11-26. Forwarding is finished at the generic
`ssh -L <port>:127.0.0.1:<port> -J tunn.sh <node>` — no per-app detection, no
allow-list; apps stay on `ssh -L`. The ideas that lived here — positioning vs
the apps' own relays and the browser app options (relay gateway, `tunn open`,
`tunn://`, `tunn browser`, native `.tunn` + SOCKS) — were explored and
dropped. The full text is in git history if ever needed. Mobile survived this
cull; see below.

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

Both avoid server-side plaintext and need no new app. The kept mobile shell is
this same idea on mobile (`-L` + a WebView local listener).

Zero-install **and** arbitrary apps means a domain gateway is unavoidable —
which is exactly why the dropped option A used per-app subdomains. The only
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

## Mobile access

A native app shell that wraps the existing `-L` forward in a WebView — the
one app-side idea kept after dropping "Local apps". A generic SSH client whose
home screen is the room's nodes and their loopback ports.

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

**Skill consistency — LAN-direct returns, bounded.** The agent skill must stay
one interface: `ssh tunn.sh+<name>` for every node, spawned or not. So the
same-LAN advantage is not exposed by giving the skill a second mechanism (e.g.
ssh the spawn group's private IP); it goes into the transport, transparently:
`Host tunn.sh+*` → `ProxyCommand tunn dial`, which races the LAN candidate against
the warm relay and falls back. That is the dropped LAN-direct increment
returning — but bounded: **no mDNS, no STUN, no punch, no QUIC**, only the TCP
listener, the candidate report, and the host-key pin, used where spawn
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

Related: `docs/PLAN-M10.md` §5, `docs/PLAN-M11.md` M11.5.

---

## Close live `ssh -J` sessions on caller revocation — landed

**Landed** as `docs/PLAN-M11.md` M11-D30, at the edge rather than on the node
as first proposed here. Revoking a caller's key used to leave its live
`ssh -J` (and `-L`, `tunn.sh open`) session running, on one edge or across
edges: only revoking the target node or closing the room ended it. Now the
edge that granted the session keeps it in a registry (room → caller key →
session) and, on every change to the room it learns of — its own, another
edge's `room.changed`, or a resync — re-runs the predicate that admitted it
(`Lookup(caller)` in the same room, `Allowed(caller, target)`) and closes the
channel when the answer changed. A sweep re-runs the same check every 5 s, so
a session granted concurrently with a revocation is closed within one
interval. A store read that fails closes nothing (M11-D29). No node change, no new inter-edge protocol. The browser terminal
already ended on device revocation (`kickDevice` / `kickRevokedDevices`,
`e2e` `TestSpliceRevocation`). Tests: `e2e` `TestSpliceCallerRevocation`,
`TestSpliceCallerOutageKeepsSessions`, `internal/server`
`TestCallerSessions*`.

Follow-up, deferred: the caller sees only `Connection to … closed by remote
host.`, like a network drop, because the edge carries the encrypted inner
session and can only close it. A node-side `SSH_MSG_DISCONNECT` with a reason
("key revoked") would tell the caller why; the node's `innerServer.setKeys`
would have to track each inner connection's key (the `fp` permission records
it) and disconnect those whose key it drops. A nicety, not a gap.

---

## Node sshd does not export `SSH_TTY` (node client)

The node's built-in sshd allocates a PTY when asked (measured 2026-11-27: 24×80,
20 000 lines intact) but does not set `SSH_TTY` in the session's environment,
as OpenSSH does. The PTY works; scripts and shell rc files that key on
`SSH_TTY` to detect an interactive SSH login take the wrong branch. Small fix:
export it, set to the PTY's terminal device, when a PTY is allocated. Ships
through the self-upgrade path like any node-client change.

Related: `internal/node/session.go` (`pty.StartWithSize`).

---

## Inter-edge stream window tuning (PLAN-M11 follow-up)

The inter-edge yamux session uses a 4 MB stream window (`PLAN-M11`
M11-D20), against yamux's 256 KB default. A stream's throughput is bounded at
window/RTT, so 4 MB allows about 27 MB/s at 150 ms. This is a **constant,
not a design decision**: tune it once Phase 4 puts edges in different regions
and cross-region throughput can be measured. The node ↔ edge leg keeps the
default window, so it can still cap a spliced stream before the inter-edge
hop does. Raising that one is a node-client change.

Related: `docs/PLAN-M11.md` M11-D20, §2.3 (backpressure).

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

Related: `docs/PLAN-M11.md` M11.5 (verified by hand), M11-D20.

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

Related: `docs/PLAN-M11.md` M11.5.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
benchmarks <https://docs.livekit.io/transport/self-hosting/benchmark/>.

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

Related: `docs/M-edge-network.md` §4; `docs/PLAN-M11.md` §1.1.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
distributed <https://docs.livekit.io/transport/self-hosting/distributed/>.

---

## Graceful drain on `SIGTERM` (Phase 4) — landed

**Landed** as the `docs/M-edge-network.md` Phase 4 drain. On `SIGTERM` (or
`SIGINT`) the edge logs `draining: N live stream(s) (L local, S spliced out),
M node(s); up to 8s`, closes its **listeners only** — SSH (`Shutdown` with an
already-canceled context: the listener closes, connections stay), the relay
(same, and its WebSockets are hijacked so `http.Server` never touches them),
and the inter-edge listener (`interedge.Listener.Close` now stops accepting
and leaves established peer sessions up) — and waits for its live streams to
end, polling every 50 ms, bounded by `drainTimeout = 8s`. Empty is
`Mesh.LiveStreams().Total() == 0`, the sum of two counts:

- **held-node streams**: `Node.streams` on every node this edge holds — SSH
  and web callers here, and splices other edges opened here;
- **caller streams this edge relays out** to nodes other edges hold
  (`Stream.Relay` of a spliced stream, counted in `Mesh.splicedOut`,
  decremented by `defer` on every exit path).

The second count is why the measure is not "held-node streams" alone: a
caller's `ssh -J` session on A to a node on B counts on B's `Node`, not on
A, so with held-node streams alone A would exit at once and cut it. Node
tunnels without streams do not hold the drain: a node reconnects elsewhere
after its 1 s backoff. When empty — at once if nothing was live — or at the
bound, the edge closes everything left (SSH, relay, peer pool), waits up to
1 s for its node tunnels to unregister (their normal close removes the
leases, so callers stop being sent to a dead edge), and exits 0: at most 9 s,
comfortably under the platform's `kill_timeout` (operator config — the grace
period between SIGTERM and SIGKILL). Authorization is unchanged while draining:
the `callerSessions` sweep and the revocation re-check keep running. No new
flag or env var.

Of LiveKit's definition we adopted: stop growing, finish live work, exit as
soon as empty, bounded. We deliberately did **not** adopt "keep accepting new
participants into existing rooms": a draining edge's listener closes, so a
new caller (to any room) is refused and lands on another edge, which is what
the Phase 4 bullet always said. A draining edge does still serve new splices
other edges open over an established peer session to a node it still holds.

Measured (`e2e`, two real edges, real OpenSSH, laptop): an idle edge (one
node tunnel, no stream) exits **53–56 ms** after `SIGTERM`; with a live local
session ended 1.5 s in, the edge exits **90–107 ms** after the session ends
(1.65 s after `SIGTERM`); with a spliced-out session alive past the bound it
exits at **8.01–8.02 s**; a new `ssh` to the draining edge is refused in
7–15 ms; the node is reachable again through the other edge **1.06–1.10 s**
after its edge exited. Tests: `e2e` `TestDrainIdleEdgeExitsAtOnce`,
`TestDrainWaitsForLocalSession`, `TestDrainHoldsSplicedOutSessionToBound`;
`internal/mesh` `TestLiveStreamsCountsSplicedSessionOnBothEdges`;
`internal/interedge` `TestListenerCloseKeepsSessions`.

**Verified in prod (v65, two edges in nrt, 2026-11-27).** Three restarts with
`fly machine restart -s SIGTERM`; the log shows `Sending signal SIGTERM` each
time. Measured:

- **Idle** (`8d3014aee52448`): `draining: 0 live stream(s) (0 local, 0
  spliced out), 2 node(s)`, `drain: no live stream after 0s`, `drained in
  152ms`; `started` with both checks passing about 4 s after SIGTERM. Both
  nodes were `tunnel up` on `8d96660a327998` 3 s after the stop.
- **Live, spliced out** (`8d3014aee52448`): `draining: 2 live stream(s) (0
  local, 2 spliced out), 0 node(s)`, then `drain: 8s bound reached with 2
  live stream(s): closing them`, `drained in 8.048s`; back about 11 s after
  SIGTERM. One of the two streams was a live **browser web session**
  (`web tunn.sh+laptop`), the other an `ssh -J` — so `LiveStreams` counted
  both kinds on the caller's edge.
- **Live, local** (`8d96660a327998`, holding both nodes): `draining: 2 live
  stream(s) (2 local, 0 spliced out), 2 node(s)`, bound reached, `drained in
  8.101s`; back about 10 s after SIGTERM. tinybox was `tunnel up` on the
  other machine 2 s after the drain ended, and a new `ssh -J tunn.sh
  node+tinybox` succeeded in 3.26 s and 3.30 s, the same as an ordinary
  connect.
- The caller's session ended with the clean `Connection to node+tinybox
  closed by remote host.`

A session still live at the bound **is cut at the bound, by design**:
graceful here means bounded, not seamless. In both live runs that included
someone else's browser session.

Not verified in prod (unit/e2e only): the up-to-1 s wait for node leases to
be released, the "second signal exits at once" escape hatch, and the sweep
while draining (not separately observable in prod). Two findings came out of
the live runs: *A draining edge refuses new connections instead of rerouting
them* (below) and a store read timing out mid-drain (*Redis control-plane
retry policy*, below).

Operational note: `fly machine restart` sends **SIGINT** by default
(`fly machine restart --help`); the server drains on either signal.

Related: `docs/M-edge-network.md` Phase 4 (graceful drain); `docs/PLAN-M11.md` §8.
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

Related: *Graceful drain on `SIGTERM`* (above); `docs/M-edge-network.md`
Phase 4.

---

## The browser page dead-ends on `unavailable` (web app)

Since M11-D29 the relay closes the page's socket with `unavailable` when the
room directory cannot be read, but the page's error switch (`App.tsx`
`onError`) falls through to its `failed` screen for it, so a transient store
blip needs a manual reload. Intent: treat `unavailable` like a dropped
connection and reuse the existing `connecting` retry-with-backoff path.

Related: `docs/PLAN-M11.md` M11-D29; `web/app/src/views/App.tsx`.

---

## Ports and firewall reference (PLAN-M11 follow-up)

Our ports are scattered: `:22` (raw SSH) and the relay's `:443`/`:8080` in the
operator runbook (`.prod/DEPLOY.md`), the SSH-over-443 path in
`docs/M-ssh-443.md`, and the inter-edge `:7443` only in `docs/PLAN-M11.md`
(M11-D5) and `docs/M-edge-network.md`. There is no single list, and the runbook
says nothing about firewall rules. LiveKit keeps a dedicated page of required
ports and suggested firewall rules. Worth one table once the inter-edge listener
is real.

Probing pitfall for that table: on Fly, the edge completes the TCP handshake
on **any** port of the app's IP, so a bare `connect()` success does not mean a
port is exposed. Send data and read a line. Measured 2026-11-27: off-platform,
`:22` answers `SSH-2.0-tunn.sh` while `:7443` gives no reply in 4 s; from 6PN,
`:7443` is reachable.

Related: `docs/PLAN-M11.md` M11-D5; `.prod/DEPLOY.md`.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
ports and firewall <https://docs.livekit.io/transport/self-hosting/ports-firewall/>.

---

## Redis control-plane retry policy (PLAN-M11 follow-up)

Our reconnect delays are fixed constants with no backoff and no jitter:
`resubscribeDelay = 1s` (`internal/mesh/redis.go`), the lease-refresh ticker at
10 s, and `redisPoll = 500ms` (`internal/pair/redis.go`). If Redis (or Upstash's
proxy) is unhealthy, every edge retries on the same fixed cadence, roughly in
lockstep — a retry storm. LiveKit's server config names the shape we lack: a
total retry window (`retry_timeout`), exponentially increasing waits bounded
between `min_retry_interval` and `max_retry_interval`, and a buffer that drops
beyond `stream_buffer_size`. Its relay write loop (`pkg/routing/signal.go`)
doubles the interval up to the cap and has **no jitter** — an earlier version
of this entry credited LiveKit with "backoff+jitter"; that was wrong, the
jitter is ours to add, because our edges retry in lockstep. Absorb:
exponential backoff, plus our own jitter, for the lease refresh, the event
resubscribe and the pair poll, capped, with a total window; and a refresh failure should be an explicit state, not a silent path to
lease expiry. Trigger: M11.5, when a second edge shares the Redis and a lockstep
retry across edges first exists.

From the same reading: `redisTimeout` equalled `leaseRefresh` (10 s,
`internal/mesh/redis.go`), so one slow Redis interval consumed a whole refresh
cycle — a 30 s TTL tolerates three. **Fixed in M11.5 (M11-D28):** the mesh's
`redisTimeout` is now 3 s against the 10 s refresh. What remains here is the
policy itself: backoff with jitter, a total retry window, and an explicit
refresh-failure state. (`internal/store` and `internal/pair` keep their own
10 s `redisTimeout`; neither runs on the lease-refresh cadence.)

Evidence from the prod drain runs (v65, 2026-11-27): about 5 s into a drain
the draining machine logged `ssh -J: re-check: the room directory is
unavailable; try again shortly (i/o timeout): keeping 1 session(s)`. The
behaviour is correct and fail-closed (M11-D29): an outage closes nothing. The
consequence is that **a revocation cannot be enforced** while the store cannot
be read — here bounded by the drain. Inferred: the read was the caller-session
sweep (`callerSweepInterval = 5s`). Why it timed out while the machine was
being stopped is unknown; it was not investigated.

The timeouts are scattered, and some cannot fire. The hand-written ones are
contexts: `redisTimeout` is 10 s in `internal/store/redis.go` and
`internal/pair/redis.go`, and 3 s in `internal/mesh/redis.go`. Underneath
them, `go.mod` pins `github.com/redis/go-redis/v9 v9.24.0`, whose `Options`
defaults `ReadTimeout` to 5 s (and `WriteTimeout` follows it). The client
(`store.ConnectRedis`: `redis.ParseURL` + `redis.NewClient`) sets neither, so
it inherits that 5 s, unless the operator's Redis URL sets one. Whichever fires
first is the real bound, so the store's and pair's 10 s contexts are partly
fictional: a blocked read gives up at 5 s. Also from the v9.24.0 source:
with `ContextTimeoutEnabled` unset (the default, and ours),
`baseClient.context` hands the socket `context.Background()`, so no context
deadline shortens a blocked socket read, not even the mesh's 3 s. The mid-drain
`i/o timeout`, about 5 s after SIGTERM, matches the inherited 5 s socket read,
not the store's 10 s context. The retry policy should replace this with one
explicit set of bounds.

**Library-side bounds made explicit.** `store.ConnectRedis` now sets
`ContextTimeoutEnabled`, `ReadTimeout`/`WriteTimeout` (5 s, today's effective
read bound) and `MaxRetries`/`MinRetryBackoff`/`MaxRetryBackoff` (3, 10 ms,
1 s, the values go-redis gave us), overriding the URL — each because go-redis
reads `0` as "the default", not "none". The context is now authoritative: a
blocked read gives up at the earlier of the context deadline and the 5 s
socket timeout. Measured against a black-holed socket
(`TestRedisBlockedReadBoundedByContext`, `internal/mesh`): a mesh read returns
at 3.0 s, its `redisTimeout`, where it took 5.0 s before. What remains open
is only our own call-site retry policy above; it may also retune the 5 s
socket bound, with evidence.

**Connect-path store reads now retry** (fix/store-read-retry). Measured in
prod (four edges, 2026-11-27): about 1 connect in 12 failed with `the room
directory is unavailable`, because the holding edge's splice re-check
(`Store.Lookup`, `internal/mesh/splice.go` `spliceCheck`) timed out against
the `nrt` Redis. Reproduced locally (loopback proxy in front of miniredis,
stalling the client's pooled connections): a dead pooled connection is only
detected after the 5 s `ReadTimeout`, so one dead connection already cost a
5 s stall (go-redis's own retry on a fresh connection then saved the read,
5.03 s), and **two** dead connections ended in `unavailable` at the store's
10 s bound — the prod error shape. Every store read (`Redis.Lookup`,
`Redis.Room`, `Cache.currentRev`) now goes through `readWithRetry`
(`internal/store/redis.go`), modelled on LiveKit: 3 attempts
(`SignalRelayConfig.ConnectAttempts: 3`, `pkg/config/config.go`, beside
`RetryTimeout: 7500ms`, `MinRetryInterval: 500ms`, `MaxRetryInterval: 4s`)
with a per-attempt budget that grows (1 s, 2 s, 3 s; LiveKit's join loop in
`pkg/service/rtcservice.go` uses `time.Duration(3+attempt) * time.Second`),
and a fully jittered delay between attempts (≤250 ms, then ≤500 ms; ours,
not LiveKit's). Each attempt is bounded by its budget and the caller's
context; only "no answer" is retried (net errors and timeouts,
EOF/ECONNRESET/ECONNREFUSED, `ErrUnavailable`), never a miss or an error
reply, and the caller's own cancellation returns at once. Measured
(`internal/mesh` `TestRedisStoreRead*`): two dead connections → the room at
3.3 s (was `unavailable` at 10.0 s); one → 1.15 s (was 5.03 s); a silent
Redis → `unavailable` at 6.5 s (was 10.0 s) — fail-closed (M11-D29), only
faster. Three or more dead connections still end in `unavailable`: this
shortens a blip, it does not make an unhealthy Redis succeed. Not done here:
lowering the *incidence* of dead pooled connections (a `ConnMaxIdleTime` or
TCP-keepalive reaper), and the background cadence above (`resubscribeDelay`,
the lease refresh, the `pair` poll), which is what remains open in this
entry.

Related: `internal/mesh/redis.go`, `internal/pair/redis.go`; `docs/PLAN-M10.md` §5.
Source: LiveKit self-hosting — <https://docs.livekit.io/transport/self-hosting/>,
distributed <https://docs.livekit.io/transport/self-hosting/distributed/>; server
config sample <https://github.com/livekit/livekit/blob/master/config-sample.yaml>;
retry code in `livekit/livekit` `pkg/config/config.go` (defaults),
`pkg/routing/signal.go` (relay write loop), `pkg/service/rtcservice.go` (join
attempts).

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

Related: `docs/PLAN-M11.md` M11-D20, §2.3.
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

Related: `docs/PLAN-M11.md` §5.3, M11-D6, M11-D18, M11-D22.

---

## Cross-edge presence in `info` and the browser snapshot — landed (PR #34)

**Landed** before M11.5, as `docs/PLAN-M11.md` M11-D27. `Mesh.Online` used to
list only the nodes this edge holds, so with two edges `ssh tunn.sh info` and
the browser's room snapshot on edge A showed a node held by edge B as offline,
with no host key, and the page on A offered no terminal for it. Now every
edge keeps a presence view of the nodes the other edges hold: `node.online`
carries the node's lease (host key, platform, shell, stream kinds, room,
since), `node.offline` removes it, and every (re)subscribe rebuilds the view
from the leases (pub/sub has no replay). The display read is unchanged —
`Room()` from RAM gates it by membership — and no grant path reads the view.

What remains is the accepted **phantom**: an edge that dies without
`node.offline` leaves its nodes "online" elsewhere until they reconnect, the
next resync, or a splice to them is answered `offline`. A click on one is told
`offline` (M11-D7). Revisit only if M11.5 shows phantoms lingering in
practice; the cheap fix then is a resync on a timer, not a heartbeat.

Related: `docs/PLAN-M10.md` M10-D8, `docs/PLAN-M11.md` M11-D27,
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

Related: `docs/PLAN-M11.md` M11-D5 (corrected), M11-D26;
`internal/interedge` `ResolveAddr`.
