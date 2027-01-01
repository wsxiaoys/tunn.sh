//go:build windows

package dial

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isOSTransientDialErr matches Windows Winsock and Win32 transient network
// errnos explicitly. On Windows, Go's syscall.E* POSIX constants do not match
// Winsock WSAE* values, and syscall.Errno.Timeout() returns false even for
// WSAETIMEDOUT / ERROR_SEM_TIMEOUT. We intentionally avoid matching generic
// net.Error.Timeout() so caller-imposed deadlines are never accidentally retried.
func isOSTransientDialErr(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) ||
		errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.WSAECONNABORTED) ||
		errors.Is(err, windows.WSAETIMEDOUT) ||
		errors.Is(err, windows.WSAENETUNREACH) ||
		errors.Is(err, windows.WSAEHOSTUNREACH) ||
		errors.Is(err, windows.WSAENETRESET) ||
		errors.Is(err, windows.WSAEHOSTDOWN) ||
		errors.Is(err, windows.WSAENETDOWN) ||
		errors.Is(err, windows.WSAEADDRNOTAVAIL) ||
		errors.Is(err, windows.WSAENOBUFS) ||
		errors.Is(err, windows.ERROR_CONNECTION_ABORTED) ||
		errors.Is(err, windows.ERROR_SEM_TIMEOUT)
}
