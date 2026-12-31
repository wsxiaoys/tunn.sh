package cli

import (
	"context"
	"io"
	"net"
	"strings"
	"time"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
)

const (
	relayDirectTimeout = 10 * time.Second
)

// RelayHostConfig configures DialRelayHost.
type RelayHostConfig struct {
	Relay     string
	Target    string
	Port      string
	SSH       []string
	Stdin     io.Reader
	Stdout    io.Writer
	TouchHint io.Writer

	// dialTCP overrides the direct TCP :22 dialer in tests (nil uses net.Dialer).
	dialTCP func(ctx context.Context, addr string) (net.Conn, error)
}

// ssh443ProxyForHost returns the ProxyCommand for this caller's relay ssh
// scoped to configHost and whether to use it.
func ssh443ProxyForHost(_ context.Context, relay, configHost string, sshCmd []string) (string, bool) {
	return ssh443.ResolveProxyCommand(ssh443.ProxyCommandOptions{
		Relay:      relay,
		ConfigHost: configHost,
		SSH:        sshCmd,
	})
}

// IsRelayTarget reports whether target names the relay host itself (e.g.
// `ssh tunn.sh` hitting the managed `Host tunn.sh` ProxyCommand), rather than
// a node (`<name>.tunn`). When the user's ~/.ssh/config overrides `HostName`
// on `Host <relay>`, OpenSSH passes that resolved HostName as `%h`, so for a
// non-`*.tunn` target we also check `ssh -G <relay>`'s resolved hostname.
func IsRelayTarget(relay, target string, sshCmd []string) bool {
	relayHost, _ := ssh443.SplitRelay(relay)
	if relayHost == "" || target == "" {
		return false
	}
	trimmed := strings.TrimSuffix(target, ".")
	if strings.EqualFold(trimmed, strings.TrimSuffix(relayHost, ".")) {
		return true
	}
	if strings.HasSuffix(strings.ToLower(trimmed), naming.TargetSuffix) {
		return false
	}
	if resolved := resolveSSHHostname(sshCmd, relayHost); resolved != "" &&
		strings.EqualFold(trimmed, strings.TrimSuffix(resolved, ".")) {
		return true
	}
	return false
}

// resolveSSHHostname returns the resolved `hostname` from `ssh -G <host>`
// (no network I/O), or "" on error.
func resolveSSHHostname(sshCmd []string, host string) string {
	out, err := sshresolve.RunSSHG(context.Background(), sshCmd, host)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "hostname "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// DialRelayHost proxies OpenSSH's stdio directly to the relay's SSH service
// (`Host <relay>` ProxyCommand): in auto mode it delegates to
// ssh443.ProxyAutoWithOptions (Happy Eyeballs race with bounded handshake and
// banner-read deadline between direct TCP :22 and the relay's :443 WebSocket
// endpoint), in always mode it delegates to ssh443.ProxyWithOptions, and in
// off mode (or when no :443 endpoint applies) it dials TCP directly and
// splices stdio. It does not start the resume engine or punch/signal
// machinery.
func DialRelayHost(ctx context.Context, cfg RelayHostConfig) error {
	relayHost, relayPort := ssh443.SplitRelay(cfg.Relay)
	targetPort := cfg.Port
	if targetPort == "" {
		targetPort = relayPort
	}
	if targetPort == "" {
		targetPort = "22"
	}
	dialHost := cfg.Target
	if dialHost == "" {
		dialHost = relayHost
	}
	mode := ssh443.SSH443Mode()
	wsURL, hasWS := ssh443.SSH443URL(net.JoinHostPort(relayHost, targetPort))
	addr := net.JoinHostPort(dialHost, targetPort)

	if mode == "off" || !hasWS {
		var (
			conn net.Conn
			err  error
		)
		if cfg.dialTCP != nil {
			conn, err = cfg.dialTCP(ctx, addr)
		} else {
			d := net.Dialer{Timeout: relayDirectTimeout}
			conn, err = d.DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			return err
		}
		return ssh443.Splice(ctx, conn, cfg.Stdin, cfg.Stdout)
	}

	relayForAuth := cfg.Relay
	if relayHost != "" && targetPort != "" && targetPort != "22" && relayPort == "" {
		relayForAuth = net.JoinHostPort(relayHost, targetPort)
	}
	dialOpts := ssh443.DialOptions{
		Relay:     relayForAuth,
		SSH:       cfg.SSH,
		TouchHint: cfg.TouchHint,
		DialTCP:   cfg.dialTCP,
	}
	if mode == "always" {
		return ssh443.ProxyWithOptions(ctx, wsURL, dialOpts, cfg.Stdin, cfg.Stdout)
	}
	return ssh443.ProxyAutoWithOptions(ctx, addr, wsURL, dialOpts, cfg.Stdin, cfg.Stdout)
}
