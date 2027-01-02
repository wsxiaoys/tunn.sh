# tunn.sh server image — package-only.
#
# It ships the release binaries `make dist` produced; no compiler runs at image
# build time, so `make dist` is a hard prerequisite (a missing file fails the
# build at COPY):
#   make dist
#   docker build -t tunn.sh .
#
# The image runs the linux/amd64 server and ships only manifest.json for the
# five tunn clients (linux/amd64, linux/arm64, darwin/arm64, windows/amd64,
# windows/arm64). The client binaries themselves are distributed via GitHub
# Releases (--dl-base-url / TUNN_DL_BASE_URL), while manifest.json powers
# client version checks and installer checksum verification.
FROM --platform=linux/amd64 alpine:3.22

# OCI labels, so an image names its source however it was built. CI's
# docker/metadata-action passes --label flags that override every one of these;
# a plain `docker build` has no metadata-action, so it passes
# `--build-arg GIT_SHA=$(git rev-parse HEAD)` (and optionally VERSION) instead.
ARG GIT_SHA=""
ARG VERSION=""
LABEL org.opencontainers.image.revision=$GIT_SHA \
      org.opencontainers.image.version=$VERSION \
      org.opencontainers.image.source="https://github.com/wsxiaoys/tunn.sh" \
      org.opencontainers.image.url="https://github.com/wsxiaoys/tunn.sh" \
      org.opencontainers.image.title="tunn.sh" \
      org.opencontainers.image.description="One agent that thinks, many boxes that execute — E2EE SSH mesh" \
      org.opencontainers.image.licenses="Apache-2.0"

RUN apk add --no-cache ca-certificates && \
    adduser -D -H -s /sbin/nologin tunn && \
    mkdir -p /usr/local/share/tunn/clients /data/rooms && \
    chown -R tunn:tunn /data

# The static server binary from `make dist` and the PQ-signed manifest.json
# produced after `scripts/sign-clients.sh` signs the darwin client. Client
# binaries are served from GitHub Releases rather than bundled in the image.
COPY dist/tunn.sh-linux-amd64 /usr/local/bin/tunn.sh
COPY dist/manifest.json /usr/local/share/tunn/clients/manifest.json
COPY dist/manifest-ext.json /usr/local/share/tunn/clients/manifest-ext.json
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

RUN chmod 0755 /usr/local/bin/tunn.sh /usr/local/bin/docker-entrypoint.sh && \
    chmod 0644 /usr/local/share/tunn/clients/*

VOLUME ["/data"]
EXPOSE 2222 8080 7443 3478/udp

# Run unprivileged; /data is owned by tunn:tunn so fresh volumes inherit it.
# Pre-existing bind mounts used for local disk state (when TUNN_REDIS_URL or
# TUNN_HOST_KEY is unset) must be writable by tunn (or override --user).
USER tunn

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

# --public is the host[:port] clients use to reach this server, so it cannot be
# baked into the image: the entrypoint reads TUNN_PUBLIC (plus TUNN_ADDR,
# TUNN_ROOMS, TUNN_HOST_KEY, TUNN_CLIENTS) and execs the server, keeping PID 1
# and therefore SIGTERM handling intact.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
