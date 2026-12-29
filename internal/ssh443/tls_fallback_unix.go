//go:build !windows

package ssh443

import (
	"errors"
	"syscall"
)

// isTransportResetErr reports whether err indicates a peer/middlebox TCP reset
// or connection abort on non-Windows platforms.
func isTransportResetErr(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED)
}
