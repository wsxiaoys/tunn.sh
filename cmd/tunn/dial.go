package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/knownhosts"
	"tunn.sh/internal/node"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// runDial is the ProxyCommand agent (`tunn dial`): it resolves the target's
// host candidates via the relay, connects directly when it can (LAN first,
// Happy Eyeballs), and falls back to the relay otherwise. Its stdout is
// OpenSSH's byte stream, so every diagnostic goes to stderr.
func runDial(args []string, stderr io.Writer) int {
	fs := newFlagSet("dial", usageDial, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	rest := fs.Args()
	if len(rest) < 1 || len(rest) > 2 {
		fmt.Fprintln(stderr, "usage: "+usageDial)
		return exitUsage
	}
	target, port := rest[0], "22"
	if len(rest) == 2 {
		port = rest[1]
	}
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), dialShutdownSignals()...)
	defer stopSignals()
	if cli.IsRelayTarget(*relay, target, sshCmd) {
		err := cli.DialRelayHost(ctx, cli.RelayHostConfig{
			Relay:     *relay,
			Target:    target,
			Port:      port,
			SSH:       sshCmd,
			Stdin:     os.Stdin,
			Stdout:    os.Stdout,
			TouchHint: ssh443.TouchHintWriter(stderr),
		})
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			fmt.Fprintln(stderr, dialErrorLine(err))
			return exitErr
		}
		return 0
	}
	dataDir := env.DataDir()
	cacheDir := env.CacheDir()
	stateDir := env.StateDir()
	khPath := knownhosts.Path(dataDir)
	targetSSH := sshresolve.ResolveTargetSSH(ctx, sshCmd, target)
	tracker := newDialSessionTracker(stateDir, target, port)
	cfg := dial.Config{
		Relay:  *relay,
		Target: target,
		Port:   port,
		Log:    stderr,
		RelayTransport: cli.NewTransport(cli.TransportConfig{
			Relay:  *relay,
			Target: target,
			Port:   port,
			SSH:    targetSSH,
		}),
		OnSync:  func() { cli.SpawnSyncWithSSH(*relay, cacheDir, stateDir, targetSSH) },
		OnRoute: tracker.UpdateRoute,
		OnHostKey: func(hostKey string) {
			if khPath == "" {
				return
			}
			if err := knownhosts.Ensure(khPath, target, port, hostKey); err != nil && !errors.Is(err, knownhosts.ErrHostKeyMismatch) {
				fmt.Fprintf(stderr, "tunn.sh: known_hosts: %v\n", err)
			}
		},
	}
	device.ApplyDialEnv(&cfg, cacheDir, stateDir)
	var dialErr error
	code := runDialSession(ctx, func(dctx context.Context) (net.Conn, error) {
		conn, err := dial.Dial(dctx, cfg)
		dialErr = err
		return conn, err
	}, tracker, os.Stdin, os.Stdout, stderr)
	if code != 0 {
		if hint := dialDeniedHostKeyHint(dialErr, targetSSH, dataDir); hint != "" {
			fmt.Fprintln(stderr, hint)
		}
	}
	return code
}

func dialDeniedHostKeyHint(err error, sshCmd []string, dataDir string) string {
	if err == nil || !isDialDeniedError(err) || !sshCmdUsesHostKey(sshCmd, dataDir) {
		return ""
	}
	return "tunn.sh: hint: this machine dialed *.tunn with its node key (host_ed25519), which may be Restricted; disable Restricted for this node in `ssh tunn.sh` ([1] nodes -> e) or the tunn.sh app to allow outbound *.tunn access"
}

func isDialDeniedError(err error) bool {
	if err == nil {
		return false
	}
	if link.ErrorCode(err) == link.ErrCodeDenied {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), link.ErrDenied)
}

func sshCmdUsesHostKey(sshCmd []string, dataDir string) bool {
	hostKeyPath := strings.TrimSpace(node.HostKeyPath(dataDir))
	if hostKeyPath == "" {
		return false
	}
	want := filepath.Clean(hostKeyPath)
	home, _ := os.UserHomeDir()
	for _, raw := range ssh443.IdentityFlags(sshCmd) {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if home != "" && (strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)) {
			p = filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(p[2:], `\`, "/")))
		}
		if filepath.Clean(p) == want {
			return true
		}
	}
	return false
}

func runDialSession(
	ctx context.Context,
	dialFn func(context.Context) (net.Conn, error),
	tracker *dialSessionTracker,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) int {
	defer tracker.Close()
	conn, err := dialFn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintln(stderr, dialErrorLine(err))
		return exitErr
	}
	tracker.EnsureWritten()
	if err := spliceStdio(ctx, conn, stdin, stdout); err != nil {
		fmt.Fprintln(stderr, dialErrorLine(err))
		return exitErr
	}
	return 0
}

const defaultHalfCloseDrainTimeout = 2 * time.Second

// spliceStdio copies OpenSSH's stdin/stdout to conn until the remote side
// closes, ctx is cancelled by a termination signal, or stdin reaches EOF on a
// resume connection. On stdin EOF for non-resume connections it half-closes
// conn (via CloseWrite when supported) and gives stdout a bounded drain window
// before closing conn so a blackholed transport cannot strand the ProxyCommand
// indefinitely after ssh exits. On resume connections, CloseWrite is a no-op so
// stdin EOF closes conn immediately (flushing frameClose via CloseWithFlush).
// It does NOT wait for the stdin copy goroutine after remote EOF: on an abrupt
// disconnect (e.g. revocation), OpenSSH will not close stdin until the
// ProxyCommand exits and closes stdout.
func spliceStdio(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	return spliceStdioWithDrain(ctx, conn, stdin, stdout, defaultHalfCloseDrainTimeout)
}

func spliceStdioWithDrain(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer, drainTimeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		closeOnce  sync.Once
		closeDone  = make(chan struct{})
		localClose atomic.Bool
	)
	closeConn := func() {
		closeOnce.Do(func() {
			defer close(closeDone)
			_ = conn.Close()
		})
		<-closeDone
	}
	defer closeConn()

	if ctx.Err() != nil {
		localClose.Store(true)
		return nil
	}
	stopCancel := context.AfterFunc(ctx, func() {
		localClose.Store(true)
		closeConn()
	})
	defer stopCancel()

	readDone := make(chan struct{})
	defer close(readDone)

	isResume := dial.IsResumeConn(conn)
	go func() {
		_, copyErr := io.Copy(conn, stdin)
		if isResume {
			if copyErr == nil {
				localClose.Store(true)
				closeConn()
			}
			return
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
			if copyErr != nil {
				return
			}
			if drainTimeout > 0 {
				timer := time.NewTimer(drainTimeout)
				defer timer.Stop()
				select {
				case <-readDone:
					return
				case <-ctx.Done():
					return
				case <-timer.C:
				}
			}
			localClose.Store(true)
			closeConn()
			return
		}
		if copyErr == nil {
			localClose.Store(true)
			closeConn()
		}
	}()

	_, err := io.Copy(stdout, conn)
	if err != nil && (localClose.Load() || ctx.Err() != nil) {
		return nil
	}
	return err
}

// dialErrorLine renders a dial failure for stderr without double-prefixing a
// message the server already stamped with "tunn.sh:". Such a message (an
// unknown/offline/denied target, surfaced through the punch or the relay) is
// printed verbatim; anything else gets the local "tunn.sh: dial:" tag.
func dialErrorLine(err error) string {
	if msg := err.Error(); strings.HasPrefix(msg, "tunn.sh:") {
		return msg
	}
	return "tunn.sh: dial: " + err.Error()
}
