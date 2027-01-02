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
(`innerServer`). The outer transport—whether direct QUIC over LAN/WAN, a blind
in-room or external AMP Geneve UDP relay, or the central `tunn.sh` relay—only
carries opaque bytes.

```mermaid
flowchart LR
  subgraph Caller["Caller (OpenSSH / tunn dial / App)"]
    C_SSH["Inner SSH client<br/>(E2EE, pins node host key)"]
    C_TR["Outer transport<br/>(QUIC TLS 1.3 / ssh -W / :443 WS)"]
  end

  subgraph Untrusted["Blind Transports (cannot decrypt inner SSH)"]
    Relay["Central relay (tunn.sh)<br/>signaling + blind ssh -W splice"]
    Peer["Peer / external AMP relay<br/>blind Geneve UDP forwarder"]
  end

  subgraph Node["Target Node (tunn daemon)"]
    N_TR["Outer transport<br/>(QUIC cert pinned to host key)"]
    N_SSH["Embedded sshd<br/>(host_ed25519, room authorized keys)"]
  end

  C_TR -.->|"direct / direct-wan (QUIC)"| N_TR
  C_TR -.->|"peer-relay / amp (Geneve UDP)"| Peer
  Peer -.->|"Geneve UDP forward"| N_TR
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
| **Public web expose (`ssh -R`, opt-in)** | Local services not forwarded with `-R`, and SSH private keys. | **Plaintext HTTP/WebSocket/SSE traffic** on explicitly forwarded `-R` routes (outside the E2EE blind-relay invariant), public route hostnames (`<name>-<hmac8>.<expose-domain>`, derived via a server-keyed HMAC over `(room.ID, name)` without exposing `room.ID`), Basic Auth credentials when `--auth` is set, and request/byte telemetry. Disabled unless `--expose-domain` / `TUNN_EXPOSE_DOMAIN` is configured. |
| **Exit Node & Mobile System VPN** | Outbound TCP/UDP payloads and target destinations routed over end-to-end `tunn-exit/1` QUIC (pinned to the exit node's `host_ed25519`), either directly or via a blind in-room peer relay or external AMP Geneve UDP forwarder. Exit traffic never traverses the central TCP relay. | Direct-link and peer/AMP relay signaling metadata only (which caller requested candidates or peer/AMP relays for which exit node, plus sanitized caller/callee public network anchors—public IP, region, and public candidates—sent to configured AMP upstreams, and outer UDP endpoints/byte volume when a peer or AMP relay is used). |
| **Identity & keys** | SSH private keys (device and node `host_ed25519` private keys never leave their host). | SSH public keys and SHA-256 fingerprints, room membership, and member roles (`device`, `node`, and optional `Restricted` flag on nodes). |
| **Node directory & presence** | Local filesystem, `~/.config/tunn.sh/NOTES.md` Markdown body (read only over E2EE SSH), running processes, or shell contents. | Node names, optional `NOTES.md` YAML frontmatter `description:` (up to 240 runes, cached for up to 30 days while offline), OS/arch platform, NAT class, holding-edge region, online/offline status, and direct-link candidates during signaling. |
| **Device pairing** | Pairing URL secret in the `#fragment` is never sent in HTTP `GET` requests to the web origin; the app presents it only over the `/v1/pair` WebSocket after signing a challenge. | Pending pairing claims (device public key, fingerprint, label) while awaiting TUI approval, and pairing rate-limit counters by IP. |
| **Push alerts (E2EE)** | Alert payload plaintext: agent app name, state, title, message, workspace, and terminal snippet. Both the relay and APNs/FCM receive only opaque ciphertext, signature, and a per-recipient wrapped DEK. | Push routing metadata: recipient device fingerprint, APNs/FCM device push token, platform (`ios`/`android`), environment (`prod`/`sandbox`), room ID, node name, node `host_ed25519` public key, and opaque alert ID. |
| **Live Activity / Live Status (opt-in)** | Tab titles, workspace paths, prompts, messages, and terminal text are never included. | Only if a paired app explicitly opts in (`push live --enabled true`): desensitized room-level agent state counts (`working`, `blocked`, `error`, `done`) forwarded to APNs/FCM. |

---

## 3. Cryptographic Mechanisms

### Identity & Authentication

- **SSH keys only:** There are no user accounts, emails, or passwords. A room is
  a set of authorized SSH public keys stored in the room directory.
