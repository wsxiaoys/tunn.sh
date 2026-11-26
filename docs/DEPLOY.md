# Deploying tunn.sh on Fly.io

Reference deployment: **one machine, one volume, anycast on port 22**. Fly
terminates the TCP connection at the nearest edge PoP and carries it over its
backbone to the single machine, so `ssh tunn.sh` works from anywhere without a
machine per region.

That is also the ceiling: `ssh -J` opens a *second* TCP connection, and Fly's
edge load-balances each connection independently. One machine means every
connection lands in the same place, which is exactly what the in-memory mesh
needs. **Do not scale past one machine** until there is a room-aware router
(see [`archive/PLAN-M2.md`](archive/PLAN-M2.md) §8, *Future*).

## 0. Prerequisites

```sh
brew install flyctl
fly auth login

# The image is built by CI; make sure master is green and :latest exists.
gh run list --workflow build.yml --limit 3
```

The GHCR package must be **public**, otherwise Fly cannot pull it:
<https://github.com/users/wsxiaoys/packages/container/tunn.sh/settings> →
*Danger Zone* → *Change visibility* → *Public*.

## 1. Create the app

```sh
fly apps create tunn-sh                        # pick another name if taken
fly platform regions | grep -E 'hkg|nrt|sin'   # pick the closest one
```

Set `app` and `primary_region` in `fly.toml` to match.

## 2. Create the volume — before the first boot

```sh
fly volumes create tunn_data --region nrt --size 1 --app tunn-sh
```

Do this explicitly instead of letting the first deploy do it, so the region and
size are what you chose. `/data` holds `host_ed25519` and `rooms/`; if the
machine ever boots without it, the host key is regenerated (every node then
fails host key verification and must be re-authorized) and `rooms/` starts
empty, so the next `ssh tunn.sh` silently auto-creates a brand-new room.

The entrypoint warns about this on every boot:

```
tunn.sh: WARNING: /data is not a mount point; ...
```

## 3. Deploy

```sh
fly deploy --app tunn-sh
```

`fly.toml` sets `[build] image`, so this pulls `ghcr.io/wsxiaoys/tunn.sh:latest`
rather than building locally. The deploy strategy is `rolling`, which is the
volume-aware default (`canary` and `bluegreen` are rejected for apps with
volumes); with one machine that means stop → start, so expect a few seconds of
downtime and then a health check before `fly deploy` reports success. If a deploy
ever fails with the volume still attached, retry with
`fly deploy --strategy immediate`.

The first deploy also allocates the app's anycast addresses (step 4).

## 4. Anycast addresses

```sh
fly ips list --app tunn-sh
```

Every app with a public service gets a **dedicated anycast IPv6** address for
free, and it serves any port — port 22 included. So a dedicated IPv4 is
**optional**:

| | Free anycast IPv6 | Dedicated IPv4, ~$2/mo |
| --- | --- | --- |
| Serves port 22 | ✅ | ✅ |
| Reaches IPv4-only clients | ❌ | ✅ |
| Routing | per-app address | per-app address |

What does *not* work is the **shared** IPv4 (`fly ips allocate-v4 --shared`,
free): it is shared across apps and routed by domain, which the edge can only do
on ports 80/443, where it reads the Host header / SNI. The docs put it the same
way — *"You can use a shared IPv4 address for TCP ports other than 80 and 443 by
using the TLS handler"* — and the TLS handler terminates TLS, which SSH cannot
use. Fly's own list of reasons to buy a dedicated IPv4 starts with *"your app
uses a non-HTTP protocol that doesn't use TLS."*

Buy it if clients on IPv4-only networks need to reach you (most of them,
including a lot of mobile broadband in China):

```sh
fly ips allocate-v4 --app tunn-sh
```

## 5. Point `tunn.sh` at the app

At your registrar (or wherever the zone lives):

| Type | Name | Value | TTL |
| --- | --- | --- | --- |
| `AAAA` | `@` | the IPv6 from step 4 | 300 |
| `A` | `@` | the dedicated IPv4 from step 4 — **only if you allocated one** | 300 |

No `CNAME`, no certificate: this is raw TCP, not HTTPS. If the zone is on
Cloudflare, the record **must be grey-clouded (DNS only)** — the orange cloud
only proxies HTTP(S) ports and will not carry port 22.

## 6. Verify

```sh
fly status --app tunn-sh
fly logs   --app tunn-sh
# expect: tunn.sh listening on :2222 (public tunn.sh:22)

fly ssh console -C "ls -l /data /data/rooms" --app tunn-sh
# expect: host_ed25519 present, rooms/ present

nc -vz tunn.sh 22
ssh-keyscan -p 22 tunn.sh | head -1   # run again after a redeploy: must be identical
ssh tunn.sh                           # the Wish TUI
```

Then, on a machine you want in the mesh:

```sh
ssh tunn.sh connect --daemon | sh
```

To test before DNS has propagated:

```sh
fly proxy 2222:22 --app tunn-sh
ssh -p 2222 127.0.0.1
```

## 7. Browsers: `relay.tunn.sh` and `app.tunn.sh` (M4)

