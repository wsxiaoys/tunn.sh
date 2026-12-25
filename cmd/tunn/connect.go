package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"tunn.sh/internal/env"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/x/link/listener"
)

// Test seams for runConnect / runDaemon.
var (
	chooseShell   = ChooseShell
	installDaemon = node.InstallDaemon
	runNode       = node.Run
	connectGOOS   = runtime.GOOS
	lookPath      = exec.LookPath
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
	if _, err := lookPath(firstWord); err != nil {
		return prog, true
	}
	return prog, false
}

func reportMissingMuxer(stderr io.Writer, prog string) {
	fmt.Fprintf(stderr, "tunn.sh: muxer %q is not installed (not found in PATH)\n", prog)
	if connectGOOS == "windows" {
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
	systemFlag := fs.Bool("system", false, "install a boot-level scheduled task (Windows, requires Administrator)")
	sessionFlag := fs.Bool("session", false, "install a session-level logon task even when elevated (Windows)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *systemFlag && *sessionFlag {
		fmt.Fprintln(stderr, "tunn.sh: --system and --session cannot be used together")
		return exitUsage
	}
	if (*systemFlag || *sessionFlag) && connectGOOS != "windows" {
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

	if foreground {
		return runDaemonLoop(cfg, stderr, true)
	}

	// Step 1: ask which command a plain `ssh <node>.tunn` login should run.
	// On Windows, skip the muxer picker and default directly to PowerShell
	// unless --shell was explicitly set.
	if connectGOOS != "windows" && !shellSet && cfg.Shell == "" {
		chosen, interactive, err := chooseShell("")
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
	host, port := splitRelayHostPort(cfg.Server)
	chosen, _, cancelled, err := chooseSetup(initial, setupContext{Relay: host, Port: port})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitErr
	}
	if cancelled {
		fmt.Fprintln(stderr, "tunn.sh: cancelled")
		return exitErr
	}
	if relaySet {
		chosen.Relay = strings.TrimSpace(*relay)
	}
	chosen.Node.Enabled = true
	chosen.Node.Shell = cfg.Shell
	chosen.Node.PeerRelay = !cfg.NoRelay
	chosen.Node.MDNS = !cfg.NoMDNS
	chosen.Node.DirectPort = cfg.DirectPort
	if err := prefs.Save(cfg.DataDir, chosen); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: prefs:", err)
		return exitErr
	}

	var sshStatus string
	if chosen.SSHConfig {
		// Pin the identity and define `Host *.tunn` in ~/.ssh/config so the
		// skill's short `ssh <name>.tunn` form works for a tool (M8).
		if _, err := node.InstallSSHConfig(cfg); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: ssh config:", err)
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

	bin := filepath.Join(cfg.CacheDir, selfupdate.BinaryNameFor(connectGOOS))
	if _, err := os.Stat(bin); err != nil {
		if exe, err := os.Executable(); err == nil {
			bin = exe
		}
	}
	res, alreadyRunning, err := ensureDaemon(cfg, bin)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: daemon:", err)
		return exitErr
	}
	if alreadyRunning {
		if err := newDaemonClient(daemonSockPath()).nodeReload(context.Background()); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: reload node:", err)
			return exitErr
		}
	}
	what := "the login shell (" + LoginShellName() + ")"
	reinstall := "ssh tunn.sh connect | sh"
	if connectGOOS == "windows" {
		reinstall = "ssh tunn.sh connect --ps1 | Out-String | iex"
	}
	if cfg.Shell != "" {
		what = cfg.Shell
		if connectGOOS == "windows" {
			reinstall = "ssh tunn.sh connect --ps1 --shell '" + cfg.Shell + "' | Out-String | iex"
		} else {
			reinstall = "ssh tunn.sh connect --shell '" + cfg.Shell + "' | sh"
		}
	}
	ssh443Line := ""
	if chosen.SSH443 {
		ssh443Line = "  ssh 443      always\n"
	}
	if res.Fallback {
		noMgr := "no systemd --user / launchd here"
		if connectGOOS == "windows" {
			noMgr = "no Windows Task Scheduler here"
		}
		if alreadyRunning {
			fmt.Fprintf(stderr, "✔ reloaded node (background mode)\n"+
				"  %s, so the daemon runs detached (log: %s)\n"+
				"  `ssh <node>.tunn` runs: %s\n"+
				"  ssh config   %s\n"+
				"  agent skill  %s\n"+
				"  auto update  %s\n"+
				"%s"+
				"  re-install without prompts: %s\n",
				noMgr, filepath.Join(cfg.StateDir, "daemon.log"), what, sshStatus, skillStatus, autoStatus, ssh443Line, reinstall)
			return 0
		}
		fmt.Fprintf(stderr, "✔ installed (background mode)\n"+
			"  %s, so the node daemon runs detached (log: %s)\n"+
			"  survives this shell/logout · does NOT survive a container restart\n"+
			"  to also survive a restart, start it from your entrypoint / startup hook:\n"+
			"    %s\n"+
			"  `ssh <node>.tunn` runs: %s\n"+
			"  ssh config   %s\n"+
			"  agent skill  %s\n"+
			"  auto update  %s\n"+
			"%s"+
			"  re-install without prompts: %s\n",
			noMgr, filepath.Join(cfg.StateDir, "daemon.log"), res.Command, what, sshStatus, skillStatus, autoStatus, ssh443Line, reinstall)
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
		"  `ssh <node>.tunn` runs: %s\n"+
		"  ssh config   %s\n"+
		"  agent skill  %s\n"+
		"  auto update  %s\n"+
		"%s"+
		"  re-install without prompts: %s\n",
		res.Path, startDesc, what, sshStatus, skillStatus, autoStatus, ssh443Line, reinstall)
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
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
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
		detachDaemonConsole()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runUnifiedDaemon(ctx, supCfg, stderr)
}

