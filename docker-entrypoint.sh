#!/bin/sh
# tunn.sh container entrypoint.
#
# Everything the server needs to know about its deployment is an environment
# variable, so the same image runs on Fly, Railway or a plain VPS with no
# rebuild:
#
#   TUNN_PUBLIC   host[:port] clients use to reach this server (default tunn.sh)
#   TUNN_ADDR     listen address (default :2222)
#   TUNN_ROOMS    directory of room-<id>.json files (default /data/rooms)
#   TUNN_KEY      SSH host private key (default /data/host_ed25519)
#   TUNN_CLIENTS  directory of tunn-<os>-<arch> clients (default: image path)
#
# `--public` is the one flag that cannot be guessed: it is printed in every
# `ssh -J` command and baked into the bootstrapper that nodes pipe to `sh`.
set -eu

if [ -z "${TUNN_PUBLIC:-}" ]; then
	echo "tunn.sh: TUNN_PUBLIC is unset; assuming tunn.sh:22" >&2
	TUNN_PUBLIC=tunn.sh
fi

# The host key and the rooms live on the volume. Booting without it is silent
# data loss, so say so loudly instead of failing later.
if command -v mountpoint >/dev/null 2>&1 && ! mountpoint -q /data; then
	echo "tunn.sh: WARNING: /data is not a mount point; the host key and rooms will not survive a redeploy" >&2
fi

exec /usr/local/bin/tunn.sh \
	--addr "${TUNN_ADDR:-:2222}" \
	--rooms "${TUNN_ROOMS:-/data/rooms}" \
	--key "${TUNN_KEY:-/data/host_ed25519}" \
	--clients "${TUNN_CLIENTS:-/usr/local/share/tunn/clients}" \
	--public "$TUNN_PUBLIC" \
	"$@"
