#!/bin/sh
# sampler.sh — the edge's half of the capacity measurement (docs/loadtest.md).
#
# The edge's CPU, RSS and syscall counters live in its own /proc, on its own
# machine, so the generator cannot read them: this runs there instead and
# prints one line per sample. Nothing here IS the measurement — it is the
# input to `scripts/loadtest-fly`'s join, which pairs these counters with the
# generator's measured windows.
#
#   sh sampler.sh [pid|auto] [interval_s]
#
# On Fly the edge is not pid 1: the machine's init (/fly/init) is, and the
# server is its child, so the default is to find it by name.
#
# Output, one line per sample, space-separated:
#
#   <cpu_ticks> <rss_kb> <hwm_kb> <syscr> <syscw> <rchar> <wchar>
#
# cpu_ticks is utime+stime (field 14+15 of /proc/<pid>/stat, USER_HZ = 100 on
# every Linux this runs on); the rest are VmRSS/VmHWM and the four byte/syscall
# counters the local harness samples too. No timestamp is printed on purpose:
# the consumer stamps each line when it arrives, so the edge machine needs no
# sub-second clock and the join is anchored on the generator's own windows.
set -u

pid="${1:-auto}"
interval="${2:-1}"

if [ "$pid" = auto ]; then
	pid=$(pgrep -f 'bin/tunn\.sh' 2>/dev/null | head -n 1) || true
	[ -n "$pid" ] || pid=$(pgrep -f 'tunn\.sh' 2>/dev/null | head -n 1) || true
fi
if [ -z "${pid:-}" ] || [ ! -e "/proc/$pid/stat" ]; then
	echo "sampler: no edge process found (looked for a pid, got ${pid:-none})" >&2
	exit 1
fi

# One sample. `set --` on the fields after "comm)" so $12/$13 are utime/stime
# whatever the process is called.
sample() {
	stat=$(cat "/proc/$pid/stat" 2>/dev/null) || return 1
	# shellcheck disable=SC2086 # word splitting is the point
	set -- ${stat##*') '}
	ut=${12}
	st=${13}

	rss=0
	hwm=0
	while read -r key val _; do
		case "$key" in
		VmRSS:) rss="$val" ;;
		VmHWM:) hwm="$val" ;;
		esac
	done <"/proc/$pid/status"

	syscr=0
	syscw=0
	rchar=0
	wchar=0
	while IFS=: read -r key val; do
		val=${val# }
		case "$key" in
		syscr) syscr="$val" ;;
		syscw) syscw="$val" ;;
		rchar) rchar="$val" ;;
		wchar) wchar="$val" ;;
		esac
	done <"/proc/$pid/io"

	echo "$((ut + st)) $rss $hwm $syscr $syscw $rchar $wchar"
}

while :; do
	sample || exit 1
	sleep "$interval"
done
