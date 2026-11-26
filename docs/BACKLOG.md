# BACKLOG — tunn.sh

Status: **unplanned ideas** — no concrete plan, no committed scope.
Last updated: 2026-11-26

This is a scratchpad for directions worth exploring. Nothing here is a
milestone; when an idea becomes work it moves to a `PLAN-M*.md` with a real
scope and phases. No milestone is active right now; shipped plans are in
[`archive/`](archive/). [`M-edge-network.md`](M-edge-network.md) is a draft,
unscheduled roadmap.

---

## P2P / NAT traversal

**The idea:** whenever two ends can reach each other directly, carry the same
end-to-end encrypted inner SSH over that path instead of through the tunn.sh
relay. Today tunn.sh is a star: node → server → caller. Node→node reach is
already authorized in policy (`Allowed(caller, target)`: a node caller may
reach a `Reachable` target), it just physically flows through the server. P2P
makes the server a control plane only.

**Why this is tractable here (unlike generic P2P):** two pieces that generic
NAT traversal has to invent already exist:

1. an always-on authenticated control channel to every node (the yamux/SSH
   tunnel), which is a free signaling plane;
2. a working relay (the current `ssh -J` path), which is a free fallback.

So the whole problem collapses to **candidate discovery + hole punching +
reliable framing**, with the relay always available underneath.

### Why not WireGuard

WireGuard is a data-plane crypto layer, not discovery/NAT traversal. It would
replace the framing cell while leaving discovery, signaling, punching and
fallback untouched — i.e. it does not delete any of the hard parts. It also
adds a TUN device / `CAP_NET_ADMIN`, needs UDP (often blocked), and its
`AllowedIPs` is network-level, widening a member key's blast radius from
per-service to the whole subnet. tunn.sh already has a better fit in that
cell: the inner SSH that every caller already speaks. Revisit only if
tunn.sh ever decides to be an L3 fabric ("every app, transparently"), which
is explicitly not tunn.sh's positioning.

### Sketch

Four problems, and where each lands:

| Problem | Approach |
| --- | --- |
| Discovery (learn public addr) | server doubles as STUN (it already sees every node) |
| Signaling (swap candidates) | reuse `hello` / control messages; on-demand request when a caller dials a node |
| Punching (open the NAT) | simultaneous UDP sends from the punching socket |
| Framing (reliable stream) | QUIC, each stream fed to `innerServer.serveConn` |
| Fallback | existing relay via `ssh -W node+<name>:22 tunn.sh` |

Candidate kinds, gathered on the same UDP socket used to punch:

- **host** — local interface IPs;
- **srflx** — server-reflexive, from a STUN binding request answered by the
  server;
- **v6** — a public IPv6 address is a direct path with no NAT at all; common
  on mobile, cheap to support;
- **UPnP / NAT-PMP** — optional stable inbound mapping on cooperative routers.

Because the **inner SSH remains the real auth**, the untrusted punch path
needs no new trust model: caller-key auth and node host-key pinning are
identical to the relayed path. The server brokers candidates and never sees
data — the blind-relay property holds.

### Command shape

Unchanged UX: `ssh -J tunn.sh <node>` becomes direct-first with relay
fallback; the ProxyCommand underneath does the gathering and racing.

```sh
ssh -J tunn.sh macbook
# internally: gather -> signal -> race direct candidates -> else relay
# prints "direct <addr>" or "relayed via tunn.sh"
```

`tunn info` / TUI could report per node: `direct (v6)` / `direct (srflx)` /
`relayed` / `symmetric NAT`.

### Fallback and lifetime

- Never all-or-nothing: race direct candidates against a warm relay and use
  whichever connects first.
- QUIC keepalive + connection migration keeps a punched path alive across NAT
  rebinds and network changes.
- On path death, re-punch or drop to relay.

### Suggested build order (if pursued)

1. **mDNS + host candidates** — same-LAN direct with zero server involvement
   and no new port. Best payoff per line.
2. **IPv6 direct** — free direct path for a large slice of clients.
3. **STUN + signaling + punch + QUIC** — real NAT traversal.
4. **Relay always as fallback**, plus resume/re-punch.

### Limits / open questions

- **Symmetric NAT / CGNAT** (common on mobile and some ISPs) will not punch;
  a meaningful fraction stays relayed. Accept and rely on fallback.
