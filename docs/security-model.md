# Security & Threat Model

This document describes the security architecture, cryptographic primitives, trust
boundaries, and known limitations of `tunn.sh`. Every claim below maps directly
to the implementation in this repository; see [Verify It Yourself](#6-verify-it-yourself-code-map)
at the end for exact file paths.

---

## 1. Overview & Trust Boundary

**Core invariant:** `tunn.sh` carries encrypted bytes end-to-end and never
terminates the inner SSH session or inspects plaintext traffic.

Every connection between a caller (a device or another node using OpenSSH,
`tunn dial`, or the native app) and a target node runs an **end-to-end
encrypted inner SSH session** directly
between the caller's SSH client and the target node's embedded SSH server
(`innerServer`). The outer transport—whether direct QUIC over LAN/WAN, an
in-room peer relay, or the central `tunn.sh` relay—only carries opaque bytes.

```mermaid
flowchart LR
  subgraph Caller["Caller (OpenSSH / tunn dial / App)"]
    C_SSH["Inner SSH client<br/>(E2EE, pins node host key)"]
    C_TR["Outer transport<br/>(QUIC TLS 1.3 / ssh -W / :443 WS)"]
  end

  subgraph Untrusted["Blind Transports (cannot decrypt inner SSH)"]
    Relay["Central relay (tunn.sh)<br/>signaling + blind ssh -W splice"]
    Peer["In-room peer relay<br/>blind QUIC splice"]
  end

  subgraph Node["Target Node (tunn daemon)"]
    N_TR["Outer transport<br/>(QUIC cert pinned to host key)"]
    N_SSH["Embedded sshd<br/>(host_ed25519, room authorized keys)"]
  end

  C_TR -.->|"direct / direct-wan (QUIC)"| N_TR
  C_TR -.->|"peer-relay (QUIC)"| Peer
  Peer -.->|"QUIC splice"| N_TR
  C_TR -.->|"relay (ssh -W / wss :443)"| Relay
  Relay -.->|"yamux stream"| N_TR
  C_SSH <==>|"End-to-end encrypted SSH (shell, SFTP, -L/-D, tunn up)"| N_SSH
```

---

## 2. What the Relay Sees vs. Cannot See

| Category | Relay **Cannot See** (E2EE / Local-Only) | Relay **Does See** (Metadata) |
| --- | --- | --- |
| **Interactive sessions & files** | Terminal I/O, shell commands, environment variables, SFTP file contents, and SSH agent forwarding traffic. | Connection timing, source IPs, which caller reached which node, and byte volume when using the central relay fallback. |
| **Port forwarding & `tunn up`** | Loopback HTTP/HTTPS/WebSocket traffic forwarded via `ssh -L`, `ssh -D`, `tunn up`, or the in-app browser. | None beyond the outer SSH tunnel metadata above (local loopback targets are only visible inside the encrypted SSH channel). |
| **Identity & keys** | SSH private keys (device, app, and node `host_ed25519` private keys never leave their host). | SSH public keys and SHA-256 fingerprints, room membership, and member roles (`ssh`, `app`, `node`). |
| **Node directory & presence** | Local filesystem, running processes, or shell contents. | Node names, optional notes (up to 240 runes), OS/arch platform, NAT class, holding-edge region, online/offline status, and direct-link candidates during signaling. |
| **Device pairing** | Pairing URL secret in the `#fragment` is never sent in HTTP `GET` requests to the web origin; the app presents it only over the `/v1/pair` WebSocket after signing a challenge. | Pending pairing claims (device public key, fingerprint, label) while awaiting TUI approval, and pairing rate-limit counters by IP. |
| **Push alerts (E2EE)** | Alert payload plaintext: agent app name, state, title, message, workspace, and terminal snippet. Both the relay and APNs/FCM receive only opaque ciphertext, signature, and a per-recipient wrapped DEK. | Push routing metadata: recipient device fingerprint, APNs/FCM device push token, platform (`ios`/`android`), environment (`prod`/`sandbox`), room ID, node name, node `host_ed25519` public key, and opaque alert ID. |
| **Live Activity / Live Status (opt-in)** | Tab titles, workspace paths, prompts, messages, and terminal text are never included. | Only if a paired app explicitly opts in (`push live --enabled true`): desensitized room-level agent state counts (`working`, `blocked`, `error`, `done`) forwarded to APNs/FCM. |

---

## 3. Cryptographic Mechanisms

### Identity & Authentication

- **SSH keys only:** There are no user accounts, emails, or passwords. A room is
  a set of authorized SSH public keys stored in the room directory.
- **Least-privilege roles:** Each member key carries an explicit `Access` role:
  - `ssh` — a CLI/TUI device key that can manage the room (open the room TUI)
    and reach every node.
  - `app` — an access-only paired mobile/desktop app key that can reach every
    node and manage its own push registration, but cannot open the room TUI,
    administer room membership, or enroll as a node.
  - `node` — a machine running `tunn connect`; can reach other nodes in the room
    but cannot use device/admin TUI commands or manage room membership.
  - A key may hold both `ssh` and `node` when appropriate.
- **Immediate revocation:** When a key is removed from a room, the relay pushes
  the updated authorized-key set to online nodes (`setKeys`). Each node:
  1. Immediately closes all active inner SSH connections authenticated by the
     revoked fingerprint (covering direct paths that bypass the relay).
  2. Rotates its QUIC TLS 1.3 session-ticket key (`rotateTicketKey`), invalidating
     any warm 0-RTT LAN resumption tickets at once.
  3. Terminates all active and detached resumable sessions owned by that
     fingerprint (`CloseByOwner`), preventing reattach during the grace window.

### Transport & Direct Path Security

- **QUIC certificate pinned to the node's SSH host key:** Each node generates a
  persistent Ed25519 host key (`host_ed25519`, written `0600`) for its embedded
  `sshd`. Its QUIC listener (`tunn-direct/3` ALPN, TLS 1.3 minimum) mints an
  in-memory self-signed X.509 certificate from that **exact same Ed25519 key**.
  On the caller side (`pinTLS`), CA/hostname validation is disabled and replaced
  by an exact Ed25519 leaf public-key pin in `VerifyPeerCertificate` against the
  node's host key learned over authenticated signaling. An impostor on the LAN
  or WAN cannot complete the QUIC handshake.
- **One-time punch token & 0-RTT safety:** Fresh direct connections carry a
  128-bit random hex punch token in the TLS 1.3 SNI (`EncodeDirectSNI`). The
  node checks token validity in `GetConfigForClient` without consuming it (so a
  spoofed `ClientHello` cannot burn a valid token) and consumes it only once the
  first QUIC stream is accepted (`AcceptStream`). Repeat warm LAN dials may use
  a ticket-only SNI (`EncodeDirectTicketSNI`), which the node admits **only**
  when `TLS.DidResume` is true.
- **In-room peer-relay blindness:** When direct LAN/WAN fails, another reachable
  node in the same room can act as a peer relay. The control plane arms a
  short-lived pairing slot (15 s TTL, capped at 32 concurrent pairs) with two
  independent 128-bit tokens (`TokenA`, `TokenB`). Both caller and target pin
  the peer relay's Ed25519 host key for their outer QUIC legs, and the peer
  relay blindly splices bytes between the two streams. Because the inner SSH
  session runs end-to-end between caller and target, the peer relay can neither
  decrypt traffic nor impersonate the target.
- **Central relay & `:443` WebSocket fallback (`ssh443`):** The central relay
  forwards `ssh -W` / `direct-tcpip` streams as raw bytes without parsing. When
  outbound TCP `:22` is blocked, `ssh443` tunnels the outer SSH byte stream over
  a binary WebSocket on HTTPS `:443`, authenticated before WebSocket upgrade via
  a signed `X-Tunn-Auth` header (or `Sec-WebSocket-Protocol` token):
  `<base64url pubkey>.<unix_ts>.<base64url sig>` signing
  `tunn.sh-ssh-443\nGET\n/\n<host>\n<unix_ts>` within a ±30 s clock window.

### Session Resume

- Resumable sessions (`internal/x/link/internal/resume`) wrap the inner SSH stream in a
  transport-agnostic, EternalTerminal-style dual-buffer byte stream so SSH
  sequence numbers and MACs survive laptop sleep/wake, network roams, and
  in-place path upgrades (`relay` → `peer-relay` → `direct-wan` / `direct`)
  without dropping or duplicating bytes.
- On `OPEN`, the client generates a 16-byte random session ID (`SID`) and a
  32-byte random session secret.
- On `REATTACH` (wire protocol v2), the client sends a 1-RTT reattach frame
  containing `sid || epoch || peer_recv_off || mac`, where `epoch` is a strictly
  monotonic per-session counter and `mac` is:
  ```text
  HMAC-SHA256(secret, "tunnres-reattach-v2" || sid || epoch || peer_recv_off)
  ```
  The session secret is never transmitted during reattach, monotonic `epoch`
  values prevent replay without a server challenge round-trip, and the node
  never supersedes an active transport until the HMAC and epoch verify.
- Each resumed session is bound to the caller's authenticated SSH key
  fingerprint (`AttachOwner`) so key revocation terminates both live and
  detached sessions immediately.

### Device Pairing & Node Invites

- **Node invite codes (`KindNode`):** Single-use, 10-minute TTL, 10-character
  Crockford base32 code (50 bits of entropy, formatted `XXXXX-XXXXX`). The
  joining node submits its public key; an authorized `ssh` device in the room
  must explicitly approve or deny the SHA-256 fingerprint in the TUI.
- **App/device pairing (`KindDevice`):** Single-use, 5-minute TTL, 128-bit
  random URL-safe secret placed in the URL `#fragment` so browsers never send
  the secret in HTTP requests to the web origin. The app connects to `/v1/pair`
  over WebSocket (enforcing an `Origin` allowlist and per-IP rate limiting of
  10 attempts/minute), proves possession of its Ed25519 key by signing:
  ```text
  "tunn-relay-v1\x00" || nonce(32B) || origin || 0x00 || relay_host
  ```
  and waits until the room approves the displayed SHA-256 fingerprint in the
  TUI.

### End-to-End Encrypted Push Alerts

Agent attention alerts are encrypted on the node before leaving the host so
neither the `tunn.sh` relay nor Apple (APNs) / Google (FCM) can read alert
content:

1. **Payload encryption:** The node serializes the sanitized alert payload
   (agent metadata + optional cleaned terminal snippet) and encrypts it with a
   fresh random 32-byte **ChaCha20-Poly1305** DEK and 12-byte random nonce using
   AAD `tunn-alert-v1:<room>:<id>`.
2. **Per-recipient DEK wrapping:** For each authorized Ed25519 recipient key in
   the room, the node converts the Ed25519 public key to X25519, generates an
   ephemeral X25519 key pair (`ephPriv`, `ephPub`), computes the X25519 shared
   secret, derives a 32-byte wrap key with **HKDF-SHA256**
   (`salt = ephPub || recipXPub`, `info = "tunn-alert-dek-v1"`), and wraps the
   DEK with **ChaCha20-Poly1305** (`ephPub || wrapNonce || wrappedDEK || tag`).
3. **Host authentication:** The node signs `tunn-alert-v1:<room>:<id>:<ct>` with
   its persistent **Ed25519 host key** (and signs silent alert dismissals over
   `tunn-alert-dismiss-v1:<room>:<id>`).
4. **Blind relay dispatch:** The relay trims `Keys` to the single recipient's
   wrapped DEK and dispatches to APNs (with a generic placeholder alert and
   `mutable-content: 1`) or FCM (data-only message).
5. **On-device verification & decryption:** The iOS `UNNotificationServiceExtension`
   and Android `PushAlertCrypto` verify the node's Ed25519 signature against the
   pinned host key stored in the shared keychain/keystore, derive the device's
   X25519 private scalar (`SHA-512(ed25519_seed)[0:32]`), unwrap the DEK, and
   decrypt the payload locally. Any signature, room, or decryption mismatch
   fails closed to a generic notification.

### Port Forwarding & Browser Proxy Boundaries

- **Loopback-only forwarding, no `-R`:** The node's embedded `sshd` accepts only
  `session` and `direct-tcpip` channels and rejects all reverse-forwarding (`-R`)
  global requests (`handleGlobalRequests` succeeds only for
  `keepalive@openssh.com`). Every `direct-tcpip` request (`ssh -L`, `ssh -D`,
  or browser proxy traffic) is validated by `isLoopback` and permitted only to
  `127.0.0.1`, `::1`, or `localhost` on the node—preventing lateral pivoting to
  other hosts on the node's network.
- **Local browser proxy (`tunn up`):**
  - Binds strictly to loopback (`127.0.0.1:22879` by default; non-loopback
    listen addresses are rejected).
  - Serves a string-matching `/proxy.pac` script (no `dnsResolve()`) that routes
    only `*.tunn` hosts through the proxy and leaves all other traffic `DIRECT`.
  - Rejects non-`*.tunn` targets and tunnels HTTPS/WSS `CONNECT` opaquely.
  - Backs each node with a pooled system `ssh -N -o BatchMode=yes -D 127.0.0.1:<port> -- <node>.tunn`
    child. Because `BatchMode=yes` is enforced, OpenSSH requires the node's host
    key to already be verified in `~/.ssh/known_hosts` before proxying any
    browser traffic.

### Client Self-Update & Local Agent Skill Rendering

- **Pinned self-update download origin (`AllowedURLPrefix`):** Automatic binary
  updates (node `TypeWelcome` and caller `tunn _sync`) pin the HTTPS download
  URL to `DefaultAllowedURLPrefix`
  (`https://github.com/wsxiaoys/tunn.sh/releases/download/`, overridable at
  link time for self-hosted builds via `-ldflags`). `ValidateDownloadURL`
  enforces exact case-insensitive scheme and host matching, requires a non-empty
  asset path beneath the prefix, and rejects userinfo, query strings, fragments,
  backslashes, `..` traversal segments, and percent-encoded `.`, `/`, or `\`
  characters. When `AllowedURLPrefix` is non-empty, `selfupdate.Download` also
  refuses empty-URL `ssh download` fallbacks—failing closed before creating temp
  files, opening any HTTP connection, or executing `Preflight`.
- **Locally rendered built-in `SKILL.md`:** Connected nodes and caller sync
  never accept raw agent-skill markdown over the control plane. The server
  supplies only the room ID (`TypeWelcome.Room` / `cmdSync` `room`), and the
  client renders its embedded `SKILL.md` template locally via
  `skill.InstallRoom` after `skill.ValidRoom` verifies the room ID is 1–64
  ASCII lowercase `[a-z0-9-]` characters starting and ending with `[a-z0-9]`,
  preventing prompt injection or path/markup tampering from a compromised relay.

---

## 4. Current Trust Assumptions & Known Limitations

We prefer to be explicit about where trust still exists today:

1. **First-time host key discovery (TOFU):** On a caller's *first* connection to
   a node, the node's inner SSH host key (`host_ed25519`) is learned over
   relay-authenticated signaling (`resolve` / `punch`) and then pinned in
   `~/.ssh/known_hosts` (for OpenSSH) or the app's trusted host-key store. All
   subsequent connections verify that pinned key directly and fail closed on
   mismatch.
   - **Mitigation today:** Verify the node's host key fingerprint out-of-band on
     first connect (compare the prompt against `ssh-keygen -lf ~/.local/share/tunn.sh/host_ed25519`
     on the node). Signed room manifests are currently out of scope unless an
     adversarial-relay threat model is needed.
2. **Control-plane membership authority:** Today, the relay/store is the source
   of truth that pushes the room's authorized-key list (`setKeys`) to nodes and
   mediates signaling. A compromised control plane cannot decrypt an active
   session or impersonate a node whose host key is already pinned, but could
   attempt to add an unauthorized key to a room or deny service.
3. **Node OS user boundary:** `tunn` runs as an unprivileged user-space binary
   with no root or `/dev/net/tun`. Commands, interactive shells, and SFTP run
   with the exact permissions of the OS user running `tunn`; `tunn.sh` does not
   add an extra OS sandbox beyond the host user or container boundary.
4. **Opt-in Live Activity counts:** Enabling Live Activities / Live Status
   intentionally shares room-level aggregate agent counts (`working`, `blocked`,
   `error`, `done`) with the relay and APNs/FCM. Leaving the feature disabled
   avoids sending these counts.
5. **Self-update rollback & initial bootstrap scripts:** Pinning self-update
   downloads to `DefaultAllowedURLPrefix` prevents a compromised relay from
   serving an arbitrary binary, but a compromised relay could still advertise an
   older official GitHub Release asset (rollback) until Ed25519 release signing
   with a monotonic timestamp/version floor is added. Separately, the manual
   zero-install shell helpers (`curl ... | sh`, `ssh tunn.sh connect | sh`,
   `ssh tunn.sh install | sh`) execute scripts fetched
   from the relay at bootstrap time; users who prefer not to pipe remote scripts
   to a shell can install the `tunn` binary directly from GitHub Releases and
   run `tunn install` / `tunn connect`.

---

## 5. Post-Quantum Readiness & Migration Path

`tunn.sh` separates **session confidentiality** (which is exposed to
harvest-now-decrypt-later attacks today) from **identity signatures** (where
256-bit classical elliptic curves such as Ed25519 are under accelerated
migration pressure and rotating long-lived trust anchors across deployed clients
has a long tail):

- **Key exchange (already hybrid PQ on the wire):**
  - Outer **QUIC / `:443` TLS 1.3** links (Go `crypto/tls`) negotiate hybrid
    **`X25519MLKEM768`** by default.
  - Inner **SSH** sessions negotiate hybrid **`mlkem768x25519-sha256`** when
    connecting from OpenSSH 9.9+ to the node's embedded `sshd`
    (`golang.org/x/crypto/ssh`).
  - **E2EE push alerts** (`tunn-alert-v1`) currently wrap DEKs with classical
    X25519; because envelopes are explicitly versioned, they can migrate
    cleanly to a hybrid `X25519 + ML-KEM-768` envelope (`tunn-alert-v2`) once
    mobile crypto toolchains standardize it.
- **Identity & signatures (decoupled SSH + QUIC migration):**
  - CLI SSH authentication accepts standard OpenSSH `authorized_keys` rather
    than locking callers to a custom format.
  - Today, node host keys (`host_ed25519`), QUIC leaf-certificate pinning
    (`pinTLS`), app device pairing, and push alert signatures reuse Ed25519 so
    a single host key covers both inner SSH and outer QUIC.
  - Upstream support has now landed along two distinct tracks: **OpenSSH 10.6+**
    and **`golang.org/x/crypto/ssh` (`v0.60+`)** both support composite
    **`ssh-mldsa44-ed25519`**, whereas **Go 1.27 `crypto/tls`** natively
    supports pure **`ML-DSA`** (`MLDSA44` / `MLDSA65` / `MLDSA87`) without
    composite TLS certificate signatures.
  - Rather than waiting for SSH and TLS 1.3 to converge on a single composite
    key format, `tunn.sh`'s planned path decouples per-layer keys where needed:
    1. Upgrade `golang.org/x/crypto/ssh` to accept `ssh-mldsa44-ed25519` user
       keys and advertise dual SSH host keys (`host_ed25519` alongside
       `host_mldsa44_ed25519`) for backward-compatible negotiation.
    2. Allow outer QUIC (`pinTLS`) to adopt Go-native pure `ML-DSA`
       independently of the inner SSH host key, binding a node's SSH and QUIC
       keys together under a **Signed Room Manifest**.
    3. Prioritize **multi-key room membership**, **host-key rotation**, and
       explicit **legacy-key retirement/lockout**—and adopt hybrid PQ signatures
       from v1 for any new long-lived trust roots (such as Signed Room Manifests
       or binary/configuration signing).

---

## 6. Verify It Yourself (Code Map)

| Security Property | Source Files |
| --- | --- |
| Embedded `sshd`, `host_ed25519`, key revocation, loopback-only `-L`, `-R` refusal | [internal/node/sshd.go](../internal/node/sshd.go) |
| Node QUIC TLS 1.3 cert minted from `host_ed25519`, punch token SNI, 0-RTT ticket rotation | [internal/x/link/listener/quic.go](../internal/x/link/listener/quic.go), [internal/x/link/quic.go](../internal/x/link/quic.go) |
| Caller QUIC Ed25519 host-key pinning (`pinTLS`), punch token generation | [internal/x/link/dial/util.go](../internal/x/link/dial/util.go), [internal/x/link/dial/race.go](../internal/x/link/dial/race.go) |
| In-room peer-relay blind QUIC splicing & pairing slots | [internal/x/link/listener/relay.go](../internal/x/link/listener/relay.go), [internal/server/relay.go](../internal/server/relay.go) |
| Blind punch signaling & host-key resolution | [internal/server/punch.go](../internal/server/punch.go), [internal/server/resolve.go](../internal/server/resolve.go) |
| `:443` WebSocket fallback & signed `X-Tunn-Auth` upgrade | [internal/ssh443/ssh443.go](../internal/ssh443/ssh443.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go) |
| Session resume 1-RTT HMAC-SHA256 reattach & owner revocation | [internal/x/link/internal/resume/proto.go](../internal/x/link/internal/resume/proto.go), [internal/x/link/internal/resume/manager.go](../internal/x/link/internal/resume/manager.go) |
| Room roles (`ssh`, `app`, `node`) & membership store | [internal/store/store.go](../internal/store/store.go) |
| Device pairing (`#fragment` token, challenge signature) & node invite codes | [internal/pair/pair.go](../internal/pair/pair.go), [internal/relayproto/relayproto.go](../internal/relayproto/relayproto.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go) |
| E2EE push alert sealing (X25519 + HKDF-SHA256 + ChaCha20-Poly1305 + Ed25519 sig) | [internal/node/alert.go](../internal/node/alert.go) |
| Relay push dispatch (APNs/FCM) & opt-in desensitized Live Summary | [internal/push/router.go](../internal/push/router.go), [internal/push/apns.go](../internal/push/apns.go), [internal/push/fcm.go](../internal/push/fcm.go), [internal/push/live.go](../internal/push/live.go), [internal/server/push.go](../internal/server/push.go) |
| Mobile E2EE push decryption (iOS NSE & Android) | [flutter/ios/Shared/PushAlertCrypto.swift](../flutter/ios/Shared/PushAlertCrypto.swift), [flutter/ios/NotificationService/NotificationService.swift](../flutter/ios/NotificationService/NotificationService.swift), [flutter/android/app/src/main/kotlin/sh/tunn/app/PushAlertCrypto.kt](../flutter/android/app/src/main/kotlin/sh/tunn/app/PushAlertCrypto.kt), [flutter/lib/features/push/domain/push_keychain_material.dart](../flutter/lib/features/push/domain/push_keychain_material.dart) |
| `tunn up` loopback binding, `*.tunn` scope, `BatchMode=yes` host-key enforcement | [internal/webproxy/proxy.go](../internal/webproxy/proxy.go), [internal/webproxy/pool.go](../internal/webproxy/pool.go) |
| Self-update URL prefix pinning (`DefaultAllowedURLPrefix`, `ValidateDownloadURL`, SSH fallback refusal) | [internal/selfupdate/selfupdate.go](../internal/selfupdate/selfupdate.go) |
| Locally rendered built-in `SKILL.md` & room ID validation (`ValidRoom`, `InstallRoom`) | [internal/skill/skill.go](../internal/skill/skill.go), [internal/node/skill.go](../internal/node/skill.go), [internal/clientsync/sync.go](../internal/clientsync/sync.go), [cmd/tunn/install.go](../cmd/tunn/install.go) |
