package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"tunn.sh/internal/env"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/x/link"
)

// validateConnectShell checks whether shell names a registered muxer that is
// not installed (not found via lookPath). Unknown commands and plain shells
// return missing=false to avoid false positives.
func validateConnectShell(shell string) (prog string, missing bool) {
	trimmed := strings.TrimSpace(shell)
	if trimmed == "" {
		return "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", false
	}
	firstWord := fields[0]
	prog = muxer.ProgramName(trimmed)
	known := false
	for _, m := range muxer.All() {
		if m.Name() == prog {
			known = true
			break
		}
	}
	if !known {
		return "", false
	}
	if _, err := appDeps.LookPath(firstWord); err != nil {
		return prog, true
	}
	return prog, false
}

func reportMissingMuxer(stderr io.Writer, prog string) {
	fmt.Fprintf(stderr, "tunn.sh: muxer %q is not installed (not found in PATH)\n", prog)
	if appDeps.GOOS == "windows" {
		fmt.Fprintf(stderr, "tunn.sh: install %s first, or re-run without --shell to use the default shell\n", prog)
		return
	}
	fmt.Fprintf(stderr, "tunn.sh: install %s first, or re-run without --shell to use the login shell (%s)\n", prog, LoginShellName())
}

// runConnect onboards this machine as a node: it pins the identity and writes
// the managed ssh block, asks which command a plain login should run, installs
// the autostart daemon, and returns. The unit itself runs `tunn _daemon`.
// With -f / --foreground it runs the foreground loop directly without prompting
// or installing anything.
func runConnect(args []string, stderr io.Writer) int {
	fs := newFlagSet("connect", usageConnect, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	var foreground bool
	fs.BoolVar(&foreground, "f", false, "run in the foreground without installing a user service")
	fs.BoolVar(&foreground, "foreground", false, "run in the foreground without installing a user service")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins (asked for when installing)")
	peerRelay := fs.Bool("peer-relay", env.Bool("TUNN_PEER_RELAY", true), "serve as an in-room peer relay when reachable")
	mdnsFlag := fs.Bool("mdns", env.Bool("TUNN_MDNS", true), "advertise and discover LAN peers over mDNS")
	directPort := fs.Int("direct-port", 0, "fixed UDP port for direct links (1-65535, 0 = random; env TUNN_DIRECT_PORT)")
	inviteCode := fs.String("code", "", "room invite code (enrolls host_ed25519)")
	oidcToken := fs.String("oidc", "", "OIDC JWT enrollment token (enrolls host_ed25519)")
	nodeName := fs.String("name", "", "optional node name")
	systemFlag := fs.Bool("system", false, "install a boot-level scheduled task (Windows, requires Administrator)")
	sessionFlag := fs.Bool("session", false, "install a session-level logon task even when elevated (Windows)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	codeVal := strings.TrimSpace(*inviteCode)
	oidcVal := strings.TrimSpace(*oidcToken)
	nameVal := strings.TrimSpace(*nodeName)
	if codeVal != "" && oidcVal != "" {
		fmt.Fprintln(stderr, "tunn.sh: --code and --oidc cannot be used together")
		return exitUsage
	}
	if *systemFlag && *sessionFlag {
		fmt.Fprintln(stderr, "tunn.sh: --system and --session cannot be used together")
		return exitUsage
	}
	if (*systemFlag || *sessionFlag) && appDeps.GOOS != "windows" {
		fmt.Fprintln(stderr, "tunn.sh: --system and --session are only supported on Windows")
		return exitUsage
	}
	dPort, err := resolveDirectPort(fs, *directPort)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitUsage
	}
	shellSet := false
	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "shell":
			shellSet = true
		case "relay":
			relaySet = true
		}
	})

	cfg := nodeConfig(*relay, *shell, !*peerRelay, !*mdnsFlag, dPort)
	switch {
	case *systemFlag:
		cfg.Persist = node.PersistSystem
	case *sessionFlag:
		cfg.Persist = node.PersistSession
	}

	if prog, missing := validateConnectShell(cfg.Shell); missing {
		reportMissingMuxer(stderr, prog)
		return exitErr
	}

	var (
		enrolling    bool
		selfEnrolled bool
		enrollRes    node.EnrollResult
	)
	if codeVal != "" || oidcVal != "" {
		enrolling = true
		enrollCtx, stopEnroll := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		res, err := appDeps.EnrollNode(enrollCtx, cfg, node.EnrollOptions{
			Code:   codeVal,
			OIDC:   oidcVal,
			Name:   nameVal,
			Stderr: stderr,
		})
		stopEnroll()
		if err != nil {
			var eerr *node.EnrollError
			if !errors.As(err, &eerr) || !eerr.AlreadyReported {
				fmt.Fprintln(stderr, "tunn.sh:", err)
			}
			return exitErr
		}
		enrollRes = res
		cfg.NoSSHIdentity = enrollRes.Restricted
		cfg.HasLocalDevice = false
	} else if node.UseHostKeyActive(cfg) {
		enrollCtx, stopEnroll := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		res, didEnroll, err := appDeps.SelfEnrollNode(enrollCtx, cfg, node.SelfEnrollOptions{
			Name:   nameVal,
			Stderr: stderr,
		})
		stopEnroll()
		if err != nil {
			var eerr *node.EnrollError
			if !errors.As(err, &eerr) || !eerr.AlreadyReported {
				fmt.Fprintln(stderr, "tunn.sh:", err)
			}
			return exitErr
		}
		if didEnroll {
			enrolling = true
			selfEnrolled = true
			enrollRes = res
			cfg.NoSSHIdentity = enrollRes.Restricted
			cfg.HasLocalDevice = true
		}
	}

	if foreground {
		if appDeps.BindForegroundJob != nil {
			appDeps.BindForegroundJob()
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		supCfg := daemonSupervisorConfig{
			Mode:                   daemonModeForegroundNode,
			RelayOverride:          cfg.Server,
			RelaySet:               true,
			ShellOverride:          cfg.Shell,
			ShellSet:               true,
			PeerRelayOverride:      !cfg.NoRelay,
			PeerRelaySet:           true,
			MDNSOverride:           !cfg.NoMDNS,
			MDNSSet:                true,
			DirectPortOverride:     cfg.DirectPort,
			DirectPortSet:          true,
			NoSSHIdentityOverride:  cfg.NoSSHIdentity,
			NoSSHIdentitySet:       enrolling,
			HasLocalDeviceOverride: cfg.HasLocalDevice,
			HasLocalDeviceSet:      enrolling,
			NoPanel:                true,
			SkipLogFile:            true,
			ExtraLog:               stderr,
		}
		return runUnifiedDaemon(ctx, supCfg, stderr)
	}

	// Step 1: ask which command a plain `ssh <node>.tunn` login should run.
	// On Windows, skip the muxer picker and default directly to PowerShell
	// unless --shell was explicitly set.
	if appDeps.GOOS != "windows" && !shellSet && cfg.Shell == "" {
		chosen, interactive, err := appDeps.ChooseShell("")
		switch {
		case err != nil:
			fmt.Fprintln(stderr, "tunn.sh:", err)
			return exitErr
		case interactive:
			cfg.Shell = chosen
		default:
			fmt.Fprintf(stderr, "tunn.sh: no terminal to ask which shell; using the login shell (%s).\n", LoginShellName())
			fmt.Fprintln(stderr, "tunn.sh: pass --shell '<cmd>' to choose, e.g. --shell herdr")
		}
	}
	if prog, missing := validateConnectShell(cfg.Shell); missing {
		reportMissingMuxer(stderr, prog)
		return exitErr
	}

	// Step 2: ask what tunn.sh should set up on this machine. Cancelling here
	// exits before modifying ~/.ssh/config, skill, prefs, or installing the daemon.
	initial, _ := prefs.Load(cfg.DataDir)
	applySSH443Env(&initial)
	host, port := link.SplitRelayHostPort(cfg.Server)
	chosen, interactive, cancelled, err := appDeps.ChooseSetup(initial, setupContext{Relay: host, Port: port})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitErr
	}
	if cancelled {
		fmt.Fprintln(stderr, "tunn.sh: cancelled")
		return exitErr
	}
	updatedPrefs, err := prefs.Update(cfg.DataDir, func(cur *prefs.Prefs) error {
		cur.SSHConfig = chosen.SSHConfig
		cur.Skill = chosen.Skill
		cur.AutoUpdate = chosen.AutoUpdate
		cur.SSH443 = chosen.SSH443
		if relaySet {
			cur.Relay = strings.TrimSpace(*relay)
		}
		cur.DaemonManaged = true
		cur.Node.Enabled = true
		cur.Node.Shell = cfg.Shell
		cur.Node.PeerRelay = !cfg.NoRelay
		cur.Node.MDNS = !cfg.NoMDNS
		cur.Node.DirectPort = cfg.DirectPort
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: prefs:", err)
		return exitErr
	}
	if enrolling {
		cfg.NoSSHIdentity = enrollRes.Restricted
		cfg.HasLocalDevice = selfEnrolled || updatedPrefs.Device.Enabled
	} else {
		cfg.HasLocalDevice = updatedPrefs.Device.Enabled
	}

	var sshStatus string
	if chosen.SSHConfig {
		// Pin the identity and define `Host *.tunn` in ~/.ssh/config so the
		// skill's short `ssh <name>.tunn` form works for a tool (M8).
		var sshErr error
		if !enrolling && node.IsDefaultSSH(cfg.SSH) {
			_, sshErr = node.EnsureSSHConfigForHostKey(cfg)
		} else {
			_, sshErr = node.InstallSSHConfig(cfg)
		}
		if sshErr != nil {
			fmt.Fprintln(stderr, "tunn.sh: ssh config:", sshErr)
		}
		sshStatus = "~/.ssh/config.d/tunn.conf (Host *.tunn)"
	} else {
		sshStatus = "off"
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if removed, err := sshconfig.Remove(filepath.Join(home, ".ssh", "config")); err != nil {
				fmt.Fprintln(stderr, "tunn.sh: ssh config:", err)
			} else if removed {
				sshStatus = "removed"
			}
		}
	}

	var skillStatus string
	if chosen.Skill {
		skillStatus = "~/.agents/skills/tunn"
		if claudeDirExists() {
			skillStatus += " (+ ~/.claude/skills/tunn)"
		}
	} else {
		skillStatus = "off"
		if removed, err := skill.Uninstall(); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: skill:", err)
		} else if removed {
			skillStatus = "removed"
		}
	}

	autoStatus := "off"
	if chosen.AutoUpdate {
		autoStatus = "enabled"
	}

	if err := node.CheckIdentity(cfg); err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitErr
	}

	ready, err := ensureDaemonReady(daemonReadyOpts{
		Config: func() node.Config { return cfg },
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: daemon:", err)
		return exitErr
	}
	res, alreadyRunning := ready.Install, ready.AlreadyRunning
	if alreadyRunning {
		if err := ready.Client.nodeReload(context.Background()); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: reload node:", err)
			return exitErr
		}
	}
	what := "the login shell (" + LoginShellName() + ")"
	reinstall := "ssh tunn.sh connect | sh"
	if appDeps.GOOS == "windows" {
		reinstall = "ssh tunn.sh connect --ps1 | Out-String | iex"
	}
	if cfg.Shell != "" {
		what = cfg.Shell
		if appDeps.GOOS == "windows" {
			reinstall = "ssh tunn.sh connect --ps1 --shell '" + cfg.Shell + "' | Out-String | iex"
		} else {
			reinstall = "ssh tunn.sh connect --shell '" + cfg.Shell + "' | sh"
		}
	}
	githubStarLine := maybeStarGitHubRepo(cfg.DataDir, initial, chosen, interactive)
	var tail strings.Builder
	fmt.Fprintf(&tail, "  `ssh <node>.tunn` runs: %s\n", what)
	fmt.Fprintf(&tail, "  ssh config   %s\n", sshStatus)
	fmt.Fprintf(&tail, "  agent skill  %s\n", skillStatus)
	fmt.Fprintf(&tail, "  auto update  %s\n", autoStatus)
	if chosen.SSH443 {
		tail.WriteString("  ssh 443      always\n")
	}
	if githubStarLine != "" {
		tail.WriteString(githubStarLine)
	}
	if enrolling || cfg.NoSSHIdentity {
		if cfg.NoSSHIdentity {
			tail.WriteString("  access       restricted (inbound only — cannot SSH to other nodes; change in `ssh tunn.sh`)\n")
		} else {
			tail.WriteString("  access       full peer (can SSH to other nodes via host_ed25519)\n")
		}
	}
	tail.WriteString("  manage       tunn status · tunn logs · tunn disconnect\n")
	tail.WriteString("  phone        " + phoneAppSummaryLine + "\n")
	fmt.Fprintf(&tail, "  re-install   %s\n", reinstall)

	if res.Fallback {
		noMgr := "no systemd --user / launchd here"
		if appDeps.GOOS == "windows" {
			noMgr = "no Windows Task Scheduler here"
		}
		if res.FallbackReason != "" {
			noMgr = res.FallbackReason
		}
		if alreadyRunning {
			fmt.Fprintf(stderr, "✔ reloaded node (background mode)\n"+
				"  %s, so the daemon runs detached (log: %s)\n"+
				"%s",
				noMgr, filepath.Join(cfg.StateDir, "daemon.log"), tail.String())
			return 0
		}
		fmt.Fprintf(stderr, "✔ installed (background mode)\n"+
			"  %s, so the node daemon runs detached (log: %s)\n"+
			"  survives this shell/logout · does NOT survive a container restart\n"+
			"  to also survive a restart, start it from your entrypoint / startup hook:\n"+
			"    %s\n"+
			"%s",
			noMgr, filepath.Join(cfg.StateDir, "daemon.log"), res.Command, tail.String())
		return 0
	}
	startDesc := "starts at login · reconnects automatically"
	switch {
	case res.System || res.Linger:
		startDesc = "starts at boot · survives sign-out · reconnects automatically"
	case res.LingerDisabled:
		startDesc = "starts at login · stops when you log out · reconnects automatically"
	}
	fmt.Fprintf(stderr, "✔ installed %s\n"+
		"  %s\n"+
		"%s",
		res.Path, startDesc, tail.String())
	return 0
}