- **Hardware & FIDO2 caller keys:** Caller authentication across SSH (`:22`,
  both the relay server and each node's embedded `sshd`), `:443` WebSocket
  upgrade (`X-Tunn-Auth`), and QUIC Exit Node (`tunn-exit/1` Stream 0) supports
  standard OpenSSH key algorithms—including hardware-backed
  `ecdsa-sha2-nistp256` (e.g. Apple Secure Enclave via Secretive, TPM 2.0,
  1Password, Windows Hello) and FIDO2 security keys
  (`sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com`)—
  alongside `ssh-ed25519` and RSA. On all three paths, `golang.org/x/crypto/ssh`
  verification enforces FIDO2 **User Presence** (`flags & 0x01`) on `sk-*`
  signatures and rejects `flags = 0x00` (e.g. `-O no-touch-required`). Desktop
  `:443` and Exit Node clients share a unified signer resolver
  (`ResolveCallerSigners`) that honors `ssh -G` (`IdentityAgent`,
  `IdentityFile`, `IdentitiesOnly`) and matches `.pub` files against the
  resolved `ssh-agent` without leaking unrelated agent keys (private key
  material never leaves the hardware token or agent). Outbound data-plane and
  background callers (`tunn dial <peer>.tunn`, `_signal`, `_sync`, `tunn up`
  `info --json` / Exit Node, and `tunn expose`) resolve identity from
  `Host *.tunn`, while `ssh tunn.sh` (`DialRelayHost`) continues resolving from
  `Host tunn.sh`.
- **Hardware-backed mobile & macOS device keys (Secure Enclave & StrongBox):**
  On capable devices (Apple Secure Enclave on iOS/macOS, Android StrongBox with
  hardware TEE Keystore fallback on Android API 31+), the native app generates a
  non-exportable NIST P-256 (`ecdsa-sha2-nistp256`) device key inside the
  hardware security module during onboarding. Zero private key bytes are ever
  written to `FlutterSecureStorage`, Dart memory, or Go memory:
  - Inner SSH terminal and SFTP sessions—alongside embedded `libtunn`
    transport, room control-plane, pairing, SOCKS5, and System VPN
    connections—all run inside Go `cmd/libtunn` (via `TunnSshBackend` /
    `tunn_ssh_*` for inner SSH and SFTP), accept a structured JSON hardware key
    specifier (`{"hw_key_id":…,"hw_public_key_openssh":…}`), and authenticate
    through the same registered native C signing callback
    (`tunn_set_hardware_signer_callback`), converting canonical ASN.1 DER
    signatures to OpenSSH `ecdsa-sha2-nistp256` wire format.
  - Unsupported environments (iOS Simulator, Android API < 31, unsigned macOS
    dev builds) fall back seamlessly to software `ssh-ed25519` keys.
  - Hardware-backed keys are selected automatically on initial pairing on
    capable devices. Previously paired devices using software `ssh-ed25519`
    keys continue working unchanged; to switch an existing device to a
    hardware-backed key, disconnect and pair it again.
- **Roles:** Each key in a room is a `device` or a `node` (legacy setups may
  hold both roles on one key):
  - `device` — your interactive human identity (Secretive, YubiKey, 1Password,
    `~/.ssh/id_*`, or paired mobile/desktop app). Manages the room (opens the
    room TUI, administers room membership, manages its own push registration),
    accesses the read-only `skills@` SFTP/SCP surface, and reaches every node.
  - `node` — a machine running `tunn connect`; joins as `Restricted` by default
    (accepts inbound connections, zero lateral SSH access to other nodes in the
    room) and can be explicitly granted peer-node access when needed, while
    never being able to open the room TUI or manage room membership.
- **Unified node identity (`$data/host_ed25519`):** Every node persists a
  dedicated, passphrase-less Ed25519 key at `~/.local/share/tunn.sh/host_ed25519`
  (`0600`, `$TUNN_DATA/host_ed25519`). During enrollment (`connect --code` / `connect --oidc` via `--enroll-only`,
  or local Device self-enrollment via `node add --restricted=false` passing
  `host_ed25519.pub` on stdin), the relay records **`host_ed25519.pub` as both
  `Node.Key` and `Node.HostKey` at enrollment time**—eliminating the first-connect
  node-to-relay `HostKey` TOFU window where `Node.HostKey` was previously
  learned lazily on the first `TypeHello`. Reusing `host_ed25519` across SSH
  `USERAUTH`, SSH `KEX` host-key signing, QUIC TLS 1.3 `CertificateVerify`,
  `tunn-alert-v1` / `AgentsBlob`, and `tunn.sh/node-rotate-key/v1` is
  domain-separated: every protocol signs mutually disjoint message formats and
  prefixes, preventing cross-protocol signature confusion. Because
  `<DataDir>/host_ed25519` is used unconditionally for all default node uplinks
  (unless overridden by a custom `TUNN_SSH`) and isolates itself with
  `IdentityAgent=none`, a Device+Node machine keeps its interactive Device key
  (e.g., Secretive Touch ID or YubiKey) completely decoupled from the
  unattended background daemon. On daemon restarts, any existing managed
  `~/.ssh/config.d/tunn.conf` is preserved (or initialized fail-safe with
  `Host tunn.sh` free of `IdentityFile` and `Host *.tunn` pinned to isolated
  `host_ed25519` if missing) until `TypeWelcome` / `TypeKeys` syncs the
  authoritative role live.
- **Zero-trust `Restricted: true` default for invited/OIDC nodes,
  unrestricted Device self-enrollment, & `Host tunn.sh` vs `Host *.tunn`
  identity separation:** All third-party and automated node enrollment entry
  points—`connect --code`, `connect --oidc`, TUI `[1] nodes → i`, mobile/macOS
  app `InviteSheet`, and CLI `invite approve` and `node add`—strictly default
  newly enrolled nodes to `Restricted: true` (zero lateral SSH access to other
  nodes in the room). When an authenticated `device` self-enrolls its own
  workstation via `ssh tunn.sh connect | sh` or bare `tunn connect`, the relay
  does **not** enroll the interactive Device key as a node; instead, local
  `tunn connect` probes `$data/host_ed25519` via `info --json` and, when not
  yet enrolled (or when `--name` is specified), invokes `ssh tunn.sh node add
  --restricted=false [--name <name>] --json` with `$data/host_ed25519.pub` on
  stdin using the caller's Device key. In `~/.ssh/config.d/tunn.conf` on a
  `tunn connect` node:
  - `Host tunn.sh` omits `IdentityFile` whenever `isDevice || restricted`, so
    room administration (`ssh tunn.sh`) stays gated by the user's interactive
    Device key (e.g., Secretive Touch ID or YubiKey).
  - `Host *.tunn` always pins `$data/host_ed25519` with `IdentitiesOnly yes`
    and `IdentityAgent none` regardless of `Restricted`, and outbound
    data-plane/background callers (`tunn dial <peer>.tunn`, `_signal`, `_sync`,
    `tunn up`, `tunn expose`) propagate `Host *.tunn`'s identity instead of
    falling back to `Host tunn.sh`. When `Restricted: false`, peer SSH and
    background `tunn up` / `tunn expose` run silently with zero hardware-key
    prompts while never exposing room-admin privileges; when `Restricted: true`,
    the server enforces isolation and outbound `*.tunn` fails cleanly with
    permission denied instead of silently triggering background Touch ID
    popups. Pure caller machines (`ssh tunn.sh install | sh`, no `tunn connect`)
    leave `Host *.tunn` free of `IdentityFile` so users can explicitly pin a
    silent key on `Host *.tunn` and a Touch ID key on `Host tunn.sh` in
    `~/.ssh/config`.
- **Algorithm-agnostic `RotateKey` protocol (`TypeRotateKey` / `TypeRotateKeyAck`):**
  The relay retains the algorithm-agnostic proof-of-possession key rotation wire
  protocol (`internal/proto/proto.go`, `internal/mesh/mesh.go`) so future node
  key rotations (for example, post-quantum Ed25519 → ML-DSA+Ed25519) can roll
  out without wire-format changes (the one-time legacy key-migration flag and client auto-migration state
  machine have been retired now that `$data/host_ed25519` is unconditional):
  1. On `TypeWelcome`, the relay issues a fresh 32-byte random per-connection
     `RotateChallenge`.
  2. A rotating node signs the canonical domain-separated transcript
     (`proto.RotateKeyTranscript`):
     ```text
     tunn.sh/node-rotate-key/v1\n<roomID>\n<oldKey>\n<newKey>\n<challenge>
     ```
     with the new private key and sends `TypeRotateKey`.
  3. The relay verifies the challenge in constant time
     (`subtle.ConstantTimeCompare`), caps attempts (8 per connection) and
     signature size (16 KiB), checks proof of possession via algorithm-agnostic
     `ssh.PublicKey.Verify` (without requiring `newKey == Node.HostKey`),
     consumes the one-shot challenge, and atomically commits
     `Store.RotateNodeKey(roomID, oldKey, newKey)`—preserving `Node.Name`,
     `Node.HostKey` (only backfilling when empty and `newKey` is `ssh-ed25519`),
     `Node.Restricted`, `Node.Upstream`, `Node.Added`, and leaving
     `Room.Devices` untouched.
  4. `TypeRotateKeyAck` returns `OK`, `IsDevice`, `Restricted`, and `NodeName`
     so a rotating client can confirm server commit and update local state
     before reconnecting with the new key.
- **External OIDC workload enrollment & hard node TTL (`--oidc-issuers` /
  `TUNN_OIDC_ISSUERS`, `ssh tunn.sh oidc`):** Disabled by default (`""`). When
  enabled by the operator, external issuers are configured as an explicit JSON
  map from canonical HTTPS issuer URL to static `jwks_uri`, `required_claims`,
  and node `ttl` (default `4h`, hard cap `24h`):
  - **No dynamic discovery (zero SSRF):** the relay never fetches
    `/.well-known/openid-configuration` from user-supplied URLs; outbound JWKS
    fetches go exclusively to operator-pinned HTTPS `jwks_uri` endpoints.
  - **Room-scoped claim rules enforced at add time and verify time:** every
    external OIDC rule added via `ssh tunn.sh oidc add` (device keys only) must
    include at least one non-reserved claim and every claim listed in the
    issuer's `required_claims` (e.g., `repository` for GitHub Actions);
    reserved JWT claims (`iss`, `aud`, `exp`, `nbf`, `iat`, `jti`) are
    rejected. The same policy (`ruleMeetsIssuerPolicy`) is re-verified at
    enrollment time (`cmdOIDC`), so tightening `required_claims` immediately
    blocks stale rules already persisted in the store.
  - **Single-use tokens, restricted isolation, and hard expiration:** each JWT
    must target `aud = https://<public-host>/rooms/<room-id>`, pass signature
    (`RS256`/`ES256`/`EdDSA`) and `exp`/`nbf` checks, and have its `jti`
    atomically claimed across edges (`ClaimOIDCJTI`). Enrolled external nodes
    are always `Restricted: true` (zero lateral movement), have `Upstream: ""`,
    and carry a hard `Node.ExpiresAt = now + ttl` enforced on store reads,
    live tunnel expiry eviction, and `PruneExpiredNodes`; operators or
    developers can also terminate a session early via
    `ssh tunn.sh node revoke <name>`.
- **Immediate revocation:** When a key is removed from a room, the relay pushes
  the updated authorized-key set to online nodes (`setKeys`). Each node:
  1. Immediately closes all active inner SSH connections authenticated by the
     revoked fingerprint (covering direct paths that bypass the relay).
  2. Rotates its QUIC TLS 1.3 session-ticket key (`RotateTicketKey`), invalidating
     any warm 0-RTT LAN resumption tickets at once.
  3. Terminates all active and detached resumable sessions owned by that
     fingerprint (`CloseByOwner`), preventing reattach during the grace window.
  4. Immediately terminates all live QUIC Exit Node connections owned by that
     fingerprint (`exitRegistry.CloseByOwner`), sending a `NoticeRevoked`
     control frame on Stream 0 before closing the QUIC connection.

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
- **Off-relay mDNS LAN discovery:** Passive LAN multicast discovery uses a
  room-derived `LANAuthToken` to reach same-LAN room nodes when the central
  relay is unreachable. Host keys learned over unauthenticated mDNS are tagged
  `untrustedHostKey` so `tunn dial` never auto-pins them into
  `~/.local/share/tunn.sh/known_hosts`, preventing LAN spoofing from poisoning
  the managed `known_hosts` file.
- **Peer-relay & external AMP relay blindness (Geneve UDP forwarding):** When
  direct LAN/WAN fails or degrades, an in-room peer relay or an external AMP
  relay (for SSH or Exit Node) forwards **Geneve-encapsulated UDP packets**
  blindly without terminating QUIC or TLS. Caller and target still
  perform the QUIC TLS 1.3 handshake **end-to-end** with each other, pinning the
  target node's `host_ed25519` key:
  - For in-room peer relays, the control plane arms a 24-bit Geneve VNI slot
    (15 s unbound bind TTL, 10 min steady-state idle TTL, capped at 32
    concurrent slots) with two independent bind tokens (`TokenA`, `TokenB`).
    Neither peer's UDP address receives forwarded traffic until it proves live
    reachability via a 3-way anti-amplification bind (`BindReq` →
    `BindChallenge` → `BindAnswer` → `BindAck`; 5 s challenge TTL, max 8
    pending challenges per slot).
  - For external AMP relays, the control plane queries configured `amp`-capable
    upstreams via `POST /v1/amp` signed with the relay's Ed25519 host key
    (`X-Tunn-Signature: ed25519=<hex>` and `X-Tunn-Timestamp` over
    `tunn.sh/exec/v1\nPOST\n/v1/amp\n<ts>\n<sha256(body)>`), sending only
    `room_id`, the `exit` flag, and sanitized public network anchors
    (`RelayAnchors`: public IP, region, public candidates)—never private keys
    or session payloads. Because both outer QUIC TLS 1.3 and inner SSH run
    end-to-end between caller and target, neither an in-room peer relay nor an
    external AMP relay can decrypt traffic or impersonate the target.
- **Central relay & `:443` WebSocket fallback (`ssh443`):** The central relay
  forwards `ssh -W` / `direct-tcpip` streams as raw bytes without parsing. When
  outbound TCP `:22` is blocked, `ssh443` tunnels the outer SSH byte stream over
  a binary WebSocket on HTTPS `:443`, authenticated before WebSocket upgrade via
  a signed `X-Tunn-Auth` header (or `Sec-WebSocket-Protocol` token):
  `<base64url pubkey>.<unix_ts>.<base64url sig>` signing
  `tunn.sh-ssh-443\nGET\n/\n<host>\n<unix_ts>` within a ±30 s clock window.
  `verifyUpgradeAuth` verifies any room-authorized OpenSSH public key algorithm
  (including `ecdsa-sha2-nistp256`, `sk-ssh-ed25519@openssh.com`, and
  `sk-ecdsa-sha2-nistp256@openssh.com`, with FIDO2 User Presence `flags & 0x01`
  enforced on `sk-*` signatures).

### Session Resume

- Resumable sessions (`internal/x/link/internal/resume`) wrap the inner SSH stream in a
  transport-agnostic, EternalTerminal-style dual-buffer byte stream so SSH
  sequence numbers and MACs survive laptop sleep/wake, network roams, and
  in-place path upgrades (`relay` → `peer-relay` → `direct-wan` / `direct`)
  without dropping or duplicating bytes.
- On `OPEN`, the client generates a 16-byte random session ID (`SID`) and a
  32-byte random session secret.
- On `REATTACH` (wire protocol v3), the client sends a 1-RTT reattach frame
  containing `sid || epoch || peer_recv_off || mac`, where `epoch` is a strictly
  monotonic per-session counter and `mac` is:
  ```text
  HMAC-SHA256(secret, "tunnres-reattach-v3" || sid || epoch || peer_recv_off)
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
  joining node runs `tunn connect --code`, which loads or generates
  `$data/host_ed25519` and submits its public key over an isolated SSH
  connection; an authorized `device` key in the room must explicitly approve or
  deny that `host_ed25519` SHA-256 fingerprint in the TUI, app, or CLI (defaulting
  to `Restricted: true`), binding both `Node.Key` and `Node.HostKey` at approval
  time.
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
2. **Per-recipient DEK wrapping (X25519 & NIST P-256 ECDH):** For each
   authorized recipient device key in the room, the node wraps the DEK according
   to the recipient's key algorithm:
   - **Hardware-backed NIST P-256 (`ecdsa-sha2-nistp256`):** The node generates
     an ephemeral NIST P-256 key pair (`ephPub` = 65-byte uncompressed SEC1
     `0x04 || X || Y`), computes the 32-byte P-256 ECDH shared secret with the
     recipient's public key, derives a 32-byte wrap key with **HKDF-SHA256**
     (`salt = ephPub || recipPub`, `info = "tunn-alert-dek-p256-v1"`), and wraps
     the DEK with **ChaCha20-Poly1305** producing a 125-byte entry
     (`ephPub(65) || wrapNonce(12) || wrappedDEK(32) || tag(16)`). The same
     P-256 ECDH wrapping seals live Room Agents snapshots (`AgentsBlob`).
   - **Legacy software Ed25519 (`ssh-ed25519`):** The node converts the Ed25519
     public key to X25519, generates an ephemeral X25519 key pair
     (`ephPriv`, `ephPub`), computes the X25519 shared secret, derives a 32-byte
     wrap key with **HKDF-SHA256** (`salt = ephPub || recipXPub`,
     `info = "tunn-alert-dek-v1"`), and wraps the DEK with **ChaCha20-Poly1305**
     producing a 92-byte entry (`ephPub(32) || wrapNonce(12) || wrappedDEK(32) || tag(16)`).
3. **Host authentication:** The node signs `tunn-alert-v1:<room>:<id>:<ct>` with
   its persistent **Ed25519 host key** (and signs silent alert dismissals over
   `tunn-alert-dismiss-v1:<room>:<id>`).
4. **Blind relay dispatch:** The relay trims `Keys` to the single recipient's
   wrapped DEK and dispatches to APNs (with a generic placeholder alert and
   `mutable-content: 1`) or FCM (data-only message).
5. **On-device verification & decryption:** The iOS `UNNotificationServiceExtension`
   and Android `PushAlertCrypto` verify the node's Ed25519 signature against the
   pinned host key stored in the shared keychain/keystore, then unwrap the DEK
   locally:
   - For hardware-backed devices, the shared push keychain stores only
     `hw_key_id` (zero raw private key bytes); native code performs NIST P-256
     ECDH directly inside Secure Enclave / StrongBox / TEE via
     `HardwareKeyStore` to unwrap the 125-byte DEK. Live sealed Room Agents
     blobs use the identical hardware ECDH path via `cmd/libtunn`'s
     `tunn_set_hardware_ecdh_callback`.
   - For software Ed25519 devices, native code uses the device's derived X25519
     private scalar (`SHA-512(ed25519_seed)[0:32]`) to unwrap the 92-byte DEK.
   Any signature, room, or decryption mismatch fails closed to a generic
   notification.

### Port Forwarding, Exit Node & Unified Proxy Boundaries

- **Loopback-only SSH forwarding, no `-R` on nodes:** The node's embedded `sshd`
  accepts only `session` and `direct-tcpip` channels and rejects all
  reverse-forwarding (`-R`) global requests (`handleGlobalRequests` succeeds
  only for `keepalive@openssh.com`). Every `direct-tcpip` request (`ssh -L`,
  `ssh -D`, or `*.tunn` browser proxy traffic) is validated by `isLoopback` and
  permitted only to `127.0.0.1`, `::1`, or `localhost` on the node—preventing
  lateral pivoting to other hosts on the node's network.
- **Opt-in public web expose (`ssh -R` via `expose@tunn.sh`):** When a server
  operator enables `--expose-domain` (`TUNN_EXPOSE_DOMAIN`, disabled by
  default), `tunn.sh` runs an **opt-in L7 TLS-terminating reverse proxy** on
  the edge HTTP listener (`edgehttp`) for authenticated room devices and
  unrestricted nodes (`tcpip-forward` / `forwarded-tcpip` on the edge server,
  never on node `sshd`). Unlike node-to-node SSH, Exit Node, and `tunn up`
  traffic, public expose **intentionally operates outside the E2EE blind-relay
  invariant**: the edge terminates TLS, enforces Host routing and optional Basic
  Auth, and proxies plaintext HTTP/1.1, WebSocket, and SSE streams to the
  forwarding OpenSSH client (and over `interedge` when a request lands on a peer
  edge):
  - **Server-keyed HMAC hostnames (`<name>-<hmac8>`):** Every expose route
    requires a DNS-label route `<name>` (1..54 chars); unnamed/wildcard binds
    are rejected. The server derives a 32-byte key from the SSH host private key
    via `HKDF-SHA256` (`info = "tunn.sh/expose-host/v1"`) and computes an
    8-character lowercase base32 (40-bit) suffix from
    `HMAC-SHA256(exposeHostKey, normRoomID + "\x00" + normName)`. Because the
    suffix is keyed server-side per `(room.ID, name)`, `room.ID` is never
    disclosed in public URLs and distinct route names in the same room receive
    unrelated suffixes.
  - **Hard Host isolation:** Public expose is served exclusively on a dedicated
    `--expose-domain` (for example `expose.example.com`), never on `*.tunn.sh`.
    The top-level `edgehttp` handler dispatches requests matching
    `<label>.<expose-domain>` exclusively to the expose reverse proxy—never
    falling through to `/v1/pair`, `/install.sh`, `/healthz`, or the root
    landing page—and returns `404 Not Found` for unknown, inactive, apex, or
    multi-label hostnames without leaking room existence.
  - **`X-Tunn-*` stripping for fail-closed backends:** Before forwarding any
    public request, `edgehttp` strips every incoming `X-Tunn-*` header
    (case-insensitive) and sets `X-Forwarded-Host` and
    `X-Forwarded-Proto: https`. Backends that authenticate room callers via
    node-injected identity headers (`X-Tunn-Key`, `X-Tunn-Name`, `X-Tunn-Room`
    on private `<node>.tunn:<port>` connections) remain **fail-closed** when
    exposed publicly: public callers can never spoof caller identity headers.
  - **`Host` rewriting, Basic Auth, and revocation:** `Host` is rewritten to
    `localhost` by default (preventing local dev-server DNS-rebinding errors;
    pass `--preserve-host` to forward the public `Host` unchanged). Optional
    `--auth user:pass` is verified in constant time
    (`subtle.ConstantTimeCompare`) before forwarding, and pending `-R` routes
    remain hidden until `expose@` session flags are applied. Unknown keys,
    keyless clients, and restricted nodes are rejected; revoking or restricting
    an owning key immediately tears down its active expose routes and closes the
    backing SSH connection.
- **Exit Node (`tunn-exit/1`):** A room node can serve as an outbound internet
  Exit Node over a dedicated QUIC ALPN (`tunn-exit/1`):
  - **Host-key-pinned QUIC, direct or via peer/AMP relay:** Exit connections
    reuse the node's host-key-pinned QUIC listener (`pinTLS`), one-time punch
    token SNI, and an isolated TLS config with `SessionTicketsDisabled` (so
    0-RTT never applies to exit connections). Exit traffic never falls back to
    the central TCP relay, but may traverse either an in-room peer relay or an
    external AMP relay as a blind Geneve UDP forwarder (including fallback on
    high RTT or port-hop exhaustion) while keeping `tunn-exit/1` QUIC TLS 1.3
    end-to-end between caller and exit node with Stream 0 SSH authentication.
    Nodes started with `--peer-relay=false` / `TUNN_PEER_RELAY=false` do not
    advertise or serve Exit Node connections.
  - **Stream 0 SSH-key EKM authentication:** Both sides derive a
    32-byte connection-bound challenge from TLS 1.3 `ExportKeyingMaterial`
    (`"tunn-exit/1-auth"`), and the caller sends `[version][flags][proofs]`
    signing `"tunn-exit/1" || nodeHostPub || challenge` with its
    room-authorized SSH key (trying its preferred/cached key alone in a single
    1-proof flight first, and retrying remaining signers one-by-one via
    `HelloFlagAuthRetry` on `StatusErrAuth`, up to 16 total proofs across
    flights so hardware keys avoid multi-popup sign storms). `handleStream0Auth`
    verifies proofs via `pk.Verify` across standard OpenSSH algorithms
    (including `ecdsa-sha2-nistp256`, `sk-ssh-ed25519@openssh.com`, and
    `sk-ecdsa-sha2-nistp256@openssh.com`, enforcing FIDO2 User Presence
    `flags & 0x01` on `sk-*` signatures). Any Stream 1+ opened
    concurrently with Stream 0 waits in the QUIC accept queue until Stream 0
    authentication completes (bounded by `prefaceTimeout`) and is never served
    if authentication fails. On verification, the node atomically checks room
    membership and registers the connection in `exitRegistry` under its
    authorization lock (`authExitConnWithRoute`), closing the TOCTOU window with
    `setKeys` revocation (`exitRegistry.CloseByOwner`).
  - **Public-only egress guard & DNS-rebinding protection (`internal/exit/guard.go`):**
    Every outbound TCP stream (Streams 1..N) and RFC 9221 QUIC Datagram UDP
    session is validated by `IsAllowedExitIP` before dialing. Invalid and zoned
    addresses are rejected, 4-in-6 addresses are unmapped, and all non-public
    ranges are blocked (loopback, link-local, multicast, unspecified, RFC 1918,
    ULA `fc00::/7`, CGNAT `100.64.0.0/10`, RFC 2544 `198.18.0.0/15`, IPv4
    special-purpose prefixes `0.0.0.0/8`, `192.0.0.0/24`, `192.88.99.0/24`,
    `240.0.0.0/4`, and IPv6 outside `2000::/3` or in `2002::/16`, `2001::/32`,
    `2001:2::/48`, `2001:10::/28`, `2001:20::/28`). Domain targets are resolved
    once, filtered through `IsAllowedExitIP`, and dialed directly by the
    approved literal IP (`resolveAndFilter`), preventing DNS-rebinding bypasses
    into loopback or private LAN hosts.
- **Unified `:22880` Mixed proxy & local control panel (`tunn up`):**
  - The local control panel, LocalAPI, and `/proxy.pac` bind strictly to
    loopback (`127.0.0.1:22879` by default). `/proxy.pac` uses string matching
    (no `dnsResolve()`) to route only `*.tunn` hosts to `127.0.0.1:22880` and
    leaves all other traffic `DIRECT`.
  - The unified Mixed proxy (`internal/exit/mixed.go`) binds strictly to
    loopback (`127.0.0.1:22880` by default; non-loopback addresses are rejected
    before listening) and accepts HTTP/1.1 (`CONNECT` + plain HTTP), SOCKS5 TCP
    (`socks5h`), and SOCKS5 UDP ASSOCIATE on one port.
  - **Split routing:** Single-label `<node>.tunn:<port>` requests are routed to
    the target node's loopback via `webproxy.Handler.DialNode` over an
    in-process `exitdial.NodePool` (`internal/device/exitdial/nodepool.go`,
    backed by `desktopNodeDialer`), which pools one `*ssh.Client` per room node,
    opens `direct-tcpip` channels to `localhost:<port>`, automatically pins the
    node's relay-learned Ed25519 host key into
    `~/.local/share/tunn.sh/known_hosts` via `knownhosts.Ensure` on first
    connect, and fails closed if a pinned key changes or is revoked. Malformed
    or multi-label `.tunn` hosts are
    rejected fail-closed so they never leak to the exit node or direct dialer,
    and requests targeting the proxy's own loopback port are blocked
    (`isSelfTarget`). Local/private/LAN targets, STUN hosts (and UDP/3478 STUN
    probes), external AMP/peer relay endpoints, and the active Exit Node's own
    public IP are routed direct via `internal/exitroute` and the bypass IP set
    to avoid routing loops; other public internet destinations (including
    `tunn.sh`) are routed through the active Exit Node over `tunn-exit/1` (and
    rejected when no Exit Node is selected).
- **Mobile System VPN (`internal/tun`):** On iOS (`NEPacketTunnelProvider`) and
  Android (`VpnService`), the optional, user-initiated System VPN hands the OS
  TUN file descriptor to an in-process gVisor userspace netstack with built-in
  Fake-IP DNS (`198.18.0.0/15`). L4 TCP/UDP flows are terminated in userspace
  and re-originated over `tunn-exit/1` (public destinations, or directly over
  protected sockets when bypassed by optional `internal/exitroute` split-routing
  policy or when no Exit Node is selected—stale Fake-IPs are never dialed
  directly and are rejected with TCP RST / silent UDP drop so the client
  re-resolves) or SSH (`<node>.tunn:22` connects directly to the node's embedded
  `sshd`, other TCP `*.tunn` ports use SSH loopback forwarding, and UDP `*.tunn`
  is dropped). Private/LAN subnets never traverse the Exit Node: iOS excludes
  them from OS tunnel routes via `NEIPv4Settings.excludedRoutes`, while Android
  routes them directly via `internal/exitroute` and `VpnService.protect(fd)`.
  The desktop CLI/node binary (`cmd/tunn`) never links `internal/tun` or gVisor
  (enforced by `deps_test.go`).

### Client Self-Update & Local Agent Skill Rendering

- **PQ-signed release `manifest.json` (`ssh-mldsa44-ed25519`), anti-rollback, &
  pinned download origin (`AllowedURLPrefix`):** Automatic binary updates (node
  `TypeWelcome` and caller `tunn _sync`) enforce three independent layers before
  downloading or executing a replacement binary:
  1. **URL-prefix pinning (`AllowedURLPrefix`):** `ValidateDownloadURL` pins
     HTTPS downloads to `DefaultAllowedURLPrefix`
     (`https://github.com/wsxiaoys/tunn.sh/releases/download/`, overridable at
     link time for self-hosted builds via `-ldflags`), enforcing exact
     case-insensitive scheme/host matching, a non-empty asset path beneath the
     prefix, and rejecting userinfo, query strings, fragments, backslashes, `..`
     traversal segments, and percent-encoded `.`, `/`, or `\` characters. When
     `AllowedURLPrefix` or `ReleasePubKeys` is non-empty, `selfupdate.Download`
     also refuses empty-URL `ssh download` fallbacks.
  2. **Post-quantum release manifest signature (`ReleasePubKeys`):** Every
     official release publishes a sibling `manifest.json` (`v: 1`, `release_ts`,
     per-platform SHA-256 map, and base64-encoded SSH signature over the
     deterministic `tunn-release-v1` canonical payload) signed in CI by an
     offline-backed composite post-quantum **`ssh-mldsa44-ed25519`** key (hybrid
     ML-DSA-44 + Ed25519) whose private key is never deployed to relay edges.
     Clients embed both the active CI primary public key and an offline
     cold-reserve backup public key (`DefaultReleasePubKeys`, overridable or
     disableable with `""` via `-ldflags` for self-hosted builds) and verify
     `manifest.json` via algorithm-agnostic `ssh.PublicKey.Verify` (capped at
     64 KiB) **before** fetching the client binary.
  3. **Monotonic anti-rollback (`buildinfo.BuildTime`):** Release client
     binaries stamp their compile-time Unix timestamp (`RELEASE_TS`) into
     `buildinfo.BuildTime`—matching the signed `release_ts` in `manifest.json`.
     Before fetching the binary, `selfupdate.Download` verifies
     `manifest.clients[platform] == WantSHA` and rejects any older release
     (`manifest.release_ts < buildinfo.BuildTimestamp()`, skipped only on local
     unstamped `go build` binaries where `BuildTimestamp() == 0`), preventing a
     compromised relay from rolling clients back to an older signed release.
     After download, the binary's on-disk SHA-256 is still verified against
     `WantSHA` before `chmod`, `Preflight`, and atomic replacement.
- **Locally rendered built-in `SKILL.md`:** Connected nodes and caller sync
  never accept raw agent-skill markdown over the control plane. The server
  supplies only the room ID (and, for connected nodes, the node name via
  `TypeWelcome.Name`), and the client renders its embedded `SKILL.md` template
  locally via `skill.InstallRoom` after `skill.ValidRoom` verifies the room ID
  is 1–64 ASCII lowercase `[a-z0-9-]` characters starting and ending with
  `[a-z0-9]` and `skill.ValidNode` verifies any non-empty node name matches
  `naming.ValidName`, preventing prompt injection or path/markup tampering from
  a compromised relay.

---

## 4. Current Trust Assumptions & Known Limitations

We prefer to be explicit about where trust still exists today:

1. **Caller-side first-connect host key pinning (TOFU):** For nodes enrolled
   via `tunn connect --code`, `tunn connect --oidc`, or Device self-enrollment (`node add --restricted=false`),
   node-to-relay `Node.HostKey` TOFU is eliminated—the room binds
   `Node.HostKey = Node.Key` (`host_ed25519.pub`) at enrollment/approval time
   rather than learning it lazily on first `TypeHello`. On a *caller's* first
   connection to a node, however, the caller still learns that host key over
   relay-authenticated signaling (`resolve` / `punch`) and automatically pins it
   in `~/.local/share/tunn.sh/known_hosts` (for OpenSSH via `tunn dial` and
   `UserKnownHostsFile`) or the app's trusted host-key store. Host keys learned
   over unauthenticated LAN mDNS discovery are marked untrusted
   (`untrustedHostKey`) and are never auto-pinned. All subsequent connections
   verify the pinned key directly and fail closed on mismatch.
   - **Mitigation today:** Verify the node's host key fingerprint out-of-band
     (compare `ssh-keygen -lf ~/.local/share/tunn.sh/known_hosts -F <node>.tunn`
     against `ssh-keygen -lf ~/.local/share/tunn.sh/host_ed25519` on the node).
     Signed room manifests are currently out of scope unless an
     adversarial-relay threat model is needed.
2. **Control-plane membership authority:** Today, the relay/store is the source
   of truth that pushes the room's authorized-key list (`setKeys`) to nodes and
   mediates signaling. A compromised control plane cannot decrypt an active
   session or impersonate a node whose host key is already pinned, but could
   attempt to add an unauthorized key to a room or deny service.
3. **Node OS user boundary:** The desktop CLI/node binary (`cmd/tunn`) runs as
   an unprivileged user-space binary with no root or `/dev/net/tun` (mobile
   System VPN runs inside the app using the OS-provided `NEPacketTunnelProvider`
   / `VpnService` tunnel fd). Commands, interactive shells, and SFTP run with
   the exact permissions of the OS user running `tunn`; `tunn.sh` does not add
   an extra OS sandbox beyond the host user or container boundary.
   - **Windows target node privilege boundaries:** By default, `tunn connect`
     on Windows runs strictly with the current non-admin user's token, writes
     only under `%USERPROFILE%`, and registers a `LeastPrivilege`
     `InteractiveToken` (`LogonTrigger`) Task Scheduler entry (or falls back to
     a detached user process). Each interactive ConPTY session runs inside a
     kill-on-close Windows Job Object (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`) so
     child and grandchild processes are terminated when the SSH session drops.
     Boot-level persistence (`BootTrigger` + `S4U` + `HighestAvailable`)
     requires an elevated Administrator token, stores no user password, and is
     selected automatically when `tunn connect` is run elevated (pass
     `--session` to force a `LeastPrivilege` session task) or requested
     explicitly via `--system` (which fails closed rather than silently
     downgrading when unprivileged).
