# tunn.sh server image.
#
# Build after `make dist` (CI downloads the `tunn-binaries` artifact into
# dist/ first):
#   make dist
#   docker build -t tunn.sh .
#
# The image runs the linux/amd64 server and carries the tunn clients for
# linux/amd64, linux/arm64 and darwin/arm64, because the server hands them
# out to nodes over SSH.
FROM --platform=linux/amd64 alpine:3.22

RUN apk add --no-cache ca-certificates && \
    mkdir -p /usr/local/share/tunn/clients /data/rooms

COPY dist/tunn.sh-linux-amd64 /usr/local/bin/tunn.sh
COPY dist/tunn-linux-amd64 dist/tunn-linux-arm64 dist/tunn-darwin-arm64 /usr/local/share/tunn/clients/
COPY dist/SHA256SUMS /usr/local/share/tunn/clients/SHA256SUMS

RUN chmod 0755 /usr/local/bin/tunn.sh && \
    chmod 0644 /usr/local/share/tunn/clients/*

VOLUME ["/data"]
EXPOSE 2222

ENTRYPOINT ["/usr/local/bin/tunn.sh"]
# --public is the host[:port] clients use to reach this server. Override the
# whole CMD (Docker replaces it, not appends) for Railway/Fly/VPS, keeping the
# other flags and changing --public to the public host and port.
CMD ["--addr", ":2222", "--rooms", "/data/rooms", "--key", "/data/host_ed25519", "--clients", "/usr/local/share/tunn/clients", "--public", "tunn.sh"]
