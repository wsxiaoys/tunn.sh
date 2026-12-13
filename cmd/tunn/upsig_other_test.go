//go:build !windows

package main

import "syscall"

// signalSelf delivers sig to the current process, which is how the PAC-restore test
// exercises runUp's SIGINT/SIGTERM handling. Windows has no syscall.Kill, so its twin
// (upsig_windows_test.go) provides the same symbol as a non-compiling-failure stub;
// the test itself skips on Windows because POSIX signal delivery does not apply there.
func signalSelf(sig syscall.Signal) error {
	return syscall.Kill(syscall.Getpid(), sig)
}
