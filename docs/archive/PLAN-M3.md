# PLAN — tunn.sh (M3, archived)

> **Archived.** Implemented, deployed and kept for history. Next plan:
> [`PLAN-M4.md`](PLAN-M4.md).

Status: **implemented, deployed** · builds on
[`PLAN-M2.md`](PLAN-M2.md) · Last updated: 2026-11-25

No backward compatibility (as in M2): protocol, room files and CLI are a
developing interface.

**M3 in one line:** nodes detect a running Ovis, tunn.sh shows it in `info`
and the TUI together with a ready-to-paste `ssh -L` command, and the node
accepts that forward, so a remote Ovis opens in a local browser over the same
end-to-end encrypted `ssh -J` path. `info` and the TUI are cut down to what
matters: the node's OS/arch and the command to reach it.

```sh
$ ssh tunn.sh info
room hazy-gecko-59 · you are admin

mac                    offline
tinybox (ovis/0.5.4)   linux/amd64   ssh -J tunn.sh tinybox

$ ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox   # then open http://localhost:7317
```

Mobile access, the relay gateway and other apps are out of scope; they are in
`BACKLOG.md`: [Mobile access](../BACKLOG.md#mobile-access),
[Node web apps from the browser](../BACKLOG.md#node-web-apps-from-the-browser).

---

## 1. Why

tunn.sh provides **reachability and identity** (transport). It does not own
terminals (herdr / tmux / zellij) or agent semantics (Ovis). Ovis is already a
server plus a thin web client behind a loopback port. To use it from another
machine with no inbound port, no VPN and no account, the only missing piece is
a forward to that loopback port. The dial-out mesh already has every other
part; the node just has to accept `direct-tcpip` (`ssh -L`), and tunn.sh has
to tell you that Ovis is there and how to reach it.

---

## 2. Scope

| In M3 | Not in M3 (→ [`BACKLOG.md`](../BACKLOG.md)) |
| --- | --- |
| Ovis probe on every node (`hello.apps`, `caps`) | T3 Code and other app detectors |
| Apps in `ssh tunn.sh info` and the TUI, with the `ssh -L` command | `info --json` / listing API |
| Leaner `info` / TUI: OS/arch + connect command only | CPU / memory / GPU labels in `info` / TUI |
| Node accepts `direct-tcpip` to probed Ovis ports on loopback | arbitrary ports (dev servers), LAN / SOCKS egress |
| e2e with a fake Ovis | mobile access (app shell, Ovis "SSH PC" + ProxyJump) |
| | relay gateway (`<node>.relay.tunn.sh`) |

---

## 3. Ovis probe (node)

Read-only, best-effort, never blocks startup, loopback only, runs on every
node (no flag; a node without Ovis simply reports no apps).

1. **Descriptors first.** Read `~/.config/herdr-web-ui/bridges/*.json`
   (Ovis's bridge registry). Skip symlinks, `*.guard`, `*.tmp`, and files over
   a small size cap (64 KiB). Decode **only** `port` and `pid` (a struct with
   just those two fields); skip entries whose pid is dead (`kill(pid, 0)`).
   ⚠ These files also hold Ovis's bridge `token`: it must never be decoded,
   logged or sent.
2. **Confirm over HTTP.** For each candidate port (descriptor ports, then the
   default `7317`, deduplicated): `GET http://127.0.0.1:<port>/api/health`,
   1 s timeout, no redirects, body capped (64 KiB), no credentials, no
   proxy from the environment. It is Ovis if the JSON has `ok: true` and an
   `auth` object (the shape Ovis's own probes rely on); take `version` if
   present (truncated, printable only).
3. **When.** At startup (result goes in `hello`; the probe runs with a short
   overall deadline so `connect` is not delayed) and every 30 s after; send
   `caps` only when the list changed.
4. **On a forward miss** (§5), re-probe once before rejecting, rate-limited
   (at most once per 5 s), so a restarted Ovis on a new port works without
   waiting for the next tick.

The probe is a list of detectors with one entry (Ovis) so another app is one
more entry later. Only first-party detectors exist: no generic service
registry and no service-name discovery; addressing stays `(node, port)`.

Lives in `internal/node/probe.go`. The registry is looked up under
`$XDG_CONFIG_HOME` (default `~/.config`); the hidden `TUNN_OVIS_PORT`
overrides the default port (`0` disables it), so e2e tests on a machine with
a real Ovis stay deterministic.

---

## 4. Protocol

`hello` gains `apps`; a new node → server `caps` message replaces the list.
Both stay in the dependency-free `internal/proto`.

`hello.labels` is replaced by `hello.platform` (`GOOS/GOARCH`): the server
only displays OS/arch now. CPU / memory / GPU stay on the node's own connect
line and are no longer sent.

```json
{"type":"hello","version":1,"host_key":"ssh-ed25519 AAAA…",
 "platform":"linux/amd64","shell":"herdr","hostname":"tinybox",
 "apps":[{"id":"ovis","port":7317,"version":"0.5.4"}]}
```

```json
{"type":"caps","apps":[]}
```

```go
TypeCaps = "caps" // node → server: local apps changed (full replacement)

Apps []App `json:"apps,omitempty"` // on Message (hello, caps)

type App struct {
	ID      string `json:"id"`                // "ovis"
	Port    int    `json:"port"`              // 7317
	Version string `json:"version,omitempty"` // "0.5.4"
}
```

Server: `mesh.Node.Apps` / `NodeInfo.Apps`, replaced under `m.mu` on `caps`
(validated: known `id`, port 1–65535, at most a handful of entries, short
version), bumping the generation so the TUI redraws. Unknown message types
stay ignored, so the server needs no version bump.

---

## 5. Node `direct-tcpip`

The node's embedded SSH server accepts `direct-tcpip` channels (it currently
accepts session channels only):

- **Destination:** host `127.0.0.1`, `::1` or `localhost`, and a port
  currently reported in `apps`. Everything else is rejected with
  `administratively prohibited` and a message naming the allowed ports.
  `tcpip-forward` (`-R`) stays rejected.
- **Who:** anyone whose key the node's inner server already accepts, i.e.
  `Allowed(caller, target)` from M2. No separate forward permission in M3.
- **How:** the node dials `127.0.0.1:<port>` itself and copies both ways, so
  Ovis sees a genuine local connection. tunn.sh never touches the app port;
  it still relays only inner SSH ciphertext (the outer `direct-tcpip` relay
  already exists).
- ⚠ Ovis treats loopback callers as "this PC" with no token. The forward
  therefore grants full Ovis access to anyone `Allowed` on that node, which is
  no more than the shell they already have. It is also why the allowlist is
  probed ports only.

### The command shown

```sh
ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox    # then open http://localhost:7317
```

- Local port = remote port, so origin-sensitive behaviour (redirects,
  absolute URLs, websockets) works unchanged.
- If the target name needs the ssh_config escape from M2, the command uses
  `node+<name>` like every other printed command.
- **Collision:** if the caller runs its own Ovis on 7317, `ssh -L` fails with
  "Address already in use". Documented next to the command: pick another
  local port (`-L 17317:127.0.0.1:7317`, open `http://localhost:17317`).
  See open question 1.

---

## 6. `info` and TUI

Apps belong to a node, so they are shown *through* their node rather than as
a list of their own. Uptime, reach, CPU / memory / GPU, relayed bytes and the
"(E2EE)" tag are gone from both views; the end-to-end note stays in the TUI
help.

**`ssh tunn.sh info`** (any member, filtered by `Allowed` as in M2): one
line per node — `name (app/version, …)`, OS/arch, login command; offline
nodes say `offline`. No forward commands: those are in the TUI and in
`ssh tunn.sh help` (`ssh -N -L <port>:127.0.0.1:<port> -J … <name>`).
Example at the top.

**TUI** — two tabs, `[1] nodes  [2] access`. The node table is
`NAME  STATUS  OS`; apps are not in the table, only in the detail pane:

```
  NAME          STATUS     OS
▸ tinybox       ● online   linux/amd64
  mac           ○ offline

ssh       ssh -J tunn.sh tinybox
apps      ovis 0.5.4  enter to open
reach     admins only  r toggles
shell     herdr
key       SHA256:…
```

**`enter`** on a node with apps opens the apps dialog: a scrollable list on
top, the selected app's details below.

```
Apps on tinybox · linux/amd64

▸ ovis        0.5.4       :7317
────────────────────────────────────────────────
ovis 0.5.4 on tinybox

forward   ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox
open      http://localhost:7317
note      if 7317 is taken locally, use -L 17317:127.0.0.1:7317
```

- In the dialog: `↑/↓` select, `enter` (or `c`) copies the forward command,
  `esc` closes. It follows the node live; if the node goes offline it says
  "No apps on tinybox right now." instead of closing.
- `c` copies the login (`enter` is now "open"); `enter` does nothing on a
  node without apps, and the footer only offers it when there are apps.

---

## 7. Open questions

1. ~~Local port collisions~~ — decided: keep local = remote (`7317`). It
   does clash when the caller runs its own Ovis (the admin's Mac does); the
   workaround is a different local port. Original note: keep "local = remote" and document the
   workaround (proposed), or print a different default local port when the
   remote port is Ovis's default? Ovis's cookies are not port-isolated, so a
   local and a forwarded Ovis on the same `localhost` may interfere; needs a
   quick check against a real Ovis.
2. ~~Health shape~~ — confirmed on tinybox (Ovis 0.5.4): `/api/health`
   returns `{"ok":true,"auth":{…},"version":"0.5.4",…}`; the bridge
   descriptor has `port` 7317 and `pid` (plus `token`, never read).
3. **Ovis on a non-loopback bind** (e.g. `0.0.0.0`): still forward to
   `127.0.0.1` (proposed), never to the LAN address.

---

## 8. Phases

### M3.1 — Probe & report
- [x] `probe.go`: Ovis detector (descriptors → health), periodic re-probe, `caps` on change.
- [x] Unit test: descriptor `token` is never decoded or sent; symlinks / oversize / dead pids skipped.
- [x] `proto.App`, `hello.apps`, `TypeCaps`; server validates, stores in `mesh.Node`, bumps generation.
- [x] `hello.platform` replaces `hello.labels`.
- [x] `info`: one line per node, `name (app/version)`, OS, login command.
- [x] TUI: NAME / STATUS / OS; `enter` opens the node's apps dialog (list + forward command).

### M3.2 — Forwarding
- [x] `direct-tcpip` in the node SSH server: loopback + probed ports only; re-probe on miss.
- [x] e2e: fake Ovis (health endpoint + descriptor under a temp `XDG_CONFIG_HOME`) shows up
      in `info`; `ssh -W` / `ssh -N -L` reach it through `-J`; rejected for other ports,
      non-loopback hosts, and callers not `Allowed`. (`-R` unchanged: global requests are
      discarded.)
- [x] Manual check against a real Ovis on `tinybox`: `ssh -N -L 17317:127.0.0.1:7317 -J tunn.sh node+tinybox` → `/api/health` ok (0.5.4, `via: local`), `GET /` 200.
- [x] Resolve open question 1: keep 7317.
- [x] Reorganize: apps shown through their node (`info` suffix, TUI dialog); no apps tab.
- [x] Docs: `ssh tunn.sh help` row, plan status.

---

## 9. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M3-D1 | tunn.sh stays transport + identity; it never implements terminal or agent semantics. | Per-agent integration cost belongs to apps like Ovis. |
| M3-D2 | First-party app detectors only (Ovis only in M3); no generic service registry or name discovery. | Addressing is `(node, port)`; keeps the node a passive reporter. |
| M3-D3 | The probe never reads Ovis's bridge token. | The descriptor holds a credential. |
| M3-D4 | The node dials the app's loopback port itself; tunn.sh never reaches app ports. | Preserves E2EE blind relay and the app's "loopback = this PC" model. |
| M3-D5 | Forward allowlist = probed app ports on loopback; permission = M2 `Allowed`. | Smallest surface that makes `ssh -L` to Ovis work; no new policy. |
| M3-D6 | Desktop only (`ssh -L` shown in `info` / TUI); mobile and the relay gateway moved to the backlog. | Covers the actual need now; the mobile path likely belongs inside Ovis's own app (ProxyJump). |
| M3-D7 | `info` / TUI show OS/arch and the login command per node; apps appear through their node (`info` suffix, TUI `enter` dialog), never as their own column or tab; `hello.platform` replaces `labels`. | What you need to act; apps belong to a node, and mixing them into the node table was confusing. |
