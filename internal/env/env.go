// Package env parses the process environment shared by the tunn.sh client
// binaries. Bool is the single boolean parser: every client toggle is a
// positive name with an explicit default, so `0`/`false` turn it off and an
// unset or unrecognized value keeps the default.
package env

import (
	"os"
	"strings"
)

// Bool reports the boolean value of the environment variable name, falling back
// to def when it is unset, empty (after trimming surrounding spaces), or set to
// an unrecognized word. "1", "true", "yes" and "on" (any case) are true; "0",
// "false", "no" and "off" are false.
func Bool(name string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// winOpenSSHFDStateSuffix is the suffix of the internal environment variable
// Win32-OpenSSH's win32compat layer injects into ProxyCommand children
// (<guid>_POSIX_FD_STATE=...) to pass inherited fd state. If a ProxyCommand
// passes that variable on to a nested ssh.exe (or a detached helper that later
// spawns ssh.exe), the inner ssh.exe misinterprets Go's synchronous pipes as
// overlapped/nonblocking handles and deadlocks.
const winOpenSSHFDStateSuffix = "_POSIX_FD_STATE"

// CleanSubprocessEnv returns a copy of environ with Win32-OpenSSH's internal
// *_POSIX_FD_STATE variables removed (case-insensitive key suffix match). All
// other entries are preserved in order.
func CleanSubprocessEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		if isWinOpenSSHFDState(entry) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// SubprocessEnv returns os.Environ() sanitized with CleanSubprocessEnv for
// child ssh / tunn subprocesses.
func SubprocessEnv() []string {
	return CleanSubprocessEnv(os.Environ())
}

func isWinOpenSSHFDState(entry string) bool {
	key, _, _ := strings.Cut(entry, "=")
	if len(key) < len(winOpenSSHFDStateSuffix) {
		return false
	}
	return strings.EqualFold(key[len(key)-len(winOpenSSHFDStateSuffix):], winOpenSSHFDStateSuffix)
}