4. **Opt-in Live Activity counts:** Enabling Live Activities / Live Status
   intentionally shares room-level aggregate agent counts (`working`, `blocked`,
   `error`, `done`) with the relay and APNs/FCM. Leaving the feature disabled
   avoids sending these counts.
5. **Initial bootstrap scripts (`| sh`):** Automatic self-updates are protected
   by `AllowedURLPrefix`, PQ `ssh-mldsa44-ed25519` `manifest.json` signatures,
   and monotonic `buildinfo.BuildTime` anti-rollback, so a compromised relay
   cannot serve an arbitrary binary or roll back an installed client to an older
   release. Separately, the manual zero-install shell helpers (`curl ... | sh`,
   `ssh tunn.sh connect | sh`, `ssh tunn.sh install | sh`) still execute scripts
   fetched from the relay at initial bootstrap time; users who prefer not to
   pipe remote scripts to a shell can install the `tunn` binary directly from
   GitHub Releases (verifying `manifest.json`) and run `tunn install` /
   `tunn connect`.
6. **Local loopback boundary for `tunn up`:** While `tunn up` is running, the
   LocalAPI (`127.0.0.1:22879`) and unified Mixed proxy (`127.0.0.1:22880`) bind
   to loopback without per-request client authentication. Browser-originated
   DNS rebinding and cross-site requests are blocked by `Host`, `Origin`, and
   `Sec-Fetch-Site` checks, but any non-browser local process that can reach
   host loopback (including other local users on a shared machine or local
   containers/sandboxes that share the host network namespace without direct
   `~/.ssh` access) can query or mutate `tunn up` state (`POST /v1/exit`,
   `POST /v1/web`, `POST /v1/web/rewrite`), read logs/status, route traffic
   through the active Exit Node, or reach `<node>.tunn:<port>` loopback
   services on online room nodes via the in-process `*.tunn` SSH node pool.
   Isolate host loopback (e.g., separate network namespace) when running
   untrusted local sandboxes alongside `tunn up`.
