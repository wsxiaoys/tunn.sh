package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/webproxy"
)

// The caller-side `tunn up` / `tunn down` commands, backed by the unified
// `tunn _daemon` supervisor (including foreground device mode for `tunn up -f`).
const (
	// upDefaultRelay is the default relay address when unset in prefs.json.
	upDefaultRelay = prefs.DefaultRelay

	// upReadyTimeout bounds how long `tunn up` waits for the freshly started
	// daemon's LocalAPI to answer.
	upReadyTimeout = 5 * time.Second
	upReadyPoll    = 100 * time.Millisecond

	// upProbeTimeout bounds the liveness / status probe `tunn status` and the
	// ready wait use.
	upProbeTimeout = 500 * time.Millisecond

	// upShutdownWait bounds how long shutdown waits for subsystems to unwind.
	upShutdownWait = 2 * time.Second

	// upLogRingCap is the number of recent log lines retained in memory for
	// `GET /v1/logs`.
	upLogRingCap      = 1000
	upDefaultLogLines = 200

	// Short-lived in-memory Host-rejection prompt bounds.
	rewritePromptTTL  = 5 * time.Minute
	maxRewritePrompts = 32
)

// upPACStatePath is the file sysproxy records its changes in. The filename
// stays `web-pac.json` across the upgrade so a PAC applied before the upgrade
// is still restorable by `tunn down`.
func upPACStatePath() string { return filepath.Join(env.StateDir(), "web-pac.json") }

// ── CLI entrypoints ─────────────────────────────────────────────────────────

