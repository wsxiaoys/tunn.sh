//go:build windows

package main

import (
	"errors"
	"syscall"
)

// errSignalSelfUnsupported is what signalSelf reports on Windows, where syscall.Kill
// does not exist and POSIX signal delivery does not apply. The test that calls it
// skips on Windows before reaching this point; this twin exists so cmd/tunn's test
// files still COMPILE for GOOS=windows (vet/build in the CI matrix).
var errSignalSelfUnsupported = errors.New("sending a signal to the current process is not supported on Windows")

func signalSelf(syscall.Signal) error { return errSignalSelfUnsupported }
