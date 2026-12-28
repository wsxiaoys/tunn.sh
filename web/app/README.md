# tunn.sh app

Static showcase and pairing fallback page for the tunn.sh iOS & Android app,
served on `app.tunn.sh` as a Cloudflare Worker (Workers Static Assets).

## Local preview

Quick preview with zero install:

```sh
python3 -m http.server 8787 --directory web/app/public
```

Then open:
- `http://127.0.0.1:8787/` — App showcase page
- `http://127.0.0.1:8787/#t=demo-secret` — Preview the pairing banner state

Or with Wrangler (mirrors production routing for `app.tunn.sh`):

```sh
cd web/app
npm install
npm run dev
```

Then open `http://127.0.0.1:8787/` or `http://127.0.0.1:8787/#t=demo-secret`.

## Mobile feedback relay (`POST /feedback`)

The Worker relays in-app mobile feedback submissions (message, optional contact,
redacted diagnostics metadata, and optional screenshot) to a Discord channel via
an incoming webhook. When diagnostics are present, the full Timeline is attached
as `diagnostics.txt` next to `debug.log` and the embed shows a truncated preview.
Configure the webhook URL as a Wrangler secret before deploying:

```sh
cd web/app
npx wrangler secret put DISCORD_WEBHOOK_URL
```

If `DISCORD_WEBHOOK_URL` is not set, `POST /feedback` returns `503`.

## Universal Links & App Links (`/.well-known/*`)

The Worker generates the iOS and Android association files from Wrangler secrets:

- `TUNN_ASC_TEAM_ID` — feeds `/.well-known/apple-app-site-association`
- `TUNN_ANDROID_CERT_SHA256` — feeds `/.well-known/assetlinks.json` (comma-separated SHA-256 certificate fingerprints)

```sh
cd web/app
npx wrangler secret put TUNN_ASC_TEAM_ID
npx wrangler secret put TUNN_ANDROID_CERT_SHA256
```

A path whose secret is unset answers `404`.

## Tests

Run the Worker unit tests with Node 22+:

```sh
cd web/app && npm test
```

## Deployment

Production deployments to `app.tunn.sh` run through the manual-only GitHub
Actions workflow [`.github/workflows/worker.yml`](../../.github/workflows/worker.yml)
(`workflow_dispatch`):

```sh
gh workflow run worker.yml --ref master
```

The workflow serializes concurrent dispatches, verifies the target commit has
already been proved by CI via `scripts/require-proven-commit.sh` (a green
`release.yml` run on `master`, or a green `build.yml`/`release.yml` run on
other refs), runs `npm ci`, `npm run typecheck`, and `npm test` in `web/app`,
and deploys with `npx wrangler deploy`.

Configure the following GitHub Actions secrets in the repository before
dispatching:

- `CLOUDFLARE_API_TOKEN` (required) — Cloudflare API token with Workers
  deployment permissions. The workflow fails loudly if unset.
- `CLOUDFLARE_ACCOUNT_ID` (optional) — Cloudflare account ID, required when the
  API token has access to more than one account.
