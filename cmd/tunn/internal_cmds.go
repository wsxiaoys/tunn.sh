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
	"syscall"
	"time"

	"tunn.sh/internal/clientsync"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/sshconfig"
)

// runSync is the internal `tunn _sync` subcommand: the background refresh
// spawned by `tunn dial`. It is best-effort; its output goes to the log (the
// caller discards stdout/stderr), never to a dial pipe.
func runSync(args []string, stderr io.Writer) int {
	fs := newFlagSet("_sync", usageSync, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	cache := fs.String("cache", env.CacheDir(), "cache directory")
	state := fs.String("state", env.StateDir(), "state directory")
	var sshArgs repeatedFlag
	fs.Var(&sshArgs, "ssh-arg", "SSH argv token (repeatable; overrides TUNN_SSH)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	sshCmd := []string(sshArgs)
	if len(sshCmd) == 0 {
		sshCmd = sshresolve.ResolveTargetSSH(context.Background(), strings.Fields(os.Getenv("TUNN_SSH")), "")
	}
	if err := clientsync.Run(context.Background(), clientsync.Config{
		Relay:    *relay,
		CacheDir: *cache,
		StateDir: *state,
		SSH:      sshCmd,
		Log:      os.Stderr,
	}); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: _sync:", err)
		return exitErr
	}
	migrateLegacyUpOnSync(*relay, *cache, *state, stderr)
	return 0
}

// runRefreshSSHConfig is the internal `tunn _refresh-ssh-config` subcommand: it
// rewrites the managed ssh config block in place from the current binary. It
// is silent on success and is invoked by the detached sync worker; it is a
// no-op when no managed block is present.
func runRefreshSSHConfig(args []string, stderr io.Writer) int {
	fs := newFlagSet("_refresh-ssh-config", usageRefreshSSHConfig, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return exitErr
	}
	if _, err := sshconfig.Refresh(filepath.Join(home, ".ssh", "config"), *relay); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: _refresh-ssh-config:", err)
		return exitErr
	}
	return 0
}

// runSSH443Bridge is the hidden `tunn _ssh443` stdio proxy: it dials the
// relay's SSH-over-HTTPS endpoint and splices the byte stream between stdio and
// the WebSocket, so stock ssh can use it as a ProxyCommand. Like a
// ProxyCommand it writes nothing to stdout beyond the SSH stream (diagnostics
// go to stderr) and exits when either side ends.
func runSSH443Bridge(args []string, stderr io.Writer) int {
	fs := newFlagSet("_ssh443", usageSSH443, stderr)
	tcpHost := fs.String("tcp-host", "", "direct TCP host to race against :443 (Happy Eyeballs)")
	tcpPort := fs.String("tcp-port", "", "direct TCP port to race against :443 (Happy Eyeballs)")
	relay := fs.String("relay", "", "relay host[:port] for lazy SSH identity lookup on :443")
	sshHost := fs.String("ssh-host", "", "SSH config host for identity resolution (defaults to --relay)")
	var ids repeatedFlag
	fs.Var(&ids, "i", "SSH identity file (repeatable; default: ssh-agent or ~/.ssh/id_ed25519)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(stderr, "usage: "+usageSSH443)
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	touchHint := ssh443.TouchHintWriter(stderr)
	var err error
	if *tcpHost != "" {
		port := *tcpPort
		if port == "" {
			port = "22"
		}
		if *relay != "" {
			err = cli.ProxySSH443Auto(ctx, cli.SSH443AutoConfig{
				Relay:      *relay,
				ConfigHost: *sshHost,
				Target:     *tcpHost,
				Port:       port,
				WSURL:      rest[0],
				Identities: ids,
				SSH:        strings.Fields(os.Getenv("TUNN_SSH")),
				Stdin:      os.Stdin,
				Stdout:     os.Stdout,
				TouchHint:  touchHint,
			})
		} else {
			err = ssh443.ProxyAutoWithOptions(ctx, net.JoinHostPort(*tcpHost, port), rest[0], ssh443.DialOptions{
				ConfigHost: *sshHost,
				Identities: ids,
				TouchHint:  touchHint,
			}, os.Stdin, os.Stdout)
		}
	} else {
		err = ssh443.ProxyWithOptions(ctx, rest[0], ssh443.DialOptions{
			Relay:      *relay,
			ConfigHost: *sshHost,
			Identities: ids,
			SSH:        strings.Fields(os.Getenv("TUNN_SSH")),
			TouchHint:  touchHint,
		}, os.Stdin, os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: ssh443:", err)
		return exitErr
	}
	return 0
}

// runSignal is the hidden `tunn _signal` subcommand: the local proxy that keeps
// one persistent `ssh -T <relay> signal` stream open and multiplexes the caller's
// resolve/punch/relay requests onto it (see internal/device/cli/signalproxy.go). With
// --warm it only ensures the detached proxy is running and returns, which the
// installers call after setup so the very first `tunn ping` is warm.
func runSignal(args []string, stderr io.Writer) int {
	fs := newFlagSet("_signal", usageSignal, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	sock := fs.String("sock", "", "Unix socket path (default: the relay's runtime socket)")
	idle := fs.Duration("idle", 0, "idle timeout before the proxy exits (default 4h; TUNN_SIGNAL_IDLE overrides)")
	warm := fs.Bool("warm", false, "only ensure the detached proxy is running, then return")
	var sshArgs repeatedFlag
	fs.Var(&sshArgs, "ssh-arg", "SSH argv token (repeatable; overrides TUNN_SSH)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *warm {
		if err := cli.WarmSignal(ctx, *relay); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: _signal --warm:", err)
			return exitErr
		}
		return 0
	}

	idleDur := *idle
	if idleDur == 0 {
		idleDur = signalIdleDefault()
	}
	sshCmd := []string(sshArgs)
	if len(sshCmd) == 0 {
		sshCmd = sshresolve.ResolveTargetSSH(ctx, strings.Fields(os.Getenv("TUNN_SSH")), "")
	}
	if err := cli.RunSignalProxy(ctx, cli.SignalProxyConfig{
		Relay: *relay,
		Sock:  *sock,
		Idle:  idleDur,
		SSH:   sshCmd,
	}); err != nil {
		// An idle exit, a network-change teardown, a retire/denied self-heal,
		// and a signal-driven shutdown are all clean, not errors.
		if errors.Is(err, cli.ErrSignalIdle) || errors.Is(err, cli.ErrSignalNetChanged) || errors.Is(err, cli.ErrSignalRetired) || errors.Is(err, cli.ErrSignalDenied) || errors.Is(err, context.Canceled) {
			return 0
		}
		fmt.Fprintln(stderr, "tunn.sh: _signal:", err)
		return exitErr
	}
	return 0
}

// signalIdleDefault resolves the signal proxy's idle timeout: TUNN_SIGNAL_IDLE
// when it parses as a duration, else the built-in default.
func signalIdleDefault() time.Duration {
	if v := strings.TrimSpace(os.Getenv("TUNN_SIGNAL_IDLE")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return cli.SignalIdleDefault
}

// repeatedFlag collects a repeatable string flag.
type repeatedFlag []string

func (r *repeatedFlag) String() string { return strings.Join(*r, ",") }
func (r *repeatedFlag) Set(v string) error {
	*r = append(*r, v)
	return nil
}
