# PLAN — tunn.sh (M4)

Status: **draft** · builds on [`archive/PLAN-M3.md`](archive/PLAN-M3.md) ·
Last updated: 2026-11-25

No backward compatibility (as in M2 / M3): protocol, room files and CLI are a
developing interface.

**M4 in one line:** a browser joins the room once (link from the TUI,
approved in the TUI), then `https://app.tunn.sh` shows the room live, like the
TUI, and opens an end-to-end encrypted shell on any node or a node's web app
(Ovis) in one click.

```
┌ app.tunn.sh ───────────────────────────────────────────────────────────┐
│ room hazy-gecko-59 · this browser: chrome-macos                        │
│                                                                        │
│ NODES             │ tinybox  ● online  linux/amd64                     │
│ ▸ tinybox   ●     │                                                    │
│   mac       ○     │ [ Open shell ]                                     │
│                   │ apps   ovis 0.5.4  :7317   [ Open ]                │
│                   │ ssh    ssh -J tunn.sh tinybox            [copy]    │
└────────────────────────────────────────────────────────────────────────┘
```

**Desktop-first, not desktop-only.** The layout, shortcuts and tests target a
desktop browser, but nothing stops a phone browser: pairing by QR, the room
view and Ovis tabs work there too. Mobile gets no dedicated work in M4 (no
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
- **No end-to-end encryption at the app layer** (M4-D9). App traffic is
  TLS to `relay.tunn.sh`, decrypted there, and carried to the node inside
  the node's outer SSH tunnel. tunn.sh is the app gate; it says so in the UI.
- **The TUI is the control plane.** Pairing and revocation happen there.

---

## 2. Shape

Three parts, one of them new on each side:

| Part | Where | Does |
| --- | --- | --- |
| **`relay.tunn.sh`** | inside the `tunn.sh` server binary (new HTTP/WS listener) | pairing, device sign-in, live room state, WebSocket ↔ node stream relay; in M4.3 also the app gateway `*.relay.tunn.sh` |
| **`app.tunn.sh`** | static site (`web/`), on a CDN, **not** served by tunn.sh | device key, pairing page, room view, terminal (wterm + Noise), "open app" |
| **`tunn` node** | existing node binary | stream kinds (`ssh` / `web` / `tcp`), Noise responder → PTY, in M4.3 dials probed app ports for the gateway |

```
browser ──wss──> relay.tunn.sh ──yamux stream──> node
   │   control: sign-in, room state, pairing (JSON, metadata only)
   │   data:    Noise IK ciphertext  ─────────────> Noise responder → PTY
   │
   └──https──> room-hazy-gecko-59-tinybox-7317.relay.tunn.sh ─gate─> node → 127.0.0.1:7317   (M4.3)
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
  editable in the TUI's access tab, which lists devices with a `device` label
  and last-seen time. Removing a device closes its open relay sockets and, via
  `keys`, its Noise sessions on nodes.

Device sign-in on every WebSocket: the server sends a random nonce; the
browser signs `"tunn-relay-v1\0" ‖ nonce ‖ origin`; the server checks the
signature against device members. No cookies means no CSRF; the `Origin`
header is still checked against an allowlist (`https://app.tunn.sh` plus
configured extras) to stop cross-site WebSocket hijacking.

---

## 4. Pairing (TUI link → browser → approve)

```
TUI (access tab, p)                       browser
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
open question 2.

---

## 5. Room view

After sign-in the control WebSocket carries room state, filtered exactly like
`info` (`mesh.Reachable` for the caller; devices see all nodes):

```json
{"type":"room","gen":42,"room":"hazy-gecko-59","me":{"name":"chrome-macos"},
 "nodes":[{"name":"tinybox","online":true,"platform":"linux/amd64",
           "apps":[{"id":"ovis","port":7317,"version":"0.5.4",
                    "url":"https://room-hazy-gecko-59-tinybox-7317.relay.tunn.sh/"}]},
          {"name":"mac","online":false}]}
