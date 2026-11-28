# PLAN — tunn.sh (M2, archived)

> **Archived.** Implemented and kept for history. Superseded by
> [`PLAN-M3.md`](PLAN-M3.md), then [`PLAN-M4.md`](PLAN-M4.md).

Status: **M2 implemented** · M1 implemented ·
Last updated: 2026-11-25

**No backward compatibility.** The control protocol, room files and CLI are a
developing interface: M2 replaces M1 outright. No migrations, no aliases, no
compat fields; existing rooms are recreated and nodes re-run `connect`.

M1 (agent / box roles, P0–P4) is archived in
[`PLAN-M1.md`](PLAN-M1.md); the next milestone (Ovis discovery +
`ssh -L`) is planned in [`PLAN-M3.md`](PLAN-M3.md). Everything M1 says about the
transport (outbound subsystem, yamux, blind relay, embedded node SSH,
bootstrapper, storage) still holds unless this document says otherwise.

**M2 in one line:** there are no more agents or boxes. A room has **nodes**
(machines that ran `connect`) and **admins** (keys that manage the room).
Admins reach every node; a node reaches another node only if the target is
switched **reachable**.

---

## 0. What changes from M1

| Perspective | M1 | M2 |
| --- | --- | --- |
| Concepts | `agent` / `box` node roles + `admin` flag | **node** + **admin** (independent), in a **room** |
| Member record | `role: agent \| box \| ""`, `admin` | `node: bool`, `reachable: bool`, `admin: bool` |
| TUI "add node" | name + role radio (agent / box) | name + `[ ] reachable by other nodes` |
| Addressing | `agent`, `agent+<name>`, `box+<name>` | **`<name>`** |
| Nodes per room | exactly one agent, any number of boxes | any number of nodes |
| Plain login (`ssh -J tunn.sh <name>`) | agent: mux attach (herdr → tmux → shell); box: login shell | login shell, or the node's `--shell` command if set |
| Node SSH surface | agent: terminal attach only; box: shell / exec / sftp | **shell / exec / sftp on every node** |
| Who reaches whom | admin → all; agent → boxes; box → nothing | admin → all; node → node **iff target is reachable** |
| Keys pushed to a node | box: admins + agents; agent: admins | admins, plus every other node key if the node is reachable |
| Policy code | role checks spread over `Resolve`, `CallerKeys`, `RoleKeys`, session code | one function, `Allowed(caller, target)` |
| Terminal mux | detected by the node (`detectMux`, `TUNN_MUX`) | not tunn.sh's business; opt in with `connect --shell` |
| Node → server report | `hello.mux` | `hello.shell` |
| `ssh tunn.sh info` | admins: agent + boxes; agents: boxes | admins: all nodes; a node: nodes it can reach |

Why: the agent/box split was mostly a preset of what a node exposes, not two
kinds of machine. The "agent only runs the mux, so a compromised tunn.sh
cannot run code on it" guarantee never held (tunn.sh pushes the caller keys,
and a mux pane is a shell). The one property worth keeping — *a compromised
compute machine must not be able to get into your laptop* — is kept by the
per-node **reachable** switch, default off.

---

## 1. Usage

- **Control plane** — `ssh tunn.sh` (Wish TUI), `ssh tunn.sh connect | sh`,
  `ssh tunn.sh info`.
- **Data plane (E2EE via `ProxyJump`)** — `ssh -J tunn.sh <name>` routes an
  end-to-end encrypted SSH connection through tunn.sh to that node's embedded
  SSH server. tunn.sh relays ciphertext only.

### Command summary

| Caller | Command | What it does |
| --- | --- | --- |
| **Admin** | `ssh tunn.sh` | Wish TUI: list nodes, authorize / revoke keys, toggle *reachable*, copy `ssh -J` commands. A new key auto-creates a room. |
| **Node** | `ssh tunn.sh connect [--daemon] [--shell '<cmd>'] \| sh` | Caches the static `tunn` client and opens the outbound tunnel. |
| **Admin / node** | `ssh tunn.sh info` | Plain-text room info: the nodes the caller can reach, status and labels. |
| **Admin / node** | `ssh -J tunn.sh <name> ['<cmd>']`<br>`scp` / `sftp` / `rsync -e 'ssh -J tunn.sh'` | E2EE login shell, command execution and file transfer, subject to §3. |

