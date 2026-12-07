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
	"tunn.sh/internal/dial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443"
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
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if err := clientsync.Run(context.Background(), clientsync.Config{
		Relay:    *relay,
		CacheDir: *cache,
		StateDir: *state,
		SSH:      strings.Fields(os.Getenv("TUNN_SSH")),
		Log:      os.Stderr,
	}); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: _sync:", err)
		return exitErr
	}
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

// runInstallSSHConfig is the internal `tunn _install-ssh-config` subcommand: it
// atomically installs or updates the managed ~/.ssh/config block (UTF-8 without
// BOM, LF endings) pointing at the stable cache binary path. Invoked by the
// PowerShell bootstrapper so Go owns config editing.
func runInstallSSHConfig(args []string, stderr io.Writer) int {
	fs := newFlagSet("_install-ssh-config", usageInstallSSHConfig, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay host")
	port := fs.String("port", "", "tunn.sh relay SSH port (omitted when 22)")
	dialMode := fs.Bool("dial", true, "install the tunn dial ProxyCommand (--dial=false writes a ProxyJump instead)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: "+usageInstallSSHConfig)
		return exitUsage
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		fmt.Fprintln(stderr, "tunn.sh: _install-ssh-config: cannot determine home directory")
		return exitErr
	}
	host, portVal := *relay, *port
	if portVal == "" {
		if h, p, err := net.SplitHostPort(host); err == nil {
			host, portVal = h, p
		}
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	binPath := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	if _, err := sshconfig.Install(cfgPath, host, portVal, "", *dialMode, binPath); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: _install-ssh-config:", err)
		return exitErr
	}
	fmt.Fprintf(stderr, "tunn.sh: installed the ssh config block in %s\n", cfgPath)
	return 0
}

// runSSH443Bridge is the hidden `tunn _ssh443` stdio proxy: it dials the
// relay's SSH-over-HTTPS endpoint and splices the byte stream between stdio and
// the WebSocket, so stock ssh can use it as a ProxyCommand. Like a
// ProxyCommand it writes nothing to stdout beyond the SSH stream (diagnostics
// go to stderr) and exits when either side ends.
func runSSH443Bridge(args []string, stderr io.Writer) int {
	fs := newFlagSet("_ssh443", usageSSH443, stderr)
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
	if err := ssh443.Proxy(ctx, rest[0], ids, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: ssh443:", err)
		return exitErr
	}
	return 0
}

// runSignal is the hidden `tunn _signal` subcommand: the local proxy that keeps
// one persistent `ssh -T <relay> signal` stream open and multiplexes the caller's
// resolve/punch/relay requests onto it (see internal/dial/signalproxy.go). With
// --warm it only ensures the detached proxy is running and returns, which the
// installers call after setup so the very first `tunn ping` is warm.
func runSignal(args []string, stderr io.Writer) int {
	fs := newFlagSet("_signal", usageSignal, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	sock := fs.String("sock", "", "Unix socket path (default: the relay's runtime socket)")
	idle := fs.Duration("idle", 0, "idle timeout before the proxy exits (default 4h; TUNN_SIGNAL_IDLE overrides)")
	warm := fs.Bool("warm", false, "only ensure the detached proxy is running, then return")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}

	if *warm {
		if err := dial.WarmSignal(*relay); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: _signal --warm:", err)
			return exitErr
		}
		return 0
	}

	idleDur := *idle
	if idleDur == 0 {
		idleDur = signalIdleDefault()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dial.RunSignalProxy(ctx, dial.SignalProxyConfig{
		Relay: *relay,
		Sock:  *sock,
		Idle:  idleDur,
		SSH:   strings.Fields(os.Getenv("TUNN_SSH")),
	}); err != nil {
		// An idle exit, a network-change teardown and a signal-driven shutdown
		// are all clean, not errors.
		if errors.Is(err, dial.ErrSignalIdle) || errors.Is(err, dial.ErrSignalNetChanged) || errors.Is(err, context.Canceled) {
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
	return dial.SignalIdleDefault
}

// repeatedFlag collects a repeatable string flag.
type repeatedFlag []string

func (r *repeatedFlag) String() string { return strings.Join(*r, ",") }
func (r *repeatedFlag) Set(v string) error {
	*r = append(*r, v)
	return nil
}