```

- Pushed on connect and whenever `Mesh.Generation()` changes. Add
  `Mesh.Watch() <-chan struct{}` (closed-and-replaced on each bump) instead of
  polling, and use it from the TUI too.
- Full snapshots, no diffs: a room is small.
- Never includes app content, keys of other members, or anything the TUI
  wouldn't show the caller.

UI (desktop): node list on the left, detail pane on the right (OS, shell,
apps, the `ssh -J` command with copy), terminals as tabs in the main area.
Keyboard: `↑/↓` select node, `enter` open shell, `o` open first app,
`⌘/ctrl+1..9` switch terminal tabs. Offline nodes stay listed, greyed.

Until M4.3 lands, an app's **Open** button is replaced by the M3 `ssh -L`
command with copy, so the view is useful from M4.1.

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
one JSON line from the server: `{"kind":"ssh"}`, `{"kind":"web"}` or (M4.3)
`{"kind":"tcp","port":7317}` (the node dials `127.0.0.1:7317` if it is a
probed app port). The node dispatches on `kind`; unknown kinds
are closed. Nodes advertise support in `hello` (`"streams":["ssh","web"]`) so
the UI can say "update tunn on this node" instead of failing silently.

---

## 7. Apps in the browser (M4.3) — via `*.relay.tunn.sh`

Goal: **Open** on Ovis opens a new browser tab at
`https://room-hazy-gecko-59-tinybox-7317.relay.tunn.sh/`, a real HTTPS
origin per app.

**Addressing.** One DNS label: `room-<room>-<node>-<port>.relay.tunn.sh`.

- **One wildcard certificate** `*.relay.tunn.sh` covers every app on every
  node (a wildcard covers exactly one label, so the name must stay flat).
