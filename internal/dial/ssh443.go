package dial

import (
	"os"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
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

// SSH443Mode returns the fallback policy: explicit TUNN_SSH_443 wins,
// otherwise <DataDir>/prefs.json's ssh_443 (when true -> "always"), else
// "auto".
func SSH443Mode() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv(dialSSH443Env))); v != "" {
		switch v {
		case "off", "0", "false", "no", "never":
			return "off"
		case "always", "on", "1", "true", "yes", "force":
			return "always"
		default:
			return "auto"
		}
	}
	if p, _ := prefs.Load(env.DataDir()); p.SSH443 {
		return "always"
	}
	return "auto"
}

// SSH443URL returns the :443 endpoint for a relay and whether one applies:
// TUNN_SSH_443_URL when set, else wss://<relay host>:443 for a default-port
// relay. A relay addressed at a custom non-22 port with no explicit endpoint is
// a local/dev relay, not tunn.sh over :443.
func SSH443URL(relay string) (string, bool) {
	if u := strings.TrimSpace(os.Getenv(dialSSH443URLEnv)); u != "" {
		return u, true
	}
	host, port := splitRelay(relay)
	if port != "" && port != "22" {
		return "", false
	}
	return "wss://" + host + ":443", true
}
