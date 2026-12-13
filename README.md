# tunn.sh

[![License](https://img.shields.io/badge/License-Apache%202.0-blue?style=flat-square)](LICENSE)
[![iOS](https://img.shields.io/badge/iOS-TestFlight-3B6E8C?style=flat-square&logo=apple&logoColor=white)](https://tunn.sh/app)
[![Android](https://img.shields.io/badge/Android-APK-3B7A57?style=flat-square&logo=android&logoColor=3DDC84)](https://tunn.sh/app)

Peer-to-peer SSH to any machine, container, or sandbox. No root, no
`/dev/net/tun`, no firewall changes. No account, no signup — your SSH key is the
identity.

## Quick Start

### Set up

```sh
# on your computer: creates a room on first run; invite a node in the TUI
# no SSH key yet? create one: ssh-keygen -t ed25519
ssh tunn.sh

# on the node: single static binary, outbound-only
ssh tunn.sh connect --code <code> | sh

# back on your computer: list nodes in your room
ssh tunn.sh info
```

### Reach a node

```sh
# nothing to install, relay-only: the session crosses the relay
ssh -J tunn.sh <node>

# or install the dialer (managed ssh config) to punch directly over QUIC
# (also works over HTTPS if outbound :22 is blocked: curl -fsSL https://tunn.sh/install.sh | sh)
ssh tunn.sh install | sh
ssh <node>.tunn
```

On **Windows (PowerShell)** — [Windows Terminal](https://aka.ms/terminal) recommended (device-only; connecting a Windows machine as a target node is not yet supported):

```powershell
# install tunn.exe dialer and managed ~/.ssh/config (or add --dial=false for relay-only)
# (also works over HTTPS if outbound :22 is blocked: irm https://tunn.sh/install.ps1 | iex)
ssh tunn.sh install --ps1 | Out-String | iex
ssh <node>.tunn
```

For step-by-step setup, container patterns, access control, and troubleshooting,
see [the tunn.sh guide](docs/guide.md).

## What You Get

- **Standard OpenSSH workflows & Remote-SSH editors** — `ssh`, `scp`, `sftp`,
  `rsync`, `-L`/`-D`/`-A`, and Remote-SSH (VS Code, Cursor, Zed) all work
  against `<node>.tunn`.
- **Seamless session resume & path upgrades** — connections survive laptop
  sleep/wake and network changes, and upgrade in place to a faster path without
  dropping SSH.
- **Local device panel & browser access to remote loopback** — run `tunn up` to
  start the local control panel (`http://127.0.0.1:22879/`) and toggle the
  `*.tunn` browser proxy to open a node's local web services at
  `http://<node>.tunn:<port>` (or `https://`) without a VPN or root.
- **Native app (iOS / macOS / Android)** — end-to-end encrypted terminal, SFTP Files /
  Git Changes / Docs drawer, an in-app browser for a node's loopback services,
  and QR pairing from the TUI ([tunn.sh/app](https://tunn.sh/app)).
- **Multiplexer auto-reattach** — choose `herdr` or `zellij` during
  node setup to create or reattach to a persistent session on interactive login.
- **Built-in coding agent skill** — included in `install` and `connect` (or
  standalone via `ssh tunn.sh skill | sh`) so coding agents can discover room
  nodes and run commands or transfer files over SSH.
- **Zero-privilege static binary** — prebuilt for `linux/amd64`, `linux/arm64`,
  `darwin/arm64`, `windows/amd64`, and `windows/arm64` (Windows is device-only),
  auto-updated in place, with no root, `/dev/net/tun`, inbound firewall rules,
  or accounts.

## How It Works

`tunn dial` runs as the `ProxyCommand` behind a managed `~/.ssh/config` block.
On connect, it signals the target over the relay to exchange candidates and
learn the node's inner SSH host key, then establishes a resumable session:

- Same-LAN candidates get a short head start, so local traffic never touches the
  relay.
- Otherwise, `tunn dial` starts fast on a reachable relay (`peer-relay` when an
  in-room peer relay is offered, else the central `relay`) while concurrently
  racing UDP hole-punching (`direct-wan`).
- Once a better path is ready (`relay` → `peer-relay` → `direct-wan` /
  `direct`) and measures faster, `tunn dial` swaps the live transport in place
  with zero dropped SSH bytes — and reconnects automatically across network
  drops or sleep/wake.

```mermaid
flowchart LR
  Caller["caller"]
  Signal["signaling + central relay"]
  Peer["in-room peer relay"]
  Node["target node"]

  Caller -->|"1 direct: QUIC over the LAN"| Node
  Caller -->|"2 direct-wan: hole-punch + QUIC"| Node
  Caller -->|"3 peer-relay: QUIC splice"| Peer
  Peer -->|"QUIC splice"| Node
  Caller -->|"4 relay: encrypted ssh -W"| Signal
  Signal -->|"ssh -W"| Node
```

1. **Direct LAN (`direct`)** — QUIC over UDP to the node's LAN candidates.
   Given a short head start when a candidate shares the caller's subnet, so
   same-LAN traffic never touches the relay.
2. **Direct WAN (`direct-wan`)** — STUN-discovered server-reflexive candidates,
   UDP hole-punching, and QUIC. Skipped automatically when the target node sits
   behind a symmetric NAT. A symmetric *caller* still attempts it against a cone
   node: it has no usable srflx of its own, so it succeeds only when the node does
   not filter by source port.
3. **In-room peer relay (`peer-relay`)** — another reachable node in the same
   room splices QUIC traffic between caller and target; the central relay's
   data plane never sees a byte.
4. **Central relay (`relay`)** — an encrypted `ssh -W` tunnel through the
   central relay. This is the same path zero-install `ssh -J tunn.sh <node>`
   uses. If TCP `:22` is blocked, the relay and signaling legs fall back to SSH
   over WebSocket on `:443`.

**Trust boundary.** The inner stream is the caller's own end-to-end encrypted
SSH session to the node's embedded SSH server; tunn.sh only ever carries bytes
and never parses them. The node's QUIC certificate is pinned to the host key
learned over authenticated signaling, and the direct link requires a one-time
punch token, so neither a peer relay nor the central relay can decrypt the
traffic or impersonate a node. See the
[Security & Threat Model](docs/security-model.md) for the full cryptographic
design, metadata boundaries, and code map.

## License

Apache-2.0 — see [LICENSE](LICENSE).

The `./flutter` directory is a stripped Apache-2.0 fork of
[`gwitko/Conduit`](https://github.com/gwitko/Conduit); see
[flutter/README.md](flutter/README.md) and
[flutter/THIRD_PARTY_NOTICES.md](flutter/THIRD_PARTY_NOTICES.md).