- **Always 443**: no firewall trouble, no per-port Fly config.
- **One origin per app**: cookies, storage and service workers are isolated
  per app (fixes M3's shared `localhost` jar).
- **Unambiguous parse, no extra state**: room ids are always
  `<adjective>-<animal>-<NN>` (letters only, then two digits), so after
  `room-` the first three parts are the room, the last part is the port, and
  the rest is the node name (which may contain `-`). Longest case is 60
  characters, under the 63 limit; keep room-id words ≤ 6 letters.
- Readable and debuggable; the room id is an identifier, not a secret (all
  access goes through the gate below). Renaming a node changes its URLs.

**Routing.** By the `Host` header (TLS already ended at Fly's edge):

- `relay.tunn.sh` → relay HTTP / WebSocket (§3–6);
- `room-…-<port>.relay.tunn.sh` → parse, look up the room and node, check the
  port is one of the node's probed `apps`, open a `tcp` stream to the
  node. Unknown or offline → a plain error page.

**TLS terminates at the gateway** (decided, M4-D9; settles the backlog's
open question). The alternatives and why they lost:

| | Gateway terminates (**chosen**) | Node terminates |
| --- | --- | --- |
| Certificates | one `*.relay.tunn.sh` on the server | one exact-name cert per (node, port) — the wildcard key can't be given to nodes (any node could impersonate all others) |
| Exposure | tunn.sh sees app plaintext (not terminal bytes) | blind relay kept |
| CT logs | only `*.relay.tunn.sh` | every room id + node name published |
| Work | small: Fly terminates TLS; gate in `internal/web` | ACME DNS-01 per app via the server, renewals, LE limit 50 / week |

A third option, tunnelling the app through a service worker over Noise with
the device key, would keep apps end-to-end but can't intercept the app's own
WebSockets, drops `Set-Cookie`, takes the app's service-worker slot and dies
when the worker is stopped. Not worth it.

So: app traffic is decrypted at relay.tunn.sh, and the UI and docs say so
("terminals are end-to-end encrypted; apps are not"). Terminals (§6) are
unaffected. The device key's only role for apps is signing the login ticket
below.

**Auth gate** (in `internal/web`). Ovis trusts loopback, so the gateway must
gate every request:

1. **Open** in app.tunn.sh signs a ticket with the device key:
   `{host, exp (≤60 s), nonce}`, and opens
   `https://<host>/.tunn/login#<ticket>`.
2. That path is served by the gate (tiny page): it reads the fragment and
   POSTs it; the gate verifies signature, host, expiry and single use against
   the room's device keys, then sets `__Host-tunn` (`HttpOnly; Secure;
   SameSite=Lax`, 12 h, random, in memory, tied to the device key) and
   redirects to `/`.
3. Any other request without a valid cookie gets 401 with an "open from
   app.tunn.sh" page. `/.tunn/` is reserved; the cookie is stripped before
   the request goes on.
4. Then reverse proxy (HTTP + WebSocket upgrade) over a node stream to
   `127.0.0.1:<port>`, the node dialing it itself as in M3-D4 and enforcing
   the probed-ports allowlist again. `Host` and `Origin` pass through
   unchanged: Ovis doesn't check them behind a reverse proxy (verified), and
   keeping the public host keeps absolute URLs and redirects right. Strip
   `Forwarded` / `X-Forwarded-*` / `X-Real-IP` from the request, so Ovis
   sees a plain loopback caller (its "this PC" model, M3-D4).

Revoking a device drops its cookies at once.

---

## 8. Mobile browsers (best effort)

Nothing in M4 is desktop-specific at the protocol level, so a phone browser
works: scan the TUI's QR code, approve, and use the room view, terminals and
Ovis tabs. M4 only makes sure it doesn't break:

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
- Ovis tabs get secure context (real HTTPS), so its PWA / push features work
  as far as the phone browser allows.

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
- **`relay.tunn.sh`** and **`*.relay.tunn.sh`**: same Fly app and machine as
  the SSH server. New HTTP service on 443 with Fly's `tls` + `http`
  handlers; `fly certs add relay.tunn.sh` and `fly certs add
  "*.relay.tunn.sh"` (wildcard via a DNS-validation CNAME). The process gets
  plain HTTP / WebSocket and routes by `Host`. This works on Fly's free shared
  IPv4, unlike the raw-TCP SSH port.
- **DNS**: `relay.tunn.sh` and `*.relay.tunn.sh` → the Fly app.
- Health: the existing TCP check on 22, plus an HTTP `/healthz` on the relay.

---

## 10. Binaries, hostnames and code layout

Still **two Go binaries** plus one static bundle. No new binary in M4.

| Artifact | Built from | Runs on | Serves |
| --- | --- | --- | --- |
| `tunn.sh` (server) | `cmd/tunn.sh` | Fly, one machine | `tunn.sh:22` (SSH, TUI, `ssh -J`), `relay.tunn.sh` (WS: sign-in, pairing, room feed, terminal streams), `*.relay.tunn.sh` (app gate) |
| `tunn` (node client) | `cmd/tunn` | every node, handed out by `connect` | outbound tunnel; inner SSH, Noise → PTY, app streams |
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
              ──> internal/web      NEW: HTTP listener, routing by Host, sign-in,
                                    room feed, stream relay, app gate
                     both ──> internal/mesh, internal/store, internal/pair
internal/pair/       NEW: pairing tokens + pending claims (TTL, single use, approve/deny);
                     shared by internal/tui (creates, approves) and internal/web (claims)
                     so neither imports the other
internal/tui/        + pairing dialog, devices in the access tab

cmd/tunn/     ──> internal/node     + web.go (Noise responder → PTY), stream kinds, tcp dial
                     ──> internal/proto      control messages (dependency-free, exists)
                     ──> internal/webproto   NEW: relay messages, stream header, Noise frames,
                                             tickets; dependency-free like proto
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
  src/crypto/            device key, Noise IK, tickets (no DOM; tested headless)
  src/net/               control socket (room feed, reconnect), stream sockets
  src/term/              terminal wrapper (wterm + @wterm/ghostty)
  src/views/             Pair, Room, Terminal
  test/                  vitest (vectors) + Playwright e2e
testdata/webproto/       shared vectors: Noise IK handshakes, frame encodings, ticket signatures
e2e/                     + Go web client (sign-in, pair, Noise terminal, app gate)
```

Go is the source of truth for the protocol; both `go test` and `vitest` run
the shared vectors, so drift fails CI. Release: CI builds the two binaries as
today (`make dist`, GHCR image) and deploys `web/` to Pages separately.

### Hostnames → process

| Hostname | TLS | Handled by |
| --- | --- | --- |
| `tunn.sh:22` | SSH | `tunn.sh` → `internal/server` |
| `relay.tunn.sh:443` | Fly edge | `tunn.sh` → `internal/web` (relay) |
| `*.relay.tunn.sh:443` | Fly edge (wildcard) | `tunn.sh` → `internal/web` (app gate) → node |
| `app.tunn.sh:443` | Pages | static files, no server code |
| `api.tunn.sh` | — | not in M4; would map to `internal/web` in the same process |

---

## 11. Phases

### M4.1 — Pairing + room view
- [ ] `store.Access.Device`; `Allowed` for devices; device keys rejected by the SSH front door.
- [ ] `internal/web`: HTTPS listener for `relay.tunn.sh`, Origin allowlist, sign-in challenge.
- [ ] Pairing tokens: create (TUI), claim (WS), approve / deny (TUI), TTL, single use, rate limit.
- [ ] TUI: `p` in access tab → link + QR + live claim + `y/N`; devices listed with last seen; remove closes sockets.
- [ ] `Mesh.Watch()`; room snapshot feed filtered like `info`.
- [ ] `web/`: device key, `/pair`, room view with `ssh -J` / `ssh -L` copy buttons.
- [ ] e2e: Go client pairs, signs in, sees the room, sees presence change; revoked device is cut off.
- [ ] Deploy: 443 HTTP service, DNS, Fly certs, Pages site.
- [ ] Phone sanity check: pair by QR, room view usable, storage-eviction notice on Safari.

### M4.2 — Web terminal
- [ ] Stream header (`ssh` / `web`) on server and node; `hello.streams`.
- [ ] Noise IK in Go (`flynn/noise`) and TS (`@noble/*`), shared vectors.
- [ ] Node: Noise responder → PTY via `session.go`; frames `open/data/resize/exit/ping`.
- [ ] Relay: `/v1/stream` → `Resolve` → `web` stream; same policy as `ssh -J`.
- [ ] `web/`: terminal tabs on wterm + `@wterm/ghostty` behind `term/terminal.ts`, host-key pinning, reconnect.
- [ ] e2e: Go Noise client runs `echo hi`, resizes; non-member and revoked keys rejected. Playwright: pair → open shell → `echo hi`.

### M4.3 — Apps in the browser
- [ ] Hostname parse `room-<room>-<node>-<port>`; route by `Host`; check port is a probed app.
- [ ] Stream kind `tcp` on the node: dial `127.0.0.1:<port>` for probed ports only.
- [ ] Gate in `internal/web`: `/.tunn/login` tickets, `__Host-tunn` cookie, reverse proxy (HTTP + WS) over the node stream; revocation drops cookies.
- [ ] Room state carries each app's `url`; `web/`: **Open** button replaces the `ssh -L` command.
- [ ] UI / docs say plainly that app traffic is decrypted at relay.tunn.sh.
- [ ] Manual check against real Ovis on tinybox (chat, terminal, WS updates, push/PWA under HTTPS).
- [ ] e2e: fake Ovis behind the gate (no cookie → 401, ticket → 200, unprobed port / unknown host → refused).

---

## 12. Open questions

1. **Hostname format**: `room-<room>-<node>-<port>.relay.tunn.sh` (chosen:
   one label, one wildcard, readable, 443). It relies on room ids keeping the
   fixed `<word>-<word>-<NN>` shape and the label staying ≤ 63 characters;
   renames break URLs. Alternative: an opaque per-node handle (shorter, leaks
   nothing, rename-proof, but needs stored state and is unreadable).
2. **Typed-code pairing** as a fallback (page shows a code, admin types it in
   the TUI) for when the TUI's link can't be clicked or copied.
3. **Terminal widget maturity**: wterm / `@wterm/ghostty` are pre-1.0. Check
   on Chrome, Firefox and Safari (IME, selection, wide chars, herdr / tmux
   redraw) in M4.2 before committing; fall back per §6.
4. **Device key at rest**: noble keys in IndexedDB are readable by XSS on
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
| M4-D8 | Apps live at `room-<room>-<node>-<port>.relay.tunn.sh` on 443, one origin per app. | One wildcard cert, no firewall issues, per-app cookie isolation, readable URLs. |
| M4-D9 | No app-layer E2EE: TLS for `*.relay.tunn.sh` terminates at the gateway (Fly edge, one wildcard cert); tunn.sh gates and proxies app traffic over the node's tunnel. Terminals stay end-to-end (Noise). | Full app compatibility and the least work; node certificates or a service-worker tunnel cost far more than they protect. Stated plainly in the UI. |
