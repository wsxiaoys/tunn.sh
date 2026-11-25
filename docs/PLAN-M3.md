# PLAN — tunn.sh (M3, draft)

Status: **draft** — direction agreed, details open · builds on
[`PLAN-M2.md`](PLAN-M2.md) · Last updated: 2026-11-25

No backward compatibility (as in M2): protocol, room files and CLI are a
developing interface.

**M3 in one line:** nodes find local web apps (Ovis first) and let authorized
callers reach them over the same end-to-end encrypted `ssh -J` path — from a
desktop with `ssh -L`, and from a phone through a mobile app shell.

---

## 1. Why

tunn.sh only provides **reachability and identity** (transport). It does not
own terminals (herdr / tmux / zellij) or agent semantics (Ovis / T3 Code's
per-agent adapters). Apps like Ovis are already a server + thin web client
behind a loopback port; the missing piece for using them from anywhere — with
no inbound port, no VPN, no account — is a forward to that loopback port.
tunn.sh's dial-out mesh already has every part except the node accepting
`direct-tcpip`.

Compared with Tailscale / VPN: they give network-level reachability (every
native app works, the OS keeps it alive in the background); tunn.sh gives
per-service reachability with stock `ssh` and E2EE blind relay, but needs a
client that speaks SSH (desktop `ssh`, or our app shell on mobile).

### Positioning: a shared layer, not a competing relay

We do not compete with Tailscale. In practice we compete with the apps' own
relays (Ovis relay, T3 Connect). Those exist because a tailnet is too much
setup for most users (VPN app + third-party account on the phone; iOS allows
one VPN at a time; WireGuard / UDP is blocked on some networks), and they
also carry product features: accounts, pairing, push, billing.

For "use *one* app from my phone", the app's own relay wins: it owns the
client, pairing and push. We should not fight that. Where we win is being
**one layer for everything on your machines**: shell / exec / sftp, coding
agents using `ssh -J` to reach compute, *and* every local web app, with no
account and self-hostable. Per-app relays are silos and cover only their own
UI.

So the goal is to become **a connection option inside those apps**, not a
replacement:

- Ovis's mobile app already has an "SSH PC" mode (phone-side SSH client +
  `direct-tcpip` + WebView). If it supports a jump host (ProxyJump), tunn.sh
  is simply "one way to reach your PC over SSH" and we need no mobile app of
  our own. Ask / contribute this before building M3.3.
- T3 Code's desktop app already connects over SSH; same idea.
- For Ovis / T3 this is additive: a relay-free, account-free path for users
  who want to self-host.

---

## 2. Scope

| In M3 | Later / open |
| --- | --- |
| Ovis probe on nodes (`apps`, `caps`) | T3 Code probe (no test environment yet) |
| Node accepts `direct-tcpip` to probed app ports on loopback | arbitrary ports (dev servers), LAN / SOCKS egress |
| Desktop: `ssh -J … -L` shown in TUI / `info` | relay gateway (`<node>.relay.tunn.sh`) |
| Mobile app shell (first platform TBD) | second platform |

---

## 3. Local app probe

Read-only, best-effort, never blocks startup, loopback only, runs on every
node.

### Ovis