7. **Opt-in public expose (`ssh -R`) L7 boundary:**
   Exposing a local HTTP service with `ssh -R <name>:80:... expose@tunn.sh`
   intentionally terminates TLS at the edge server (`edgehttp`) outside the E2EE
   blind-relay invariant, so the edge server sees plaintext HTTP/WebSocket/SSE
   payloads for that tunnel. Public expose hostnames have the form
   `https://<name>-<hmac8>.<expose-domain>`, where `<hmac8>` is an 8-character
   lowercase base32 (40-bit) suffix derived from
   `HMAC-SHA256(exposeHostKey, normRoomID + "\x00" + normName)` using an
   `HKDF-SHA256` key (`tunn.sh/expose-host/v1`) derived from the SSH host
   private key. Because the suffix is server-keyed per `(room.ID, name)`,
   neither `room.ID` (nor `mdns.LANAuthToken(room)`) nor sibling route names in
   the same room can be derived or enumerated from a public expose URL.

---

## 5. Post-Quantum Readiness & Migration Path

`tunn.sh` separates **session confidentiality** (which is exposed to
harvest-now-decrypt-later attacks today) from **identity signatures** (where
256-bit classical elliptic curves such as Ed25519 are under accelerated
migration pressure and rotating long-lived trust anchors across deployed clients
has a long tail):