### 1.1 Admin — Wish TUI

```console
$ ssh tunn.sh
┌─ tunn.sh · otter-42 ─────────────── [1] nodes  [2] access ──────┐
│    NAME        STATUS      REACH   INFO                          │
│  ▸ macbook     ● up 2h     —       herdr, darwin/arm64           │
│    gpu-1       ● up 5d     ✓       linux/amd64, gpu              │
│                                                                  │
│  connect  ssh -J tunn.sh macbook  (E2EE)                         │
│                                                                  │
│  [enter] Copy cmd  [a] Add  [e] Edit  [r] Reachable  [d] Revoke  │
└──────────────────────────────────────────────────────────────────┘
```

- **Nodes tab**: every node, sorted by name. `a` authorizes a node key
  (reachable checkbox, default off; the name is optional and derived, §1.4),
  `e` edits, `r` toggles
  *reachable*, `d` revokes. Toggling *reachable* takes effect immediately (new
  `keys` push); no reconnect.
- **Access tab**: admin keys. A key can be a node and an admin at once (your
  laptop); each tab adds / removes only its own side (unchanged from M1).
- Empty state explains the model in one line: *"Nodes run `ssh tunn.sh
  connect | sh`. Admins reach every node; nodes reach each other only when
  the target is reachable by other nodes."*

### 1.2 Node — `connect`

Every machine runs the same command:

```console
$ ssh tunn.sh connect | sh
✔ connected to otter-42 as gpu-1  (reachable)  linux/amd64, 64 cpu, 256G
```

Flags (passed to `ssh tunn.sh connect …`, forwarded by the bootstrapper to
`tunn connect`):

- `--daemon` — install a user-level autostart unit (unchanged).
- `--shell '<cmd>'` — the command a **plain interactive login** runs instead
  of the login shell (see §4). Typical use:

  ```sh
  ssh tunn.sh connect --shell 'herdr --session default' | sh
  ssh tunn.sh connect --daemon --shell herdr | sh   # persisted in the unit
  ```

  Equivalent env on the `sh` side: `… | TUNN_SHELL=herdr sh` (like
  `TUNN_SSH` / `TUNN_CACHE`). The flag wins if both are set.

### 1.3 Using nodes

```sh
ssh tunn.sh info                                       # what can I reach?
ssh -J tunn.sh macbook                                 # login shell (or --shell cmd)
ssh -t -J tunn.sh macbook herdr                        # pick your own mux per connection
ssh -t -J tunn.sh macbook zellij attach -c
ssh -J tunn.sh gpu-1 'cd ~/proj && pytest -x'          # exit code is returned
ssh -J tunn.sh gpu-1 bash -s < script.sh
scp -J tunn.sh file gpu-1:~/proj/
rsync -az -e 'ssh -J tunn.sh' ./proj/ gpu-1:~/proj/
sftp -J tunn.sh gpu-1
```

The M1 "agent + boxes" workflow is now just a convention: run your coding
agent on any node and switch the compute nodes it should use to *reachable*.

### 1.4 Names are derived, always editable

Names are unique per room (nodes and admins share one namespace) and are the
node's address (`ssh -J tunn.sh <name>`). Nobody has to type one:

1. **From the key comment** when a key is added. `ssh-ed25519 AAAA…
   meng@MacBook-Pro.local` → `macbook-pro`. Applies to keys added in the TUI
   (both tabs) and to the first admin key of an auto-created room.
2. **From the node's hostname** on its **first** `connect` (sent in
   `hello.hostname`), if the name is still automatic. The hostname is more
   reliable than a key comment (comments are often missing or stale).
3. **Fallback** when neither exists: `node-<4 hex of the key fingerprint>`
   (nodes) or `admin-<…>` (admin-only keys).

Rules:

- **Normalize**: lowercase; keep the host part of `user@host`; drop the
  domain (first DNS label only, so `.local` / FQDNs go away); replace other
  characters with `-`; collapse repeated `-`; trim to 32; strip leading /
  trailing `-`.
- **Single DNS label**: names match `^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`
  (no `.` or `_`, unlike M1's rule), so `<name>.relay.tunn.sh` (M3) stays
  under one wildcard certificate. Applies to edited names too.
- **Conflicts**: the first keeps the plain name, later ones get `-1`, `-2`, …
  (`gpu`, `gpu-1`, `gpu-2`), trimming the base so the result fits 32.
- **Automatic until fixed**: a member keeps `name_auto: true` until either an
  admin edits the name, or the node's first connect sets it from the
  hostname. After that it never changes by itself: renaming changes the
  node's address, so it must be a deliberate edit.
- **Always editable**: the TUI add form pre-fills the derived name; `e` edits
  it any time. A manual name is never overwritten.

---

## 2. Concepts & vocabulary

| Term | Meaning |
| --- | --- |
| **room** | Membership and trust boundary. A key belongs to at most one room. |
| **node** | A machine authorized in the Nodes tab that runs `connect`. Has a unique **name** and a **reachable** switch. |
| **reachable** | Per-node switch, **default off**. On: other nodes in the room may `ssh -J` into it. Off: only admins may. |
| **admin** | A key that opens the Wish TUI and may `ssh -J` into every node. Independent of being a node. |
| **`--shell`** | Per-node command for plain interactive logins (e.g. `herdr`). Chosen by whoever runs `connect`; tunn.sh does not interpret it. |
| **stream mux** | yamux over the node's single outbound `tunn.sh` subsystem channel (unchanged). Not to be confused with a *terminal* mux (herdr / tmux / zellij), which tunn.sh no longer knows about. |

---

## 3. Access policy

One function decides everything; both enforcement points derive from it so
they can never disagree:

```go
// Allowed reports whether caller may open an inner SSH session on target.
func Allowed(caller, target store.Member) bool {
	switch {
	case caller.Admin:
		return true // admins reach every node
	case caller.Node && target.Reachable && caller.Key != target.Key:
		return true // nodes reach reachable nodes
	}
	return false
}
```

| caller \ target | node, reachable **off** | node, reachable **on** | manage room |
| --- | --- | --- | --- |
| **node** (not admin) | ✗ | ✓ shell / exec / sftp | ✗ |
| **admin** | ✓ | ✓ | ✓ |

Enforcement:

1. **tunn.sh, outer hop** — `mesh.Resolve(callerKey, name)` looks up both
   members and returns `ErrDenied` unless `Allowed`.
2. **Node, inner hop** — `CallerKeys(room, target)` = keys of every member
   `m` with `Allowed(m, target)`. Sent on `welcome` and re-sent (`keys`) on
   every membership / reachable change; the node's embedded SSH server
   rejects any other key.

Visibility follows the same rule: `info` and the node list show a non-admin
node only the nodes it can reach.

**Trust model: you trust the tunn.sh server.** Both hops are driven by
tunn.sh (the node trusts the keys tunn.sh pushes, and the node binary itself
is served by tunn.sh), so a compromised server can impersonate callers and
replace node code. End-to-end encryption only stops it from *reading*
traffic. If that is not acceptable, **self-host tunn.sh** (one binary + a
rooms directory, see `DEPLOY.md`) so the server is yours.

Deliberately not planned: node-local key allowlists (just a public-key
distribution problem users can solve with their own tools), a signed
membership scheme like Tailscale's tailnet lock (needs a user-held signing
step on every change, which conflicts with zero-install admins), and printing
node host keys (the printed value would come from the same server; `ssh`'s
own `known_hosts` pinning already detects a changed host key).

A room is otherwise a trust zone: anything inside a reachable node is
available to every node in the room.

**Extensibility.** Groups / tags and rules ("laptops → gpu", per-capability
rules such as `forward:7317`) later replace the body of `Allowed` and the data
it reads, without protocol, node or CLI changes. A room with no rules keeps
today's behaviour.

---

## 4. Node behaviour

The node's embedded SSH server is identical on every node (the M1 box
behaviour plus `--shell`):

| Inner SSH request | Behaviour |
| --- | --- |
| `shell` + `pty-req` | `--shell` set: `$SHELL -l -c 'exec <cmd>'` (login PATH, so `~/.local/bin/herdr` resolves). Unset: login shell. |
| `shell` without pty | login shell (a mux needs a terminal; `--shell` is ignored) |
| `exec '<cmd>'` | `$SHELL -c '<cmd>'` — `--shell` is ignored |
| `subsystem sftp` | `pkg/sftp` server |
| `direct-tcpip`, `tcpip-forward` | rejected in M2 (`direct-tcpip` is M3) |

- `--shell` is only a default. `ssh -t -J tunn.sh <name> bash -l` always gets
  a plain shell, so a broken `--shell` command can't lock you out.
- If the `--shell` command fails, that session prints the shell's error and
  exits; the node keeps running.
- Removed: `detectMux`, `muxSpec`, `TUNN_MUX`, `Config.Mux`, the
  agent-only session branch, the dedicated `tmux -L tunn` socket. Herdr /
  zellij / tmux persistence is entirely the user's (`--shell`, or their shell
  rc auto-start).
- Env hygiene, signals, exit status, `SIGHUP` on disconnect: unchanged.

---

## 5. Control protocol

Control stream (newline-delimited JSON on yamux stream 0). Breaking change
from M1, no compatibility: M1 and M2 nodes / servers are not expected to
interoperate.

### `hello` (node → server)

Before (M1):

```json
{"type":"hello","version":1,"host_key":"ssh-ed25519 AAAA…",
 "labels":["darwin/arm64","10 cpu","32G"],"mux":"herdr"}
