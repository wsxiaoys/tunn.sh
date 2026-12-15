# PLAN: Migrate Client Binary Distribution to GitHub Releases

- **Status:** In progress
- **One-liner:** Serve all `tunn` client binaries from GitHub Releases (`--dl-base-url` / `TUNN_DL_BASE_URL`, default `https://github.com/wsxiaoys/tunn.sh/releases/download/prod`) and ship only `SHA256SUMS` in the server Docker image.

## Why

Today, the server Docker image embeds all five `tunn` client binaries (`linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`) and serves them directly from edge nodes over both HTTPS (`GET /dl/{os}/{arch}`) and SSH (`ssh tunn.sh download <os>/<arch>`). This bloats the container image and exposes edge bandwidth to large-binary download DDoS traffic.

Moving binary distribution to GitHub Releases eliminates large binary downloads from edge servers and trims the container image to only the `tunn.sh` server binary plus `SHA256SUMS` (still needed for `ClientSum` version checks and installer SHA-256 verification).

## Scope

1. **Client metadata & configuration (`cmd/tunn.sh`, `internal/server`)**
   - Add `server.DefaultDownloadBaseURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod"`.
   - Add `--dl-base-url` flag (env fallback `TUNN_DL_BASE_URL`) on `cmd/tunn.sh` and `DownloadBaseURL` on `server.Config`.
   - Extend `clientSet` / `loadClientSet` to load platform checksums from `SHA256SUMS` even when no `tunn-<os>-<arch>` binaries are present on disk (ignoring `tunn.sh-*` server entries). On-disk binaries take precedence when present (local dev / tests).
   - Validate `DownloadBaseURL` (strict `http`/`https`, non-empty host, no userinfo/query/fragment/control chars). When `DownloadBaseURL` is unset and `clients` has no local binary files (`SHA256SUMS`-only mode), default to `DefaultDownloadBaseURL`.
2. **HTTP download endpoint (`internal/edgehttp`, `internal/server/install.go`)**
   - Add `RedirectURL` to `edgehttp.ClientDownload`.
   - `GET /dl/{os}/{arch}` returns `302 Found` (`Cache-Control: no-store`) to `<dlBaseURL>/<filename>` when configured; falls back to serving the local file in local dev/test when unconfigured; unknown platforms still `404`.
3. **Install & connect scripts (`internal/server/install.go`, `internal/server/bootstrap.go`)**
   - When `dlBaseURL` is configured:
     - `GET /install.sh`, `ssh tunn.sh install`, and `ssh tunn.sh connect` download directly from `<dlBaseURL>/tunn-$os-$arch` via `curl -fsSL` (fallback `wget -qO`) and verify SHA-256.
     - `GET /install.ps1` and `ssh tunn.sh install --ps1` download directly from `<dlBaseURL>/tunn-windows-$arch.exe` via `Invoke-WebRequest -UseBasicParsing` (TLS 1.2) and verify SHA-256.
   - When `dlBaseURL` is empty (local dev/tests): retain local `<baseURL>/dl/...` for HTTP scripts and `ssh download` for SSH scripts.
4. **Auto-update & `cmdDownload` (`internal/proto`, `internal/mesh`, `internal/selfupdate`, `internal/node`, `internal/clientsync`, `internal/server`)**
   - Add `DownloadURL string` (`json:"download_url,omitempty"`) to `proto.Msg` (`TypeWelcome`) and `cmdSync` JSON reply.
   - Add `ClientDownloadURL func(platform string) string` on `mesh.Mesh`, wired from `server.New`.
   - Extend `selfupdate.DownloadConfig` with `URL string` and `HTTPClient *http.Client`. When `URL != ""`, download via Go `net/http` (validating `http`/`https`, blocking `https` → `http` redirect downgrade, capping body at 256 MiB, requiring HTTP 200 OK) before SHA-256 check, `chmod 0755`, `Preflight`, and atomic `Replace`.
   - `internal/node` and `internal/clientsync` prefer HTTPS `DownloadURL` when provided by the server, falling back to `Command` (`ssh download`) only when `DownloadURL == ""` (local dev/tests).
   - `cmdDownload` refuses to stream bytes whenever `s.dlBaseURL != ""`, returning exit 1 with a message pointing to the HTTPS download URL.
5. **Docker & CI (`Dockerfile`, `docker-entrypoint.sh`, `.github/workflows/release.yml`)**
   - Remove the 5 client binary `COPY`s from `Dockerfile`; keep `COPY dist/SHA256SUMS /usr/local/share/tunn/clients/SHA256SUMS`.
   - Wire `TUNN_DL_BASE_URL` in `docker-entrypoint.sh` (default `https://github.com/wsxiaoys/tunn.sh/releases/download/prod`; explicit empty string disables external URL).
   - In `.github/workflows/release.yml`, make `image` depend on `[build, clients]` so GitHub Release assets are published before the container image referencing their `SHA256SUMS`.
   - **Operational ordering:** When promoting a build to production, the 5 client binaries must be uploaded to the `prod` GitHub Release *before* deploying the matching server image so `SHA256SUMS` matches the live release assets.
6. **Tests**
   - Unit tests across `edgehttp`, `server`, `proto`, `mesh`, `selfupdate`, `node`, `clientsync`, `cmd/tunn.sh`, plus `deps_test.go` verification.
   - E2E test exercising `SHA256SUMS`-only `--clients` + `--dl-base-url` (against a local `httptest.Server`) covering `connect | sh`, `GET /dl/{os}/{arch}` 302, `GET /install.sh`, and `cmdDownload` refusal.

## Decisions

- **Clean break on edge SSH downloads:** When `dlBaseURL` is configured (all production deployments), `cmdDownload` refuses to stream bytes rather than proxying GitHub Releases, keeping edge bandwidth strictly off the download path. Existing nodes on older binaries must re-run the installer once to pick up HTTPS self-update.
- **Local dev compatibility without extra setup:** When running locally with on-disk binaries (`make dev`, unit tests, existing SSH e2e tests) and no `--dl-base-url`, local file serving and `ssh download` remain intact.
- **Direct URLs in scripts:** Install/connect scripts embed `<dlBaseURL>/<filename>` directly rather than routing through `/dl/{os}/{arch}` to save a redirect hop on the edge; `/dl/{os}/{arch}` remains a 302 redirect for direct callers and docs.