// runDaemon runs the unified `tunn _daemon` supervisor in the foreground: it is
// what the installed autostart unit runs (`tunn _daemon …`). It hosts the
// Control Plane (daemon.sock + optional 127.0.0.1:<panel_port>), Node
// subsystem, Device subsystem, and built-in SignalMux under a single process
// flock ($TUNN_STATE/daemon.pid).
func runDaemon(args []string, stderr io.Writer) int {
	fs := newFlagSet("_daemon", usageDaemonInternal, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins")
	peerRelay := fs.Bool("peer-relay", env.Bool("TUNN_PEER_RELAY", true), "serve as an in-room peer relay when reachable")
	mdnsFlag := fs.Bool("mdns", env.Bool("TUNN_MDNS", true), "advertise and discover LAN peers over mDNS")
	directPort := fs.Int("direct-port", 0, "fixed UDP port for direct links (1-65535, 0 = random; env TUNN_DIRECT_PORT)")
	port := fs.Int("port", appDeps.DefaultPort, "loopback port for the local panel and browser proxy")
	noPanel := fs.Bool("no-panel", false, "disable the loopback HTTP panel listener (daemon.sock remains active)")
	logPath := fs.String("log", "", "append daemon logs to this file (used by Windows Task Scheduler)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	dPort, err := resolveDirectPort(fs, *directPort)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitUsage
	}

	var supCfg daemonSupervisorConfig
	supCfg.RelayOverride = *relay
	supCfg.ShellOverride = *shell
	supCfg.PeerRelayOverride = *peerRelay
	supCfg.MDNSOverride = *mdnsFlag
	supCfg.DirectPortOverride = dPort
	supCfg.PanelPortOverride = *port
	supCfg.NoPanel = *noPanel
	supCfg.LogPath = *logPath

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "relay":
			supCfg.RelaySet = true
		case "shell":
			supCfg.ShellSet = true
		case "peer-relay":
			supCfg.PeerRelaySet = true
		case "mdns":
			supCfg.MDNSSet = true
		case "direct-port":
			supCfg.DirectPortSet = true
		case "port":
			supCfg.PanelPortSet = true
		}
	})
	if supCfg.PanelPortSet && (*port < 1 || *port > 65534) {
		fmt.Fprintf(stderr, "tunn.sh: _daemon: invalid --port %d\n", *port)
		return exitUsage
	}

	if *logPath != "" {
		// Windows Task Scheduler XML cannot carry environment variables, so
		// when TUNN_STATE is unset and --log points at <stateDir>/daemon.log,
		// derive TUNN_STATE from the log directory so daemon.pid, daemon.sock,
		// and daemon.log stay co-located.
		if os.Getenv("TUNN_STATE") == "" && strings.EqualFold(filepath.Base(*logPath), "daemon.log") {
			if dir := filepath.Dir(*logPath); dir != "" && dir != "." && filepath.IsAbs(dir) {
				_ = os.Setenv("TUNN_STATE", dir)
			}
		}
		detachDaemonConsole()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runUnifiedDaemon(ctx, supCfg, stderr)
}

