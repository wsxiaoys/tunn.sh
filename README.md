# tunn.sh

Peer-to-peer SSH to any machine, container, or sandbox. No root, no
`/dev/net/tun`, no firewall changes. No account, no signup — your SSH key is the
identity.

## Quick Start

### Set up

```sh
# on your computer: invite a node in the tui
ssh tunn.sh

# on the node: single static binary, outbound-only
ssh tunn.sh connect --code <code> | sh
```

### Reach a node

```sh
# nothing to install, relay-only: the session crosses the relay
ssh -J tunn.sh <node>

# or install the dialer (managed ssh config) to punch directly over QUIC
ssh tunn.sh ssh-config | sh
ssh tunn.sh+<node>
```

## Documentation

- [Open a room node's web app](docs/web.md)

## How It Works

`tunn dial` runs as the `ProxyCommand` behind a managed `ssh` config block. On
connect it punches the target over the relay for the node's current candidates
and its inner SSH host key, then races four transports and keeps the first that
becomes ready:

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

1. **Direct LAN (`direct`)** — QUIC over UDP to the node's LAN candidates. They
   get a short head start, so same-LAN traffic never touches the relay.
2. **Direct WAN (`direct-wan`)** — STUN-discovered server-reflexive candidates,
   UDP hole-punching, and QUIC. Skipped automatically when either side sits
   behind a symmetric NAT.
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
traffic or impersonate a node.

## License

Apache-2.0 — see [LICENSE](LICENSE).

The `./flutter` directory is a stripped Apache-2.0 fork of
[`gwitko/Conduit`](https://github.com/gwitko/Conduit); see
[flutter/README.md](flutter/README.md) and
[flutter/THIRD_PARTY_NOTICES.md](flutter/THIRD_PARTY_NOTICES.md).
