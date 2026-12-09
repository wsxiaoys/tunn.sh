//go:build !darwin && !linux

package node

import "time"

func hostIdleDuration() (time.Duration, bool) {
	return 0, false
}
