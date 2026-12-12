package dial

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

	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/prefs"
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
	relayDirectTimeout = 10 * time.Second
)

// dialSSH443Mode returns the fallback policy: explicit TUNN_SSH_443 wins,
// otherwise <DataDir>/prefs.json's ssh_443 (when true -> "always"), else
// "auto".
func dialSSH443Mode() string {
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
// through :443, and whether to use it. In auto mode it probes :22 once
// (honoring ctx cancellation) and falls back only when that direct connect
// fails.
func ssh443Proxy(ctx context.Context, cfg Config) (string, bool) {
	mode := dialSSH443Mode()
	if mode == "off" {
		return "", false
	}
	url, ok := dialSSH443URL(cfg.Relay)
	if !ok {
		return "", false
	}
	if mode == "auto" && probeRelay22(ctx, cfg.Relay) {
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
// within the probe timeout (or ctx deadline/cancellation). It is a var so tests
// can stub reachability without waiting for real TCP timeouts.
var probeRelay22 = defaultProbeRelay22

func defaultProbeRelay22(ctx context.Context, relay string) bool {
	host, port := splitRelay(relay)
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

// isRelayTarget reports whether cfg.Target names the relay host itself (e.g.
// `ssh tunn.sh` hitting the managed `Host tunn.sh` ProxyCommand), rather than
// a node (`<name>.tunn`). When the user's ~/.ssh/config overrides `HostName`
// on `Host <relay>`, OpenSSH passes that resolved HostName as `%h`, so for a
// non-`*.tunn` target we also check `ssh -G <relay>`'s resolved hostname.
func isRelayTarget(cfg Config) bool {
	relayHost, _ := splitRelay(cfg.Relay)
	if relayHost == "" || cfg.Target == "" {
		return false
	}
	target := strings.TrimSuffix(cfg.Target, ".")
	if strings.EqualFold(target, strings.TrimSuffix(relayHost, ".")) {
		return true
	}
	if strings.HasSuffix(strings.ToLower(target), naming.TargetSuffix) {
		return false
	}
	if resolved := resolveSSHHostname(cfg.SSH, relayHost); resolved != "" &&
		strings.EqualFold(target, strings.TrimSuffix(resolved, ".")) {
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

// dialRelayHost proxies OpenSSH's stdio directly to the relay's SSH service
// (`Host <relay>` ProxyCommand): try direct TCP first (bounded by
// ssh443ProbeTimeout in auto mode), falling back to the relay's :443 WebSocket
// endpoint when :22 is unreachable or TUNN_SSH_443=always. It does not start
// the resume engine or punch/signal machinery.
func dialRelayHost(ctx context.Context, cfg Config, targetPort string) error {
	relayHost, relayPort := splitRelay(cfg.Relay)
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
	mode := dialSSH443Mode()
	wsURL, hasWS := dialSSH443URL(net.JoinHostPort(relayHost, targetPort))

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
	if id := ssh443.ResolveIdentity(cfg.SSH, relayHost, targetPort); id != "" && !slices.Contains(ids, id) {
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
