//go:build windows

package main

import (
	"os"
	"syscall"
)

func dialShutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}
