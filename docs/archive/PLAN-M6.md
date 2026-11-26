# PLAN — tunn.sh (M6, archived)

> **Archived.** M6 shipped: the static landing page at tunn.sh and the
> `web/app` + `web/site` split. Kept for history. There is no active milestone
> plan right now; [`../M-edge-network.md`](../M-edge-network.md) is a draft,
> unscheduled roadmap.

No backward compatibility (as in M2–M5): this is a new surface plus a clean
build-layout move, not a migration.

**M6 in one line:** a small static landing page at `https://tunn.sh` that says
what tunn.sh is and gives the one command to start — styled as a felt shell
session — while `web/` splits into `web/app/` (the Vite app) and `web/site/`
(the page).

```
  https://tunn.sh                 https://app.tunn.sh
  ────────────────                ────────────────────
  landing, static                 the app, Vite/React
  web/site/                       web/app/
  served by the relay             Cloudflare Pages
  (Go image, Fly edge TLS)        (tunn-app → app.tunn.sh)
```

---

## 1. Why

Anyone who hears the name types `tunn.sh` and finds nothing. The apex carries
only raw SSH/22 today (DEPLOY §5, *"No CNAME, no certificate"*), and the web
app is `app.tunn.sh` — a tool that already assumes you know tunn.sh and holds a
device key. There is no front door that says what this is and how to try it in
one line.

The page is that door: one command to try it, and nothing else. It is not a
product site — tunn.sh is a no-account, self-hostable SSH fabric, and the page
should read like the thing itself.

---

## 2. Scope

| In M6 | Not in M6 (→ [`BACKLOG.md`](../BACKLOG.md)) |
| --- | --- |
| A static page at `https://tunn.sh`, one short shell session | A marketing site, feature tour or pricing page |
| `web/app/` for the current Vite app, `web/site/` for the page | Any change to the app itself |
| `fly certs add tunn.sh` + a `Host: tunn.sh` route in the relay | Moving SSH off the apex, or proxying the apex via Cloudflare |
| The `web/` move (Makefile, CI, DEPLOY) | New web routes beyond `GET /{$}` |

---

## 3. The page

Direction (2026-11-26): the [keypub.sh](https://keypub.sh/) look — a felt shell
session under a plain `tunn.sh` title, each block a `$ command` with muted
output. No large ASCII/figlet wordmark; the title is small and plain.

**Content (draft):**

```
tunn.sh — end-to-end encrypted SSH to your machines, wherever they are.

$ ssh tunn.sh                              # the room TUI
$ ssh tunn.sh connect | sh                 # enroll this machine
$ ssh -J tunn.sh <node>                    # reach a node from anywhere
$ ssh -L 3000:127.0.0.1:3000 -J tunn.sh <node>   # a local app on the node

# no account, no signup — your SSH key is the identity
```

That is the whole page. **No external links** — no `app.tunn.sh` URL and no
repo/source link (the project is not open-sourced yet); the commands are the
whole invitation.

**Constraints:**

- Monospace, terminal palette, one column, a plain title; no ASCII logo, cards,
  hero image, or marketing sections. This is the same design bar as the app
  (tasteful, uncluttered, plain text over chrome); a border is fine only as
  part of the terminal-frame metaphor.
- Plain HTML + one inline stylesheet, **no JS** beyond optional
  copy-to-clipboard on a command. No third-party requests, no analytics.
- Light/dark via `prefers-color-scheme` like the app, and a CSP as strict.
- Budget the whole page to about a screen and a half: a short session, not a
  command reference.

---

## 4. Hosting — do not break SSH

The apex `A`/`AAAA` already point at the Fly app's dedicated IPs (verified:
`fly ips list` → `149.248.193.152`), and that is what routes port 22; the
records are deliberately **DNS only**, because Cloudflare's proxy cannot carry
port 22. A Cloudflare Pages project on the apex would have to be orange-clouded
and would cut SSH off. So the page is served by the relay already running on
the same app:

1. `fly certs add tunn.sh` — Fly terminates TLS at the edge exactly as for
   `relay.tunn.sh` (currently the only cert), with **no DNS change**;
2. in `internal/web`, answer `GET /{$}` for `Host: tunn.sh` with the page,
   alongside the existing `relay.tunn.sh` health/WebSocket routes.

---

## 5. Layout: `web/` → `web/app` + `web/site`

`web/` becomes a parent with two children:

- `web/app/` — the current Vite/React app, moved as-is; still deploys to
  Cloudflare Pages (`tunn-app` → `app.tunn.sh`);
- `web/site/` — the landing page, embedded in the Go image and served by the
  relay.

Because `go:embed` cannot leave its own package directory, `web/site/` carries
a tiny `embed.go` (`//go:embed index.html` → `site.HTML`) that `internal/web`
imports. Keeping the page a Go-embedded asset, separate from the Vite build,
is what lets it render with JS off and ship with the relay.

The move itself is mechanical but touches the `make web-*` targets,
`.github/workflows/build.yml` (`working-directory`, cache path, `web-dist`
artifact) and the `docs/DEPLOY.md` wrangler command — do it as its own commit
before adding `web/site/`.

---

## 6. Phases

### M6.1 — Split `web/`
- [ ] `git mv web web/app`; update `make web`, `web-dev`, `web-build`,
      `web-test`, `.github/workflows/build.yml` paths and `docs/DEPLOY.md`.
- [ ] Confirm the app still builds, tests and deploys from `web/app`.

### M6.2 — The page
- [ ] `web/site/index.html` (+ `embed.go`, `//go:embed`), plain HTML/CSS,
      light/dark, no JS.
- [ ] `internal/web`: serve it for `GET /{$}` on `Host: tunn.sh`; keep
      `relay.tunn.sh` behavior unchanged; test both hosts.

### M6.3 — Serve at the apex
- [ ] `fly certs add tunn.sh`; deploy the relay; verify `https://tunn.sh`
      serves the page and `https://relay.tunn.sh/healthz` still works.
- [ ] Verify `ssh tunn.sh` (port 22) is unaffected.

---

## 7. Open questions

1. **Fallback.** Serve the page only for `Host: tunn.sh`, or also as the
   relay's `GET /` fallback so there is one copy? (Leaning only `Host:
   tunn.sh`, so the relay stays an internal endpoint.)
2. **Wordmark.** Exact title treatment — plain `tunn.sh` text, or a small
   single-line banner? (Committed: not a large ASCII/figlet logo.)

---

## 8. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M6-D1 | The page is a [keypub.sh](https://keypub.sh/)-style **felt shell session** under a plain title; no ASCII/figlet logo. | The command *is* the product; a big logo is noise the user explicitly does not want. |
| M6-D2 | **No external links** on the page — no `app.tunn.sh`, no repo. | tunn.sh is not open-sourced yet, and the commands are the whole invitation. |
| M6-D3 | The apex is served by the **Fly relay** with a `tunn.sh` cert, not Cloudflare Pages. | The apex records are DNS-only to carry SSH/22; Pages would force a proxy and break SSH. |
| M6-D4 | `web/` splits into **`web/app/` + `web/site/`**; the page is a Go-embedded static asset. | The page must render with JS off and deploy with the relay, not the Vite app. |
