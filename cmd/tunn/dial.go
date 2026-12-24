package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/knownhosts"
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
	if cli.IsRelayTarget(*relay, target, sshCmd) {
		err := cli.DialRelayHost(context.Background(), cli.RelayHostConfig{
			Relay:  *relay,
			Target: target,
			Port:   port,
			SSH:    sshCmd,
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
		})
		if err != nil {
			fmt.Fprintln(stderr, dialErrorLine(err))
			return exitErr
		}
		return 0
	}
	cacheDir := env.CacheDir()
	stateDir := env.StateDir()
	khPath := knownhosts.Path(env.DataDir())
	tracker := newDialSessionTracker(stateDir, target, port)
	defer tracker.Close()
	cfg := dial.Config{
		Relay:  *relay,
		Target: target,
		Port:   port,
		Log:    stderr,
		RelayTransport: cli.NewTransport(cli.TransportConfig{
			Relay:  *relay,
			Target: target,
			Port:   port,
			SSH:    sshCmd,
		}),
		OnSync:  func() { cli.SpawnSync(*relay, cacheDir, stateDir) },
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
	conn, err := dial.Dial(context.Background(), cfg)
	if err != nil {
		fmt.Fprintln(stderr, dialErrorLine(err))
		return exitErr
	}
	tracker.EnsureWritten()
	if err := spliceStdio(conn, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(stderr, dialErrorLine(err))
		return exitErr
	}
	return 0
}

// spliceStdio copies OpenSSH's stdin/stdout to conn until the remote side
// closes. On stdin EOF it half-closes conn (via CloseWrite when supported). It
// does NOT wait for the stdin copy goroutine after remote EOF: on an abrupt
// disconnect (e.g. revocation), OpenSSH will not close stdin until the
// ProxyCommand exits and closes stdout.
func spliceStdio(conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	defer conn.Close()
	go func() {
		_, _ = io.Copy(conn, stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	_, err := io.Copy(stdout, conn)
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