```

After (M2):

```json
{"type":"hello","version":1,"host_key":"ssh-ed25519 AAAA…",
 "labels":["darwin/arm64","10 cpu","32G"],
 "shell":"herdr --session default"}
```

```go
Shell    string `json:"shell,omitempty"`    // --shell command, "" = login shell
Hostname string `json:"hostname,omitempty"` // os.Hostname(), for name derivation (§1.4)
```

`mux` is removed. `shell` is for display (TUI INFO, `info`); `hostname` only
feeds automatic naming. Local apps
(`apps`, a `caps` message) come with M3.

### `welcome` (server → node)

`role` is removed. A `reachable` field lets the node print it in its connect
line.

---

## 6. Implementation notes for M2

- **Store.** `Member{Name, NameAuto, Key, Node, Reachable, Admin, Added}`.
  Name derivation / normalization / conflict suffixes live in `store`
  (`DeriveName(keyComment, hostname, fingerprint)`, `UniqueName`), so the TUI,
  room auto-creation and the first-connect rename share them. The first-connect
  rename bumps the mesh generation and re-pushes nothing else (keys are
  unchanged). No
  migration of M1 room files (they carry `role`, which is no longer read). A
  member with neither `node` nor `admin` is skipped with a warning (as in M1).
- **Addressing.** `ParseTarget(host)` accepts a bare node name only;
  `agent`, `agent+<name>`, `box+<name>` are gone. `ErrAmbiguous` goes away.
- **Caveat — bare names and ssh_config.** `ssh -J` sends the *resolved*
  `HostName`. If the user's `~/.ssh/config` has a `Host gpu-1` entry (or a
  `Host *` rewriting `HostName`), the forward target changes. It bit in
  practice (a `Host tinybox` → ngrok entry), so the explicit **`node+<name>`**
  form is accepted too and is immune; the "unknown target" error quotes the
  target tunn.sh actually received and points at `node+<name>`. Also in
  `ssh tunn.sh help` and the TUI help.
- **`--shell` plumbing.** `connect`'s argument string arrives as one SSH exec
  string, so the server needs a small shell-word parser for `--shell '<cmd>'`
  (today it only matches `--daemon`) and must re-quote the value with `shq`
  when writing the bootstrapper. Test values with spaces, quotes and `$`.
  `--daemon` stores it in the systemd / launchd unit arguments.
- **Server.** `mesh.Node` drops `Role` / `Mux`, gains `Shell`. `NodeRole`, `RoleKeys`, `proto.RoleAgent` / `RoleBox` go away.
  `info` prints one node list.
- **Node.** One session handler; `Config.Shell` replaces `Config.Mux`.
- **TUI.** Role radio → reachable checkbox; `r` toggles; ROLE column → REACH;
  INFO shows `shell` (first word) and labels; empty-state copy.

---

## 7. Phases

### M2.0 — Docs
- [x] Archive the M1 plan (`docs/archive/PLAN-M1.md`) and write this plan.

### M2.1 — Unified node model (server)
- [x] Store: `node` / `reachable`, tests.
- [x] Derived names (§1.4): key comment, first-connect hostname, fallback, `-N` suffixes, `name_auto`, single-DNS-label name rule.
- [x] `Allowed()`; `Resolve` and `CallerKeys` built on it; `keys` push on reachable change.
- [x] Bare-name addressing (`agent` / `box+` forms removed).
- [x] `info`: one list, filtered by `Allowed`.

### M2.2 — Node binary
- [x] Single session handler (shell / exec / sftp everywhere); remove mux detection and `TUNN_MUX`.
- [x] `--shell` / `TUNN_SHELL`: bootstrapper forwarding, quoting, daemon persistence.
- [x] Connect line: `as <name> (reachable)`.
- [x] `hello.shell` replaces `hello.mux`; server stores and displays it.

### M2.3 — TUI
- [x] Reachable checkbox + `r` toggle, REACH column, INFO with shell, copy.

### M2.4 — Tests & docs
- [x] e2e: drop `TestAgentTmux` and `TUNN_MUX=shell`; add reachable on/off
      matrix, `--shell` login vs exec, bare-name targets.
- [x] Update `DEPLOY.md` cross-references.

---

## 8. Future (post-M2)

- **M3 — Ovis discovery + `ssh -L`** ([`PLAN-M3.md`](PLAN-M3.md)): Ovis
  probe, apps in `info` / TUI, node `direct-tcpip`. Mobile and the relay
  gateway are in `BACKLOG.md`: [Mobile access](../BACKLOG.md#mobile-access),
  [Node web apps from the browser](../BACKLOG.md#node-web-apps-from-the-browser).
- **Groups / rules** replacing `Allowed` (§3).
- **Multi-instance / room-aware router** before scaling past one server
  machine (see DEPLOY.md).
- Still open from M1: web terminal (Noise NK over WebSocket), optional MCP
  tool set, invite codes, local `pick` alias, Windows nodes, `info` printing
  node host keys for `known_hosts`, container-based e2e.

---

## 9. Decision log

M1 decisions D1–D4, D8, D10–D13 stand (see archive). M2 changes:

| # | Decision | Rationale |
| --- | --- | --- |
| D14 | **Agent and box merge into one kind: node.** Supersedes D5, D6, D9. | The split was a preset of exposed surfaces, not two kinds of machine. |
| D15 | **Per-node `reachable` switch, default off; admins reach all.** Supersedes D7. | Keeps the one property that mattered (a compromised compute node can't reach your laptop) with one boolean. |
| D16 | **All policy in one `Allowed()`**, feeding both `Resolve` and `CallerKeys`. | Outer and inner enforcement can't drift; groups / rules later replace one function. |
| D17 | **Plain login = login shell; `connect --shell` sets a per-node default.** | tunn.sh stops knowing about terminal muxes; users pick herdr / zellij / tmux themselves. |
| D18 | **Addressing by bare node name**, with `node+<name>` as the explicit form; `agent` / `box+` forms removed. | No roles left to encode; shortest command. `node+` bypasses ssh_config `HostName` collisions. |
| D19 | **Local app probe, port forwarding, app shell and relay gateway move to M3.** | A probe with nothing to consume it is premature; M2 stays node unification + `--shell`. |
| D20 | **No backward compatibility** (protocol, room files, CLI). | Developing interface; migrations and aliases cost more than recreating a room. |
| D21 | **Trust the server; self-hosting is the answer** — no node allowlists, no tailnet-lock-style signing, no host-key printing. | Removing the server from the trust base needs a user-held signing step per change, which conflicts with zero-install admins; the cheap alternatives add little. |
| D22 | **Names are derived** (key comment → first-connect hostname → fingerprint fallback), single DNS label, `-N` on conflict, frozen after first connect, always editable. | Nobody should have to invent names; addresses must not change behind the user's back. |