// runUp implements `tunn up [--port 22879] [--relay <host[:port]>] [-f|--foreground] [--no-open]`.
func runUp(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("up", usageUp, stderr)
	port := fs.Int("port", appDeps.DefaultPort, "loopback port for the local panel and browser proxy")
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

	portSet := false
	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			portSet = true
		case "relay":
			relaySet = true
		}
	})

	dataDir := env.DataDir()
	p, _ := prefs.Load(dataDir)
	effPort := *port
	if !portSet && p.PanelPort >= 1 && p.PanelPort <= 65534 {
		effPort = p.PanelPort
	}
	effRelay := strings.TrimSpace(*relay)
	if !relaySet && strings.TrimSpace(p.Relay) != "" {
		effRelay = p.EffectiveRelay()
	}
	if effRelay == "" {
		effRelay = upDefaultRelay
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(effPort))
	exitAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(upExitPort(effPort)))

	if foreground {
		if appDeps.BindForegroundJob != nil {
			appDeps.BindForegroundJob()
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		supCfg := daemonSupervisorConfig{
			Mode:              daemonModeForegroundDevice,
			RelayOverride:     effRelay,
			RelaySet:          true,
			PanelPortOverride: effPort,
			PanelPortSet:      true,
			LogPath:           daemonLogFilePath(),
			ExtraLog:          stderr,
			OnReady: func(bound, _ string) {
				panelURL := "http://" + bound + "/"
				fmt.Fprintln(stdout, "✔ tunn up (foreground)")
				fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
				fmt.Fprintf(stdout, "  pac:     http://%s%s\n", bound, webproxy.PACPath)
				fmt.Fprintf(stdout, "  proxy:   %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
				if !*noOpen && !appDeps.IsHeadless() {
					go func() { _ = appDeps.OpenBrowser(panelURL) }()
				}
			},
		}
		return runUnifiedDaemon(ctx, supCfg, stderr)
	}

	if appDeps.isWindowsSystemDaemon() {
		fmt.Fprintln(stderr, "tunn.sh: up:", windowsSystemDeviceErr)
		return exitErr
	}

	// When the unified daemon is already live on daemon.sock with a matching
	// binary, dc.deviceStart() owns persisting device.enabled=true under its
	// flock-backed update, so only flush explicit --relay / --port overrides
	// here. When starting fresh or restarting a stale daemon, persist
	// device.enabled=true first so the new daemon boots Device.
	ready, err := ensureDaemonReady(daemonReadyOpts{
		PreparePrefs: func(matched bool) error {
			if matched && !relaySet && !portSet {
				return nil
			}
			updated, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
				if !matched {
					cur.DaemonManaged = true
					cur.Device.Enabled = true
				}
				if relaySet {
					cur.Relay = effRelay
				}
				if portSet {
					cur.PanelPort = effPort
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("prefs: %w", err)
			}
			p = updated
			return nil
		},
		Config: func() node.Config {
			return nodeConfig(effRelay, p.Node.Shell, !p.Node.PeerRelay, !p.Node.MDNS, p.Node.DirectPort)
		},
		WaitReady: func(res node.InstallResult) error {
			if err := appDeps.WaitUpReady(addr, upReadyTimeout); err != nil {
				return fmt.Errorf("installed daemon (%s) but http://%s/v1/status is not answering: %w",
					res.Path, addr, err)
			}
			return nil
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: up:", err)
		return exitErr
	}

	cfg, res := ready.Config, ready.Install
	if ready.AlreadyRunning {
		startResp, err := ready.Client.deviceStart(context.Background())
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: up:", err)
			return exitErr
		}
		if startResp.Listen != "" {
			addr = startResp.Listen
		}
		if startResp.ExitListen != "" {
			exitAddr = startResp.ExitListen
		}
	}

	mode := "service"
	if st := node.Status(cfg); st.Mode != "" && st.Mode != "none" {
		mode = st.Mode
	} else if res.Fallback {
		mode = "detached"
	}

	panelURL := "http://" + addr + "/"
	pacURL := "http://" + addr + webproxy.PACPath
	fmt.Fprintln(stdout, "✔ tunn up")
	fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
	fmt.Fprintf(stdout, "  pac:     %s\n", pacURL)
	fmt.Fprintf(stdout, "  proxy:   %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
	if res.Path != "" {
		fmt.Fprintf(stdout, "  service: %s (%s)\n", mode, res.Path)
	} else {
		fmt.Fprintf(stdout, "  service: %s\n", mode)
	}

	if !*noOpen && !appDeps.IsHeadless() {
		_ = appDeps.OpenBrowser(panelURL)
	}
	return 0
}

// runDown implements `tunn down`: stops the Device subsystem (restoring OS PAC
// and closing 22880), sets `prefs.device.enabled = false`, and uninstalls the
// single OS service once Node is also disabled. Idempotent.
func runDown(args []string, stderr io.Writer) int {
	fs := newFlagSet("down", usageDown, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageDown)
		return exitUsage
	}

	dataDir := env.DataDir()
	p, _ := prefs.Load(dataDir)
	_, prefsExistsErr := os.Stat(prefs.Path(dataDir))
	hadDevicePref := p.Device.Enabled
	var restored, skipped []string

	res, err := stopDaemonSubsystem(context.Background(), daemonStopOpts{
		StopOnline: func(ctx context.Context, dc *daemonClient) (subsystemSummary, error) {
			stopResp, err := dc.deviceStop(ctx)
			if err != nil {
				return subsystemSummary{}, err
			}
			restored = stopResp.Restored
			skipped = stopResp.Skipped
			return stopResp.subsystemSummary, nil
		},
		StopOffline: func() (subsystemSummary, error) {
			var err error
			restored, skipped, err = appDeps.Daemon.RestorePAC(upPACStatePath())
			if err != nil {
				return subsystemSummary{}, fmt.Errorf("system PAC: %w", err)
			}
			cur := p
			if hadDevicePref || prefsExistsErr == nil {
				updated, err := prefs.Update(dataDir, func(pr *prefs.Prefs) error {
					pr.DaemonManaged = true
					pr.Device.Enabled = false
					return nil
				})
				if err != nil {
					return subsystemSummary{}, fmt.Errorf("prefs: %w", err)
				}
				cur = updated
			}
			return subsystemSummaryFromPrefs(cur), nil
		},
		AfterStop: func(bool) {
			for _, s := range restored {
				fmt.Fprintln(stderr, "tunn.sh: restored system PAC on "+s)
			}
			for _, s := range skipped {
				fmt.Fprintln(stderr, "tunn.sh: left "+s+" alone (changed since tunn applied it)")
			}
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: down:", err)
		return exitErr
	}

	if res.KeptAlive {
		fmt.Fprintf(stderr, "tunn.sh: device stopped (%s)\n", formatRemainingSubsystems(res.Summary))
		return 0
	}

	if len(res.Actions) == 0 && len(restored) == 0 && len(skipped) == 0 && !res.DaemonLive && !hadDevicePref {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already down")
		return 0
	}
	for _, a := range res.Actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: tunn down")
	return 0
}
