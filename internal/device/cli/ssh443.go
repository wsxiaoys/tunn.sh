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
	"sync/atomic"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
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

// SSH443AutoConfig configures ProxySSH443Auto (`tunn _ssh443 --tcp-host ... --relay ...`).
type SSH443AutoConfig struct {
	Relay      string
	ConfigHost string
	Target     string
	Port       string
	WSURL      string
	Identities []string
	SSH        []string
	Stdin      io.Reader
	Stdout     io.Writer
	TouchHint  io.Writer

	// Test seams (nil uses production dialers).
	dialTCP func(ctx context.Context, addr string) (net.Conn, error)
	dialWS  func(ctx context.Context, wsURL string, ids []string) (net.Conn, error)
}

// ssh443Proxy returns the ProxyCommand for this caller's relay ssh and whether
// to use it.
//
//   - "off" or no applicable :443 URL (e.g. a custom non-22 dev relay without
//     TUNN_SSH_443_URL): returns "", false (direct TCP via ProxyCommand=none).
//   - "auto": returns `tunn _ssh443 --tcp-host %h --tcp-port %p --relay <relay> ...` immediately with ZERO throwaway
//     TCP probes and ZERO `ssh -G` subprocess overhead; `_ssh443 --tcp-host ... --relay ...` runs
//     true concurrent Happy Eyeballs (ssh443.DialSSH443Auto) and splices the
//     winning socket directly to OpenSSH.
//   - "always": returns `tunn _ssh443 --relay <relay> [-i ...] <url>` targeting
//     :443 directly, passing only explicit -i flags so `_ssh443` resolves
//     `ssh -G` (IdentityAgent, IdentityFile, IdentitiesOnly)
//     through the unified ResolveCallerSigners pipeline.
func ssh443Proxy(ctx context.Context, relay string, sshCmd []string) (string, bool) {
	return ssh443ProxyForHost(ctx, relay, "", sshCmd)
}

