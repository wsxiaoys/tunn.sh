// Package env parses the process environment shared by the tunn.sh client
// binaries. Bool is the single boolean parser: every client toggle is a
// positive name with an explicit default, so `0`/`false` turn it off and an
// unset or unrecognized value keeps the default.
package env

import (
	"net/netip"
	"net/url"
	"os"
	"strconv"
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

var proxyEnvVars = []string{
	"HTTP_PROXY",
	"http_proxy",
	"HTTPS_PROXY",
	"https_proxy",
	"ALL_PROXY",
	"all_proxy",
}

// IsSelfProxyURL reports whether raw parses as a proxy URL pointing to a
// loopback host (localhost, 127.0.0.0/8, ::1) on one of the given ports.
// Values without a scheme are parsed with an "http://" prefix to match Go's
// httpproxy and ssh443 semantics. Non-positive ports in ports are ignored.
func IsSelfProxyURL(raw string, ports []int) bool {
	s := strings.TrimSpace(raw)
	if s == "" || len(ports) == 0 {
		return false
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	portStr := u.Port()
	if portStr == "" {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return false
	}
	portMatched := false
	for _, p := range ports {
		if p > 0 && p == port {
			portMatched = true
			break
		}
	}
	if !portMatched {
		return false
	}
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// SanitizeSelfProxyEnv unsets any standard proxy environment variable
// (HTTP_PROXY, HTTPS_PROXY, ALL_PROXY and their lowercase counterparts) that
// points to a loopback address on one of ports. Proxy variables targeting
// external hosts or unrelated local ports are preserved. Returns the names of
// the variables that were unset.
func SanitizeSelfProxyEnv(ports ...int) []string {
	var unset []string
	for _, key := range proxyEnvVars {
		val, ok := os.LookupEnv(key)
		if !ok || !IsSelfProxyURL(val, ports) {
			continue
		}
		if err := os.Unsetenv(key); err == nil {
			unset = append(unset, key)
		}
	}
	return unset
}
