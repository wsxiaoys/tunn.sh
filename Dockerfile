# tunn.sh server image.
#
# Self-contained: it builds the server and the clients it hands out from
# source, so no prebuilt dist/ is required.
#   docker build -t tunn.sh .
#
# The image runs the linux/amd64 server and carries the tunn clients for
# linux/amd64, linux/arm64 and darwin/arm64, because the server hands them
# out to nodes over SSH.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# The same six static binaries `make dist` produces: the server for
# linux/amd64, and the client for linux/amd64, linux/arm64 and darwin/arm64.
RUN set -eux; \
    build() { GOOS="$1" GOARCH="$2" CGO_ENABLED=0 \
        go build -trimpath -ldflags '-s -w' -o "/out/$3-$1-$2" "./cmd/$3"; }; \
    build linux amd64 tunn.sh; \
    build linux arm64 tunn.sh; \
    build darwin arm64 tunn.sh; \
    build linux amd64 tunn; \
    build linux arm64 tunn; \
    build darwin arm64 tunn; \
    cd /out; \
    sha256sum tunn.sh-linux-amd64 tunn.sh-linux-arm64 tunn.sh-darwin-arm64 \
              tunn-linux-amd64 tunn-linux-arm64 tunn-darwin-arm64 > SHA256SUMS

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
      org.opencontainers.image.licenses=""

RUN apk add --no-cache ca-certificates && \
    mkdir -p /usr/local/share/tunn/clients /data/rooms

COPY --from=build /out/tunn.sh-linux-amd64 /usr/local/bin/tunn.sh
COPY --from=build /out/tunn-linux-amd64 /out/tunn-linux-arm64 /out/tunn-darwin-arm64 /usr/local/share/tunn/clients/
COPY --from=build /out/SHA256SUMS /usr/local/share/tunn/clients/SHA256SUMS
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

RUN chmod 0755 /usr/local/bin/tunn.sh /usr/local/bin/docker-entrypoint.sh && \
    chmod 0644 /usr/local/share/tunn/clients/*

VOLUME ["/data"]
EXPOSE 2222 8080

# --public is the host[:port] clients use to reach this server, so it cannot be
# baked into the image: the entrypoint reads TUNN_PUBLIC (plus TUNN_ADDR,
# TUNN_ROOMS, TUNN_KEY, TUNN_CLIENTS) and execs the server, keeping PID 1 and
# therefore SIGTERM handling intact.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