- **UDP is sometimes blocked** — the same reason tunn.sh declines to compete
  with Tailscale. Relay fallback covers it.
- **Deployment:** the Fly service exposes TCP 22 and 443 (`fly.toml`);
  STUN/punch needs a UDP service or a separate public host.
- Should there be an explicit `--p2p` opt-in per node, or is it on by default
  with relay always available?
- Does exposing a direct listener (LAN/UDP) need a lightweight pre-auth gate
  so port scans don't reach the SSH banner, or is key-auth at the inner SSH
  enough?
- Signaling messages: extend `hello`/`keys`, or a separate on-demand
  request/response when a caller dials a node?
- mDNS discovery on a hostile LAN is spoofable; host-key pinning makes a
  spoofed advertiser harmless, but is it worth the surface?

---

## Local apps

M3 was narrowed to Ovis discovery + desktop `ssh -L`, and the node-side
probe, `apps` and `caps` commands were later removed. Forwarding is now
generic: `ssh -L <port>:127.0.0.1:<port> -J tunn.sh <node>` reaches any
loopback port on the node — no per-app detection, no allow-list. What remains
here are the ideas beyond that.

### Positioning: a shared layer, not a competing relay

We do not compete with Tailscale (network-level reachability, every native
app works, OS keeps it alive; but VPN app + account on the phone, one VPN at a
time on iOS, UDP blocked on some networks). In practice we would compete with
the apps' own relays (Ovis relay, T3 Connect), which also carry product
features: accounts, pairing, push, billing. For "use *one* app from my
phone", the app's relay wins. Where tunn.sh wins is being **one layer for
everything on your machines** — shell / exec / sftp, coding agents using
`ssh -J`, and every local web app — with no account, self-hostable. So aim to
be **a connection option inside those apps**, not a replacement.

### Remaining gaps

- **Separate forward permission** (`forward:<port>`) narrower than
  `Allowed`: today any member who may reach a node may forward to any of its
  loopback ports.
- **LAN / SOCKS egress**: forwarding is loopback-only; reaching the node's
  LAN from a caller, or exposing a SOCKS proxy, is unbuilt.
- **`ssh tunn.sh info --json`** as a read-only listing for app integrations.

### Mobile access

**First choice: no app of our own.** Ovis's mobile app already has an "SSH
PC" mode (phone-side SSH client + `direct-tcpip` + WebView). If it supports a
jump host (ProxyJump), tunn.sh is simply one way to reach the PC over SSH.
Ask / contribute that first; same idea for T3 Code's apps.

**Only if that fails: a mobile app shell** — a generic SSH client whose home
screen is the room's nodes and their loopback ports.

- **Transport:** embedded SSH client (SwiftNIO SSH on iOS, ConnectBot
  `sshlib` on Android). Two hops: SSH to `tunn.sh` → `direct-tcpip` to the
  node → inner SSH → `direct-tcpip` to `127.0.0.1:<app port>`.
- **Presentation:** one phone-local loopback listener per app; WebView loads
  `http://127.0.0.1:<port>` (secure context for free, one origin per app). A
  random `HttpOnly` gate cookie per listener keeps other phone apps out.