1. **Descriptors first.** Read `~/.config/herdr-web-ui/bridges/*.json`
   (Ovis's bridge registry). Skip symlinks, `*.guard`, `*.tmp`, files over a
   small size cap. Decode **only** `port` and `pid`; skip entries whose pid is
   dead. ⚠ These files also hold Ovis's bridge `token`: it must never be
   decoded, logged or sent.
2. **Confirm over HTTP.** For each candidate port (descriptor ports, then the
   default `7317`): `GET http://127.0.0.1:<port>/api/health`, 1 s timeout, no
   redirects, capped body, no credentials. It is Ovis if the JSON has
   `ok: true` and an `auth` object (the shape Ovis's own probes rely on);
   take `version` if present.
3. **When.** At startup (in `hello`) and every 30 s; send `caps` only on
   change.

The probe is a list of app detectors, so T3 Code (`~/.t3/runtime`,
`t3 status --json`, default port `3773`) is one more entry later.

Only these first-party detectors exist. No generic service registry and no
service-name discovery: addressing stays `(node, port)`.

---

## 4. Protocol additions

`hello` gains `apps`; a new `caps` message carries changes.

```json
{"type":"hello","version":1,"host_key":"ssh-ed25519 AAAA…",
 "labels":["darwin/arm64","10 cpu","32G"],
 "shell":"herdr --session default",
 "apps":[{"id":"ovis","port":7317,"version":"0.5.4"}]}
```

```json
{"type":"caps","apps":[]}
```

```go
TypeCaps = "caps" // node → server, local apps changed (full replacement)

Apps []App `json:"apps,omitempty"`

type App struct {
	ID      string `json:"id"`                // "ovis"
	Port    int    `json:"port"`              // 7317
	Version string `json:"version,omitempty"` // "0.5.4"
}
```

Server: `mesh.Node.Apps`, updated under `m.mu` on `caps`, bumping the
generation for the TUI. Shown in TUI INFO (`ovis:7317`) and `info`.

---

## 5. Node `direct-tcpip`

The embedded SSH server accepts `direct-tcpip` channels:

- **Destination:** `127.0.0.1` / `::1` / `localhost` only, and only a port
  currently reported in `apps`. Everything else is rejected
  (`administratively prohibited`). `tcpip-forward` (`-R`) stays rejected.
- **Who:** callers whose key the node accepts, i.e. `Allowed(caller, target)`
  from M2. Later, per-capability rules (`forward:7317`) can narrow it.
- **How:** the node dials the loopback port itself, so the app sees a genuine
  local connection. tunn.sh never touches the app port; it still only relays
  the inner SSH ciphertext (its outer `direct-tcpip` relay already exists).
- ⚠ Ovis treats loopback callers as "this PC" with no token. The forward
  therefore grants full Ovis access to anyone `Allowed` on that node; this is
  intended, and is why the allowlist is probed ports only.

### Desktop usage

```sh
ssh -J tunn.sh macbook -N -L 7317:127.0.0.1:7317   # then open http://localhost:7317
```

Keep the local port equal to the remote port so origin-sensitive apps
(redirects, absolute URLs, websockets) work unchanged. The TUI / `info` print
this command next to each app.

---

## 6. Mobile app shell

A generic mobile SSH client whose home screen is the room's apps, not an Ovis
client.

- **Transport:** embedded SSH *client* (SwiftNIO SSH on iOS, ConnectBot
  `sshlib` on Android — what Ovis's own apps use). Two hops: SSH to
  `tunn.sh` → `direct-tcpip` to the node (ProxyJump) → inner SSH to the node
  → `direct-tcpip` to `127.0.0.1:<app port>`.
- **Presentation:** one phone-local loopback listener per app, WebView loads
  `http://127.0.0.1:<port>`. Loopback is a secure context for free; one origin
  per app keeps cookies / storage separate. A random `HttpOnly` gate cookie on
  each listener keeps other phone apps out.
- **Discovery:** the node list and `apps` from tunn.sh (needs a small
  read-only listing for the app, e.g. a JSON `info`).
- **Lifecycle:** iOS suspends sockets in the background → reconnect on
  foreground, never resend a draft (Ovis's `SshTunnel.wake` behaviour).
- **Identity:** a device key in Keychain / Secure Enclave (iOS) or Android
  Keystore, authorized in the TUI as an admin key (or a future narrower
  role). Host keys of tunn.sh and nodes are pinned.
- Both Ovis and T3 Code work on plain HTTP; secure-context-only features
  (web push, PWA, mic, clipboard) are replaceable natively in the shell.
- **SOCKS** inside the shell (iOS `ProxyConfiguration.matchDomains`, Android
  `ProxyController` + `setReverseBypassEnabled`) is possible but not needed
  while per-app loopback origins suffice.
- App Store guideline 4.2: the shell must carry real native value (key
  management, host pinning, terminal) beyond loading web pages.

---

## 7. Relay gateway (later)

Browser access without an app:

- `https://<node>.relay.tunn.sh:<port>` → the gateway routes by SNI +
  destination port to the node's loopback `<port>` (through the same node
  `direct-tcpip`). One wildcard `*.relay.tunn.sh` certificate; certificates
  are per hostname, never per port.
- **Unsettled: where TLS terminates.** Gateway (simple, but tunn.sh sees
  plaintext — breaks the blind-relay promise) vs node (keeps E2EE; per-node
  certificates via DNS-01). Keep routing independent of termination so the
  choice is a configuration switch, not a rewrite.
- The gateway must authenticate requests itself (Ovis trusts loopback).
- Cookies are not port-isolated across one node's ports.
- SSH has no SNI, so `ssh <node>.tunn.sh` is not a goal; `ssh -J` stays.

---

## 8. Open questions

0. Will Ovis's "SSH PC" mode (and later T3's mobile app) support a jump host?
   If yes, M3.3 (our own app shell) may not be needed at all.

1. Forward allowlist: probed app ports only (proposed), or any loopback port
   with an explicit per-node opt-in (needed for dev servers)?
2. Should forwarding have its own permission, separate from shell access, or
   stay identical to `Allowed` in M3?
3. First mobile platform: iOS or Android? Same repo or separate?
4. Device identity for the phone: admin key, or a new narrower "viewer"
   member kind?
5. Listing API for the app shell: extend `ssh tunn.sh info` with `--json`,
   or a separate exec command?
6. Relay gateway: in M3 at all, and TLS termination point.

---

## 9. Phases (tentative)

### M3.1 — Probe & report
- [ ] `probe.go` with the Ovis detector; test that the descriptor `token` is never read.
- [ ] `hello.apps`, `caps`; server stores and displays apps (TUI, `info`).

### M3.2 — Node forwarding
- [ ] `direct-tcpip` in the node SSH server: loopback + probed ports + `Allowed`.
- [ ] TUI / `info` print the `ssh -J … -L` command per app.
- [ ] e2e: forward to a fake Ovis health server; rejected for other ports / non-loopback.

### M3.3 — Mobile access
- [ ] First: ProxyJump support in Ovis's "SSH PC" mode (ask / contribute).
- [ ] Only if that fails: our own app shell spike (two-hop SSH, per-app loopback listener, WebView, reconnect).

### M3.4 — Relay gateway (optional)
- [ ] Decide TLS termination; SNI + port routing.

---

## 10. Decisions so far

| # | Decision | Rationale |
| --- | --- | --- |
| M3-D1 | tunn.sh stays transport + identity; it never implements terminal or agent semantics. | Per-agent integration cost belongs to apps like Ovis / T3 Code. |
| M3-D2 | First-party app detectors only (Ovis first); no generic service registry or name discovery. | Addressing is `(node, port)`; keeps the node a passive reporter. |
| M3-D3 | Probe never reads Ovis's bridge token. | The descriptor holds a credential. |
| M3-D4 | The node dials the app's loopback port itself; tunn.sh never reaches app ports. | Preserves E2EE blind relay and the app's "loopback = this PC" model. |
| M3-D5 | Mobile shell uses per-app loopback origins on the phone. | Secure context for free, origin isolation, no DNS / certificates. |
| M3-D6 | Relay gateway TLS termination is unsettled; routing must not depend on it. | Lets us choose later without a rewrite. |
| M3-D7 | Be a connection option inside Ovis / T3, not a competitor to their relays; prefer their mobile apps (ProxyJump) over building our own. | App relays win single-app mobile access; our edge is one account-free, self-hostable layer for all machines and apps. |