// runDaemonLoop is the single foreground node loop shared by `tunn _daemon`
// (and its temporary `daemon` alias) and `tunn connect -f`. When
// requirePrefsFile is true (`connect -f`), the managed ssh block is only
// refreshed if prefs.json already exists, so a debug/CI run on a machine that
// never ran `connect` does not write ~/.ssh/config out of prefs.Default().
func runDaemonLoop(cfg node.Config, stderr io.Writer, requirePrefsFile bool) int {
	refreshSSH := true
	if requirePrefsFile {
		if cfg.DataDir == "" {
			refreshSSH = false
		} else if _, err := os.Stat(prefs.Path(cfg.DataDir)); err != nil {
			refreshSSH = false
		}
	}
	if refreshSSH {
		if p, _ := prefs.Load(cfg.DataDir); p.SSHConfig {
			if _, err := node.InstallSSHConfig(cfg); err != nil {
				fmt.Fprintln(stderr, "tunn.sh: ssh config:", err)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sigGrace := newResumeGraceSignal(stderr)
	defer sigGrace.Stop()
	prevOnDirect := cfg.OnDirectListener
	cfg.OnDirectListener = func(l *listener.Listener) {
		sigGrace.attach(l)
		if prevOnDirect != nil {
			prevOnDirect(l)
		}
	}
	if err := runNode(ctx, cfg); err != nil {
		fmt.Fprintln(stderr, err)
		var fatal *node.FatalError
		var running *node.DaemonRunningError
		if errors.As(err, &fatal) || errors.As(err, &running) {
			// Refused, not failed: another daemon already holds this cache
			// dir's lock, or tunn.sh will not have us (revoked, replaced, room
			// closed). Retrying is pointless, so exit 0 and let each
			// supervisor's restart-on-failure rule (systemd Restart=on-failure,
			// launchd KeepAlive{SuccessfulExit:false}) leave the node down.
			// That is the one rule both platforms share — neither an exit code
			// nor an exit-code allowlist is needed, and launchd has no
			// equivalent of RestartPreventExitStatus anyway. The stderr line
			// above is the signal; the exit code means "nothing left to do".
			return 0
		}
		return exitErr
	}
	return 0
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
