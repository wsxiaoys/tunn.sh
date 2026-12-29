package env

import (
	"fmt"
	"runtime"
)

// UnixSocketPathLimit returns the maximum filesystem Unix domain socket path
// length (in UTF-8 bytes, excluding the NUL terminator) supported by
// sockaddr_un.sun_path on the current OS (103 on macOS/BSD, 107 on
// Linux/Windows).
func UnixSocketPathLimit() int {
	return unixSocketPathLimitFor(runtime.GOOS)
}

func unixSocketPathLimitFor(goos string) int {
	switch goos {
	case "darwin", "ios", "freebsd", "netbsd", "openbsd", "dragonfly":
		return 103
	default:
		return 107
	}
}

// CheckUnixSocketPath returns an actionable error when path exceeds the
// platform's sockaddr_un.sun_path limit, instructing the caller to shorten
// envVar (e.g. "TUNN_STATE" or "TUNN_RUNTIME").
func CheckUnixSocketPath(path, envVar string) error {
	return checkUnixSocketPathFor(runtime.GOOS, path, envVar)
}

func checkUnixSocketPathFor(goos, path, envVar string) error {
	limit := unixSocketPathLimitFor(goos)
	if len(path) <= limit {
		return nil
	}
	return fmt.Errorf(
		"unix socket path %q is %d bytes (exceeds %d-byte %s sun_path limit); set %s to a shorter directory",
		path, len(path), limit, goos, envVar,
	)
}
