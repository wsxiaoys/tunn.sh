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
#   TUNN_REDIS_URL keep the rooms in this Redis instead (redis[s]://…); when
#                 set, TUNN_ROOMS is ignored
#   TUNN_KEY      SSH host private key file (default /data/host_ed25519)
#   TUNN_HOST_KEY SSH host private key as inline OpenSSH/PEM text; when set,
#                 no key file and no volume is needed (TUNN_KEY is ignored)
#   TUNN_CLIENTS  directory of tunn-<os>-<arch> clients (default: image path)
#
# relay.tunn.sh (browsers, PLAN-M4):
#   TUNN_WEB_ADDR       relay HTTP listen address (default :8080; empty = off)
#   TUNN_APP_URL        the web app pairing links point to (default https://app.tunn.sh)
#   TUNN_RELAY_URL      how the web app reaches the relay (default wss://relay.tunn.sh)
#   TUNN_WEB_ORIGIN     comma-separated allowed page origins (default: TUNN_APP_URL's)
#   TUNN_WEB_IP_HEADER  client IP header set by the proxy (Fly: Fly-Client-IP)
#
# `--public` is the one flag that cannot be guessed: it is printed in every
# `ssh -J` command and baked into the bootstrapper that nodes pipe to `sh`.
set -eu

if [ -z "${TUNN_PUBLIC:-}" ]; then
	echo "tunn.sh: TUNN_PUBLIC is unset; assuming tunn.sh:22" >&2
	TUNN_PUBLIC=tunn.sh
fi

# The rooms live on the volume, and the host key too unless TUNN_HOST_KEY
# passes it inline. Booting without the volume is silent data loss, so say so
# loudly instead of failing later.
if command -v mountpoint >/dev/null 2>&1 && ! mountpoint -q /data; then
	echo "tunn.sh: WARNING: /data is not a mount point; ${TUNN_ROOMS:-/data/rooms} will not survive a redeploy" >&2
fi

set -- --web-addr "${TUNN_WEB_ADDR-:8080}" "$@"
[ -n "${TUNN_APP_URL:-}" ] && set -- --app-url "$TUNN_APP_URL" "$@"
[ -n "${TUNN_RELAY_URL:-}" ] && set -- --relay-url "$TUNN_RELAY_URL" "$@"
[ -n "${TUNN_WEB_ORIGIN:-}" ] && set -- --web-origin "$TUNN_WEB_ORIGIN" "$@"
[ -n "${TUNN_WEB_IP_HEADER:-}" ] && set -- --web-ip-header "$TUNN_WEB_IP_HEADER" "$@"

# An inline host key needs no file: the server reads TUNN_HOST_KEY itself, so
# --key (which would be a second, conflicting source) must not be passed.
# Likewise the server reads TUNN_REDIS_URL itself (its password stays out of
# argv), and --rooms must not be passed alongside it.
[ -z "${TUNN_HOST_KEY:-}" ] && set -- --key "${TUNN_KEY:-/data/host_ed25519}" "$@"
[ -z "${TUNN_REDIS_URL:-}" ] && set -- --rooms "${TUNN_ROOMS:-/data/rooms}" "$@"

exec /usr/local/bin/tunn.sh \
	--addr "${TUNN_ADDR:-:2222}" \
	--clients "${TUNN_CLIENTS:-/usr/local/share/tunn/clients}" \
	--public "$TUNN_PUBLIC" \
	"$@"
