//go:build !darwin && !linux

package observer

import "time"

func hostIdleDuration() (time.Duration, bool) {
	return 0, false
}
