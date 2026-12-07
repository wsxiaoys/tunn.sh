package dial

import (
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"tunn.sh/internal/ssh443"
)

// The caller reaches the relay's SSH service over TCP :22 for the punch
// signaling, the relay fallback and the metadata lookups. When a network blocks
// outbound :22 but the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) is
// reachable, the relay ssh is tunnelled through it. TUNN_SSH_443 selects the
// policy: off, always, or auto (probe :22 once and fall back only when it is
// unreachable; default).
const (
	dialSSH443Env      = "TUNN_SSH_443"
	dialSSH443URLEnv   = "TUNN_SSH_443_URL"
	ssh443ProbeTimeout = 2 * time.Second
)

// dialSSH443Mode returns the fallback policy named by TUNN_SSH_443.
func dialSSH443Mode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(dialSSH443Env))) {
	case "off", "0", "false", "no", "never":
		return "off"
	case "always", "on", "1", "true", "yes", "force":
		return "always"
	default:
		return "auto"
	}
}

// dialSSH443URL returns the :443 endpoint for a relay and whether one applies:
// TUNN_SSH_443_URL when set, else wss://<relay host>:443 for a default-port
// relay. A relay addressed at a custom non-22 port with no explicit endpoint is
// a local/dev relay, not tunn.sh over :443.
func dialSSH443URL(relay string) (string, bool) {
	if u := strings.TrimSpace(os.Getenv(dialSSH443URLEnv)); u != "" {
		return u, true
	}
	host, port := splitRelay(relay)
	if port != "" && port != "22" {
		return "", false
	}
	return "wss://" + host + ":443", true
}

// ssh443Proxy returns the ProxyCommand that tunnels this caller's relay ssh
// through :443, and whether to use it. In auto mode it probes :22 once and
// falls back only when that direct connect fails.
func ssh443Proxy(cfg Config) (string, bool) {
	mode := dialSSH443Mode()
	if mode == "off" {
		return "", false
	}
	url, ok := dialSSH443URL(cfg.Relay)
	if !ok {
		return "", false
	}
	if mode == "auto" && probeRelay22(cfg.Relay) {
		return "", false
	}
	host, port := splitRelay(cfg.Relay)
	if port == "" {
		port = "22"
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		if runtime.GOOS == "windows" {
			exe = "tunn.exe"
		} else {
			exe = "tunn"
		}
	}
	ids := ssh443.IdentityFlags(cfg.SSH)
	if id := ssh443.ResolveIdentity(cfg.SSH, host, port); id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ssh443.ProxyCommand(exe, url, ids), true
}

// probeRelay22 reports whether a direct TCP :22 connect to the relay succeeds
// within the probe timeout.
func probeRelay22(relay string) bool {
	host, port := splitRelay(relay)
	if port == "" {
		port = "22"
	}
	d := net.Dialer{Timeout: ssh443ProbeTimeout}
	c, err := d.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}
