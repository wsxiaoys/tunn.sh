//go:build !windows

package main

import (
	"os"
	"syscall"
)

func dialShutdownSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT}
}
