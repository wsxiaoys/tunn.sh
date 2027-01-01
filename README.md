# tunn.sh

[![License](https://img.shields.io/badge/License-Apache%202.0-blue?style=flat-square)](LICENSE)
[![iOS](https://img.shields.io/badge/iOS-TestFlight-3B6E8C?style=flat-square&logo=apple&logoColor=white)](https://app.tunn.sh)
[![Android](https://img.shields.io/badge/Android-APK-3B7A57?style=flat-square&logo=android&logoColor=3DDC84)](https://app.tunn.sh)
[![Live Factory](https://img.shields.io/badge/Factory-Live-2E7D32?style=flat-square)](https://fct-npzfc2z2.tunn.rocks/)

Peer-to-peer SSH for your personal rig — no VPN interface, no account; your SSH
key is the identity.

## Quick Start

```sh
# 1. on your computer: create a room and invite a node in the TUI
ssh tunn.sh

# 2. on the node: single static binary, outbound-only (add --name <name> to set the node name)
ssh tunn.sh connect --code <code> | sh
# or non-interactively with an OIDC token:
# ssh tunn.sh connect --name <name> --oidc <jwt> | sh

# 3. back on your computer: list nodes in your room
ssh tunn.sh info
```

Reach a node:

```sh
# zero-install, relay-only
ssh -J tunn.sh <node>

# or install the dialer for direct QUIC
ssh tunn.sh install | sh
ssh <node>.tunn
```

`<node>.tunn` works with standard OpenSSH (`scp`, `rsync`, `-L`/`-D`/`-A`) and
Remote-SSH editors (VS Code, Cursor, Zed), with seamless resume across
sleep/network switches, `tunn up` for `http://<node>.tunn:<port>` browser
access, and optional `herdr`/`zellij`/`tuios`/`hc`/`rex`/`tmux` auto-reattach (`tmux` is tabs-only, without OSC 7501 agent status). Both Linux/macOS and
Windows (PowerShell) are supported as callers and target nodes (zero-admin by
default). For Windows setup, HTTPS-only networks, containers, and
troubleshooting, see [the tunn.sh guide](docs/guide.md).

## Why?

`tunn.sh` is built for a narrower, personal problem: connecting one developer's
own machines.

- [tailscale](https://tailscale.com/) is great for team VPNs, but for your own
  machines, giving up the OS VPN slot and running a privileged daemon is
  overkill just to SSH in.
- [cloudflare tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/)
  is relay-only — every connection has to go through cloudflare, even on the
  same LAN, with no P2P direct path.

The reasons to use `tunn.sh` are:

- You want to keep your OS VPN slot free. If you already use that slot for a
  corporate VPN or proxy, `tunn.sh` stays in userspace and never fights with
  it.
- You want to reach unprivileged environments like containers and ephemeral
  sandboxes where a system VPN won't run.
- You want a slick native SSH client as a bonus. Our
  [iOS / Android app](https://app.tunn.sh) is powered by your tunn room with
  native OSC 7501 agent status across your nodes.

`tunn.sh` **is not a general-purpose VPN** and will not try to become one.

## How It Works

`tunn dial` runs as an OpenSSH `ProxyCommand` behind `~/.ssh/config.d/tunn.conf`
(included from `~/.ssh/config`). On connect, it exchanges candidates over signaling, starts on the
fastest reachable path, and upgrades transports in place without dropping SSH
bytes. If outbound `:22` is blocked, signaling and relay traffic fall back to
SSH over WebSocket on `:443`.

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

**Trust boundary.** The inner stream is your own end-to-end encrypted SSH
session to the node's embedded SSH server; relays only forward opaque bytes.
Direct QUIC certificates are pinned to the host key learned over authenticated
signaling and require a one-time punch token, so neither a peer relay nor the
central relay can decrypt traffic or impersonate a node. See the
[Security & Threat Model](docs/security-model.md) for the full design.

## Agent Factory

`tunn.sh` is developed and maintained by a multi-agent coding factory running
across our own `tunn.sh` room — coordinating implementation, code review, CI
deflake, tech-debt audits, and release tracking across Linux and macOS nodes.

Watch the live read-only dashboard (published directly from the room via
`tunn expose`): **[Live Factory Floor →](https://fct-npzfc2z2.tunn.rocks/)**

## License

Apache-2.0 — see [LICENSE](LICENSE).

The `./flutter` directory is a stripped Apache-2.0 fork of
[`gwitko/Conduit`](https://github.com/gwitko/Conduit); see
[flutter/README.md](flutter/README.md) and
[flutter/THIRD_PARTY_NOTICES.md](flutter/THIRD_PARTY_NOTICES.md).
