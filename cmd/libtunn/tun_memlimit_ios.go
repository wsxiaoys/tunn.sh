//go:build ios

package main

import (
	"io"
	"runtime/debug"
	"sync"
)

var iosTUNMemLimitOnce sync.Once

func applyTUNMemoryLimit(logw io.Writer) {
	applyMemoryLimitOnce(&iosTUNMemLimitOnce, debug.SetMemoryLimit, debug.SetGCPercent, logw)
}