func ssh443ProxyForHost(_ context.Context, relay, configHost string, sshCmd []string) (string, bool) {
	mode := ssh443.SSH443Mode()
	if mode == "off" {
		return "", false
	}
	url, ok := ssh443.SSH443URL(relay)
	if !ok {
		return "", false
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
	if mode == "auto" {
		return ssh443.AutoProxyCommandForHost(exe, relay, configHost, url, ids), true
	}
	return ssh443.ProxyCommandWithRelayForHost(exe, relay, configHost, url, ids), true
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

// resolveSSHIdentity resolves the ssh IdentityFile for a relay host/port. It
// is a var so tests can stub identity lookup without spawning `ssh -G`.
var resolveSSHIdentity = sshresolve.ResolveIdentity

// ProxySSH443Auto runs the Happy Eyeballs stdio proxy (`tunn _ssh443 --tcp-host ... --relay ...`):
// it races direct TCP against the relay's :443 WebSocket concurrently via
// ssh443.DialSSH443Auto (250ms head start for direct TCP without cancelling it
// at 250ms) and splices the winning socket directly to OpenSSH's stdio.
// Identity resolution (`ssh -G`) runs lazily only if the :443 branch is
// actually started, keeping the direct :22 fast path completely free of
// subprocess and throwaway-socket overhead.
func ProxySSH443Auto(ctx context.Context, cfg SSH443AutoConfig) error {
	relayHost, relayPort := ssh443.SplitRelay(cfg.Relay)
	targetHost := cfg.Target
	if targetHost == "" {
		targetHost = relayHost
	}
	targetPort := cfg.Port
	if targetPort == "" {
		targetPort = relayPort
	}
	if targetPort == "" {
		targetPort = "22"
	}
	idHost := strings.TrimSpace(cfg.ConfigHost)
	idPort := ""
	if idHost == "" {
		idHost = relayHost
		if idHost == "" {
			idHost = targetHost
		}
		idPort = targetPort
	}
	addr := net.JoinHostPort(targetHost, targetPort)
	dialTCP := func(dctx context.Context) (net.Conn, error) {
		if cfg.dialTCP != nil {
			return cfg.dialTCP(dctx, addr)
		}
		d := net.Dialer{Timeout: relayDirectTimeout}
		return d.DialContext(dctx, "tcp", addr)
	}
	dialWS := func(dctx context.Context) (net.Conn, error) {
		explicitIDs := append([]string(nil), cfg.Identities...)
		for _, id := range ssh443.IdentityFlags(cfg.SSH) {
			if !slices.Contains(explicitIDs, id) {
				explicitIDs = append(explicitIDs, id)
			}
		}
		var hintIDs []string
		if len(explicitIDs) == 0 {
			if id := resolveSSHIdentity(cfg.SSH, idHost, idPort); id != "" {
				hintIDs = append(hintIDs, id)
			}
		}
		if cfg.dialWS != nil {
			ids := append(append([]string(nil), explicitIDs...), hintIDs...)
			return cfg.dialWS(dctx, cfg.WSURL, ids)
		}
		return ssh443.DialWithOptions(dctx, cfg.WSURL, ssh443.DialOptions{
			Relay:          cfg.Relay,
			ConfigHost:     cfg.ConfigHost,
			SSH:            cfg.SSH,
			Identities:     explicitIDs,
			HintIdentities: hintIDs,
			TouchHint:      cfg.TouchHint,
		})
	}
	conn, usedWS, err := ssh443.DialSSH443AutoResult(ctx, dialTCP, dialWS)
	if err != nil {
		return err
	}
	if path := os.Getenv(ssh443.TransportReportEnv); path != "" {
		label := "22"
		if usedWS {
			label = "443"
		}
		_ = os.WriteFile(path, []byte(label), 0o600)
	}
	return spliceRelayConn(ctx, conn, cfg.Stdin, cfg.Stdout)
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

func resolveSSHHostnameCmd(sshCmd []string, host string) *exec.Cmd {
	prog := "ssh"
	var args []string
	if len(sshCmd) > 0 {
		prog = sshCmd[0]
		args = append(args, sshCmd[1:]...)
	}
	args = append(args, "-G", host)
	cmd := exec.Command(prog, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// resolveSSHHostname returns the resolved `hostname` from `ssh -G <host>`
// (no network I/O), or "" on error.
func resolveSSHHostname(sshCmd []string, host string) string {
	out, err := resolveSSHHostnameCmd(sshCmd, host).Output()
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
		explicitIDs := ssh443.IdentityFlags(cfg.SSH)
		var hintIDs []string
		if id := resolveSSHIdentity(cfg.SSH, relayHost, targetPort); id != "" && !slices.Contains(explicitIDs, id) {
			hintIDs = append(hintIDs, id)
		}
		return ssh443.DialWithOptions(dctx, wsURL, ssh443.DialOptions{
			Relay:          cfg.Relay,
			SSH:            cfg.SSH,
			Identities:     explicitIDs,
			HintIdentities: hintIDs,
			TouchHint:      cfg.TouchHint,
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
	return spliceRelayConn(ctx, conn, cfg.Stdin, cfg.Stdout)
}

func spliceRelayConn(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	var localClose atomic.Bool
	if ctx != nil {
		stop := context.AfterFunc(ctx, func() {
			localClose.Store(true)
			_ = conn.Close()
		})
		defer stop()
	}

	go func() {
		_, copyErr := io.Copy(conn, stdin)
		// ssh closed our stdin (the session is over): close the transport so
		// the stdout copy unblocks immediately instead of stalling in
		// FIN-WAIT-1 via CloseWrite on a blackholed TCP socket.
		if copyErr == nil {
			localClose.Store(true)
		}
		_ = conn.Close()
	}()
	_, err := io.Copy(stdout, conn)
	localClosed := localClose.Load()
	_ = conn.Close()
	if err != nil && (localClosed || errors.Is(err, net.ErrClosed)) {
		err = nil
	}
	return err
}