- **Discovery:** node list from `info --json`.
- **Lifecycle:** iOS suspends sockets in the background → reconnect on
  foreground, never resend a draft (Ovis's `SshTunnel.wake` behaviour).
- **Identity:** device key in Keychain / Secure Enclave or Android Keystore,
  authorized as an admin key (or a future narrower "viewer" member). Host
  keys of tunn.sh and nodes pinned.
- Secure-context-only features (web push, PWA, mic, clipboard) replaced
  natively; SOCKS inside the shell possible but not needed.
- App Store guideline 4.2: must carry real native value (key management, host
  pinning, terminal).
- Open: first platform (iOS / Android), same repo or separate.

### Apps in the browser (moved out of M4)

M4 shipped browser **terminals** (end-to-end, Noise) but not browser access
to a node's **web apps** (Ovis, dev servers). Apps stay on `ssh -L`. This
section records the options explored in M4 so they don't have to be
re-derived.

**The core problem.** A browser can only reach a node's app end to end
through a client we control (SOCKS / forward). Anything that works in a plain
browser puts an HTTP gateway in front of apps that trust loopback (Ovis: "can
reach 127.0.0.1 = me"), i.e. moves their security model from the network
layer to cookies and origins.

| Option | Best at | Worst at |
| --- | --- | --- |
| A. Relay gateway `*.relay.tunn.sh` | zero install, any browser | tunn.sh sees app plaintext; a full web-security surface (below) |
| B. `tunn open <node> <port>` (wrapped `ssh -L`) | trivial, end to end, secure context (`localhost`) | ports not names; all apps share the `localhost` cookie jar |
| C. `tunn://<node>/<port>` URL handler + agent | one click from app.tunn.sh / TUI | OS registration (macOS needs an AppleScript `.app` + `lsregister`), a resident agent, sticky local ports; **any website can trigger a forward**, exposing loopback-trusting apps on the laptop's `localhost` |
| D. `tunn browser` (dedicated Chrome profile + local SOCKS) | names (`cpu01.tunn:7317`), per-node site isolation, nothing on `localhost`, end to end | needs Chromium; separate window; insecure-origin flag shows a warning bar |
| E. Native app (`.tunn` + SOCKS in a WebView) | best UX, same scheme on phone and desktop | build + store cost |

Leaning: **E** when mobile matters, with **B** as the cheap desktop helper
meanwhile. A and C are recorded below for completeness.

#### A. Relay gateway — design if ever built

- **Addressing:** `room-<room>-<node>-<port>.relay.tunn.sh`, one label, one
  wildcard cert, 443 (room ids are `<adj>-<animal>-<NN>`, words ≤ 6 letters,
  longest label 60 chars). TLS terminates at Fly's edge: no app-layer E2EE.
  Node-terminated TLS (per-app certs, CT-log leakage) and a service-worker
  Noise tunnel (can't carry the app's own WebSockets, drops `Set-Cookie`)
  were rejected.
- **Login:** app.tunn.sh asks the relay for a one-time ticket over the
  already-authenticated control WebSocket (relay checks device ∈ room, node
  online, port allowed; no client signing, no clock skew), then
  **form-POSTs** it to `https://<host>/.tunn/login`; the gate requires
  `Origin: https://app.tunn.sh`. (A ticket in a plain link allows *login
  CSRF*: anyone could plant their own room's app in your browser.)
- **Cookie:** `__Host-tunn`, HttpOnly, SameSite=Lax; stateless value
  `{device fp, host, node key fp, issued}` HMAC'd with a key derived (HKDF)
  from the server host key, so it survives redeploys. Sliding: re-issued on
  responses (including the WebSocket 101) once a day old, 30-day idle
  expiry — long-running tabs (Ovis for weeks) never expire mid-use.
- **Every request:** valid MAC; host matches; node key unchanged (a new node
  under an old name doesn't inherit cookies); device still a member **and**
  `issued ≥ member.Added` (revoke + re-add doesn't revive old cookies); port
  still allowed. Revoke → 401 at once and open proxied connections closed.
- **No cookie** (bookmark, typed URL) → 401 page bouncing to
  `app.tunn.sh/open#host=…` (only own-room `*.relay.tunn.sh` hosts), which
  runs the login above.
- **Proxy:** `/.tunn/*` never proxied; strip `__Host-tunn` from requests and
  from upstream `Set-Cookie`; strip `Forwarded` / `X-Forwarded-*` /
  `X-Real-IP` / `Fly-*`; `Host` / `Origin` pass through for Ovis (generic dev
  servers like Vite need `Host` rewritten to `localhost:<port>` plus
  `Location` rewriting). Node stream kind `tcp` dials `127.0.0.1:<port>`
  only for allowed ports.
- **Risk model.** All app hosts are subdomains of `tunn.sh`, so they are
  *same-site* to each other (PSL); `SameSite` stops other websites but not a
  sibling app. Cross-room: not possible (one browser = one device key = one
  room; nothing on the domain is served without the gate). Same room: a
  malicious or XSS'd app on node A could use your cookie for node B (Ovis has
  a terminal → lateral movement). Fix without the PSL: a Fetch-Metadata /
  Origin check in the gate — allow same-origin, `none`, plain top-level GET
  navigations, and requests from **the same node's** other ports (front end
  on :5173 calling an API on :8000); reject other nodes. Responses get
  `Cross-Origin-Opener-Policy: same-origin` and
  `Content-Security-Policy: frame-ancestors 'self'`. Left open: GET side
  effects via top-level navigation, cookie tossing of the app's own cookies.
- **Move apps to a separate registrable domain + PSL entry when:** tunn.sh
  serves cookie-based pages (accounts), one browser can join several rooms
  or unauthenticated share links appear, or ports on one node must be
  isolated from each other.

#### D / E. `.tunn` + SOCKS

The client (Chrome profile via `--proxy-pac-url`, or a WebView: iOS
`matchDomains=["*.tunn"]`, Android reverse bypass) sends only `*.tunn` to a
local SOCKS5 listener; `cpu01.tunn:3000` → `ssh -J tunn.sh cpu01 -W
127.0.0.1:3000` (one multiplexed SSH connection per node). Properties:

- end to end (SSH), auth by the SSH / device key, no cookies, no relay
  plaintext;
- `.tunn` is an unknown TLD, so each `<node>.tunn` is its own site: per-node
  cookie / storage isolation for free;
- not a secure context (`http://`); Chrome can mark known origins secure with
  `--unsafely-treat-insecure-origin-as-secure`; a WebView shell can replace
  push / clipboard natively;
- network-level auth: whatever can use the proxy reaches every node, so
  scope it (iOS: per-WebView `matchDomains`; Android: process-wide override
  set only while the node's WebView is attached, listener allows only the
  active node) and keep the listener on 127.0.0.1 with a random port (SOCKS
  credentials where supported).

---

## Exposing the network to coding agents (a skill)

**The idea:** a machine in a room usually runs a coding agent (pi, Claude
Code, Codex, opencode). Its context is one machine, but tunn.sh already makes
the room's other machines reachable — E2EE, no account. Ship a small **skill**
so the agent knows that reach exists and how to use it: list the room's nodes,
run a command on one, copy files, forward a loopback port. The agent's
workspace becomes the whole room, with no MCP server, no CLI, and nothing to
install on the agent side.

**Shape:** one static `SKILL.md` that teaches only the *how*. Anything live —
which nodes are online, their labels — the agent fetches itself with
`ssh tunn.sh info` (see the `info --json` gap above), so the skill rarely
changes and never carries a stale machine list. The surface is the plain ssh
one the agent already has:

- `ssh -J tunn.sh node+<name> '<cmd>'` — run a command on a node
- `ssh -J tunn.sh node+<name>` — a login shell
- `scp` / `rsync` / `sftp` over the same `-J` — copy files
- `ssh -N -L <port>:127.0.0.1:<port> -J tunn.sh node+<name>` — reach a node's
  loopback app (dev server)

Rules go in the skill too: work under an agreed directory on the node;
redirect large output to a remote file and `tail`/`grep` it instead of
streaming it back; run long jobs with `nohup` and poll the log; edit a remote
file by copying it here, editing with the agent's normal tools, and copying it
back.

**Delivery.** Drop the skill in the shared cross-agent location
`~/.agents/skills/tunn/` (pi, Claude Code and Codex all scan the Agent Skills
standard), or inject it at launch — `pi --skill <path>`, `OPENCODE_CONFIG_DIR`
for opencode, the equivalent for the others — with a symlink into
`~/.claude/skills/` as fallback. A `tunn skill install` could write the right
location per agent.

**Why the ssh-native path won.** An earlier design (pre-rename, the "mesh"
sessions of 2026-11-23) considered a virtual sshd (`node+<name>@tunn.sh` as the
route, with `exec` / pty / sftp mapped onto the frame protocol) plus an
optional `ssh -T tunn.sh mcp` front end, and was deliberately dropped from the
v1 plan. The ssh surface via `-J` gives the same reach with no server-side
virtual sshd and no MCP dependency, so the skill is the whole integration.

**Open questions:**

- **Identity.** An interactive `ssh -J` from the node machine uses the *user's*
  default key, which may not be a room member — but node→node policy
  (`Allowed`) authorizes the *node's* key. Does the agent use the node identity
  (a `tunn`-supplied ProxyCommand / SSH config), is the local user's key added
  as a device, or does exec route through the node daemon?
- **Scope / safety.** A skill that can run commands on every reachable node is
  a foot-gun for an autonomous agent. Keep node→node `Reachable` as the gate,
  or add a narrower per-node grant (list / exec / forward) for agent identities?
- **Structured front end.** Keep plain ssh + markdown, or also expose
  `ssh -T tunn.sh mcp` for agents that prefer typed tools? (The old design
  deliberately dropped a bespoke CLI in favour of the ssh one.)
- How to keep the skill's command list in sync with the actual CLI surface as
  it changes.
