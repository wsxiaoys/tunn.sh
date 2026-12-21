package cli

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
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
)

const (
	// ssh443ProbeTimeout bounds defaultProbeRelay22's direct TCP :22 dial when
	// called directly. In ssh443Proxy auto mode, probeRelay22HeadStart caps the
	// wait at ssh443.SSH443AutoHeadStart (Happy Eyeballs head start) and cancels
	// the probe context if :22 hasn't answered in time.
	ssh443ProbeTimeout = 750 * time.Millisecond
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

	// dialTCP overrides the direct TCP :22 dialer in tests (nil uses net.Dialer).
	dialTCP func(ctx context.Context, addr string) (net.Conn, error)
}

// ssh443Proxy returns the ProxyCommand that tunnels this caller's relay ssh
// through :443, and whether to use it. In auto mode it gives direct :22 a
// Happy Eyeballs head start of ssh443.SSH443AutoHeadStart (honoring ctx
// cancellation) and falls back to :443 if :22 fails or does not answer before
// the head start elapses.
func ssh443Proxy(ctx context.Context, relay string, sshCmd []string) (string, bool) {
	mode := ssh443.SSH443Mode()
	if mode == "off" {
		return "", false
	}
	url, ok := ssh443.SSH443URL(relay)
	if !ok {
		return "", false
	}
	if mode == "auto" && probeRelay22HeadStart(ctx, relay) {
		return "", false
	}
	host, port := ssh443.SplitRelay(relay)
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
	if id := resolveSSHIdentity(sshCmd, host, port); id != "" && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	return ssh443.ProxyCommand(exe, url, ids), true
}

// probeRelay22HeadStart runs probeRelay22 concurrently with a timer of
// ssh443.SSH443AutoHeadStart. It returns true only if :22 answers before the
// head-start timer expires; on timer expiry or parent ctx cancellation it
// cancels the probe's child context and returns false so the caller falls back
// to :443.
func probeRelay22HeadStart(ctx context.Context, relay string) bool {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	res := make(chan bool, 1)
	go func() {
		res <- probeRelay22(pctx, relay)
	}()

	timer := time.NewTimer(ssh443.SSH443AutoHeadStart)
	defer timer.Stop()

	select {
	case ok := <-res:
		return ok
	case <-timer.C:
		cancel()
		return false
	case <-ctx.Done():
		cancel()
		return false
	}
}

// probeRelay22 reports whether a direct TCP :22 connect to the relay succeeds
// within the probe timeout (or ctx deadline/cancellation). It is a var so tests
// can stub reachability without waiting for real TCP timeouts.
var probeRelay22 = defaultProbeRelay22

// resolveSSHIdentity resolves the ssh IdentityFile for a relay host/port. It
// is a var so tests can stub identity lookup without spawning `ssh -G`.
var resolveSSHIdentity = sshresolve.ResolveIdentity

func defaultProbeRelay22(ctx context.Context, relay string) bool {
	host, port := ssh443.SplitRelay(relay)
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
	dialWS := func(dctx context.Context) (net.Conn, error) {
		ids := ssh443.IdentityFlags(cfg.SSH)
		if id := resolveSSHIdentity(cfg.SSH, relayHost, targetPort); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
		return ssh443.DialWithIdentities(dctx, wsURL, ids)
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
	return spliceRelayConn(ctx, conn, cfg.Stdin, cfg.Stdout)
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