- **Key exchange (already hybrid PQ on the wire):**
  - Outer **QUIC / `:443` TLS 1.3** links (Go `crypto/tls`, including the mobile
    app's `libtunn` transport) negotiate hybrid **`X25519MLKEM768`** by default.
  - Inner **SSH** sessions negotiate hybrid **`mlkem768x25519-sha256`** when
    connecting from OpenSSH 9.9+ to the node's embedded `sshd`
    (`golang.org/x/crypto/ssh`). The Flutter app's inner SSH client
    (`dartssh2_conduit`) currently negotiates classical SSH KEX (`x25519` /
    ECDH) and relies on the outer `libtunn` TLS 1.3 layer for HNDL protection
    until `dartssh2` is upgraded or replaced.
  - **E2EE push alerts** (`tunn-alert-v1`) currently wrap DEKs with classical
    X25519; because envelopes are explicitly versioned, they can migrate
    cleanly to a hybrid `X25519 + ML-KEM-768` envelope (`tunn-alert-v2`) once
    cross-version mobile support settles (Apple CryptoKit already ships
    `XWingMLKEM768X25519` on iOS 26+, while older iOS/Android OS versions still
    need a fallback or shared implementation).
- **Identity & signatures (decoupled SSH + QUIC migration):**
  - CLI SSH authentication accepts standard OpenSSH `authorized_keys` rather
    than locking callers to a custom format.
  - Today, node host keys (`host_ed25519`), managed `known_hosts` pinning,
    QUIC leaf-certificate pinning (`pinTLS`), Exit Node Stream 0 auth, app
    device pairing, and push alert signatures reuse Ed25519 so a single host
    key covers both inner SSH and outer QUIC.
  - Upstream support has landed along two distinct tracks: **OpenSSH 10.6+**
    and **`golang.org/x/crypto/ssh` (`v0.60+`, already in `go.mod`)** both
    support composite **`ssh-mldsa44-ed25519`**, whereas **Go 1.27
    `crypto/tls`** natively supports pure **`ML-DSA`** (`MLDSA44` / `MLDSA65` /
    `MLDSA87`) without composite TLS certificate signatures. On the client side,
    `dartssh2_conduit` currently supports classical host/user keys only
    (no `ssh-mldsa44-ed25519` yet).
  - Rather than waiting for SSH and TLS 1.3 to converge on a single composite
    key format, `tunn.sh`'s planned path decouples per-layer keys where needed:
    1. Wire `golang.org/x/crypto/ssh` (`v0.60+`) in the Go stack to accept
       `ssh-mldsa44-ed25519` user keys, advertise dual SSH host keys
       (`host_ed25519` alongside `host_mldsa44_ed25519`), and relax
       Ed25519-only checks (such as managed `known_hosts`) while upgrading or
       replacing the Flutter app's SSH client layer so mobile can negotiate PQ
       host keys before retiring Ed25519.
    2. Allow outer QUIC (`pinTLS`) to adopt Go-native pure `ML-DSA`
       independently of the inner SSH host key (accounting for larger ML-DSA
       handshake packets over UDP / Geneve), binding a node's SSH and QUIC keys
       together under a **Signed Room Manifest**.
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
| Managed OpenSSH `known_hosts` pinning (`~/.local/share/tunn.sh/known_hosts`, fail-closed) & untrusted mDNS exclusion | [internal/knownhosts/knownhosts.go](../internal/knownhosts/knownhosts.go), [internal/x/link/dial/mdns.go](../internal/x/link/dial/mdns.go) |
| Peer-relay & external AMP Geneve UDP forwarding, 3-way anti-amplification bind, and signed `POST /v1/amp` | [internal/x/link/listener/relay.go](../internal/x/link/listener/relay.go), [internal/x/link/internal/geneve/binder.go](../internal/x/link/internal/geneve/binder.go), [internal/x/link/internal/geneve/packetconn.go](../internal/x/link/internal/geneve/packetconn.go), [internal/server/relay.go](../internal/server/relay.go), [internal/server/exec.go](../internal/server/exec.go), [internal/mesh/relay.go](../internal/mesh/relay.go) |
| Blind punch signaling & host-key resolution | [internal/server/punch.go](../internal/server/punch.go), [internal/server/resolve.go](../internal/server/resolve.go) |
| `:443` WebSocket fallback & signed `X-Tunn-Auth` upgrade | [internal/ssh443/ssh443.go](../internal/ssh443/ssh443.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go) |
| Desktop hardware-key caller auth (`ssh -G` `IdentityAgent`/`.pub` matching, `Host *.tunn` outbound identity separation, TTY touch hint) & FIDO2 SK User Presence verification (`:22`, `:443`, `tunn-exit/1`) | [internal/ssh443/signers.go](../internal/ssh443/signers.go), [internal/ssh443/sshresolve/resolve.go](../internal/ssh443/sshresolve/resolve.go), [internal/ssh443/touch_hint.go](../internal/ssh443/touch_hint.go), [internal/ssh443/proxy.go](../internal/ssh443/proxy.go), [cmd/tunn/exit_signer.go](../cmd/tunn/exit_signer.go), [internal/server/server.go](../internal/server/server.go), [internal/node/sshd.go](../internal/node/sshd.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go), [internal/exit/client.go](../internal/exit/client.go), [internal/exit/server.go](../internal/exit/server.go) |
| Session resume 1-RTT HMAC-SHA256 reattach & owner revocation | [internal/x/link/internal/resume/proto.go](../internal/x/link/internal/resume/proto.go), [internal/x/link/internal/resume/manager.go](../internal/x/link/internal/resume/manager.go) |
| Room roles (`device`, `node`, optional `Restricted`), `RotateNodeKey`, & membership store | [internal/store/store.go](../internal/store/store.go), [internal/store/room_mutation.go](../internal/store/room_mutation.go) |
| Unified `host_ed25519` uplink isolation, Device self-enroll (`node add --restricted=false`), `Host tunn.sh` vs `Host *.tunn` split, & algorithm-agnostic `TypeRotateKey` protocol | [internal/node/hostkey.go](../internal/node/hostkey.go), [internal/node/sshconfig.go](../internal/node/sshconfig.go), [internal/proto/proto.go](../internal/proto/proto.go), [internal/mesh/mesh.go](../internal/mesh/mesh.go), [internal/server/connect.go](../internal/server/connect.go), [internal/server/node.go](../internal/server/node.go) |
| Device pairing (`#fragment` token, challenge signature) & node invite codes | [internal/pair/pair.go](../internal/pair/pair.go), [internal/relayproto/relayproto.go](../internal/relayproto/relayproto.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go) |
| Hardware-backed mobile/macOS P-256 keys (Secure Enclave, StrongBox/TEE, `libtunn` callbacks & inner SSH/SFTP engine) | [flutter/shared/HardwareKeyStore.swift](../flutter/shared/HardwareKeyStore.swift), [flutter/android/app/src/main/kotlin/sh/tunn/app/HardwareKeyStore.kt](../flutter/android/app/src/main/kotlin/sh/tunn/app/HardwareKeyStore.kt), [cmd/libtunn/hwsigner.go](../cmd/libtunn/hwsigner.go), [cmd/libtunn/sshapi.go](../cmd/libtunn/sshapi.go), [flutter/lib/core/domain/hardware_key_info.dart](../flutter/lib/core/domain/hardware_key_info.dart), [flutter/lib/core/native/tunn_ssh_backend.dart](../flutter/lib/core/native/tunn_ssh_backend.dart) |
| E2EE push alert & Room Agents sealing (P-256 ECDH & X25519 + HKDF-SHA256 + ChaCha20-Poly1305 + Ed25519 sig) | [internal/node/alert.go](../internal/node/alert.go), [internal/proto/dek_p256.go](../internal/proto/dek_p256.go), [internal/proto/agents_open.go](../internal/proto/agents_open.go), [cmd/libtunn/agentsapi.go](../cmd/libtunn/agentsapi.go) |
| Relay push dispatch (APNs/FCM) & opt-in desensitized Live Summary | [internal/push/router.go](../internal/push/router.go), [internal/push/apns.go](../internal/push/apns.go), [internal/push/fcm.go](../internal/push/fcm.go), [internal/push/live.go](../internal/push/live.go), [internal/server/push.go](../internal/server/push.go) |
| Mobile E2EE push decryption (iOS NSE & Android) | [flutter/ios/Shared/PushAlertCrypto.swift](../flutter/ios/Shared/PushAlertCrypto.swift), [flutter/ios/NotificationService/NotificationService.swift](../flutter/ios/NotificationService/NotificationService.swift), [flutter/android/app/src/main/kotlin/sh/tunn/app/PushAlertCrypto.kt](../flutter/android/app/src/main/kotlin/sh/tunn/app/PushAlertCrypto.kt), [flutter/lib/features/push/domain/push_keychain_material.dart](../flutter/lib/features/push/domain/push_keychain_material.dart) |
| `tunn up` loopback binding, `*.tunn` PAC scope, in-process `NodePool` & managed `known_hosts` enforcement | [internal/webproxy/proxy.go](../internal/webproxy/proxy.go), [internal/webproxy/pac.go](../internal/webproxy/pac.go), [internal/device/exitdial/nodepool.go](../internal/device/exitdial/nodepool.go), [cmd/tunn/up_exit.go](../cmd/tunn/up_exit.go), [internal/knownhosts/knownhosts.go](../internal/knownhosts/knownhosts.go) |
| Exit Node (`tunn-exit/1` Stream 0 SSH auth, 1-key fast path, `exitRegistry` revocation, public-only egress guard, `:22880` Mixed proxy & bypass routing) | [internal/exit/proto.go](../internal/exit/proto.go), [internal/exit/client.go](../internal/exit/client.go), [internal/exit/server.go](../internal/exit/server.go), [internal/exit/guard.go](../internal/exit/guard.go), [internal/exit/registry.go](../internal/exit/registry.go), [internal/exit/mixed.go](../internal/exit/mixed.go), [internal/exit/mixed_udp.go](../internal/exit/mixed_udp.go), [internal/exitroute/router.go](../internal/exitroute/router.go) |
| Mobile System VPN (gVisor userspace netstack, Fake-IP DNS, OS TUN fd bridge) | [internal/tun/engine.go](../internal/tun/engine.go), [internal/tun/stack.go](../internal/tun/stack.go), [internal/tun/dns.go](../internal/tun/dns.go), [internal/tun/device.go](../internal/tun/device.go) |
| Self-update PQ `ssh-mldsa44-ed25519` `manifest.json` verification (`DefaultReleasePubKeys`), `BuildTime` anti-rollback, & URL prefix pinning (`DefaultAllowedURLPrefix`) | [internal/selfupdate/manifest.go](../internal/selfupdate/manifest.go), [internal/selfupdate/selfupdate.go](../internal/selfupdate/selfupdate.go), [internal/buildinfo/buildinfo.go](../internal/buildinfo/buildinfo.go), [internal/selfupdate/cmd/signmanifest/main.go](../internal/selfupdate/cmd/signmanifest/main.go) |
| Locally rendered built-in `SKILL.md` & room/node validation (`ValidRoom`, `ValidNode`, `InstallRoom`) | [internal/skill/skill.go](../internal/skill/skill.go), [internal/node/skill.go](../internal/node/skill.go), [internal/clientsync/sync.go](../internal/clientsync/sync.go), [cmd/tunn/install.go](../cmd/tunn/install.go) |
| Opt-in public web expose (`ssh -R` edge forwarding, HMAC hostname derivation, route leases & revocation, Host-isolated `edgehttp` proxy, `X-Tunn-*` stripping, `interedge` HTTP/WS/SSE forwarding) | [internal/expose/hostname.go](../internal/expose/hostname.go), [internal/expose/registry.go](../internal/expose/registry.go), [internal/server/hostkey.go](../internal/server/hostkey.go), [internal/server/expose.go](../internal/server/expose.go), [internal/edgehttp/edgehttp.go](../internal/edgehttp/edgehttp.go), [internal/edgehttp/expose.go](../internal/edgehttp/expose.go), [internal/interedge/splice.go](../internal/interedge/splice.go) |
| External OIDC allowlist (`--oidc-issuers`), verify-time claim policy, `ssh tunn.sh oidc` CLI, & hard node TTL (`Node.ExpiresAt`) | [cmd/tunn.sh/main.go](../cmd/tunn.sh/main.go), [internal/server/oidc.go](../internal/server/oidc.go), [internal/server/oidc_mgmt.go](../internal/server/oidc_mgmt.go), [internal/server/connect.go](../internal/server/connect.go), [internal/store/room_mutation.go](../internal/store/room_mutation.go), [internal/mesh/mesh.go](../internal/mesh/mesh.go) |
