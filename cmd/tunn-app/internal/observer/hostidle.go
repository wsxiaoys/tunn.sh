package observer

import (
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// hostActiveWindow is how recently the host console must have seen keyboard
	// or mouse input to count as actively attended.
	hostActiveWindow = 30 * time.Second
	// hostIdleTimeout bounds OS subprocess probes for console idle time.
	hostIdleTimeout = 2 * time.Second
)

// hostActive reports whether the host console saw keyboard or mouse input
// within hostActiveWindow. Unknown or headless environments return false so
// the probe can only lengthen the alert dwell window and never block delivery.
func hostActive() bool {
	d, ok := hostIdleDuration()
	return ok && d < hostActiveWindow
}

// parseHIDIdleTime parses the "HIDIdleTime" = <ns> property from macOS
// `ioreg -c IOHIDSystem` output. The value is in nanoseconds.
func parseHIDIdleTime(out []byte) (time.Duration, bool) {
	const key = `"HIDIdleTime"`
	for _, line := range strings.Split(string(out), "\n") {
		idx := strings.Index(line, key)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len(key):])
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		val := strings.TrimSpace(rest[1:])
		ns, err := strconv.ParseInt(val, 10, 64)
		if err != nil || ns < 0 {
			continue
		}
		return time.Duration(ns), true
	}
	return 0, false
}

// parseXprintidle parses `xprintidle` stdout, which reports X11 idle time in
// milliseconds as a single non-negative integer.
func parseXprintidle(out []byte) (time.Duration, bool) {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return 0, false
	}
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}
