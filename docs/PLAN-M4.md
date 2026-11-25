# PLAN — tunn.sh (M4)

Status: **M4.1 + M4.2 shipped** (app access moved to the backlog) · builds on [`archive/PLAN-M3.md`](archive/PLAN-M3.md) ·
Last updated: 2026-11-25

No backward compatibility (as in M2 / M3): protocol, room files and CLI are a
developing interface.

**M4 in one line:** a browser joins the room once (link from the TUI,
approved in the TUI), then `https://app.tunn.sh` shows the room live, like the
TUI, and opens an end-to-end encrypted shell on any node in one click. A
node's web apps (Ovis) stay on `ssh -L` (§7).

```
┌ app.tunn.sh ───────────────────────────────────────────────────────────┐
│ room hazy-gecko-59 · this browser: chrome-macos                        │
│                                                                        │
│ NODES             │ tinybox  ● online  linux/amd64                     │
│ ▸ tinybox   ●     │                                                    │
│   mac       ○     │ [ Open shell ]                                     │
│                   │ ovis 0.5.4  ssh -N -L 7317:… -J tunn.sh tinybox [copy]│
│                   │ ssh    ssh -J tunn.sh tinybox            [copy]    │
└────────────────────────────────────────────────────────────────────────┘
```

**Desktop-first, not desktop-only.** The layout, shortcuts and tests target a
desktop browser, but nothing stops a phone browser: pairing by QR, the room
view and terminals work there too. Mobile gets no dedicated work in M4 (no
key bar, no touch layout), only "doesn't break" (§8). herdr's rich API,
native apps and P2P stay out of scope ([`BACKLOG.md`](BACKLOG.md)).

---

## 1. Why

M3 made a remote Ovis usable from a desktop browser, but only after running
`ssh -N -L …` by hand per app, with the local-port clash, an unauthenticated
loopback listener on the laptop (any local process or web page can hit the
forwarded Ovis), and a shared `localhost` cookie jar. The browser is where the
apps live; it should be a first-class member of the room instead of a client
of a hand-made forward.

What M4 keeps:

- **tunn.sh is transport + identity** (M3-D1). It does not implement terminal
  or agent semantics.
- **Blind relay for terminals.** tunn.sh sees room metadata (names,
  presence, apps), never terminal bytes.
- **tunn.sh never sees app traffic.** Browser access to a node's web apps
  was explored and moved to the backlog (§7, M4-D8); apps stay on `ssh -L`.
- **The TUI is the control plane.** Pairing and revocation happen there.

---

## 2. Shape

Three parts, one of them new on each side:

| Part | Where | Does |
| --- | --- | --- |
| **`relay.tunn.sh`** | inside the `tunn.sh` server binary (new HTTP/WS listener) | pairing, device sign-in, live room state, WebSocket ↔ node stream relay |
| **`app.tunn.sh`** | static site (`web/`), on a CDN, **not** served by tunn.sh | device key, pairing page, room view, terminal (wterm + Noise) |
| **`tunn` node** | existing node binary | stream kinds (`ssh` / `web`), Noise responder → PTY |

```
browser ──wss──> relay.tunn.sh ──yamux stream──> node
   │   control: sign-in, room state, pairing (JSON, metadata only)
       data:    Noise IK ciphertext  ─────────────> Noise responder → PTY
```

Why the relay lives in the server binary: room state (presence, apps,
reachability) only exists in `mesh.Mesh` memory, and the relay must open yamux
streams to nodes. A separate process would need a new internal feed for both.
The HTTP code still goes in its own package (`internal/web`) that depends only
on `Mesh` and `Store`, so it can move later.

Why the page is not served by tunn.sh: a server that serves the JS can serve
JS that leaks the device key, which would make the end-to-end claim cosmetic.
Hosting the page elsewhere (and vendoring all deps, strict CSP) keeps tunn.sh
out of that trust root. The relay URL is configurable in the page, so a
self-hosted page or another relay works the same way.

---

## 3. Identity: the browser is a device member

The browser holds its own key; there is no session cookie at tunn.sh.

