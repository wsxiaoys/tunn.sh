# tunn.sh/app

Static showcase and `/pair` fallback page for the tunn.sh iOS & Android app,
packaged as a Cloudflare Worker (Workers Static Assets).

## Local preview

Quick preview with zero install:

```sh
python3 -m http.server 8787 --directory web/app/public
```

Then open:
- `http://127.0.0.1:8787/app/` — App showcase page
- `http://127.0.0.1:8787/app/#t=demo-secret` — Preview the `/pair` banner state

Or with Wrangler (mirrors production routing for `/app` and `/pair`):

```sh
cd web/app
npm install
npm run dev
```

Then open `http://127.0.0.1:8787/app` or `http://127.0.0.1:8787/pair#t=demo-secret`.

## Replacing placeholder screenshots

Drop compressed WebP screenshots into `public/app/assets/` (e.g. `screen-terminal.webp`,
`screen-network.webp`, `screen-room.webp`) and replace the `.mock-screen` blocks in
`public/app/index.html` with `<img>` tags.
