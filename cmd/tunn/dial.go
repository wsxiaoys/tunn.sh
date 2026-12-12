package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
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
	if dialcli.IsRelayTarget(*relay, target, sshCmd) {
		err := dialcli.DialRelayHost(context.Background(), dialcli.RelayHostConfig{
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
	err := dial.Run(context.Background(), dial.Config{
		Relay:    *relay,
		Target:   target,
		Port:     port,
		CacheDir: cacheDir,
		StateDir: stateDir,
		Log:      stderr,
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
		RelayTransport: dialcli.NewTransport(dialcli.TransportConfig{
			Relay:  *relay,
			Target: target,
			Port:   port,
			SSH:    sshCmd,
		}),
		OnSync: func() { dialcli.SpawnSync(*relay, cacheDir, stateDir) },
	})
	if err != nil {
		fmt.Fprintln(stderr, dialErrorLine(err))
		return exitErr
	}
	return 0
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