- **Device key.** On first visit the page generates an **Ed25519** key pair
  (`@noble/curves`), stored in IndexedDB. The public key is stored in the room
  as a normal `ssh-ed25519` authorized key, so `store.Member.Key`,
  fingerprints and the TUI's key display all work unchanged. The X25519 key
  for Noise is derived from the same seed (Ed25519 → Montgomery), so a device
  has one identity.
- **New access flag** `Device bool` in `store.Access`. A device:
  - reaches every node, like an admin: `Allowed` returns true for
    `caller.Device` (so `CallerKeys` pushes device keys to nodes via
    `keys` with no new message);
  - cannot manage the room: no TUI, no pairing, no `connect`, no `info`;
  - **cannot use the SSH front door at all.** `ssh tunn.sh` and `ssh -J`
    reject device keys, so a stolen device seed is only good through the
    relay, where it can be revoked like any member.
- **Naming.** Auto name from the user agent (`chrome-macos`, `firefox-linux`),
  editable in the TUI's **devices** tab, which lists every room member that
  can use the room with a `TYPE` of `ssh` or `browser` (and last-seen time for
  browsers). Removing a device closes its open relay sockets and, via
  `keys`, its Noise sessions on nodes.

Device sign-in on every WebSocket: the server sends a random nonce; the
browser signs `"tunn-relay-v1\0" ‖ nonce ‖ origin`; the server checks the
signature against device members. No cookies means no CSRF; the `Origin`
header is still checked against an allowlist (`https://app.tunn.sh` plus
configured extras) to stop cross-site WebSocket hijacking.

---

## 4. Pairing (TUI link → browser → approve)

```
TUI (devices tab, p)                       browser
───────────────────                       ───────
Pair a browser       expires in 4:59
https://app.tunn.sh/pair#q7Kd…Xz          open link
[c] copy (OSC 52) · QR below    ───────>  read #fragment, wipe it (replaceState)
                                          generate / load device key
                                          WS: claim {token, pubkey, label}
"chrome-macos" SHA256:ab12…
wants to join hazy-gecko-59  [y/N]        shows the same fingerprint, waiting…
y  ──────────────────────────────────────> welcome {room, name} → room view
```

- The token is a 128-bit random secret in the **`#fragment`**, so it never
  reaches the CDN, the relay's access logs, or `Referer`.
- Single use, ~5 min TTL, bound to the room and the admin session that opened
  the dialog; closing the dialog cancels it. Claims are rate-limited per IP.
- The link alone is not enough: the admin **approves the claiming device in
  the TUI**, comparing fingerprints. This defeats a leaked link, screenshot or
  clipboard.
- On a desktop the link is clicked or pasted; a phone scans the QR code
  printed next to it. Same flow, no extra work.
- A browser that is already a member and opens a pair link just signs in.

Not in M4: typed codes (`ssh tunn.sh pair CODE` / code entry in the TUI), see
open question 1.

---

## 5. Room view

After sign-in the control WebSocket carries room state, filtered exactly like
`info` (`mesh.Reachable` for the caller; devices see all nodes):

```json
{"type":"room","gen":42,"room":"hazy-gecko-59","me":{"name":"chrome-macos"},
 "nodes":[{"name":"tinybox","online":true,"platform":"linux/amd64",
           "apps":[{"id":"ovis","port":7317,"version":"0.5.4"}]},
          {"name":"mac","online":false}]}
```

- Pushed on connect and whenever `Mesh.Generation()` changes. Add
  `Mesh.Watch() <-chan struct{}` (closed-and-replaced on each bump) instead of
  polling, and use it from the TUI too.
- Full snapshots, no diffs: a room is small.
- Never includes app content, keys of other members, or anything the TUI
  wouldn't show the caller.

UI (M4.3): **a plain machine entry point**, a browser SSH connector, not a
workspace. Two pages:

- `/` lists the nodes (online, platform, shell; offline greyed). `↑/↓` +
  `enter` or a click opens one; nodes are real links, so ⌘-click opens a
  browser tab. No in-app tabs, no detail pane, no apps or `ssh` commands
  (the TUI and `info` have those).
