#!/bin/sh
# generator.sh — the generator machine's half of the measured capacity table
# (docs/loadtest.md). It runs the local harness (e2e/loadtest) in its remote
# shape: the room lives in the scratch Redis, the edge is an address rather
# than a child process, and the edge's /proc is sampled on the edge's own
# machine (scripts/loadtest-fly/sampler.sh).
#
# Environment (set by .prod/fly.load-gen.toml, the Redis URL as a secret):
#
#   TUNN_REDIS_URL  the SCRATCH Redis (never tunn.sh's)
#   TUNN_EDGE       the edge to drive, HOST:PORT
#   TUNN_NODES      node tunnels to hold            (default 4)
#   TUNN_STEPS      session counts, one window each (default 1,2,4,8,16)
#   TUNN_PACKET     application frame size          (default 4096)
#   TUNN_WARMUP     settle time per step            (default 10s)
#   TUNN_DURATION   measured window per step        (default 30s)
#   TUNN_STATE      where results are kept          (default /run/load)
#   TUNN_SKIP_RAMP  set to skip the boot-time ramp
#
# A ramp on boot, then idle: `fly machine exec <id> generator.sh ramp` runs
# another one (each ramp generates fresh keys and a fresh room).
set -eu

: "${TUNN_REDIS_URL:?the scratch Redis URL (fly redis create ...)}"
: "${TUNN_EDGE:?the edge to drive, HOST:PORT}"

nodes="${TUNN_NODES:-4}"
steps="${TUNN_STEPS:-1,2,4,8,16}"
packet="${TUNN_PACKET:-4096}"
warmup="${TUNN_WARMUP:-10s}"
duration="${TUNN_DURATION:-30s}"
state="${TUNN_STATE:-/run/load}"

mkdir -p "$state"
# So a `fly machine exec` ramp has the configuration too, even if the exec
# does not inherit the machine's environment.
umask 077
{
	printf 'TUNN_REDIS_URL=%s\n' "'$TUNN_REDIS_URL'"
	printf 'TUNN_EDGE=%s\n' "'$TUNN_EDGE'"
} >"$state/env"

ramp() {
	# shellcheck source=/dev/null
	[ -n "${TUNN_EDGE:-}" ] || . "$state/env"

	echo "generator: edge=$TUNN_EDGE nodes=$nodes steps=$steps packet=$packet warmup=$warmup duration=$duration"
	loadtest \
		--bin /usr/local/bin \
		--redis "$TUNN_REDIS_URL" \
		--server "$TUNN_EDGE" \
		--nodes "$nodes" \
		--steps "$steps" \
		--packet "$packet" \
		--warmup "$warmup" \
		--duration "$duration" \
		--cpu-target 1000 \
		--dir "$state" --keep --quiet \
		--json "$state/result.json" 2>&1 | tee "$state/run.log"
	echo "generator: ramp done; $state/result.json"
}

case "${1:-boot}" in
ramp)
	ramp
	;;
boot)
	[ -n "${TUNN_SKIP_RAMP:-}" ] || ramp
	# Idle forever: the machine must not stop mid-run, and another ramp is one
	# `fly machine exec <id> generator.sh ramp` away.
	while :; do sleep 3600; done
	;;
*)
	echo "usage: generator.sh [ramp|boot]" >&2
	exit 2
	;;
esac
