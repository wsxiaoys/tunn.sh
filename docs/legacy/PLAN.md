# PLAN — tunn.sh

Status: draft · Last updated: 2026-11-23

Companion to [`PRD.md`](./PRD.md). This file tracks architecture, phases, and
acceptance criteria. Docs-only for now; no code lives in this repo yet.

## 1. Target architecture

```
client: stock ssh
  ssh -D 1080 user@tunn.sh        (native, no custom client)
                                 │
                            ┌────▼──────────────────────────────┐
                            │  tunn.sh (one Go binary)          │
                            │  wish.NewServer(...)              │
                            │   ├─ auth: publickey (allowlist)  │
                            │   ├─ middlewares: (TUI later)     │
                            │   └─ ChannelHandlers:             │
                            │        "direct-tcpip" → proxy      │
                            │          dial dest                │
                            │          wrap Conn{ReadLim=down,  │
                            │                    WriteLim=up}   │
                            └────┬──────────────────────────────┘
                                 │
                            ┌────▼───────────────┐
                            │ per-key registry   │
                            │  conns: 0..N       │
                            │  down: bucket      │
                            │  up:   bucket      │
                            └────────────────────┘
```

Stack: Go · `charmbracelet/wish` → `gliderlabs/ssh` → `golang.org/x/crypto/ssh`
· `golang.org/x/time/rate`.

## 2. Phases

### P0 — Docs (this)
- [x] `docs/PRD.md`
- [x] `docs/PLAN.md`

### P1 — Minimal proxy (TCP, single shared bucket, max-conns)
Goal: `ssh -D` works through the proxy with a per-key cap and a 1-connection limit.

- [x] Go module + `cmd/tunn.sh` entrypoint.
- [x] Host key: load or generate (`ed25519`).
- [x] Public-key auth against an `authorized_keys` allowlist.
- [x] Only `direct-tcpip` is served; other channels rejected (the `session` channel is added in P4).
- [x] Dial destination; bidirectional copy with half-close handling.
- [x] Per-key **shared** `rate.Limiter`, applied to both directions (superseded by P2).
- [x] Per-key concurrent-connection counter (default max 1).
- [x] Flags: `-addr -host-key -allowed-keys -speed -max-conns`.

Acceptance (see `e2e/e2e_test.go`):
- 1 MiB fetched over `ssh -D` matches the configured byte rate within ~10%.
- A second concurrent login with the same key is refused.
- Two SOCKS channels from one session do **not** exceed the shared cap.

### P2 — Per-direction caps
- [x] Replace the single bucket with `{down, up}`.
- [x] `io.Copy(chan, dest)` throttled by `down`; `io.Copy(dest, chan)` by `up`.
- [x] Flags: `-down`, `-up` (defaults `64KB/s` down, `16KB/s` up).

Acceptance:
- Download saturates while upload remains at its own rate.
- Each direction measured independently matches its configured cap.

### P3 — Move onto Wish/gliderlabs
Goal: adopt the framework so a TUI can be added with no transport changes.

- [x] Replace the hand-rolled `x/crypto/ssh` server with `wish.NewServer(...)`.
- [x] Auth via `wish.WithPublicKeyAuth`.
- [x] Register the proxy as `srv.ChannelHandlers["direct-tcpip"]`.
- [x] Confirm all P1/P2 acceptance still passes.

### P4 — Terminal app (Bubble Tea)
- [x] `session` channel served by a `bubbletea.Middleware` model.
- [x] Show current limit and live state from the shared in-memory registry.
- [x] Keep proxy behavior identical for `ssh -D`.

### P5+ — Deliberately deferred
- Metering / daily quota / reset job
- Stripe subscriptions (metered-usage model gated on the quota decision)
- Usage → billing pipeline with idempotency

## 3. Decision log

| # | Decision | Rationale |
| --- | --- | --- |
| D1 | Native client only (`ssh -D`), no custom client | Zero install friction; SSH is everywhere. |
| D2 | Rate limiting only; no metering/billing in v1 | Removes counter store, Stripe, and quota logic. |
| D3 | Plan A: shared bucket per key | Channels must not multiply the cap. |
| D4 | Per-direction buckets | Independent down/up; no cross-direction starvation. |
| D5 | Max 1 authenticated conn per key | One active device per key. |
| D6 | No UDP | SSH cannot carry UDP natively; dropped by design. |
| D7 | Wish/gliderlabs base + channel handler for proxy | Enables future TUI without transport changes. |
| D8 | No database; in-memory state only | v1 has nothing that must persist. |

## 4. Risks / notes

- **Identity = key** means one person can mint many keys; "one per user" is
  really "one per key." There is no per-human identity in v1; revisit only if
  this becomes an abuse problem.
- **Bandwidth cap ≠ consumption cap.** A user can stream at the cap forever.
  Connection-rate limiting may be needed for abuse.
- **Shared-key devices** become mutually exclusive (the 2nd session is refused).
- **Open proxy** if run without an allowlist — dev only.
- **Legal/ToS**: running a public proxy has jurisdictional implications.