- `/n/<node>` is that node's terminal, full screen: a bookmark, and a reload
  reconnects. Multiple machines = multiple browser tabs. The page defines no
  shortcuts of its own (the terminal gets every key).
- Disconnect / exit shows an overlay: `enter` reconnects, `esc` goes home.
  **tunn.sh keeps no terminal state** (M3-D1): a node whose `--shell` is a
  session manager (herdr, tmux, zellij, …) is reattached automatically with
  backoff; a plain login shell is gone, so it waits for `enter` instead of
  silently starting a new one, and the disconnect overlay says
  "`connect --shell tmux` (or herdr) keeps it".

---

## 6. Web terminal (Noise over WebSocket)

One terminal tab = one data WebSocket = one Noise session = one PTY.

1. Browser opens `wss://relay.tunn.sh/v1/stream`, signs in (§3), sends
   `{"type":"open","node":"tinybox"}`.
2. Server: `mesh.Resolve(deviceKey, node)` (same policy as `ssh -J`), opens a
   yamux stream to the node with the stream header `web`, then copies
   WebSocket binary frames ↔ stream bytes. It never looks inside.
3. Browser ↔ node: **`Noise_IK_25519_ChaChaPoly_SHA256`**.
   - Responder static = the node's SSH host key (Ed25519 → X25519). The
     browser gets it from the room state and pins it on first use per
     (room, node) in IndexedDB; a change shows a hard warning, like
     `known_hosts`.
   - Initiator static = the device key (X25519 form). The node accepts it iff
     its Ed25519 form is in the `keys` list the server pushed.
   - Prologue binds `"tunn-web-v1"`, room and node name.
