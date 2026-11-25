# PLAN — tunn.sh (M1, archived)

> **Archived.** This is the milestone-1 plan (agent / box roles), kept for
> history. It is superseded by the M2 plan in [`../PLAN-M2.md`](../PLAN-M2.md),
> which merges agent and box into a single kind of node.

Status: P0–P4 implemented · Last updated: 2026-11-24

This is the plan for the **mesh** design. It replaces an earlier, unrelated
egress-proxy (`ssh -D`) product; that code and its docs were removed and live
only in git history (last commit: `c46c6177cb303bd79f1d04542cb0964009a05874`).

`tunn.sh` is a single central SSH service that assembles scattered machines into
one ad-hoc cluster. Every machine dials **out** to `tunn.sh`; none of them needs
an inbound port, a public address, or a system `sshd`. All node traffic uses
OpenSSH **`ProxyJump` (`-J`)** so connections are **end-to-end encrypted** —
`tunn.sh` relays opaque ciphertext and never sees terminal or file plaintext.

**One `agent` that thinks, many `box`es that execute — managed and accessed by
your SSH keys (`admin`).**

- No inbound ports anywhere except `tunn.sh` itself.
- No `tunn.sh` package to install: admins use **stock `ssh`**; `agent` and
  `box` machines need only **stock `ssh` + POSIX `sh`** (a tiny static Go
  node binary is cached automatically in `~/.cache/tunn.sh/`).
- **End-to-end encrypted in v1**: `ssh -J tunn.sh agent` and
  `ssh -J tunn.sh box+<name>` tunnel an inner SSH session straight into the
  node binary's embedded Go SSH server; `tunn.sh` only sees connection metadata
  and byte counts.
- Identity is an SSH public key. Node roles and admin rights are assigned in the Wish TUI.
- Everything is scoped to a **room**; a key belongs to at most one room.

---

## 1. Usage

The boundary is simple:

- **Control plane (`tunn.sh` itself)** — `ssh tunn.sh` (Wish TUI), `ssh tunn.sh
  connect | sh` (node connect), `ssh tunn.sh info` (plain-text room info).
- **Data plane (E2EE via `ProxyJump`)** — `ssh -J tunn.sh agent` (or
  `agent+<name>` for multi-agent) and `ssh -J tunn.sh box+<name>` route an
  end-to-end encrypted SSH connection through `tunn.sh` straight to that node.

### Command summary

| Caller | Command | What it does |
| --- | --- | --- |
| **Admin (human)** | `ssh tunn.sh` | Opens the **Wish TUI** (auto-creates a room if key is new). Inspects online nodes, authorizes/revokes SSH public keys (`agent`, `box`, or additional `admin` keys), and displays/copies the `ssh -J` command for any node. |
| **Agent / box** | `ssh tunn.sh connect [--daemon] \| sh` | Caches the static Go node binary into `~/.cache/tunn.sh/` and opens the outbound relay tunnel using the machine's authorized SSH key. Same command for both roles. |
| **Agent / admin (non-interactive)** | `ssh tunn.sh info` | Plain-text room info — online boxes and their labels (for agents and scripts; denied for `box`-only keys). |
| **Admin → agent** | `ssh -J tunn.sh agent` | End-to-end encrypted attach to the agent's muxed TTY (`herdr`/`tmux`). |
| **Agent / admin → box** | `ssh -J tunn.sh box+<name> '<cmd>'`<br>`scp -J tunn.sh ...` / `sftp -J tunn.sh ...` | End-to-end encrypted command execution and file transfer on a box. |

### 1.1 Admin — `ssh tunn.sh` (Wish TUI)

First run with a new key immediately creates a room and opens the TUI. The TUI
is the room control plane: it never terminates your agent TTY in plaintext —
selecting the agent shows (and copies via OSC 52) its `ssh -J` command:

```console
$ ssh tunn.sh
┌─ tunn.sh · otter-42 ──────── [1] machines  [2] access ───────┐
│    NAME        ROLE    STATUS      INFO                      │
│  ▸ macbook     agent   ● up 2h     herdr, darwin/arm64       │
│    gpu-1       box     ● up 5d     linux/amd64, gpu          │
│                                                              │
│  connect  ssh -J tunn.sh agent  (E2EE)                       │
│                                                              │
│  [enter] Copy cmd   [a] Add   [e] Edit   [d] Revoke          │
└──────────────────────────────────────────────────────────────┘
```

