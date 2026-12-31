#!/bin/sh
# tunn.sh container entrypoint.
#
# Everything the server needs to know about its deployment is an environment
# variable, so the same image runs on any host with no rebuild:
#
#   TUNN_PUBLIC   host[:port] clients use to reach this server (default tunn.sh)
#   TUNN_ADDR     listen address (default :2222)
#   TUNN_SSH_PROXY_PROTOCOL when non-empty, honour the HAProxy PROXY protocol
#                 header on the SSH listener (for deployments behind a proxy
#                 that sends one); unset = off
#   TUNN_ROOMS    directory of room-<id>.json files (default /data/rooms)
#   TUNN_REDIS_URL keep the rooms in this Redis instead (redis[s]://…); when
#                 set, TUNN_ROOMS is ignored
#   TUNN_HOST_KEY SSH host private key as inline OpenSSH/PEM text; when set,
#                 no key file and no volume is needed
#   TUNN_CLIENTS  directory of tunn-<os>-<arch> clients, manifest.json, or SHA256SUMS (default: image path)
#   TUNN_DL_BASE_URL HTTPS base URL for tunn client binary downloads
#                 (default: https://github.com/wsxiaoys/tunn.sh/releases/download/prod;
#                 empty = serve local binaries from TUNN_CLIENTS when present)
#   TUNN_EDGE_ADDR this machine's private inter-edge HOST:PORT, bound and
#                 advertised verbatim, or "auto": the host's single ULA IPv6
#                 address (fc00::/7) on :7443, so one fleet-wide value serves
#                 every machine; never a wildcard, needs TUNN_REDIS_URL;
#                 unset = no listener
#   TUNN_EDGE_REGION this machine's region, shown on the nodes whose tunnel it
#                 holds: a literal ("sin"), or "$VAR" to read it at boot from
#                 the environment variable VAR (one fleet-wide value, each
#                 machine resolving its own); unset = none shown; used with
#                 TUNN_REDIS_URL only
#   TUNN_STUN_ADDR UDP address of the optional STUN server for the direct
#                 (rung 2) path, e.g. "203.0.113.7:3478"; on a host whose
#                 ingress preserves the client source IP and port, bind that
#                 address so the mapping survives; unset = off
#   TUNN_NODE_RATE bytes per second a node's relayed data streams (ssh -J)
#                 may move in aggregate, both directions together,
#                 after its first burst (default 1250000; 0 = no limit)
#   TUNN_METRICS_ADDR HTTP listen address for Prometheus /metrics on a dedicated
#                 internal server, e.g. ":9091" (unset = off)
#   TUNN_EXEC_UPSTREAMS JSON object mapping SSH username to HTTP(S) upstream
#                 origin for exec proxy routing, e.g.
#                 '{"ops":"http://127.0.0.1:8090"}' (unset = off)
#   TUNN_OIDC_ISSUERS JSON object mapping canonical external OIDC issuer URLs
#                 to {"jwks_uri":"...","required_claims":[...],"ttl":"4h"} for
#                 room-scoped workload enrollment (default TTL 4h, max 24h;
#                 unset = off)
#   TUNN_EXPOSE_DOMAIN dedicated public domain for ssh -R web expose, e.g.
#                 "expose.example.com" (unset = off)
#
# tunn.sh (HTTP/WebSocket relay for the mobile app and :443 fallback):
#   TUNN_WEB_ADDR       relay HTTP/WebSocket listen address (default :8080; empty = off)
#   TUNN_APP_URL        the mobile app URL pairing links point to (default https://app.tunn.sh)
#   TUNN_RELAY_URL      how the mobile app reaches the relay (default wss://tunn.sh)
#   TUNN_WEB_ORIGINS    comma-separated allowed page origins (default: TUNN_APP_URL's)
#   TUNN_WEB_IP_HEADER  client IP header set by the proxy (e.g. X-Real-IP)
#
# `--public` is the one flag that cannot be guessed: it is printed in every
# `ssh -J` command and baked into the bootstrapper that nodes pipe to `sh`.
set -eu

if [ -z "${TUNN_PUBLIC:-}" ]; then
	echo "tunn.sh: TUNN_PUBLIC is unset; assuming tunn.sh:22" >&2
	TUNN_PUBLIC=tunn.sh
