package dialcli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
)

const (
	ssh443ProbeTimeout = 2 * time.Second
	relayDirectTimeout = 10 * time.Second
)

// RelayHostConfig configures DialRelayHost.
type RelayHostConfig struct {
	Relay  string
	Target string
	Port   string
	SSH    []string
	Stdin  io.Reader
	Stdout io.Writer
}

// ssh443Proxy returns the ProxyCommand that tunnels this caller's relay ssh
// through :443, and whether to use it. In auto mode it probes :22 once
// (honoring ctx cancellation) and falls back only when that direct connect
// fails.
func ssh443Proxy(ctx context.Context, relay string, sshCmd []string) (string, bool) {
	mode := dial.SSH443Mode()
	if mode == "off" {
		return "", false
	}
	url, ok := dial.SSH443URL(relay)
	if !ok {
		return "", false
	}
	if mode == "auto" && probeRelay22(ctx, relay) {
		return "", false
	}
	host, port := dial.SplitRelay(relay)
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
	ids := ssh443.IdentityFlags(sshCmd)
	if id := sshresolve.ResolveIdentity(sshCmd, host, port); id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ssh443.ProxyCommand(exe, url, ids), true
}

// probeRelay22 reports whether a direct TCP :22 connect to the relay succeeds
// within the probe timeout (or ctx deadline/cancellation). It is a var so tests
// can stub reachability without waiting for real TCP timeouts.
var probeRelay22 = defaultProbeRelay22

func defaultProbeRelay22(ctx context.Context, relay string) bool {
	host, port := dial.SplitRelay(relay)
	if port == "" {
		port = "22"
	}
	d := net.Dialer{Timeout: ssh443ProbeTimeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// IsRelayTarget reports whether target names the relay host itself (e.g.
// `ssh tunn.sh` hitting the managed `Host tunn.sh` ProxyCommand), rather than
// a node (`<name>.tunn`). When the user's ~/.ssh/config overrides `HostName`
// on `Host <relay>`, OpenSSH passes that resolved HostName as `%h`, so for a
// non-`*.tunn` target we also check `ssh -G <relay>`'s resolved hostname.
func IsRelayTarget(relay, target string, sshCmd []string) bool {
	relayHost, _ := dial.SplitRelay(relay)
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
	prog := "ssh"
	var args []string
	if len(sshCmd) > 0 {
		prog = sshCmd[0]
		args = append(args, sshCmd[1:]...)
	}
	args = append(args, "-G", host)
	cmd := exec.Command(prog, args...)
	cmd.Env = env.SubprocessEnv()
	out, err := cmd.Output()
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
// (`Host <relay>` ProxyCommand): try direct TCP first (bounded by
// ssh443ProbeTimeout in auto mode), falling back to the relay's :443 WebSocket
// endpoint when :22 is unreachable or TUNN_SSH_443=always. It does not start
// the resume engine or punch/signal machinery.
func DialRelayHost(ctx context.Context, cfg RelayHostConfig) error {
	relayHost, relayPort := dial.SplitRelay(cfg.Relay)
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
	mode := dial.SSH443Mode()
	wsURL, hasWS := dial.SSH443URL(net.JoinHostPort(relayHost, targetPort))

	if mode != "always" || !hasWS {
		timeout := relayDirectTimeout
		if mode == "auto" && hasWS {
			timeout = ssh443ProbeTimeout
		}
		d := net.Dialer{Timeout: timeout}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(dialHost, targetPort))
		if err == nil {
			return spliceRelayConn(ctx, conn, cfg.Stdin, cfg.Stdout)
		}
		if mode == "off" || !hasWS {
			return err
		}
	}

	ids := ssh443.IdentityFlags(cfg.SSH)
	if id := sshresolve.ResolveIdentity(cfg.SSH, relayHost, targetPort); id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ssh443.Proxy(ctx, wsURL, ids, cfg.Stdin, cfg.Stdout)
}

func spliceRelayConn(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	go func() {
		_, _ = io.Copy(conn, stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = conn.Close()
		}
	}()
	_, err := io.Copy(stdout, conn)
	_ = conn.Close()
	if err != nil && errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}