- **Machines tab** (front page): the agent (pinned on top) and boxes, with
  status/labels; enter copies the selected machine's `ssh -J` command (or
  `ssh tunn.sh connect | sh` while it's offline). `a` authorizes a machine
  key (name + role: agent *or* box), `e` edits, `d` revokes.
- **Access tab**: admin keys — who may open this TUI and `ssh -J` into every
  machine. A key can be both a machine and an admin (your laptop as the
  agent); each tab only adds or removes its own side.

No separate `new`, `join`, `invite`, `allow`, `kick`, or `close` CLI commands
are needed — everything a human manages lives inside the Wish TUI.

### 1.2 Node (agent / box) — `connect`

From the machine's side, `agent` and `box` run the **exact same command**:

```console
$ ssh tunn.sh connect | sh
✔ connected to otter-42 as agent   macbook  (mux: herdr, session: default)
```

```console
$ ssh tunn.sh connect | sh
✔ connected to otter-42 as box  gpu-1
  labels: linux/x86_64, 64 cpu, 256G, gpu=2xA100
```

`tunn.sh` knows the machine's name and role(s) from its authorized public key:

- **`agent`** exposes a muxed TTY on its embedded SSH server (using sensible
  defaults: auto-detect `herdr` → `tmux` → login shell, create-or-attach on
  first SSH attach) and can reach boxes.