fi

# The local store (rooms) lives on the volume unless TUNN_REDIS_URL moves the
# rooms to Redis, and the host key too unless TUNN_HOST_KEY passes it inline.
# Booting without the volume while either is still there is silent data loss,
# so say so loudly instead of failing later.
rooms_dir="${TUNN_ROOMS:-/data/rooms}"
store_local=false
key_on_disk=false
[ -z "${TUNN_REDIS_URL:-}" ] && store_local=true
[ -z "${TUNN_HOST_KEY:-}" ] && key_on_disk=true
if { $store_local || $key_on_disk; } &&
	command -v mountpoint >/dev/null 2>&1 && ! mountpoint -q /data; then
	on_disk=""
	$store_local && on_disk="$rooms_dir"
	$key_on_disk && on_disk="${on_disk:+$on_disk and }/data/host_ed25519"
	echo "tunn.sh: WARNING: /data is not a mount point; $on_disk will not survive a redeploy" >&2
fi

# A local store left behind next to TUNN_REDIS_URL is an ambiguous source of
# truth: Redis wins, and the room-*.json files are silently ignored.
if ! $store_local; then
	for f in "$rooms_dir"/room-*.json; do
		if [ -e "$f" ]; then
			echo "tunn.sh: WARNING: rooms are served from Redis but a local store is still present in $rooms_dir (TUNN_REDIS_URL wins); migrate or remove it" >&2
		fi
		break
	done
fi

set -- --web-addr "${TUNN_WEB_ADDR-:8080}" "$@"
[ -n "${TUNN_APP_URL:-}" ] && set -- --app-url "$TUNN_APP_URL" "$@"
[ -n "${TUNN_RELAY_URL:-}" ] && set -- --relay-url "$TUNN_RELAY_URL" "$@"
[ -n "${TUNN_WEB_ORIGINS:-}" ] && set -- --web-origins "$TUNN_WEB_ORIGINS" "$@"
[ -n "${TUNN_WEB_IP_HEADER:-}" ] && set -- --web-ip-header "$TUNN_WEB_IP_HEADER" "$@"
[ -n "${TUNN_SSH_PROXY_PROTOCOL:-}" ] && set -- --ssh-proxy-protocol "$@"
[ -n "${TUNN_EDGE_ADDR:-}" ] && set -- --edge-addr "$TUNN_EDGE_ADDR" "$@"
edge_region="${TUNN_EDGE_REGION:-}"
case "$edge_region" in
'$'*) edge_region="$(printenv "${edge_region#\$}" 2>/dev/null || true)" ;;
esac
[ -n "$edge_region" ] && set -- --edge-region "$edge_region" "$@"
[ -n "${TUNN_STUN_ADDR:-}" ] && set -- --stun-addr "$TUNN_STUN_ADDR" "$@"
[ -n "${TUNN_NODE_RATE:-}" ] && set -- --node-rate "$TUNN_NODE_RATE" "$@"
[ -n "${TUNN_METRICS_ADDR:-}" ] && set -- --metrics-addr "$TUNN_METRICS_ADDR" "$@"
dl_base_url="${TUNN_DL_BASE_URL-https://github.com/wsxiaoys/tunn.sh/releases/download/prod}"
[ -n "$dl_base_url" ] && set -- --dl-base-url "$dl_base_url" "$@"

# An inline host key needs no file: the server reads TUNN_HOST_KEY itself, so
# --key (which would be a second, conflicting source) must not be passed.
# Likewise the server reads TUNN_REDIS_URL itself (its password stays out of
# argv), and --rooms must not be passed alongside it.
[ -z "${TUNN_HOST_KEY:-}" ] && set -- --key /data/host_ed25519 "$@"
[ -z "${TUNN_REDIS_URL:-}" ] && set -- --rooms "${TUNN_ROOMS:-/data/rooms}" "$@"

exec /usr/local/bin/tunn.sh \
	--addr "${TUNN_ADDR:-:2222}" \
	--clients "${TUNN_CLIENTS:-/usr/local/share/tunn/clients}" \
	--public "$TUNN_PUBLIC" \
	"$@"