4. Inside Noise, small typed frames (length-prefixed, ≤ 64 KiB, defined in
   `internal/webproto`, mirrored in `web/src/proto`):
   `open {cols, rows}` → `data`, `resize`, `exit {code}`, `ping`.
   `open` starts the same thing a plain `ssh -J tunn.sh <node>` login gets
   (login shell, or the node's `--shell` command), reusing `session.go`'s PTY
   code.

### Terminal widget: wterm + libghostty

Use **[wterm](https://github.com/vercel-labs/wterm)** (`@wterm/dom`) with the
**`@wterm/ghostty`** core (Ghostty's VT parser compiled to WASM) instead of
xterm.js:

- real VT emulation from Ghostty (graphemes, complex scripts, modern escape
  sequences) rather than xterm.js's hand-written JS parser;
- DOM rendering keeps native selection, browser find and screen readers;
  `renderer: "webgl"` for heavy output; IME / touch input handled;
- transport-agnostic: `onData` / `onResize` / `write(Uint8Array)` plug straight
  into the Noise frames (its own `WebSocketTransport` is not used).

Risk: both are young (wterm 0.6, `ghostty-web` 0.4 at the time of writing).
Keep the widget behind `web/src/term/terminal.ts` (`write`, `onData`,
`resize`, `focus`, `dispose`). Fallbacks, in order: wterm's built-in core
(~49 KB WASM), Coder's **`ghostty-web`** (libghostty, xterm.js-compatible
API), then `@xterm/xterm`.

Desktop polish: fit to pane, copy-on-select, `⌘V` paste, font size, OSC 52
copy from remote, clickable links. Reconnect with backoff on drop;
`--shell herdr`/`tmux` users get their session back, a plain shell does not
(stated in the UI).

### Stream header (node)

Today every server-opened stream is inner SSH. M4 prefixes each stream with
one JSON line from the server: `{"kind":"ssh"}` or `{"kind":"web"}`. The
node dispatches on `kind`; unknown kinds
are closed. Nodes advertise support in `hello` (`"streams":["ssh","web"]`) so
the UI can say "update tunn on this node" instead of failing silently.

---

## 7. Apps: not in M4

Opening a node's web app (Ovis, dev servers) from the browser was designed
here as M4.3 (a `*.relay.tunn.sh` gateway) and then **moved to the backlog**
(M4-D8). Every browser-only design puts an HTTP gateway in front of apps that
trust loopback: tunn.sh would see app plaintext and carry a whole web-security
surface (tickets, cookies, same-site CSRF between apps, revocation). The
clean, end-to-end alternatives need a client we control (`tunn open`, a
`.tunn` SOCKS profile, a native app). All options, the gateway's full design
and its risk model are in [`BACKLOG.md`](BACKLOG.md) ("Apps in the browser").

In M4 the room view lists each node's apps with the `ssh -N -L … -J tunn.sh
<node>` command and a copy button, as the TUI does.

---

## 8. Mobile browsers (best effort)

Nothing in M4 is desktop-specific at the protocol level, so a phone browser
works: scan the TUI's QR code, approve, and use the room view and terminals. M4 only makes sure it doesn't break:

- Responsive enough to use (node list collapses above the detail pane); no
  extra key bar or touch gestures (backlog).
- **Storage eviction.** Safari deletes script-written storage (IndexedDB)
  after 7 days without a visit unless the site is added to the home screen.
  The device key would vanish and the browser would need to pair again. The
  UI says so after pairing on Safari, and suggests "Add to Home Screen"
  (needs a minimal web manifest). Call `navigator.storage.persist()`
  everywhere.
- **Backgrounding** kills WebSockets on iOS: reconnect on `visibilitychange`,
  never resend input.

---

## 9. Deployment

- **`app.tunn.sh`**: static build of `web/` on Cloudflare Pages (or any CDN).
  `_headers`: strict CSP (`script-src 'self'`; `connect-src
  wss://relay.tunn.sh`), no third-party scripts, all deps vendored.
  HTTPS is required (WebCrypto / secure context, `wss://` without mixed
  content, the device key's origin). The certificate is an ordinary
  single-name one that Pages issues and renews when `app.tunn.sh` is added as
  a custom domain (DNS: `CNAME app.tunn.sh → <project>.pages.dev`). The CDN
  holds its key, so the CDN is the page's trust root (M4-D4), not tunn.sh.
- **`relay.tunn.sh`**: same Fly app and machine as the SSH server. HTTP
  service on 443 with Fly's `tls` + `http` handlers; `fly certs add
  relay.tunn.sh`. The process gets plain HTTP / WebSocket. This works on
  Fly's free shared IPv4, unlike the raw-TCP SSH port.
- **DNS** (Cloudflare, `cf dns records create`): `relay` A/AAAA → the Fly
  app (not proxied), `app` CNAME → `tunn-app.pages.dev`. Runbook:
  [`DEPLOY.md`](DEPLOY.md) §7.
- Health: the existing TCP check on 22, plus an HTTP `/healthz` on the relay.

---

## 10. Binaries, hostnames and code layout

Still **two Go binaries** plus one static bundle. No new binary in M4.

| Artifact | Built from | Runs on | Serves |
| --- | --- | --- | --- |
| `tunn.sh` (server) | `cmd/tunn.sh` | Fly, one machine | `tunn.sh:22` (SSH, TUI, `ssh -J`), `relay.tunn.sh` (WS: sign-in, pairing, room feed, terminal streams) |
| `tunn` (node client) | `cmd/tunn` | every node, handed out by `connect` | outbound tunnel; inner SSH, Noise → PTY |
| `web/dist` (static) | `web/` (Vite) | Cloudflare Pages | `app.tunn.sh` |

Why not more:

- **The relay can't be its own binary**: room state lives in `mesh.Mesh`
  memory and streams are yamux streams on the server's node tunnels.
  Splitting would need an internal feed + stream protocol between two
  processes on one machine, for no gain at one-machine scale (DEPLOY.md).
- **No `api.tunn.sh` in M4.** The room "API" is the control WebSocket on
  `relay.tunn.sh` (§5), authenticated by the device key. A public REST API
  (e.g. `info --json` for scripts and app integrations, see the backlog)
  would also need room state, so it would be **another hostname on the same
  server process**, not a new binary. Add the name when that API exists;
  until then one hostname is simpler (one Origin allowlist, one cert).
- **The page is not embedded in the server** (M4-D4): `app.tunn.sh` stays a
  separate deploy so tunn.sh never serves the code that holds device keys.

### Go packages

```
cmd/tunn.sh/  ──> internal/server   SSH front door, commands, Wish TUI wiring   (exists)
              ──> internal/web      NEW: HTTP listener, sign-in, room feed,
                                    stream relay
                     both ──> internal/mesh, internal/store, internal/pair
internal/pair/       NEW: pairing tokens + pending claims (TTL, single use, approve/deny);
                     shared by internal/tui (creates, approves) and internal/web (claims)
                     so neither imports the other
internal/tui/        + pairing dialog, devices tab (ssh keys + browsers)

cmd/tunn/     ──> internal/node     + web.go (Noise responder → PTY), stream kinds
                     ──> internal/proto      control messages (dependency-free, exists)
                     ──> internal/webproto   NEW: relay messages, Noise frames;
                                             dependency-free like proto
                     ──> internal/webnoise   NEW: Noise IK (flynn/noise) for node + test clients
```

Rules, checked by a test on `go list -deps`:

- `cmd/tunn` must not pull in `mesh`, `store`, `server`, `web`, `tui` or the
  Charm stack (the client stays small and static).
- **The server must not link a Noise implementation** (`flynn/noise` only in
  `internal/node` and test clients). The server can't decrypt terminals even
  by mistake.
- `internal/webproto` imports only the standard library; both binaries and
  the e2e Go client use it.

### Web and shared files

```
web/                     app.tunn.sh — Vite + TypeScript + Preact
  src/proto/             mirrors internal/webproto
  src/crypto/            device key, Noise IK (no DOM; tested headless)
  src/net/               control socket (room feed, reconnect), stream sockets
  src/term/              terminal wrapper (wterm + @wterm/ghostty)
  src/views/             Pair, Room, Terminal
  test/                  vitest (vectors)
  e2e/                   Playwright: pair → room → shell, against e2e/webharness
testdata/webproto/       shared vectors: Noise IK handshakes, frame encodings, sign-in
e2e/                     + Go web client tests (sign-in, presence, Noise terminal, refusals);
                         webharness/ (throwaway relay + node + auto-approved link)
```

Go is the source of truth for the protocol; both `go test` and `vitest` run
the shared vectors, so drift fails CI. Release: CI builds the two binaries as
today (`make dist`, GHCR image) and deploys `web/` to Pages separately.

### Hostnames → process

| Hostname | TLS | Handled by |
| --- | --- | --- |
| `tunn.sh:22` | SSH | `tunn.sh` → `internal/server` |
| `relay.tunn.sh:443` | Fly edge | `tunn.sh` → `internal/web` (relay) |
| `app.tunn.sh:443` | Pages | static files, no server code |
| `api.tunn.sh` | — | not in M4; would map to `internal/web` in the same process |

---

## 11. Phases

### M4.1 — Pairing + room view
- [x] `store.Access.Device`; `Allowed` for devices; device keys rejected by the SSH front door.
- [x] `internal/web`: HTTPS listener for `relay.tunn.sh`, Origin allowlist, sign-in challenge.
- [x] Pairing tokens: create (TUI), claim (WS), approve / deny (TUI), TTL, single use, rate limit.
- [x] TUI: `p` in the devices tab → link + QR + live claim + `y/N`; devices listed with last seen; remove closes sockets.
- [x] `Mesh.Watch()`; room snapshot feed filtered like `info`.
- [x] `web/`: device key, `/pair`, room view with `ssh -J` / `ssh -L` copy buttons.
- [x] e2e: Go client pairs, signs in, sees the room, sees presence change; revoked device is cut off.
- [x] Deploy: 443 HTTP service, DNS, Fly certs, Pages site.
- [x] Phone sanity check: pair by QR, room view usable, storage-eviction notice on Safari.

### M4.2 — Web terminal
- [x] Stream header (`ssh` / `web`) on server and node; `hello.streams`.
- [x] Noise IK in Go (`flynn/noise`) and TS (`@noble/*`), shared vectors.
- [x] Node: Noise responder → PTY via `session.go`; frames `open/data/resize/exit/ping`.
- [x] Relay: `/v1/stream` → `Resolve` → `web` stream; same policy as `ssh -J`.
- [x] `web/`: terminal tabs on wterm + `@wterm/ghostty` behind `term/terminal.ts`, host-key pinning, reconnect.
- [x] e2e: Go Noise client runs `echo hi`, resizes; non-member and revoked keys rejected. Playwright: pair → open shell → `echo hi`.

### M4.3 — Web UI: a plain machine entry point
- [x] `/` node list, `/n/<node>` full-screen terminal (bookmarkable, reload reconnects); in-app tabs, detail pane, apps and copy commands removed.
- [x] Overlay on disconnect / exit / offline / unknown node / changed host key (`enter` / `esc`); offline nodes connect when they come back.
- [x] Muxer `--shell` → automatic reattach; plain shell → no silent new shell, hint to use a muxer.
- [x] The page stays mounted while the control socket reconnects.
- [x] Playwright: pair → enter → shell → exit overlay → new session → reload → back → unknown node.

---

## 12. Open questions

1. **Typed-code pairing** as a fallback (page shows a code, admin types it in
   the TUI) for when the TUI's link can't be clicked or copied.
2. **Terminal widget maturity**: wterm / `@wterm/ghostty` are pre-1.0. Check
   on Chrome, Firefox and Safari (IME, selection, wide chars, herdr / tmux
   redraw) in M4.2 before committing; fall back per §6.
3. **Device key at rest**: noble keys in IndexedDB are readable by XSS on
   app.tunn.sh (mitigated by CSP + no third-party code). Non-extractable
   WebCrypto Ed25519 would be stronger but can't derive the X25519 key; worth
   it?

---

## 13. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M4-D1 | The browser is a **device member** with its own Ed25519 key; no session cookies at tunn.sh. | Reuses the room's key-based identity, `Allowed` and `keys` push; revocable like any member. |
| M4-D2 | Devices reach every node but can't manage the room or use the SSH front door. | A browser is a viewer/operator, not an admin; a stolen seed only works through the revocable relay. |
| M4-D3 | Pairing = one-time link from the TUI (secret in `#fragment`) **plus** explicit approval in the TUI. | No codes to type on desktop; the approval defeats leaked links. |
| M4-D4 | `relay.tunn.sh` runs inside the tunn.sh server (`internal/web`); `app.tunn.sh` is a static site hosted elsewhere. | Room state and streams live in the server; the page must stay out of tunn.sh's trust root. |
| M4-D5 | Terminals use Noise IK over WebSocket, node host key pinned in the browser; rendered with wterm + libghostty. | Keeps the blind relay without an SSH stack in the browser (M1 web-terminal note); Ghostty's VT core beats a JS reimplementation. |
| M4-D6 | Room state is pushed as full snapshots filtered like `info`, driven by `Mesh.Watch()`. | Same view as the TUI; metadata only. |
| M4-D7 | Desktop-first, not desktop-only: phone browsers work best effort; mobile layout / key bar, herdr API channel and native apps stay in the backlog. | Nothing can (or should) stop a phone browser; dedicated mobile work comes after the desktop path works end to end. |
| M4-D8 | No browser access to node web apps in M4 (the `*.relay.tunn.sh` gateway, former M4.3, is in the backlog); apps stay on `ssh -L`. | A gateway makes tunn.sh see app plaintext and own a web-security surface (tickets, cookies, same-site CSRF between apps); end-to-end options need a client we control. |
| M4-D9 | The web UI is a machine entry point: one node per page (`/n/<node>`), browser tabs for several; no in-app tabs, no session persistence in tunn.sh; session managers (herdr / tmux) provide persistence. | Keeps tunn.sh out of terminal semantics (M3-D1); the browser already is a tab manager. |