- **`box`** exposes `exec`, `shell` + PTY, and `sftp` on its embedded SSH
  server (following the box's normal OS user permissions) and cannot see
  anything else in the room.

Optional flag: `--daemon` (install a user-level autostart unit). No other
flags in v1.

### 1.3 Using boxes from the agent

From the agent machine (whether driven by a human or a coding agent), each
box is a standard SSH jump target:

```sh
ssh tunn.sh info                                          # room info: online boxes & labels
ssh -J tunn.sh box+gpu-1 'cd ~/proj && pytest -x'      # run; exit code is returned
ssh -J tunn.sh box+gpu-1 bash -s < script.sh           # pipe a script to the box
scp -J tunn.sh file box+gpu-1:~/proj/                  # copy in
scp -J tunn.sh box+gpu-1:~/proj/out.json .             # copy out
rsync -az -e 'ssh -J tunn.sh' ./proj/ box+gpu-1:~/proj/ # sync a tree
sftp -J tunn.sh box+gpu-1                              # interactive SFTP
```

All traffic between caller and box is **end-to-end encrypted**: `tunn.sh`
only handles the outer `ProxyJump` (`direct-tcpip`) forward and never decrypts
the inner SSH session.

---

## 2. Roles, topology & vocabulary

```
   admin (ssh -J tunn.sh agent)              box (compute)
        │  E2EE inner SSH                        ▲   E2EE inner SSH
        ▼                                        │   (over outbound stream mux)
   ┌─────────────────── tunn.sh ─────────────────┴──────┐
   │ Wish TUI · auth (key→room,roles) · blind byte relay │
   │ subsystem stream mux · direct-tcpip ProxyJump       │
   └───────────────────────┬────────────────────────────┘
                           │ outbound stream mux (opaque ciphertext)
                           ▼
                       agent: embedded SSH ── herdr/tmux ── pi / Claude Code / Codex
```

The mesh itself has only **two node roles** (`agent` and `box`). Humans are
not a mesh node — your SSH public key(s) are **room admins** that manage the
room via `ssh tunn.sh` and attach to nodes with plain `ssh -J`.

| Role | Connects with | Provides / can do | Not allowed |
| --- | --- | --- | --- |
| **agent** *(node)* | `ssh tunn.sh connect \| sh` | exposes a muxed terminal (E2EE); can `ssh -J` to boxes | see other rooms; manage the room |
| **box** *(node)* | `ssh tunn.sh connect \| sh` | exposes `exec` / `shell` / `sftp` (E2EE) | see the agent or other boxes |
| **admin** *(human key)* | `ssh tunn.sh` / `ssh -J tunn.sh ...` | manages the room in Wish TUI; can `ssh -J` to agent and boxes | — |

- **Exactly one `agent` per room (v1).** The agent machine muxes its own
  terminals; `tunn.sh` does not try to. (See §9 for multi-agent — addressed as
  `ssh -J tunn.sh agent+<name>`.)
- **Node role and admin are independent.** One SSH key belongs to at most one
  room, has at most one node role (`agent` or `box`) and, separately, may be an
  `admin` (e.g. your laptop's key is the agent and an admin, no second key).
  Both `agent` and `box` connect the exact same way (`connect`); the server
  and node binary enforce what each role exposes.

### Vocabulary

| Term | Meaning |
| --- | --- |
| **room** | Membership and access boundary for an agent, boxes, and admin keys. |
| **agent / box** | The only two **node roles** in the mesh: `agent` owns the muxed terminal and can reach boxes; `box` provides compute and filesystem access. |
| **admin** | An authorized human SSH public key (not a mesh node) that can open the Wish TUI to manage the room and `ssh -J` into any node. |
| **node** | Shorthand for an `agent` or `box`. Addressed via `ProxyJump` as `agent` (or `agent+<name>`) and `box+<name>`; the caller's SSH key determines what is permitted. |
| **`connect`** | The SSH command (`ssh tunn.sh connect [--daemon]`) that prints a tiny POSIX `sh` bootstrapper. Piped to `sh`, it caches the static Go **node binary** under `~/.cache/tunn.sh/` and opens the outbound SSH subsystem tunnel. |
| **stream mux** vs. **terminal mux** | **Stream mux** multiplexes opaque byte streams over the node's single outbound SSH subsystem channel (feeding `ProxyJump` connections into the node's embedded SSH server). **Terminal mux** is `herdr`/`tmux`/`zellij` running on the agent machine. |

---

## 3. Identity, rooms, roles

- **One public key → at most one room, with a node role (`agent` | `box` |
  none) and an independent `admin` flag.** The SSH request (`shell`,
  `subsystem tunn.sh`, `direct-tcpip`, `exec`) selects the action, and
  `tunn.sh` checks whether the key holds the required role / admin right.
- **First SSH creates a room automatically.** When an unknown key runs
  `ssh tunn.sh`, `tunn.sh` creates a room (e.g. `otter-42`), adds that key as
  an `admin`, and opens the Wish TUI immediately — no separate `new` command.
- **Adding members:** an `admin` authorizes a machine's SSH public key inside
  the Wish TUI, giving it a **name** (e.g. `macbook`, `gpu-1`) and either a
  machine role (`agent` / `box`, Machines tab) and/or admin access (Access tab). No invite codes or join tokens in v1.
- **End-to-end authentication:** `tunn.sh` gates the outer `ProxyJump`
  (`direct-tcpip`) by room membership and role, and syncs the room's authorized
  caller public keys to each node so the node's embedded SSH server verifies
  the caller's key directly on the inner E2EE handshake too.
- A **room id** (e.g. `otter-42`) exists internally, but an admin normally
  never types it — the key finds the room.
- **No separate owner:** every `admin` key has full room-management rights, so
  one person can authorize several device keys (laptop, phone, …) and revoke a
  lost device in the TUI.

---

## 4. Transport model — blind relay + embedded node SSH

We deliberately do **not** use `ssh -R` port forwards. `-R` binds a real host
port, which (a) collides across users, (b) is visible to every process on the
host, and (c) needs a listener (`sshd`) on the box.

Instead, each `agent` or `box` opens **one outbound SSH subsystem channel**
(`ssh -T tunn.sh -s tunn.sh`) and runs a **stream multiplexer** (e.g. `yamux`
or simple length-prefixed byte streams) on top of it:

1. **Control stream (cid 0):** lightweight JSON messages (`hello` / `welcome`
   with node labels + authorized caller pubkeys, `ping`/`pong`).
2. **Data streams (cid 1..N):** each incoming `ssh -J tunn.sh agent` or
   `ssh -J tunn.sh box+<name>` (`direct-tcpip` channel on `tunn.sh`) opens
   one stream `cid` to the target node and blindly copies bytes in both
   directions.
3. **Node side (embedded Go SSH server):** the Go node binary hands each stream
   `cid` (as a `net.Conn`) straight to `golang.org/x/crypto/ssh.NewServerConn`.
   No custom `spawn`/`resize`/`signal`/`fs` RPC protocol is needed — standard
   SSH handles PTYs, window resize, signals, exit codes, SFTP, and encryption
   end-to-end.

### What the node-side bridge looks like

Abbreviated Go — the entire data plane is just handing a muxed `net.Conn` to
`golang.org/x/crypto/ssh`:

```go
// On the node binary: each stream opened by tunn.sh over the outbound
// subsystem (e.g. via yamux) is a raw net.Conn carrying the caller's E2EE
// inner SSH session.
func acceptLoop(mux *yamux.Session, sshCfg *ssh.ServerConfig) error {
	for {
		conn, err := mux.Accept()
		if err != nil {
			return err
		}
		go serveInnerSSH(conn, sshCfg)
	}
}

func serveInnerSSH(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close()
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			_ = ch.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		go handleSession(ch) // agent: attach terminal mux | box: exec / shell / sftp
	}
}
```

**No ports, no collisions, no custom RPC protocol, and end-to-end encrypted by
default.**

### Fetching and running the node binary without installing a package

`tunn.sh` ships a tiny static Go binary (`CGO_ENABLED=0`, ~4–6 MB, cross-built
for `linux`/`darwin` × `amd64`/`arm64`) fetched on demand via a 10-line POSIX
`sh` bootstrapper:

```sh
ssh tunn.sh connect | sh
```

1. `ssh tunn.sh connect ...` prints a small POSIX `sh` bootstrapper to stdout.
2. `sh` detects `uname -sm` and caches the matching static node binary in
   `~/.cache/tunn.sh/` (skipping download if already up to date).
3. The node binary opens `ssh -T tunn.sh -s tunn.sh` (authenticated by the
   machine's authorized SSH key), starts the stream mux, and serves inner SSH
   connections using a persistent node host key stored under `~/.cache/tunn.sh/`.

Dependencies: **stock `ssh` + POSIX `sh`.** Zero language runtime, no system
`sshd`, no package manager, no inbound ports — works even in minimal
Alpine/containers. A reconnect loop with backoff is built into the node binary;
`--daemon` is an explicit opt-in that installs a `systemd --user` / `launchd`
unit for the same loop.

### Interactive Wish TUI vs. headless `connect` & `ProxyJump`

`tunn.sh` is a [Wish](https://github.com/charmbracelet/wish) app. What a caller
*sees* depends on the **SSH request type plus the calling key's role**:

| caller sends | scope | handler | shows a TUI? |
| --- | --- | --- | --- |
| `shell` + pty, **admin** (or unknown key) | interactive | Wish TUI (auto-create room if new; agent command / nodes / keys) | yes |
| `exec "connect …"` | one-shot | prints the `sh` bootstrapper | no (plain stdout) |
| `exec "info"` (**agent** or **admin** key) | one-shot | plain-text room info — online boxes & labels (denied for box-only keys) | no (plain stdout) |
| `direct-tcpip` to `agent` / `box+<name>` (`ssh -J`) | long-lived | blind byte relay to node's stream mux (E2EE) | no (transparent) |
| `subsystem tunn.sh` (opened by node binary) | long-lived | stream mux (role verified against key) | no (headless) |

The Wish TUI keeps the splash / theme from the earlier product
(`internal/tui/splash.go`, `theme.go`).

---

## 5. Visibility & permission matrix

| caller \ can act on | box | agent | manage room |
| --- | --- | --- | --- |
| **box** | — | ✗ | ✗ |
| **agent** | ✓ exec / sftp (E2EE) | ✗ | ✗ |
| **admin** | ✓ debug (E2EE) | ✓ attach (E2EE) | ✓ |

- A **box cannot see anything else** in the room, even other boxes. A
  compromised box cannot pivot.
- The **`agent` sees only boxes**, never other agents (there is only one in
  v1) and cannot manage the room.
- Box-to-box data must transit the `agent`; a direct box↔box
  channel is a possible, admin-authorised opt-in later.

---

## 6. Agent TTY (mux) — how the terminal starts

The `agent` node binary does not need the session to pre-exist. When an admin
connects with `ssh -J tunn.sh agent`, the agent's embedded SSH server runs a
*create-or-attach* command in a PTY (`creack/pty`):

```sh
herdr --session default                 # starts if absent, attaches if present
tmux -L tunn new-session -A -s default  # -A = attach if the session exists
```

- The **first SSH attach** (`ssh -J tunn.sh agent`) creates the mux session.
- Disconnect → the mux server keeps the agent running.
- Reconnect / multiple terminals → attach to the **same** session. herdr/tmux
  handle multiple attached terminals and window resize natively.

Details: the session is named `default` for both muxes, so the agent lands in
the mux's default session rather than a `main` one. tmux additionally uses a
**dedicated socket** (`-L tunn`) so we never attach into a user's own tmux
server. The `agent` node binary **only permits the one default attach command**
on its embedded SSH server (enforced on the agent machine itself, so even a
compromised `tunn.sh` cannot run arbitrary code on it).

---

## 7. Exposing boxes to coding agents (design notes)

1. **Embedded node SSH (primary).** The box's Go node binary handles `exec`,
   `shell` + `pty-req` (`creack/pty`), and `subsystem sftp`
   (`github.com/pkg/sftp`), following the box's normal OS user permissions.
   Zero installs, E2EE via `ssh -J tunn.sh box+<name>`, works with every
   coding agent's built-in `ssh`/`scp`/`rsync`/`sftp` tools.
2. **Optional MCP (later).** If structured tools (`node_list`, `node_exec`,
   `node_read`, `node_edit`, `node_grep`, `job_logs`, `job_kill`) are ever
   wanted, use a **fixed** tool set with a `node` argument — never generate one
   tool per box, or the tool list churns and breaks prompt caching.

"Large output never crosses tunn.sh" is a rule, not a mechanism: `exec` is a
transparent pipe, so callers should write big outputs on the box and tail
them.

---

## 8. Phases

### P0 — Docs
- [x] Write this plan.
- [x] Remove the legacy egress-proxy code (`internal/proxy`, `registry`, `config`, `auth`) and docs.

### P1 — Server core + rooms + Wish TUI
- [x] `cmd/tunn.sh`: a Wish/charm SSH server (`internal/server`).
- [x] Public-key auth → `{room, role, admin}` resolver; unknown key auto-creates a room on `ssh tunn.sh` (with a PTY).
- [x] Room registry and public-key allowlist (`key → {room, role, admin}`), persisted as JSON (`internal/store`).
- [x] Wish TUI for admins: `[1] machines` (agent + boxes: status, copy `ssh -J` command, authorize/edit/revoke) and `[2] access` (admin keys), plus close room (`internal/tui`).

### P2 — Outbound stream mux + `ProxyJump` blind relay
- [x] `SubsystemHandlers["tunn.sh"]`: `yamux` stream mux + JSON control stream for `hello` / `welcome` / `keys` / `error` (`internal/proto`, `internal/mesh`).
- [x] `direct-tcpip` for `agent` (`agent+<name>`) and `box+<name>`: authorize caller, blindly relay bytes (counted per node) to the node's stream mux.
- [x] `connect` emitting the `sh` bootstrapper (caches the static `tunn` client in `~/.cache/tunn.sh/`); reconnect loop, `--daemon`.

### P3 — Embedded Go SSH server on boxes + `info`
- [x] `tunn` client on boxes (`cmd/tunn`, `internal/node`): `golang.org/x/crypto/ssh` server handling `exec`, `shell`+`pty-req` (`creack/pty`), `subsystem sftp` (`pkg/sftp`), signals, exit status.
- [x] Persistent node host key in `~/.cache/tunn.sh/host_ed25519`.
- [x] Plain-text `ssh tunn.sh info` (online boxes & labels; agent + boxes for admins).

### P4 — Agent TTY attach
- [x] `tunn` client on the agent: embedded SSH server restricted to the default terminal mux (`herdr --session default` → `tmux -L tunn new-session -A -s default` → login shell); `exec`/`sftp` refused.
- [x] Multiple simultaneous terminals via the mux, E2EE via `ssh -J tunn.sh agent`.

### Implementation notes (v1)

- **Layout:** `cmd/tunn.sh` (server), `cmd/tunn` (the static client run on
  agents/boxes, ~5 MB, no charm deps), `internal/{proto,store,mesh,server,tui,node}`,
  `e2e/` (drives everything with stock `ssh`/`scp`/`sftp`/`rsync`).
- **Client binary:** `make build` puts `bin/tunn.sh` and `bin/tunn` side by
  side for local development. `make dist` builds `tunn` and `tunn.sh` for
  linux/amd64, linux/arm64 and darwin/arm64. The server hands out the clients
  from a `--clients DIR` of `tunn-<os>-<arch>` files (or a single `--client`
  for local dev) over SSH itself (`ssh tunn.sh download <os>/<arch>`), so the
  bootstrapper needs no `curl`. It detects the node's `uname -s`/`uname -m`,
  pins the matching sha256, and verifies it when `sha256sum`/`shasum` exist.
- **Storage:** see "Storage" below.
- **Bootstrapper env:** `TUNN_SSH` (ssh command, e.g. `ssh -i ~/.ssh/node`),
  `TUNN_CACHE` (cache dir), `TUNN_MUX` (`herdr|tmux|shell`). Pass them to the
  `sh` side: `ssh tunn.sh connect | TUNN_SSH='ssh -i k' sh`.
- **Server flags:** `--rooms DIR` and `--key FILE` (**required**), `--addr`, `--public`
  (what users type: `tunn.sh` or `host:port`; used in every printed command),
  `--client`, and `--clients DIR` (directory of per-platform clients; overrides
  `--client`).
- **Inner auth:** tunn.sh pushes caller keys per node role (box ← admin +
  agent keys; agent ← admin keys) on `welcome` and on every membership
  change; the node's embedded SSH server enforces them itself.
- **Machine role vs admin in the TUI:** `[1] machines` edits only a key's
  role (radio `( ) agent (•) box`: ←/→ / space, or `g`/`b`), `[2] access`
  only its admin flag. Authorizing a key that is already in the room grants
  that tab's side to it (your admin key added in Machines as `agent` → your
  laptop is the agent); revoking in one tab keeps the other side, and the key
  is deleted only when neither is left. Changing the role or name of a
  connected node asks it to reconnect.
- **Revocation / replacement:** revoking a key or closing the room sends the
  node a control `error` and drops its tunnel; a second tunnel with the same
  key replaces the first. These refusals are fatal for the node (exit code
  3, which the systemd unit does not restart).
- **Sessions:** caller env is limited to `LANG`, `LC_*`, `COLORTERM`,
  `TERM_PROGRAM*`; when the caller disconnects, the process group gets
  `SIGHUP`.

### Storage

- **Durable state = one JSON file per room** in the data dir passed with the
  required `--rooms` flag (no default): `<rooms>/room-<id>.json` holds the
  room id, created time and members (`name`, normalized public key, role, admin,
  added time). The server's SSH host key is a separate required flag
  (`--key`); tunn.sh reads no implicit paths (nothing under `~`).
- All rooms are loaded into memory at startup (with an index `key → room`;
  a key found in two room files is a startup error; a member with no valid
  role/admin, e.g. the old `"roles": [...]` format, is skipped with a logged
  warning, as is noted for a room left without an admin). Each mutation rewrites
  only the affected room's file atomically (temp file + `rename`, mode 0600)
  under a mutex, rolling back the in-memory change if the write fails;
  closing a room deletes its file.
- **Ephemeral state is memory only:** online nodes, their labels/host keys,
  live streams and relayed byte counts — rebuilt as nodes reconnect after a
  restart.
- Fine for a single server process and thousands of keys. Move to SQLite (or
  similar) when we need multiple server instances, audit history, or
  incremental writes.

### Known gaps / next

- Any key may authenticate to `tunn.sh` (needed for room auto-creation), so
  with several keys in `ssh-agent` the *first offered* key is your identity;
  use `IdentitiesOnly`/`-i` if that's not the intended one.
- `--daemon` (systemd `--user` / launchd) and the `herdr` attach path are not
  covered by automated tests yet; tmux create-or-attach is.
- A container-based Linux e2e (the Dockerfile and GHCR image are built by CI,
  but the e2e suite still runs on the host).
- Windows node support (the node still uses Unix process groups/signals).
- `ssh tunn.sh info` doesn't yet print node host keys for `known_hosts`
  pinning (they're already sent in `hello`).

---

## 9. Discussed choices & future extensions

Items explicitly discussed and scoped out of v1 — recorded here so future
readers know they were considered and how the design accommodates them:

- **Embedded node SSH scope & future `sshd` / port forwarding**: v1's embedded
  Go SSH server implements the `session` channel (`exec`, `shell` + `pty-req`,
  `subsystem sftp`) and rejects TCP port forwarding (`-L`/`-R`/`-D`) by
  default. Adding `-L`/`-D` later is simply accepting `direct-tcpip` inside the
  node binary, or forwarding the mux stream to a local system `sshd` — zero
  change to `tunn.sh` or user commands.
- **Web terminal (post-v1)**: out of scope for v1. When added later, rather
  than running a heavy WASM SSH stack in the browser or breaking E2EE, follow
  the lightweight **Ovis** pattern: `xterm.js` + pure-JS **Noise NK
  (`Noise_NK_25519_ChaChaPoly_SHA256`)** over WebSocket, paired via a URL
  `#fragment` (which browsers never send to the server) carrying the agent's
  public key and a one-time pairing code. The Go node binary terminates Noise
  on the same outbound stream mux and feeds the local terminal mux, so
  `tunn.sh` continues to blind-relay ciphertext (noting the standard web caveat
  that the hosted page itself remains a trust root unless self-hosted).
- **One-command interactive picker (optional shell alias)**: since a remote
  Wish TUI cannot spawn a local `ssh -J` process directly, power users can add
  a one-line local alias (`tunn() { target=$(ssh -t tunn.sh pick) && ssh -J tunn.sh "$target"; }`)
  if they want TUI selection + automatic E2EE attach later.
- **Multiple agents**: one `agent` per room is a v1 simplification, not a
  structural limit. Every node already has a unique name assigned in the TUI,
  so supporting several agents is additive: `ssh -J tunn.sh agent+<name>`
  selects a specific agent, while bare `ssh -J tunn.sh agent` targets the only
  online agent.
- **Invite codes**: v1 uses public-key allowlists in the Wish TUI only. Add
  one-time invite codes later only if pasting public keys proves tedious.
- **Box↔box transfer**: agent-mediated by default; expose an
  admin-approved direct channel only if needed.
- **Overlay alternative**: if a user already has Tailscale, it can carry the
  underlay; document when plain `ssh` (this design) is preferred.

---

## 10. Decision log

| # | Decision | Rationale |
| --- | --- | --- |
| D1 | Machines dial **out**; only `tunn.sh` is reachable | No inbound ports/NAT work on anyone else. |
| D2 | **Stock `ssh` + POSIX `sh`** only (static Go node binary) | Zero language runtime dependency; works in minimal containers; single Go codebase for server and node. |
| D3 | No `ssh -R` ports; use a **subsystem stream mux + `ProxyJump`** | No port collisions; real per-connection isolation; zero custom `spawn`/`fs` RPC protocol. |
| D4 | **E2EE by default in v1** (`ssh -J tunn.sh agent` / `box+<name>`) | `tunn.sh` is a blind byte relay; inner SSH terminates inside the node binary's embedded Go SSH server. |
| D5 | One key → at most one room, **one node role + independent admin flag** | Node role (agent/box) and admin rights are unrelated; a node's key can also be an `admin`. The SSH request disambiguates the action. |
| D6 | **Two mesh node roles (`agent` / `box`) + room `admin` keys** | Management power lives with people (`admin` keys), not with the agent machine. Humans aren't a mesh node — attaching to the agent is just `ssh -J tunn.sh agent`. |
| D7 | Boxes are **invisible to each other**; `agent` sees boxes | Limits blast radius of a compromised box. |
| D8 | Box tooling is **plain `ssh`/`scp`/`rsync`/`sftp` with `-J`** | Works for humans and any coding agent (pi / Claude Code / Codex / opencode) with no bespoke CLI or per-agent code. |
| D9 | Agent session uses a **dedicated mux**, create-or-attach | Survives SSH disconnect; resumes the agent conversation. |
| D10 | `connect` emits a tiny **`sh` bootstrapper**, run via `\| sh` | Caches the static Go binary under `~/.cache/tunn.sh/`; no package manager or manual install. |
| D11 | "Big data never crosses tunn.sh" is policy, not transport | Keeps the central VM small and cheap. |
| D12 | **Wish TUI is control plane only** (shows/copies `ssh -J` cmd) | Keeps all agent TTY traffic E2EE without breaking zero-install `ssh`. |
| D13 | Reference deployment is **Fly.io: one machine + one volume, anycast on port 22** (free IPv6; dedicated IPv4 optional) | Port 22 is what makes `ssh tunn.sh` / `ssh -J tunn.sh` verbatim; a single machine keeps the in-memory mesh correct. See [DEPLOY.md](../DEPLOY.md). |
