package node

import (
	"os"
	"runtime"

	"tunn.sh/internal/ssh443"
)

// The node reaches the relay's SSH service over TCP :22. On a network that
// blocks outbound :22 (hotels, airports, corporate firewalls) that fails
// outright, even though the same relay serves SSH over HTTPS :443 (M-ssh-443).
const (
	ssh443Env    = ssh443.SSH443Env
	ssh443URLEnv = ssh443.SSH443URLEnv
)

// ssh443Mode returns the fallback policy: explicit TUNN_SSH_443 wins,
// otherwise <dataDir>/prefs.json's ssh_443 (when true -> "always"), else
// "auto".
func ssh443Mode(dataDir string) string {
	return ssh443.SSH443ModeForDir(dataDir)
}

// ssh443Applies reports whether the :443 fallback is usable for this relay: a
// default-port relay (tunn.sh:22), or any relay when TUNN_SSH_443_URL names an
// explicit endpoint (as a test or a custom deployment does). A relay addressed
// at a custom non-22 port is a local/dev relay, not tunn.sh over :443.
func ssh443Applies(cfg Config) bool {
	if cfg.hooks.ssh443Policy(cfg.DataDir) == "off" {
		return false
	}
	_, ok := ssh443.SSH443URL(cfg.Server)
	return ok
}

// ssh443URL is the endpoint the fallback dials.
func ssh443URL(cfg Config) string {
	if u, ok := ssh443.SSH443URL(cfg.Server); ok {
		return u
	}
	host, _ := ssh443.SplitRelay(cfg.Server)
	return "wss://" + host + ":443"
}

func ssh443Exe() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		if runtime.GOOS == "windows" {
			return "tunn.exe"
		}
		return "tunn"
	}
	return exe
}

// ssh443ProxyCommand builds the ProxyCommand that tunnels this node's ssh
// over :443, reusing the running binary's own bridge subcommand with --relay
// and any explicit -i flags so `_ssh443` resolves IdentityAgent, IdentityFile,
// IdentitiesOnly, and cached caller fingerprints via ResolveCallerSigners.
func ssh443ProxyCommand(cfg Config) string {
	return ssh443.ProxyCommandWithRelay(ssh443Exe(), cfg.Server, ssh443URL(cfg), ssh443Identities(cfg))
}

// ssh443AutoProxyCommand builds the Happy Eyeballs ProxyCommand for auto mode,
// racing direct TCP (resolved by OpenSSH via %h and %p so ~/.ssh/config
// HostName/Port overrides are honored) with a 250ms head start against the
// :443 WebSocket fallback via `tunn _ssh443 --tcp-host %h --tcp-port %p --relay <server>`.
func ssh443AutoProxyCommand(cfg Config) string {
	return ssh443.AutoProxyCommand(ssh443Exe(), cfg.Server, ssh443URL(cfg), ssh443Identities(cfg))
}

// ssh443Identities returns the explicit -i identity flags for the :443 bridge.
// When the node is using its unified host_ed25519 identity, only that key is
// passed so `_ssh443` authenticates strictly with host_ed25519 without
// consulting ssh-agent or ~/.ssh/config. Otherwise, only explicit -i flags
// from the node's ssh command are passed; non-explicit ~/.ssh/config
// IdentityFile and IdentityAgent entries are resolved inside `_ssh443` using
// `--relay`.
func ssh443Identities(cfg Config) []string {
	if useHostKeyActive(cfg) {
		return []string{HostKeyPath(cfg.DataDir)}
	}
	return ssh443.IdentityFlags(cfg.SSH)
}
