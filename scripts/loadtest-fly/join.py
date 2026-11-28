#!/usr/bin/env python3
"""join.py — reduce the Fly measurement's two halves into the capacity table.

The generator (e2e/loadtest in its --server/--redis shape, on tunn-load-gen)
owns the measured windows; the edge's CPU, RSS and syscalls are sampled on the
edge's own Machine (sampler.sh, tunn-load). Neither half can produce the table
alone, so this joins them.

    # on the edge's machine, once a second, into a file
    fly ssh console -a tunn-load -C 'sh -s auto 1' < sampler.sh \
      | while IFS= read -r l; do printf '%s %s\\n' "$(date +%s.%N)" "$l"; done > samples.txt

    # the generator, streamed the same way (stamped on arrival), so the step
    # lines below carry this host's clock
    fly ssh console -a tunn-load-gen -C 'generator.sh ramp' \
      | while IFS= read -r l; do printf '%s %s\\n' "$(date +%s.%N)" "$l"; done > ramp.log

    python3 join.py samples.txt ramp.log [window_s]

`e2e/loadtest` prints a step's summary line right after that step's measured
window closes, so the line's arrival is the window's end (within the console
stream's latency, ~0.1-0.8 s in the measurement above) and `window_s` — the
`window_s` the same JSON reports — is its length. The edge's own io rate
(`rchar+wchar`, ~2x the payload the generator pushed) is printed next to the
generator's payload as an independent cross-check of that attribution.
"""

import re
import sys

STEP = re.compile(
    r"^(\S+) +(\d+) sessions \| tunnels +(\d+) \| +([\d.]+) MB/s \| +(\d+) pkt/s"
)


def read_edge(path):
    """<host_ts> <cpu_ticks> <rss_kb> <hwm_kb> <syscr> <syscw> <rchar> <wchar>"""
    rows = []
    for line in open(path):
        f = line.split()
        if len(f) != 8:
            continue
        try:
            rows.append((float(f[0]), float(f[1]), int(f[2]), int(f[3]),
                         int(f[4]), int(f[5]), int(f[6]), int(f[7])))
        except ValueError:
            continue
    return rows


def stats(edge, t0, t1):
    """(cpu%, rss MB, peak MB, syscalls/s, edge io MB/s) over [t0, t1]."""
    win = [r for r in edge if t0 <= r[0] <= t1]
    if len(win) < 2:
        return None
    a, b = win[0], win[-1]
    dt = b[0] - a[0]
    if dt <= 0:
        return None
    return (
        (b[1] - a[1]) / dt,                                     # % of one core
        max(r[2] for r in win) / 1024,
        max(r[3] for r in win) / 1024,
        ((b[4] - a[4]) + (b[5] - a[5])) / dt,
        ((b[6] - a[6]) + (b[7] - a[7])) / dt / 1e6,
    )


def main():
    if len(sys.argv) < 3:
        print(__doc__)
        sys.exit(2)
    edge = read_edge(sys.argv[1])
    window = float(sys.argv[3]) if len(sys.argv) > 3 else 30.0

    steps = []
    for line in open(sys.argv[2]):
        m = STEP.match(line)
        if m:
            steps.append((float(m.group(1)), int(m.group(2)), int(m.group(3)),
                          float(m.group(4)), int(m.group(5))))
    if not steps:
        print("no step lines found — was the ramp's output streamed through a "
              "host-stamping pipe?", file=sys.stderr)
        sys.exit(1)

    print(f"{'sessions':>8} {'tunnels':>7} {'MB/s':>7} {'pkt/s':>8} {'CPU%':>6} "
          f"{'CPU%/sess':>9} {'RSS MB':>7} {'peakMB':>7} {'sysc/s':>8} "
          f"{'edge io':>8}")
    for t_end, sessions, tunnels, mbps, pktps in steps:
        st = stats(edge, t_end - window, t_end)
        if st is None:
            print(f"{sessions:>8} {tunnels:>7} {mbps:>7.1f} {pktps:>8}   "
                  f"(no samples in the window)")
            continue
        cpu, rss, peak, sc, io = st
        print(f"{sessions:>8} {tunnels:>7} {mbps:>7.1f} {pktps:>8} {cpu:>6.1f} "
              f"{cpu/sessions:>9.2f} {rss:>7.1f} {peak:>7.1f} {sc:>8.0f} {io:>8.1f}")


if __name__ == "__main__":
    main()
