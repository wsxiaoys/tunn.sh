//go:build windows

package ssh443

import (
	"errors"
	"syscall"
)

// isTransportResetErr reports whether err indicates a peer/middlebox TCP reset
// or connection abort on Windows. Winsock errors are returned by net at
// runtime; syscall's synthetic POSIX constants are also matched so shared unit
// tests behave identically on Windows.
func isTransportResetErr(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) ||
		errors.Is(err, syscall.WSAECONNABORTED) ||
		errors.Is(err, syscall.ERROR_NETNAME_DELETED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED)
}
