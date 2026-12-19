package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/webproxy"
)

// The caller-side `tunn up` / `tunn down` / `tunn _up` device runtime: one
// loopback http.Server hosting the embedded local UI, LocalAPI (/v1/status,
// /v1/web, /v1/logs), PAC endpoint (/proxy.pac), and the runtime-toggleable
// `*.tunn` HTTP/CONNECT proxy (internal/webproxy), alongside the persistent
// `_signal` Unix socket supervisor (internal/device/cli).
const (
	// upUnitName / upLaunchLabel name the installed user service. They are
	// distinct from the node daemon's (`tunn` / `sh.tunn.client`) so a machine
	// can be both a node and a desktop device.
	upUnitName    = "tunn-up"
	upLaunchLabel = "sh.tunn.up"

	// upDefaultRelay is the relay `_up` resolves node names against.
	upDefaultRelay = "tunn.sh"

	// upReadyTimeout bounds how long `tunn up` waits for the freshly started
	// service's LocalAPI to answer.
	upReadyTimeout = 5 * time.Second
	upReadyPoll    = 100 * time.Millisecond

	// upProbeTimeout bounds the liveness / status probe `tunn status` and the
	// ready wait use.
	upProbeTimeout = 500 * time.Millisecond

	// upShutdownWait bounds how long `_up` waits for the `_signal` supervisor
	// to unwind after its context is cancelled.
	upShutdownWait = 2 * time.Second

	// upLogRingCap is the number of recent log lines retained in memory for
	// `GET /v1/logs`.
	upLogRingCap      = 1000
	upDefaultLogLines = 200

	// Short-lived in-memory Host-rejection prompt bounds.
	rewritePromptTTL  = 5 * time.Minute
	maxRewritePrompts = 32
)

// upState is the runtime port-discovery file stored in $TUNN_STATE/up.json.
// Persistent browser-proxy settings live in $TUNN_DATA/prefs.json.
type upState struct {
	Port int `json:"port"`
}

// upPACStatePath is the file sysproxy records its changes in. The filename
// stays `web-pac.json` across the upgrade so a PAC applied before the upgrade
// is still restorable by `tunn down`.
func upPACStatePath() string { return filepath.Join(env.StateDir(), "web-pac.json") }

// upStatePath is the device runtime state file ($TUNN_STATE/up.json).
func upStatePath() string { return filepath.Join(env.StateDir(), "up.json") }

// upLogPath is the default device runtime log file ($TUNN_STATE/up.log).
func upLogPath() string { return filepath.Join(env.StateDir(), "up.log") }

func loadUpState(path string) (upState, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return upState{}, false, nil
		}
		return upState{}, false, err
	}
	var st upState
	if err := json.Unmarshal(b, &st); err != nil {
		return upState{}, false, err
	}
	return st, true, nil
}

func saveUpState(path string, st upState) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(dir, ".up-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// ── CLI entrypoints ─────────────────────────────────────────────────────────

// runUp implements `tunn up [--port 22879] [--relay <host[:port]>] [-f|--foreground] [--no-open]`.
func runUp(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("up", usageUp, stderr)
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
	relay := fs.String("relay", upDefaultRelay, "tunn.sh relay address (host or host:port)")
	var foreground bool
	fs.BoolVar(&foreground, "f", false, "run in the foreground without installing a user service")
	fs.BoolVar(&foreground, "foreground", false, "run in the foreground without installing a user service")
	noOpen := fs.Bool("no-open", false, "do not open the local panel in the browser")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageUp)
		return exitUsage
	}
	if *port < 1 || *port > 65534 {
		fmt.Fprintf(stderr, "tunn.sh: up: invalid --port %d\n", *port)
		return exitUsage
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	exitAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(upExitPort(*port)))

	if foreground {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		cfg := upDaemonConfig{
			Addr:       addr,
			Relay:      *relay,
			Log:        stderr,
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady: func(bound string) {
				panelURL := "http://" + bound + "/"
				fmt.Fprintln(stdout, "✔ tunn up (foreground)")
				fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
				fmt.Fprintf(stdout, "  pac:     http://%s%s\n", bound, webproxy.PACPath)
				fmt.Fprintf(stdout, "  proxy:   %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
				if !*noOpen && !upIsHeadless() {
					go func() { _ = upOpenBrowser(panelURL) }()
				}
			},
		}
		return serveUp(ctx, cfg, stderr)
	}

	exe, err := upExecutable()
	if err != nil || exe == "" {
		fmt.Fprintln(stderr, "tunn.sh: up: cannot resolve the tunn executable:", err)
		return exitErr
	}

	path, mode, err := installUpService(exe, *port, *relay, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: up:", err)
		return exitErr
	}
	if err := upWaitReady(addr, upReadyTimeout); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: up: installed %s (%s) but http://%s/v1/status is not answering: %v\n",
			mode, path, addr, err)
		return exitErr
	}

	panelURL := "http://" + addr + "/"
	pacURL := "http://" + addr + webproxy.PACPath
	fmt.Fprintln(stdout, "✔ tunn up")
	fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
	fmt.Fprintf(stdout, "  pac:     %s\n", pacURL)
	fmt.Fprintf(stdout, "  proxy:   %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
	fmt.Fprintf(stdout, "  service: %s (%s)\n", mode, path)

	if !*noOpen && !upIsHeadless() {
		_ = upOpenBrowser(panelURL)
	}
	return 0
}

// runDown implements `tunn down`: restores the system PAC tunn applied, stops
// and removes the user service, and returns to no-service mode. Idempotent.
func runDown(args []string, stderr io.Writer) int {
	fs := newFlagSet("down", usageDown, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageDown)
		return exitUsage
	}
	restored, skipped, err := upRestorePAC(upPACStatePath())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: down: system PAC:", err)
		return exitErr
	}
	for _, s := range restored {
		fmt.Fprintln(stderr, "tunn.sh: restored system PAC on "+s)
	}
	for _, s := range skipped {
		fmt.Fprintln(stderr, "tunn.sh: left "+s+" alone (changed since tunn applied it)")
	}
	actions, err := uninstallUpService()
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: down:", err)
		return exitErr
	}
	stateRemoved := os.Remove(upStatePath()) == nil
	if len(actions) == 0 && len(restored) == 0 && len(skipped) == 0 && !stateRemoved {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already down")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: tunn down")
	return 0
}

// runUpDaemon is the hidden `tunn _up` subcommand: the foreground device
// runtime the installed user service executes.
func runUpDaemon(args []string, stderr io.Writer) int {
	fs := newFlagSet("_up", usageUpInternal, stderr)
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
	relay := fs.String("relay", upDefaultRelay, "tunn.sh relay address (host or host:port)")
	logPath := fs.String("log", "", "append daemon logs to this file instead of the default state log")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageUpInternal)
		return exitUsage
	}
	if *port < 1 || *port > 65534 {
		fmt.Fprintf(stderr, "tunn.sh: _up: invalid --port %d\n", *port)
		return exitUsage
	}

	targetLog := upLogPath()
	if *logPath != "" {
		targetLog = *logPath
		upDetachConsole()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := upDaemonConfig{
		Addr:    net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		Relay:   *relay,
		LogPath: targetLog,
	}
	return serveUp(ctx, cfg, stderr)
}