// resolveDirectPort resolves the direct UDP listen port from --direct-port and
// TUNN_DIRECT_PORT. The flag wins when explicitly passed; otherwise a non-empty
// TUNN_DIRECT_PORT env var is parsed. Valid values are 0 (ephemeral/random) and
// 1-65535 (fixed port).
func resolveDirectPort(fs *flag.FlagSet, flagVal int) (int, error) {
	flagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "direct-port" {
			flagSet = true
		}
	})
	port := flagVal
	source := "--direct-port"
	if !flagSet {
		raw := strings.TrimSpace(os.Getenv("TUNN_DIRECT_PORT"))
		if raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil {
				return 0, fmt.Errorf("invalid TUNN_DIRECT_PORT %q: must be an integer 0-65535", raw)
			}
			port = v
			source = "TUNN_DIRECT_PORT"
		}
	}
	if port < 0 || port > 65535 {
		return 0, fmt.Errorf("invalid %s %d: must be 0 (random) or 1-65535", source, port)
	}
	return port, nil
}

// nodeConfig builds the node.Config shared by `connect` (install) and `_daemon`
// (foreground loop): the server, the ssh command and the cache/state/data dirs
// from the environment, the login-shell command, and the optional fixed direct
// UDP listen port.
func nodeConfig(relay, shell string, noRelay, noMDNS bool, directPort int) node.Config {
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	return node.Config{
		Server:     relay,
		SSH:        sshCmd,
		CacheDir:   env.CacheDir(),
		StateDir:   env.StateDir(),
		DataDir:    env.DataDir(),
		ConfigDir:  env.ConfigDir(),
		Shell:      strings.TrimSpace(shell),
		NoRelay:    noRelay,
		NoMDNS:     noMDNS,
		DirectPort: directPort,
		Log:        os.Stderr,
	}
}
