//go:build darwin

package observer

import (
	"context"
	"os/exec"
	"time"
)

func hostIdleDuration() (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), hostIdleTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ioreg", "-c", "IOHIDSystem").Output()
	if err != nil {
		return 0, false
	}
	return parseHIDIdleTime(out)
}
