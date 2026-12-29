# The tunn.sh guide

Use tunn.sh to run a build on another machine, copy the results back, or
return to a running terminal session from your phone. The node makes an
outbound connection: you don't need root, a VPN interface, or an inbound
firewall rule. On a computer, the tools you already use — `ssh`, `scp`,
`sftp`, and `rsync` — still work.

## 1. Create a room and add a node

A **room** groups the SSH public keys you authorize. Your SSH key is your
identity—there is no separate account or password. Rooms cleanly separate two
roles:

- **Device (`device`)** — your interactive human identity (SSH on your computer
  or the paired tunn.sh app) that manages the room and reaches every node.
  Hardware/biometric agents (Secretive, YubiKey, 1Password) and
  passphrase-protected keys work out of the box for Devices.
- **Node (`node`)** — a machine, container, or sandbox you want to reach,
  running the unattended `tunn` daemon under a local OS user. Every node uses
  its own dedicated, unattended `~/.local/share/tunn.sh/host_ed25519` (`0600`)
  key for both its room identity and SSH host key, and joins as **Restricted**
  by default (inbound-only access until explicitly granted full node-to-node
  access).

See [Manage access](#8-manage-access) for what each role can do.

If you don't have an SSH key on your computer yet, create one first:
`ssh-keygen -t ed25519` (a passphrase or hardware/biometric key is fine; for
Touch ID, YubiKey, 1Password, or TPM setup, see
[Hardware & Biometric SSH Keys](#9-hardware--biometric-ssh-keys)). Remote
machines joining as nodes do not need a personal `~/.ssh/id_ed25519` key at
all—`tunn connect` creates `~/.local/share/tunn.sh/host_ed25519` automatically.

1. On your computer, run `ssh tunn.sh` from a terminal. If the key isn't in a
   room yet, this creates a room and adds your computer as its first device.
2. In the room UI, select **[1] nodes**, then press **i** to mint an invite
   code. Copy the generated command and run it **on the machine you want to
   reach**:

   ```sh
   ssh tunn.sh connect --code <code> | sh
   ```

   Pass `--name <name>` (1–32 chars of `a-z`, `0-9`, and interior `-`) to set the
   node's name instead of deriving it from the hostname, or re-run
   `ssh tunn.sh connect --name <name> | sh` on an enrolled node to rename it.

3. Keep the invite dialog open. `tunn connect` generates (or loads)
   `~/.local/share/tunn.sh/host_ed25519` on the target machine and submits it
   over an isolated SSH connection, so the approval dialog displays the exact
   SHA-256 fingerprint of that node's `host_ed25519` key—approving both its
   room membership and SSH host key in one step. New nodes default to
   **Restricted** (`[x] Restricted`, zero lateral SSH access to other nodes in
   the room); press `space` / `r` before approving (or edit later via **e** in
   the TUI / node settings in the app) if you want that node to reach peer
   nodes. Each code is single-use and expires after 10 minutes.
4. Back on your computer, run `ssh tunn.sh info` to find the node name and see
   whether it's online.

**Making your own Device a node too (Device self-enrollment):** on any computer
already authorized as a **Device** (such as your MacBook or desktop), no invite
code is needed—just run `ssh tunn.sh connect | sh`. You authenticate once with
your Device key; the relay mints a short-lived, single-use enrollment ticket
and `tunn connect` enrolls that machine's dedicated, unattended
`~/.local/share/tunn.sh/host_ed25519` key as a **Restricted** node by default
(so an unattended key on disk cannot laterally SSH into other nodes in the
room; you can toggle `Restricted` off in **[1] nodes → e** if desired).

Because the background `tunn` daemon connects to `tunn.sh` using isolated SSH
flags (`-i ~/.local/share/tunn.sh/host_ed25519 -o IdentitiesOnly=yes -o IdentityAgent=none`)
and Device self-enrollment writes `~/.ssh/config.d/tunn.conf` without
`IdentityFile`, a MacBook or desktop running `tunn connect` can simultaneously
use Secretive (Touch ID), YubiKey, 1Password, or a passphrase-protected key in
`~/.ssh/config` as its interactive Device key without editing
`~/.ssh/config.d/tunn.conf` and without triggering background biometric or
passphrase prompts.

Other machines join with an invite code (**[1] nodes → i**), a non-interactive
enrollment `--ticket` (for containers and automation), or the non-interactive
`ssh tunn.sh node add` CLI. Existing managed daemons previously enrolled with a
`~/.ssh/id_*` key automatically migrate their node identity in place to
`~/.local/share/tunn.sh/host_ed25519` on update with zero downtime, preserving
their node name and `known_hosts` host key.

`connect` runs a bootstrap script from the relay. It downloads the tunn client,
sets up the managed SSH config, and installs a user service where available.
You can inspect the script before piping it to `sh`.

When run from a terminal, `connect` shows an arrow-key menu for what to launch
on interactive logins. Choose an installed multiplexer — **herdr**, **Zellij**,
**tuios**, **hc**, or **rex** — to create a session on the first login and
reattach on later logins. Choose your regular shell if you don't need that.
Without a terminal, the installer defaults to the login shell.

For containers and cloud sandboxes without `systemd --user` or `launchd`, see
[Run in containers and cloud sandboxes](#6-run-in-containers-and-cloud-sandboxes).

## 2. Choose how to connect

**Recommended: install the dialer on the computer you're connecting from.**
Replace `builder` with the name shown by `ssh tunn.sh info`.

```sh
ssh tunn.sh install | sh
# or over HTTPS (e.g. if outbound :22 is blocked):
curl -fsSL https://tunn.sh/install.sh | sh

ssh builder.tunn
```

The dialer starts fast and connects directly over QUIC on your LAN or over the
internet using UDP hole punching, so machines behind NAT can often talk without
sending traffic through the central relay. If a direct path isn't available yet,
it starts on an in-room peer relay or the central relay and upgrades in place to
a faster path without dropping SSH. Sessions also survive laptop sleep/wake and
network switches. The inner SSH session is encrypted end to end on every route.
See [How It Works](../README.md#how-it-works) for the transport details.

The installer writes `~/.ssh/config.d/tunn.conf` and adds
`Include config.d/tunn.conf` to `~/.ssh/config`; it does not enroll
this computer as a node.

**Windows (PowerShell):** Windows is supported both as a **device** (caller)
and as a **target node** (zero-admin by default, with ConPTY interactive
PowerShell, `exec`, loopback `-L` forwarding, and SFTP). Windows Terminal is
recommended.

Install the dialer (device / caller):

```powershell
ssh tunn.sh install --ps1 | Out-String | iex
# or over HTTPS (e.g. if outbound :22 is blocked):
irm https://tunn.sh/install.ps1 | iex

ssh builder.tunn
```

This downloads and verifies `tunn.exe` into `%USERPROFILE%\.cache\tunn.sh`,
adds it to your user `PATH`, writes `%USERPROFILE%\.ssh\config.d\tunn.conf`,
and includes it from `%USERPROFILE%\.ssh\config` (UTF-8 without BOM), which works from PowerShell,
Win32-OpenSSH, VS Code / Cursor Remote-SSH, and Git Bash. Pass `--dial=false`
for a relay-only `ProxyJump` block.

Connect a Windows machine as a target node:

```powershell
# Interactive invite code (approve the fingerprint in your room TUI):
ssh tunn.sh connect --code <code> --ps1 | Out-String | iex

# Non-interactive enrollment with a room ticket:
ssh tunn.sh connect --name <name> --ticket <ticket> --ps1 | Out-String | iex

# Already enrolled (or on the same Windows machine that created the room):
ssh tunn.sh connect --ps1 | Out-String | iex
```

You can also run `tunn connect` directly once `tunn.exe` is installed, with
explicit persistence flags (`-f` / `--foreground`, `--session`, or `--system`):

| Mode | Flag | Admin required? | Trigger & Token | Survives RDP Disconnect? | Survives Sign out / Reboot? | Notes |
| --- | --- | --- | --- | --- | --- | --- |
| **Foreground** | `-f` / `--foreground` | No | Current shell process | Yes (while shell lives) | No | Best for ephemeral sessions or external supervisors. |
| **Session task (zero-admin default)** | *(default when non-admin)* or `--session` | No | Task Scheduler `LogonTrigger` + `InteractiveToken` (`LeastPrivilege`), or detached background fallback if `schtasks` is unavailable | **Yes** — disconnecting RDP (closing the RDP window without signing out) keeps the session and `tunn` alive | Starts automatically at next logon; **stops on explicit Sign out** | Writes only inside `%USERPROFILE%` (no `HKLM` or `Program Files`). Pass `--session` to force this mode even from an elevated shell. |
| **Boot-level task** | `--system` *(or default when elevated)* | **Yes** (Administrator) | Task Scheduler `BootTrigger` + `S4U` (`HighestAvailable`) under your user SID | **Yes** | **Yes** — starts at boot without logon and survives Sign out | Fails with an elevation error if run non-admin (never silently downgrades). **S4U caveat:** Windows `S4U` tasks store no password and cannot access password-authenticated mapped SMB network shares; use `--session` if your remote sessions need mapped drives. |

- **Zero-admin vs. enterprise policy boundaries:** In default non-admin mode,
  `tunn.exe` needs no UAC elevation, no inbound firewall rule, no VPN driver,
  and no writes outside `%USERPROFILE%`, and automatically falls back to
  outbound HTTPS/WebSocket (`:443`) if TCP `:22` or UDP is blocked. On managed
  enterprise endpoints where AppLocker, WDAC, or EDR policies block unsigned
  executables under `%USERPROFILE%`, an administrator allowlist or approved
  binary path is still required.
- **Inspect or stop a Windows node:** `tunn status`, `tunn logs -n 100`, and
  `tunn disconnect` (gracefully signals the running daemon to flush its lease,
  removes the `tunn-node` scheduled task, and preserves your host key).

**No installation needed: use OpenSSH with `-J`.**

```sh
ssh -J tunn.sh builder
```

This always uses the central relay. Use `ssh -J tunn.sh builder.tunn` if your
local `~/.ssh/config` already defines `Host builder`. If you want the short
hostname but can't run the dialer, install the relay-only config instead:
`ssh tunn.sh install --dial=false | sh`.

## 3. Use the SSH tools you already know

`builder.tunn` works with standard OpenSSH tools (`scp`, `rsync`, `sftp`,
`-L`, `-D`, `-A`) and Remote-SSH editors (VS Code, Cursor, Zed) — just use
`builder.tunn` as the target host.

A few `tunn.sh`-specific behaviors to know:

- **Port forwarding boundaries (`-L` / `-D` / `-R`):** forwarding is restricted
  to loopback on the node (`127.0.0.1`, `::1`, or `localhost`). When the target
  is `localhost`, the node probes IPv4 (`127.0.0.1`) and then IPv6 (`::1`), so
  `::1`-bound dev servers (such as Node or Vite) work automatically.
  Non-loopback targets are rejected, and reverse port forwarding (`-R`) is not
  supported on nodes (to expose a local HTTP service publicly through the edge
  server, see [Expose a local web app publicly](#expose-a-local-web-app-publicly-tunn-expose--ssh--r)).
- **Remote-SSH editors:** the embedded SSH server handles SFTP, local port
  forwarding, and OpenSSH keepalives (`keepalive@openssh.com`), so VS Code
  Remote-SSH, Cursor, and Zed work over direct QUIC or relay without extra
  configuration.
- **Pick up where you left off:** if you chose a multiplexer (**herdr**,
  **Zellij**, **tuios**, **hc**, or **rex**) during setup, `ssh builder.tunn`
  opens or reattaches to its session automatically, so work keeps running if
  your connection drops. Explicit commands like `ssh builder.tunn 'pwd'` still
  run outside the multiplexer.

## 4. Open remote web apps in your browser

To open remote dev servers and web UIs directly in your desktop browser without
setting up `-L` forwards for every port, start the local device runtime and
control panel:

```sh
tunn up
```

`tunn up` installs a persistent user service on `127.0.0.1:22879`
(`launchd` on macOS, `systemd --user` on Linux, Task Scheduler on Windows) and
opens the local control panel at `http://127.0.0.1:22879/` (use `-f` /
`--foreground` to run in the foreground without installing a service, or
`--no-open` to skip opening the browser).

The local proxy on `127.0.0.1:22880` always forwards `*.tunn`. The **System
PAC** toggle starts **off** on first run; flip it on in the local panel to
automatically configure the system PAC on macOS, Linux (GNOME/KDE), and Windows
so browsers route `*.tunn` through `127.0.0.1:22880` without manual proxy
settings.

Once enabled, open any loopback service on a node at
`http://<node>.tunn:<port>` (or `https://<node>.tunn:<port>`):

```text
http://builder.tunn:3000
https://builder.tunn:8443
```

HTTP, HTTPS, and WebSockets are supported — including Vite/Next.js HMR,
Jupyter, Grafana, and Storybook. Only single-label `<node>.tunn` hostnames are
routed (multi-label names like `a.b.tunn` are rejected).

- **Automatic host-key pinning:** `tunn dial` automatically pins each
  authorized room node's Ed25519 host key in `~/.local/share/tunn.sh/known_hosts`
  on first connect (so you don't need to manually `ssh builder.tunn` before
  opening `http://builder.tunn:3000`) and fails closed if a pinned key later
  changes.
- **Existing system proxy manager:** enabling the browser proxy never
  overwrites an existing system PAC or proxy configuration. When another tool
  owns the system proxy, `tunn` leaves it untouched; configure your proxy or
  browser to route `*.tunn` through `127.0.0.1:22880` directly (or point your
  browser at `http://127.0.0.1:22879/proxy.pac`).
- **Exit Node & unified `127.0.0.1:22880` proxy:** `tunn up` runs a single
  loopback proxy on `127.0.0.1:22880` that speaks both `socks5h://127.0.0.1:22880`
  (TCP and UDP ASSOCIATE) and `http://127.0.0.1:22880` (HTTP CONNECT and plain
  HTTP). Single-label `<node>.tunn:<port>` requests always route to that node's
  loopback. To route outbound public internet traffic through one of your room
  nodes over direct QUIC (`tunn-exit/1`), select an online **Exit Node** in the
  `http://127.0.0.1:22879/` panel and point your app, browser, or CLI tool at
  `socks5h://127.0.0.1:22880` or `http://127.0.0.1:22880` (for example,
  `curl --proxy socks5h://127.0.0.1:22880 https://ifconfig.me`). Exit Nodes
  allow public internet destinations only and block private/LAN ranges on the
  exit host.
- **Turn it off:** toggle the browser proxy or Exit Node off in the local panel
  (keeping the panel and persistent signal socket running), or run `tunn down`
  to stop the Device subsystem and restore only the system PAC settings that
  `tunn` applied. Under the unified daemon, `tunn down` keeps the daemon and
  user service running if Node (`tunn connect`) or Expose (`tunn expose`) is
  still active, and stops and removes the OS service only once neither is
  enabled.

### Expose a local web app publicly (`tunn expose` & `ssh -R`)

When your `tunn.sh` server has a dedicated public expose domain configured
(`--expose-domain expose.example.com` / `TUNN_EXPOSE_DOMAIN`), any room device
or unrestricted node can expose a local HTTP, WebSocket, or SSE service to the
public web using standard OpenSSH `-R` — with no extra client install. Every
route requires a `<name>` (1..54 chars of lowercase `a-z`, `0-9`, `-`); the
server assigns a deterministic `https://<name>-<suffix>.expose.example.com` URL
using a server-keyed HMAC suffix so `room.ID` is never exposed publicly:

```sh
# 1. Named public URL (https://web-<suffix>.expose.example.com)
ssh -R web:80:127.0.0.1:3000 expose@tunn.sh

# 2. Multiple named services in the same room (each gets an independent suffix)
ssh -R web:80:127.0.0.1:3000 -R api:80:127.0.0.1:8080 expose@tunn.sh
# -> https://web-<suffix>.expose.example.com
# -> https://api-<suffix>.expose.example.com

# 3. Session options: preserve public Host header, require Basic Auth, set TTL
ssh -R web:80:127.0.0.1:3000 expose@tunn.sh -- --preserve-host --auth user:pass --ttl 4h
```

Without `-N`, `expose@tunn.sh` prints the assigned `https://` URLs and streams a
compact live access log until you press **Ctrl-C** (or `--ttl` expires).

For persistent, auto-reconnecting background tunnels managed by the unified
desktop `tunn` daemon (with automatic `:443` fallback, sleep/wake & Wi-Fi roam
reconnect, and `prefs.json` persistence — without requiring Node or Device mode
to be enabled), use `tunn expose`:

```sh
# Persist & start a background expose route (--name is required)
tunn expose 3000 --name web

# Named route with Basic Auth and preserved Host header
tunn expose 127.0.0.1:8080 --name api --preserve-host --auth user:pass

# Foreground mode (runs in terminal; Ctrl-C stops; does not persist to prefs)
tunn expose -f 3000 --name preview

# Inspect live URLs, states, and logs
tunn expose ls
tunn expose ls --json
tunn logs --expose

# Remove one route by name or remove all routes
tunn expose rm api
tunn expose rm --all
```

Removing the last expose route automatically stops the daemon if neither Node
(`tunn connect`) nor Device (`tunn up`) is enabled. Conversely, `tunn down` and
`tunn disconnect` keep the daemon running while expose routes remain active. Use
`ssh -N -R web:80:127.0.0.1:3000 expose@tunn.sh` for headless/background
forwarding with defaults. By default, `Host` is rewritten to `localhost` so
local dev servers (Vite, Next.js, Astro) work without DNS-rebinding errors; pass
`--preserve-host` to forward the public `Host` header unchanged.

To expose an HTTP service running on **another node** in your room:

```sh
# Option A (recommended, direct from the target node — no laptop hop):
ssh -t builder.tunn 'ssh -R app:80:127.0.0.1:8765 expose@tunn.sh'
# -> https://app-<suffix>.expose.example.com

# Option B (via your laptop, works even if the target node is restricted):
ssh -fNL 18765:127.0.0.1:8765 builder.tunn
ssh -R app:80:127.0.0.1:18765 expose@tunn.sh
```

Public expose is an **opt-in L7 TLS-terminating reverse proxy** on the edge
server (outside the E2EE blind-relay path used by `<node>.tunn` and `tunn up`).
All incoming `X-Tunn-*` headers from public clients are stripped before reaching
your backend, and revoking or restricting the forwarding key immediately tears
down the tunnel. See [Security & Threat Model](security-model.md) for details.

## 5. Access from a phone or Mac

The native client (iOS / macOS / Android) is the way in from a phone or a Mac. Pair it
through the **[2] devices → a** flow in `ssh tunn.sh`; the pairing secret stays
in the URL `#fragment`, so it never reaches a server. Verify the incoming key
fingerprint and approve it in the TUI.

The native app embeds the same direct QUIC and session-resume engine as
`tunn dial`. In addition to the terminal and **Files / Changes / Docs** panel,
it adds:

- an in-app **Web** browser for remote loopback services (`<node>.tunn:<port>`)
  with **Bookmarks**, and
- live agent monitoring and tab/pane switching — coding agents (**Claude Code**,
  **Codex**, **OpenCode**, **Pi**, **Antigravity**) run in their own TUI in the
  terminal while `tunn` tracks OSC 7501 agent status across **herdr**,
  **Zellij**, **tuios**, **hc**, and **rex**.

## 6. Run in containers and cloud sandboxes

Containers and ephemeral cloud sandboxes typically lack `systemd --user` or
`launchd` and start without an interactive TTY. Use these flags and environment
variables to wire `tunn` cleanly into a container image or startup hook:

- **Non-interactive setup:** pass `--foreground` and `--shell` (or set
  `TUNN_SHELL`) so headless containers skip the interactive shell picker and
  let your entrypoint or supervisor own the process:

  ```sh
  ssh tunn.sh connect --foreground --name <name> --shell bash | sh
  ```

  With a stateless enrollment ticket, pass `--ticket <t>` alongside `--name`:

  ```sh
  ssh tunn.sh connect --name <name> --ticket <t> | sh
  ```

- **Detached mode caveat:** without `systemd --user` or `launchd`, `connect`
  starts a detached daemon that survives shell logout, **not** a container
  restart. Put the startup command printed by the installer (or `connect
  --foreground`) in your container entrypoint.
- **Keep a stable node identity and host key across rebuilds:** persist
  `TUNN_DATA` (default `~/.local/share/tunn.sh`, where `host_ed25519` lives) on
  a mounted volume so recreated containers keep their room enrollment and don't
  trigger `known_hosts` warnings.
- **Custom SSH override (optional):** `tunn` uses `$TUNN_DATA/host_ed25519`
  automatically by default, isolated from `~/.ssh/config`. Only set
  `TUNN_SSH='ssh -i /path/to/key'` if you explicitly want to authenticate with
  a different pre-authorized key:

  ```sh
  ssh -i /path/to/key tunn.sh connect --foreground --shell bash | TUNN_SSH='ssh -i /path/to/key' sh
  ```

- **Opt out of peer relay and Exit Node:** on ephemeral or bandwidth-capped
  containers, set `TUNN_PEER_RELAY=false` (or pass `--peer-relay=false` to
  `tunn connect`) so the container neither relays traffic for other nodes in
  the room nor serves as an Exit Node.
- **Pin the direct UDP listen port:** behind a NAT with static port forwarding
  or DNAT, set `TUNN_DIRECT_PORT=<port>` (or pass `--direct-port <port>` to
  `tunn connect`) to bind a fixed UDP port (`1`–`65535`; `0` or unset picks a
  random ephemeral port). When set, a bind failure exits with an error rather
  than falling back to a random port.

## 7. Use tunn.sh with coding agents

`install` and `connect` offer to install the agent skill (and keep it synced),
or you can install or refresh it standalone anytime over SFTP/SCP with:

```sh
mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/
```

This copies `~/.agents/skills/tunn/SKILL.md` directly from your room (no piped
shell script needed; works on Unix and Windows OpenSSH). When installed via
`tunn install` or `tunn connect`, `~/.claude/skills/tunn` is also linked when
`~/.claude` exists. The skill teaches coding agents to
discover room nodes via `ssh tunn.sh info` and work on them over `<node>.tunn`.

- **Help agents pick the right machine:** create `~/.config/tunn.sh/NOTES.md`
  on each node with a YAML frontmatter `description:` (up to 240 chars), e.g.:

  ```markdown
  ---
  description: Linux x86_64 build box
  ---

  - Work under `~/work`; Docker builds use BuildKit.
  ```

  The node daemon watches `~/.config/tunn.sh/NOTES.md` (override with
  `$TUNN_CONFIG` or `$XDG_CONFIG_HOME`) and syncs only `description:` to
  `ssh tunn.sh info`, while the Markdown body stays local on the node for
  agents to read over E2EE SSH. In Docker or container deployments, mount
  `~/.config/tunn.sh` on a persistent volume so `NOTES.md` survives restarts.
- **Bound an agent's reach:** an agent reaches the room using the SSH key of
  the machine it runs on. Run the agent on a node enrolled with a **node-only
  key** so the agent cannot manage the room (add or revoke keys, pair devices,
  or close the room).
- **Multiplexers for agent workflows:** choosing **herdr**, **Zellij**,
  **tuios**, **hc**, or **rex** during node setup lets coding agents
  (**Claude Code**, **Codex**, **OpenCode**, **Pi**, and **Antigravity**) run
  in their own TUI in the terminal while surfacing structured tab/pane
  switching and live OSC 7501 agent status in the tunn.sh app.
- **Hosted cloud agents & mobile agent apps:** to connect a cloud coding agent
  (such as Codex, Grok Bot, or Duet) to your own machines as a device over
  `:443`, see [Connect cloud agents to your room](cloud-agents.md).

## 8. Manage access

- **Devices** manage the room (open the `ssh tunn.sh` TUI, mint node invites,
  add or revoke keys, pair apps, manage push registration, or close the room)
  and can reach every node. Use **[2] devices → a** to add an SSH public key
  (including Secretive, YubiKey, 1Password, or passphrase-protected keys) or
  pair an app.
- **Nodes** use their dedicated, unattended `~/.local/share/tunn.sh/host_ed25519`
  identity and cannot manage the room. Add a node via **[1] nodes → i** (invite
  code) or by running `ssh tunn.sh connect | sh` on an existing Device; press
  **e** on a node in **[1] nodes** to rename it or toggle **Restricted**:
  - **Restricted (default for all new nodes — `--code` invites, Device
    self-enrollment, `--ticket`, and `node add`):** accepts inbound connections
    only and cannot reach other nodes in the room (zero lateral movement).
    `connect` omits `IdentityFile` from both `Host tunn.sh` and `Host *.tunn` in
    `~/.ssh/config.d/tunn.conf`, leaving your `~/.ssh/config` Device key (such
    as Secretive Touch ID) in charge of both room admin and outbound SSH.
  - **Full access (opt-in — uncheck `Restricted` during invite approval, pass
    `--restricted=false` to `invite approve` / `node add`, or toggle off later
    via `e` in the TUI / node settings in the app):** can reach peer nodes via
    `<node>.tunn`; the daemon live-updates `~/.ssh/config.d/tunn.conf`
    (included from `~/.ssh/config`) to pin `IdentityFile ~/.local/share/tunn.sh/host_ed25519`
    (`IdentitiesOnly yes`, `IdentityAgent none`) so unattended node-to-node SSH
    works out of the box.
  - **Remote-controlled Device + Node workstation (e.g. a MacBook with Secretive
    Touch ID):** uncheck **Restricted** in the TUI or mobile app and the daemon
    updates `~/.ssh/config.d/tunn.conf` live—`Host tunn.sh` stays free of
    `IdentityFile` so room admin remains gated by Secretive Touch ID (use the
    mobile app to manage the room while away), while `Host *.tunn` switches to
    unattended `~/.local/share/tunn.sh/host_ed25519` (`IdentitiesOnly yes`,
    `IdentityAgent none`) so remote sessions from a phone or local agents can
    `ssh <peer>.tunn` without physical Touch ID. Re-enabling **Restricted**
    strips those directives from `Host *.tunn` automatically.

Remote commands run as the OS user running the tunn daemon, regardless of the
SSH username.

In a large room, press `/` in the TUI to filter nodes or devices live by name,
note, or platform. Press **d** on a device or node to revoke its access. If
the same key appears in both tabs, removing it from one leaves its access in
the other. A room must keep at least one device key. Press **x** only if you
intend to close the entire room. To take a node offline without revoking
access, run `tunn disconnect` on the node.

Every room-management action is also available non-interactively over SSH for
any device key (append `--json` for machine-readable output, or `--help` for
flags):

- `ssh tunn.sh room create|close` — create a room or close it with `--confirm <room-id>`
- `ssh tunn.sh node add|edit|revoke` — authorize, rename/restrict, or revoke a node
- `ssh tunn.sh device add|edit|revoke` — authorize, rename, or revoke a device key
- `ssh tunn.sh invite create|status|approve|deny|cancel` — create a node invite code or device pairing link, inspect its state, and approve, deny, or cancel it

## 9. Hardware & Biometric SSH Keys

You can back your desktop **device** identity with a hardware or biometric SSH
key—such as MacBook Touch ID (Secretive), a YubiKey / FIDO2 security key,
1Password SSH Agent, Linux TPM 2.0 (`ssh-tpm-agent`), or Windows Hello—so the
private key never leaves secure hardware.

### MacBook Touch ID (Secretive)

`tunn.sh` separates room administration (`Host tunn.sh`) from peer and
background data-plane traffic (`Host *.tunn`, used by `ssh <peer>.tunn`,
`tunn dial`, `tunn up`, and `tunn expose`):

- **Workstation enrolled with `tunn connect`:** `ssh tunn.sh connect | sh`
  enrolls your machine's dedicated `~/.local/share/tunn.sh/host_ed25519` node key
  (unrestricted by default) and pins `Host *.tunn` to it with `IdentitiesOnly yes`
  and `IdentityAgent none`, while leaving `Host tunn.sh` free of `IdentityFile`.
  Put your Touch ID Secretive key under `Host tunn.sh` so room administration
  requires Touch ID while peer SSH, `tunn up`, and `tunn expose` run silently:

  ```sshconfig
  Host tunn.sh
    IdentityAgent ~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh
    IdentityFile ~/.ssh/secretive-touchid.pub
    IdentitiesOnly yes
  ```

- **Pure caller machine (`ssh tunn.sh install | sh`, without `tunn connect`):**
  `~/.ssh/config.d/tunn.conf` leaves `Host *.tunn` free of `IdentityFile`, so
  you can pin a Touch ID key on `Host tunn.sh` and a silent key (such as an
  exported silent Secretive `.pub`) on `Host *.tunn`:

  ```sshconfig
  Host tunn.sh
    IdentityAgent ~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh
    IdentityFile ~/.ssh/secretive-touchid.pub
    IdentitiesOnly yes

  Host *.tunn
    IdentityAgent ~/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh
    IdentityFile ~/.ssh/secretive-silent.pub
    IdentitiesOnly yes
  ```

`tunn` reads `IdentityAgent`, `IdentityFile`, and `IdentitiesOnly` automatically
via `ssh -G` across `:22`, `:443` WebSocket fallback, `tunn up` Exit Node, and
`tunn expose`.

### YubiKey / FIDO2 (`sk-ssh-ed25519` / `sk-ecdsa-sha2-nistp256`)

Generate a FIDO2 hardware key and load it into `ssh-agent` (loading into
`ssh-agent` is required for `:443` fallback and `tunn up` Exit Node; `-i` or
`IdentityFile` still pins the exact key via its `.pub` file):

```sh
ssh-keygen -t ed25519-sk -f ~/.ssh/id_ed25519_sk
# For older FIDO2 keys without Ed25519 support, use: ssh-keygen -t ecdsa-sk -f ~/.ssh/id_ecdsa_sk
ssh-add ~/.ssh/id_ed25519_sk

# Authenticate explicitly with the hardware key (or set IdentityFile + IdentitiesOnly yes):
ssh -i ~/.ssh/id_ed25519_sk tunn.sh
```

- **Physical touch enforced:** `tunn.sh` requires FIDO2 **User Presence**
  (`flags & 0x01`) on `sk-*` signatures across `:22`, `:443`, and Exit Node
  (`tunn-exit/1`). Keys created with `-O no-touch-required` are rejected.
- **Interactive touch prompt:** When `tunn` (`tunn dial` / `:443`) is attached
  to an interactive terminal and waiting on a hardware key or biometric
  confirmation, it prints `tunn.sh: confirm on your security key / Touch ID...`
  to `stderr` (immediately for `sk-*` keys, or after 400 ms if another
  `ssh-agent` key blocks; never written to `stdout` or daemon log files).
- **Touch once per session (`ControlMaster`):** Add SSH connection multiplexing
  under `Host tunn.sh *.tunn` so repeated `ssh`, `scp`, and `rsync` commands
  reuse the authenticated connection without re-prompting:

  ```sshconfig
  Host tunn.sh *.tunn
    ControlMaster auto
    ControlPath ~/.ssh/cm-%C
    ControlPersist 10m
  ```

### 1Password SSH Agent, Linux TPM 2.0 & Windows Hello

Any standard SSH agent works out of the box via `IdentityAgent` or
`SSH_AUTH_SOCK` (or the default `\\.\pipe\openssh-ssh-agent` named pipe on
Windows):

- **1Password SSH Agent:** Set `IdentityAgent` under `Host tunn.sh *.tunn` to
  `"~/Library/Group Containers/2BUA8C4S2C.com.1password/t/agent.sock"` on macOS
  or `~/.1password/agent.sock` on Linux. On Windows, 1Password exposes the
  standard `\\.\pipe\openssh-ssh-agent` named pipe, which `tunn.exe` dials
  automatically when `IdentityAgent` and `SSH_AUTH_SOCK` are unset.
- **Linux TPM 2.0 (`ssh-tpm-agent`):** Create a TPM-sealed key with
  `ssh-tpm-keygen` and point `IdentityAgent` (or `SSH_AUTH_SOCK`) at the
  `ssh-tpm-agent` socket (for example `$XDG_RUNTIME_DIR/ssh-tpm-agent.sock`
  when running the systemd user socket unit).
- **Windows Hello / Win32-OpenSSH:** Load your hardware- or Windows
  Hello-backed key into `openssh-ssh-agent` (or another agent exposing
  `\\.\pipe\openssh-ssh-agent` or a configured `IdentityAgent` pipe/socket);
  `tunn.exe` supports both Windows named pipes and Unix domain sockets.

### Device vs. Node boundary

Touch-required and biometric hardware keys (Touch ID, YubiKey FIDO2, 1Password
approval prompts) are intended for **Device** (interactive caller) keys.
Unattended 24/7 **Node** daemons (`tunn connect`) should continue using an
unattended key—either a dedicated unencrypted node-only key or a non-touch
Linux TPM 2.0 key via a reachable `ssh-tpm-agent`—so background reconnects and
reboots never block waiting for a human touch.

## Troubleshoot in this order

| Symptom | What to check |
| --- | --- |
| Missing node or permission denied | Run `ssh -v tunn.sh info` to see which key SSH offers. `ssh tunn.sh info --json` lists the nodes that key can reach. |
| Invite won't finish | Keep the invite dialog open on the device that created it and approve the claim. Create a fresh code if it expired or was canceled. |
| Node is listed but offline | On the node, run `tunn status` and `tunn logs -n 100` or `tunn logs -f`. Check whether a container restart stopped a detached daemon. |
| Node is offline and `tunn status` shows `error:   ssh: exit status 255` | Usually caused by a legacy node key or custom `TUNN_SSH` override pointing at a passphrase-protected or hardware key (`tunn` runs unattended and cannot prompt for a passphrase or touch). Unset the custom `TUNN_SSH` override or re-enroll with a fresh `connect` so the node uses its dedicated, unattended `~/.local/share/tunn.sh/host_ed25519` key. |
| Short SSH target doesn't work | Try `ssh -J tunn.sh builder` to separate a dialer or SSH config issue from a room or node issue. Check the effective config with `ssh -G builder.tunn`. |
| Hardware key / Touch ID / YubiKey not used or unexpected prompts | Run `ssh -G tunn.sh \| grep -iE 'identityagent\|identityfile\|identitiesonly'` (room admin) and `ssh -G probe.tunn \| grep -iE 'identityagent\|identityfile\|identitiesonly'` (peer/background traffic) to confirm the resolved agent socket and keys, then verify the key is listed by `ssh-add -L`. For YubiKey `sk-*` keys on `:443` or `tunn up` Exit Node, load the key with `ssh-add ~/.ssh/id_ed25519_sk` and avoid `-O no-touch-required`. Pin a Touch ID key on `Host tunn.sh` and use `tunn connect` (or a silent key with `IdentityFile <key>.pub` + `IdentitiesOnly yes`) on `Host *.tunn` to avoid background prompts. |
| SSH warns that a host key changed | Verify the node's host key with the operator before updating your known-hosts entry. Don't disable host-key checking. |
| Connection works but isn't direct | On your computer, run `tunn netcheck` and `tunn ping builder` to compare routes. `tunn ping --bw builder` also measures throughput. Symmetric NAT can rule out a direct WAN path; using a relay is expected in that case. |
| Network blocks outbound TCP `:22` | `tunn` probes `:22` and automatically falls back to SSH over WebSocket on `:443`. Set `TUNN_SSH_443=always` to force `:443` without probing, or `TUNN_SSH_443=off` to disable the fallback. |
| `*.tunn` returns 502 or doesn't resolve | Verify the remote server is listening on loopback. If the node was recreated and its host key changed, inspect with `ssh <node>.tunn` or clear the old pin with `ssh-keygen -f ~/.local/share/tunn.sh/known_hosts -R <node>.tunn`. If another proxy manager owns system PAC, configure your proxy or browser to route `*.tunn` through `127.0.0.1:22880` directly. |
| `tunn` isn't on `PATH` | Try `~/.cache/tunn.sh/tunn` with the same subcommand. If you installed the dialer and it linked the command into `~/.local/bin`, add that directory to `PATH`. |
