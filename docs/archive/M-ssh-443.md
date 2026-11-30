# M-ssh-443 — SSH Reachable on Port 443

Status: **shipped** — the authenticated `:443` upgrade is on master (PR #10, 2026-11-27); this document covers the server side only.
Last updated: 2026-11-28

**In one line:** serve a room's SSH on the same **HTTPS `:443`** endpoint the
web console already uses — one public endpoint, one certificate — so `ssh
tunn.sh` / `ssh tunn.sh+<node>` need nothing beyond the endpoint the console
already has.

```
   wss://tunn.sh     (HTTPS :443; the edge terminates TLS)
     ├─ authenticated upgrade ─▶ local SSH service
     └─ otherwise                landing page
```

---

## 1. Why

The relay serves the console on **HTTPS `:443`** and the room's SSH on
**`:22`**. This milestone serves that same SSH on the console's `:443` endpoint
as well: **one public endpoint, one certificate, no second port to open**. It
adds a reach path and changes nothing about the `:22` path, the console, the
room model, or the `tunn.sh+<node>` address.

---

## 2. Design

### Transport — the console's `:443`

Ride the relay's **existing HTTPS listener on `:443`**, the one that already
serves the console. No new port, no new certificate, no container-config change.
The edge terminates TLS exactly as it does for the console; the relay sees
plain HTTP.

### Endpoint — `wss://tunn.sh`

The endpoint is the relay's **root WebSocket, `wss://tunn.sh`** (the console's
`GET /` on the HTTPS listener), alongside the landing page:

- a plain `GET /` serves the landing page (unchanged);
- an authenticated upgrade on `wss://tunn.sh` dials the local SSH service
  (`127.0.0.1:2222`);
- an upgrade that does not authenticate is handled as an ordinary `GET /`
  (the landing page, `200`) and the SSH service is never started
  (§ Authenticate before starting SSH).

The console's existing WebSocket routes are unchanged. The endpoint accepts
**no destination**: it can only ever reach the local SSH service, so there is
no proxy surface and no allow-list to maintain.

### Authenticate before starting SSH

The handler authenticates **inside the HTTP upgrade request, before
`websocket.Accept()`**, for two reasons that are about correctness before they
are about anything else:

- **The upgrade is committed once `Accept()` returns.** After the `101` the
  handler can no longer send a `404` or serve the page — it has already
  promised a WebSocket. So the decision to start SSH has to be made before the
  response, not after a post-upgrade handshake.
- **The SSH service should only ever start for a caller that is allowed to use
  it.** It is woken by the authenticated upgrade, never by an anonymous
  request.

The exchange, in one round trip:

1. the request is a `GET /` with `Upgrade: websocket` and a credential that
   carries a **public key** together with a signature —
   `<base64url-pubkey>.<unix-timestamp>.<base64url-signature>` (unpadded
   base64url) — where the signature covers the request (method + path + host +
   timestamp) and is made by the matching **SSH private key** (the pubkey
   doubles as the key id). It travels in the `X-Tunn-Auth` header, or — since a
   browser cannot set arbitrary headers on a WebSocket, only offer
   subprotocols — as the first `Sec-WebSocket-Protocol` token (the server
   echoes the one it accepted);
2. the root handler verifies, before any upgrade: the timestamp is fresh
   (±30 s), the signature matches the request (method + path + host +
   timestamp), and the key is one the relay already knows for the room and is
   not a paired browser device;
3. **valid** → `websocket.Accept()` (the `101`), then dial the local SSH
   service and copy bytes — this also saves the post-upgrade round trip;
4. **missing or invalid** → the handler treats the request as an ordinary
   `GET /`: it serves the landing page, `200 OK`, and **never starts the SSH
   service**. No `101`, no challenge, no SSH bytes.

The signature covers method, path, host and timestamp, and only a fresh
timestamp is accepted, so a captured header is not reusable; the header travels
inside TLS. No shared secret is introduced — the signature reuses the room's
SSH key.

**Why a signature and not just the public key.** A public key is an
*identifier*, not a *credential*: it is not secret, so anyone holding it could
present it, and it would be reusable indefinitely. The signature proves
possession of the matching private key; the ±30 s window bounds reuse. It costs
one ed25519 signature.

**Gate constraint.** The check accepts only keys already authorized in the
room, so the `:443` entry point cannot *create* a brand-new room: the first key
of a new room (or any not-yet-authorized key) must still arrive over raw SSH
`:22`. Once a room exists and a key is authorized, that key can use `:443`.
Paired browser device keys are refused here exactly as at the SSH front door:
the credential carries the room's SSH key, and only the room's SSH keys (admin
and node) are accepted.

---

## 3. Phases

1. **Server** — root handler: verify the upgrade auth header first; valid →
   `Accept` → dial the local SSH service and copy bytes; otherwise serve the
   landing page. Never starts SSH for an unauthenticated request.
2. **Config** — expose the endpoint alongside the existing console routes; no
   container config, port, or certificate change.
3. **Consistency** — a request without a valid header is handled as an ordinary
   `GET /` (landing page, `200`), never a partial upgrade. No rate limit and no
   separate log line on a rejected upgrade (see Decisions).

## 4. Decisions

- **One endpoint (`wss://tunn.sh`)** — served on the console's root; the
  upgrade authentication is the boundary.
- **Authenticate before `Accept()`** — the upgrade is committed once the `101`
  is sent, so the decision to start SSH is made before the response; an
  unauthenticated request gets the landing page and never starts SSH.
- **Transport auth = a signed credential** (`<pubkey>.<ts>.<signature>`,
  unpadded base64url; `X-Tunn-Auth` or the first `Sec-WebSocket-Protocol`) —
  reuses the room's SSH key, so **no shared secret** to distribute or rotate. A
  public key is an identifier, so the signature is what proves possession.
- **Ride the existing HTTPS listener** — no new port, no new certificate, no
  container-config change.
- **The check accepts only already-authorized keys** — new-room creation stays
  on raw SSH `:22`.
- **No rate limit, and no separate log line, on a rejected upgrade.** A request
  without a valid signature is handled as an ordinary `GET /`: the landing page,
  `200`. That is indistinguishable from the root traffic this endpoint already
  serves to the world, so counting or throttling it would throttle the console
  and the landing page for everyone instead of an attacker, and logging every
  rejection would let an unauthenticated caller flood our logs. The boundary is
  the signature check *before* `Accept()` — an unauthenticated request never
  starts SSH. Revisit only if we see attempted abuse.
