package main

import (
	"io"
	"sync"
)

const (
	// iosTUNMemoryLimitMiB sets Go's soft memory limit inside the iOS
	// PacketTunnel Network Extension, leaving ~22 MiB headroom below iOS's
	// 50 MiB Jetsam ceiling for non-Go allocations (gVisor/kernel/Swift).
	iosTUNMemoryLimitMiB   = 28
	iosTUNMemoryLimitBytes = iosTUNMemoryLimitMiB << 20
	iosTUNGOGC             = 25
)

// applyMemoryLimitOnce applies the iOS TUN Go soft memory limit and GC target
// once per process via once, using the injectable setters (runtime/debug in
// production), and logs a single diagnostic line to logw.
func applyMemoryLimitOnce(
	once *sync.Once,
	setLimit func(int64) int64,
	setGC func(int) int,
	logw io.Writer,
) {
	once.Do(func() {
		setLimit(iosTUNMemoryLimitBytes)
		setGC(iosTUNGOGC)
		tunLogf(logw, "tun: memlimit=%dMiB gogc=%d", iosTUNMemoryLimitMiB, iosTUNGOGC)
	})
}
