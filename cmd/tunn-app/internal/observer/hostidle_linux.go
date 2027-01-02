//go:build linux

package observer

import (
	"context"
	"os"
	"os/exec"
	"time"
)

func hostIdleDuration() (time.Duration, bool) {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostIdleTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xprintidle").Output()
	if err != nil {
		return 0, false
	}
	return parseXprintidle(out)
}
