//go:build !windows

package netmon

import "time"

// readPlatformMono returns (0, false) on non-Windows platforms where Go's
// time.Now() monotonic clock (CLOCK_MONOTONIC on Linux, mach_absolute_time on
// Darwin) already pauses during host suspend.
func readPlatformMono(time.Time) (int64, bool) {
	return 0, false
}
