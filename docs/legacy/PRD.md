# PRD — tunn.sh

Status: draft · Owner: — · Last updated: 2026-11-23

## 1. Summary

`tunn.sh` is an SSH endpoint that gives a user **capped, native-client network
egress**. A user connects with the stock `ssh` client and turns it into a proxy:

- `ssh -D 1080 user@tunn.sh` → SOCKS5 (dynamic forward)

Traffic is shaped by a **per-user bandwidth cap** and a **concurrent-connection
limit**. There is no metering, no quota, no billing, and no account database in
this version — the product is *rate limiting only*.

The server is built on [Wish](https://github.com/charmbracelet/wish) /
gliderlabs-ssh so that a terminal (TUI) experience can be layered on later
without changing the transport or auth.

## 2. Goals

- **Native client.** Work with unmodified `ssh`. No custom client, no
  WebSocket relay, no browser extension.
- **Fair bandwidth.** Cap each user's throughput, independently per direction
  (download / upload).
- **Trivial identity.** A user *is* an SSH public key.
- **Ephemeral.** One Go binary, in-memory state only; restart = clean slate.
- **Extensible.** Session layer is Wish/Bubble Tea-ready for a future TUI.

## 3. Non-goals (this version)

- Metering, traffic quota, daily reset, usage dashboards
- Stripe, subscriptions, billing
- UDP / QUIC (explicitly dropped)
- WebSocket / CDN transport
- Custom client application
- Persistent database, user accounts, email registration

## 4. Identity & access

- **Identity = SSH public-key fingerprint.** The SSH username is not used for
  identity.
- **Authorization** (MVP): an `authorized_keys`-style allowlist file, reloadable.
  An empty path means "accept any key" (open proxy — dev only).
- **Concurrency limit**: at most `N` (default `1`) authenticated SSH
  connections per fingerprint. Note: this counts `ssh` transport connections,
  not forwarded SOCKS channels — one `ssh -D` may carry many proxied
  connections and still count as one.

## 5. Functional requirements

| ID | Requirement |
| --- | --- |
| FR1 | Accept `direct-tcpip` channels from SOCKS5 (`ssh -D`) and proxy them. |
| FR2 | Cap aggregate **download** (server→client) per key. |
| FR3 | Cap aggregate **upload** (client→server) per key. |
| FR4 | Buckets are **shared across all channels** of a key (Plan A), so extra SOCKS connections do not multiply the cap. |
| FR5 | Reject a connection when the per-key concurrent-connection cap is reached. |
| FR6 | Reject channel types other than `direct-tcpip` (until a `session`/TUI exists). |
| FR7 | Configurable: listen addr, host key path, allowlist path, down speed, up speed, max-conns. |

## 6. Non-functional requirements

- One goroutine per connection / channel; no leaks on close (half-close aware).
- No per-packet disk I/O; the only state is in memory.
- Works with OpenSSH clients as-is (`-o` flags not required beyond normal key auth).
- Host key generated on first run if absent.

## 7. Key design decisions

1. **Plan A — shared token bucket per key.** All of a user's streams draw from a
   single limiter, so `N` concurrent SOCKS channels do not yield `N ×` the
   bandwidth. Alternative (per-channel buckets) was rejected because it defeats
   the per-user cap.
2. **Per-direction buckets.** Download and upload are limited independently;
   a large download does not starve upload, and vice versa.
3. **Proxy lives at the channel layer, not middleware.** Wish middlewares are
   session-scoped; rate limiting wraps a raw `net.Conn` in a `direct-tcpip`
   channel, so it must be a channel handler. The two coexist on one server.
4. **Wish/gliderlabs as the base.** `wish.NewServer(...)` returns the underlying
   `*ssh.Server`; we register `ChannelHandlers["direct-tcpip"]` for the proxy
   and keep the middleware stack free for the future TUI.
5. **TCP only.** UDP is dropped by design; SSH has no native UDP.

## 8. Open questions

- Default speed values and whether symmetric (`100/100`) or asymmetric.
- Whether the free/public layer should accept any key or require an allowlist.
- Abuse posture: bandwidth-only caps set *fairness*, not consumption — a user
  can stream at the cap indefinitely. Do we need connection-rate limits later?
- Terms of service / jurisdiction for running a public proxy.
