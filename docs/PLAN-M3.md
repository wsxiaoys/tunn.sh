# PLAN — tunn.sh (M3)

Status: **planned** (docs only; no code yet) · builds on
[`PLAN-M2.md`](PLAN-M2.md) · Last updated: 2026-11-25

No backward compatibility (as in M2): protocol, room files and CLI are a
developing interface.

**M3 in one line:** nodes detect a running Ovis, tunn.sh shows it in `info`
and the TUI together with a ready-to-paste `ssh -L` command, and the node
accepts that forward, so a remote Ovis opens in a local browser over the same
end-to-end encrypted `ssh -J` path.

```sh
$ ssh tunn.sh info
room hazy-gecko-59 · you are admin (admin)

nodes:
  tinybox  online  up 2h  admins only  linux/amd64, 64 cpu, 126G, gpu=6xRTX, ovis  ssh -J tunn.sh tinybox
           ovis 0.5.4 on :7317  ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox

$ ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox   # then open http://localhost:7317
```

Mobile access, the relay gateway and other apps are out of scope; they are in
[`BACKLOG.md`](BACKLOG.md#local-apps-beyond-m3).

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

| In M3 | Not in M3 (→ [`BACKLOG.md`](BACKLOG.md#local-apps-beyond-m3)) |
| --- | --- |
| Ovis probe on every node (`hello.apps`, `caps`) | T3 Code and other app detectors |
| Apps in `ssh tunn.sh info` and the TUI, with the `ssh -L` command | `info --json` / listing API |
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

Lives in `internal/node/probe.go`. The descriptor dir and default port are
parameters so tests can point them at a temp dir and a fake server.

---

## 4. Protocol

`hello` gains `apps`; a new node → server `caps` message replaces the list.
Both stay in the dependency-free `internal/proto`.

```json
{"type":"hello","version":1,"host_key":"ssh-ed25519 AAAA…",
 "labels":["linux/amd64","64 cpu","126G","gpu=6xRTX"],
 "shell":"herdr","hostname":"tinybox",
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

**`ssh tunn.sh info`** (any member, filtered by `Allowed` as in M2): `ovis`
is appended to the node's labels, and each app gets an indented line under
its node with version, port and the `ssh -L` command (example at the top).

**TUI, Nodes tab:**

- INFO column: `ovis` joins shell and labels (`herdr, ovis, linux/amd64, …`).
- Detail pane: one row per app:
  `ovis      ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox  (0.5.4)`
  followed by a muted `then open http://localhost:7317`.
- Copy: `enter` / `c` keeps copying the `ssh -J` login; **`o`** copies the
  forward command of the selected node's Ovis (hidden from the footer and
  help when the node has no app).
- `?` help gains a row `open ovis  ssh -N -L <port>:127.0.0.1:<port> -J …`.

---

## 7. Open questions

1. **Local port collisions.** Keep "local = remote" and document the
   workaround (proposed), or print a different default local port when the
   remote port is Ovis's default? Ovis's cookies are not port-isolated, so a
   local and a forwarded Ovis on the same `localhost` may interfere; needs a
   quick check against a real Ovis.
2. **Health shape.** Confirm `/api/health` → `{ok: true, auth: {…},
   version}` against the current Ovis release before freezing the detector.
3. **Ovis on a non-loopback bind** (e.g. `0.0.0.0`): still forward to
   `127.0.0.1` (proposed), never to the LAN address.

---

## 8. Phases

### M3.1 — Probe & report
- [ ] `probe.go`: Ovis detector (descriptors → health), periodic re-probe, `caps` on change.
- [ ] Unit test: descriptor `token` is never decoded or sent; symlinks / oversize / dead pids skipped.
- [ ] `proto.App`, `hello.apps`, `TypeCaps`; server validates, stores in `mesh.Node`, bumps generation.
- [ ] `info`: `ovis` label + per-app line with the `ssh -L` command.
- [ ] TUI: INFO column, detail rows, `o` copy, help row.

### M3.2 — Forwarding
- [ ] `direct-tcpip` in the node SSH server: loopback + probed ports only; re-probe on miss.
- [ ] e2e: fake Ovis (health endpoint + descriptor in a temp `HOME`) shows up in `info`;
      `ssh -N -L` reaches it through `-J`; rejected for other ports, non-loopback hosts, and
      callers not `Allowed`; `-R` still rejected.
- [ ] Manual check against a real Ovis on `tinybox`; resolve open questions 1–2.
- [ ] Docs: `ssh tunn.sh help` row, plan status.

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
