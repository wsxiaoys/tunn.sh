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

// ssh443Proxy returns the ProxyCommand for this caller's relay ssh and whether
// to use it.
//
//   - "off" or no applicable :443 URL (e.g. a custom non-22 dev relay without
//     TUNN_SSH_443_URL): returns "", false (direct TCP via ProxyCommand=none).
//   - "auto": returns `tunn _ssh443 --tcp-host %h --tcp-port %p --relay <relay> ...`
//     immediately with ZERO throwaway TCP probes and ZERO `ssh -G` subprocess
//     overhead; `_ssh443 --tcp-host ... --relay ...` runs true concurrent Happy
//     Eyeballs (ssh443.ProxyAutoWithOptions) and splices the winning socket
//     directly to OpenSSH.
//   - "always": returns `tunn _ssh443 --relay <relay> [-i ...] <url>` targeting
//     :443 directly, passing only explicit -i flags so `_ssh443` resolves
//     `ssh -G` (IdentityAgent, IdentityFile, IdentitiesOnly) through the unified
//     ResolveCallerSigners pipeline.
func ssh443Proxy(ctx context.Context, relay string, sshCmd []string) (string, bool) {
	return ssh443ProxyForHost(ctx, relay, "", sshCmd)
}

func ssh443ProxyForHost(_ context.Context, relay, configHost string, sshCmd []string) (string, bool) {
	return ssh443.ResolveProxyCommand(ssh443.ProxyCommandOptions{
		Relay:      relay,
		ConfigHost: configHost,
		SSH:        sshCmd,
	})
}

// TargetProxyCommandArgs returns the OpenSSH `-o ProxyCommand=...` option pair
// for an outbound relay SSH command running on behalf of `Host *.tunn`
// (`sshresolve.DefaultTargetProbeHost`):
//
//   - When SSH-over-HTTPS :443 is active ("auto" or "always" with a :443 URL),
//     returns `["-o", "ProxyCommand=<tunn _ssh443 ... --ssh-host probe.tunn ...>"]`.
//   - Otherwise ("off" or no applicable :443 URL), returns `["-o", "ProxyCommand=none"]`.
//
// Passing this explicitly prevents OpenSSH from inheriting `Host <relay>`'s
// managed `ProxyCommand tunn dial %h %p`, which would resolve :443 auth against
// `Host <relay>` instead of `Host *.tunn`.
func TargetProxyCommandArgs(ctx context.Context, relay string, sshCmd []string) []string {
	if pc, ok := ssh443ProxyForHost(ctx, relay, sshresolve.DefaultTargetProbeHost, sshCmd); ok && pc != "" {
		return []string{"-o", "ProxyCommand=" + pc}
	}
	return []string{"-o", "ProxyCommand=none"}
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
// (`Host <relay>` ProxyCommand): in auto mode it runs the shared Happy Eyeballs
// race (ssh443.DialSSH443Auto, ssh443.SSH443AutoHeadStart) between direct TCP :22
// and the relay's :443 WebSocket endpoint, returning the first live connection
// and closing any late loser. In off mode it dials TCP directly; in always mode
// it goes straight to :443. It does not start the resume engine or punch/signal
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
	dialTCP := func(dctx context.Context) (net.Conn, error) {
		if cfg.dialTCP != nil {
			return cfg.dialTCP(dctx, addr)
		}
		d := net.Dialer{Timeout: relayDirectTimeout}
		return d.DialContext(dctx, "tcp", addr)
	}
	relayForAuth := cfg.Relay
	if relayHost != "" && targetPort != "" && targetPort != "22" && relayPort == "" {
		relayForAuth = net.JoinHostPort(relayHost, targetPort)
	}
	dialWS := func(dctx context.Context) (net.Conn, error) {
		return ssh443.DialWithOptions(dctx, wsURL, ssh443.DialOptions{
			Relay:     relayForAuth,
			SSH:       cfg.SSH,
			TouchHint: cfg.TouchHint,
		})
	}

	var (
		conn net.Conn
		err  error
	)
	switch {
	case mode == "off" || !hasWS:
		conn, err = dialTCP(ctx)
	case mode == "always":
		conn, err = dialWS(ctx)
	default:
		conn, err = ssh443.DialSSH443Auto(ctx, dialTCP, dialWS)
	}
	if err != nil {
		return err
	}
	return ssh443.Splice(ctx, conn, cfg.Stdin, cfg.Stdout)
}
