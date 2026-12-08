package node

import (
	"os"
	"slices"
	"strings"

	"tunn.sh/internal/ssh443"
)

// The node reaches the relay's SSH service over TCP :22. On a network that
// blocks outbound :22 (hotels, airports, corporate firewalls) that fails
// outright, even though the same relay serves SSH over HTTPS :443 (M-ssh-443).
// TUNN_SSH_443 selects the policy:
//
//   - "off"    — never fall back (also 0/false/no);
//   - "always" — dial :443 directly (also on/1/true/yes/force);
//   - "auto"   — try :22 first and fall back to :443 when it fails (default).
const ssh443Env = "TUNN_SSH_443"

// ssh443URLEnv overrides the endpoint the fallback dials (a full ws:// or
// wss:// URL). Unset, it is wss://<relay host>:443.
const ssh443URLEnv = "TUNN_SSH_443_URL"

// ssh443Mode returns the fallback policy named by TUNN_SSH_443.
func ssh443Mode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ssh443Env))) {
	case "off", "0", "false", "no", "never":
		return "off"
	case "always", "on", "1", "true", "yes", "force":
		return "always"
	default:
		return "auto"
	}
}

// ssh443Applies reports whether the :443 fallback is usable for this relay: a
// default-port relay (tunn.sh:22), or any relay when TUNN_SSH_443_URL names an
// explicit endpoint (as a test or a custom deployment does). A relay addressed
// at a custom non-22 port is a local/dev relay, not tunn.sh over :443.
func ssh443Applies(cfg Config) bool {
	if cfg.hooks.ssh443Policy() == "off" {
		return false
	}
	if strings.TrimSpace(os.Getenv(ssh443URLEnv)) != "" {
		return true
	}
	_, port := splitServer(cfg.Server)
	return port == "" || port == "22"
}

// ssh443URL is the endpoint the fallback dials.
func ssh443URL(cfg Config) string {
	if u := strings.TrimSpace(os.Getenv(ssh443URLEnv)); u != "" {
		return u
	}
	host, _ := splitServer(cfg.Server)
	return "wss://" + host + ":443"
}

// ssh443ProxyCommand builds the ProxyCommand that tunnels this node's ssh
// over :443, reusing the running binary's own bridge subcommand and the SSH
// identity ssh itself would present.
func ssh443ProxyCommand(cfg Config) string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "tunn"
	}
	return ssh443.ProxyCommand(exe, ssh443URL(cfg), ssh443Identities(cfg))
}

// ssh443Identities is the SSH identity the :443 bridge should present: any -i
// on the node's ssh command, plus the identity ssh itself resolves for the
// relay — so a node whose key is pinned in ~/.ssh/config still authenticates
// the upgrade, not just one using the agent or a default key.
func ssh443Identities(cfg Config) []string {
	ids := ssh443.IdentityFlags(cfg.SSH)
	host, port := splitServer(cfg.Server)
	if id := ssh443.ResolveIdentity(cfg.SSH, host, port); id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ids
}