The relay is the same process on a second Fly service (`fly.toml`: 443 with
the `tls` + `http` handlers → `:8080`, health check `GET /healthz`). Fly
terminates TLS at its edge, which works on the free shared IPv4.

```sh
fly certs add relay.tunn.sh
# DNS: relay.tunn.sh  CNAME  tunn-sh.fly.dev   (or A/AAAA to the app's IPs)
fly certs show relay.tunn.sh        # wait for "Issued"
curl -fsS https://relay.tunn.sh/healthz
```

The page is static (`make web-build` → `web/app/dist`, CI uploads it as the
`web-dist` artifact). Host it on Cloudflare Pages:

```sh
cd web/app && npm ci && npm run build
# once: --force keeps it a classic Pages project (new wranglers delegate to Workers)
npx wrangler pages project create tunn-app --production-branch master --force
npx wrangler pages deploy dist --project-name tunn-app --branch master
# Pages → Custom domains → app.tunn.sh   (CNAME app.tunn.sh → tunn-app.pages.dev)
```

DNS (Cloudflare zone `tunn.sh`, both **DNS only**, not proxied — Fly must
terminate the relay's TLS itself):

| name | type | value |
|---|---|---|
| `relay` | A / AAAA | the app's IPs (`fly ips list`) |
| `app` | CNAME | `tunn-app.pages.dev` (proxied is fine) |

```sh
cf dns records create -z tunn.sh --body '{"type":"A","name":"relay.tunn.sh","content":"<v4>","proxied":false}'
cf dns records create -z tunn.sh --body '{"type":"AAAA","name":"relay.tunn.sh","content":"<v6>","proxied":false}'
cf dns records create -z tunn.sh --body '{"type":"CNAME","name":"app.tunn.sh","content":"tunn-app.pages.dev","proxied":true}'
fly certs check relay.tunn.sh       # → Issued
```

`web/app/public/_headers` sets the CSP (`connect-src wss://relay.tunn.sh`) and
`_redirects` serves `/pair`. The relay only accepts WebSockets whose `Origin`
is `https://app.tunn.sh` (override with `TUNN_WEB_ORIGIN`; the server's
`--app-url` / `--relay-url` defaults already match production).

Verify: `ssh tunn.sh` → `2` → `p`, open the link, approve with `y`, open a
shell from the page.

## 8. Operating it

```sh
fly deploy --app tunn-sh                    # stop → start, same volume
fly logs   --app tunn-sh
fly scale count 1 --app tunn-sh             # never 2: the volume is single-attach
fly volumes list --app tunn-sh
fly volumes snapshots list <volume-id> --app tunn-sh
```

- **Backups.** Fly snapshots volumes daily (5-day retention). For an off-Fly
  copy:
  `fly ssh console -C "tar czf - -C /data host_ed25519 rooms" > tunn-data.tgz`.
  Keep the host key: restoring it is what saves every node from
  re-authorization.
- **Restarts.** `fly machine restart` keeps the volume. `fly apps restart` is
  the same thing for a one-machine app.
- **Restart policy.** Machines default to `on-failure`; if you want the server
  back after a clean exit, `fly machine update <id> --restart-policy always`.
- **Idle sessions.** Nodes keep themselves alive (`ServerAliveInterval=15`).
  For the TUI, add `ServerAliveInterval 30` to `~/.ssh/config` if a long-idle
  session ever drops.

## 9. Cost

Fly's list prices (October 2026). Machine prices are the Ashburn (`iad`) price
times the region multiplier — Tokyo (`nrt`) is **1.308**. Volumes, snapshots
and egress do not take that markup.

| Item | ~Monthly |
| --- | --- |
| `shared-cpu-1x`, 512 MB in `nrt` ($3.69 × 1.308) | $4.83 |
| Volume, 1 GB | $0.15 |
| Volume snapshots (1 GB stored; first 10 GB free) | $0.00 |
| Anycast IPv6 | free |
| Dedicated IPv4 | $2.00 (optional, IPv4 clients only) |
| Egress (APAC, $0.04/GB) | negligible for SSH |
| **Total** | **~$7.00**, or **~$5.00** without the IPv4 |

These are 30-day figures; a 31-day month costs slightly more. Check the org's
plan: the Free plan includes $5 of usage a month, Pay As You Go has no
allowance. A regional reservation block cuts compute by 30% if you commit for a
year, which is not worth it at this size.

## 10. Troubleshooting

| Symptom | Cause |
| --- | --- |
| `fly deploy` fails pulling the image | GHCR package is private |
| `Connection refused` on port 22 | the `A` record points at the **shared** IPv4, which only routes 80/443 |
| Works over IPv6, times out over IPv4 | no dedicated IPv4 allocated, and the client has no IPv6 route |
| `Connection timed out` | DNS is orange-clouded at Cloudflare, or the record points at the wrong IP |
| `Host key verification failed` on every node | `/data` was not mounted on first boot; the key regenerated |
| Nodes connect, then `ssh -J` says offline | more than one machine, or the machine was auto-stopped |
| TUI works, `connect \| sh` prints `ssh -p 2222` | `TUNN_PUBLIC` is unset, so the server fell back to the listen address |
