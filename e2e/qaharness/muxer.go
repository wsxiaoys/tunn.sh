package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// errMuxerNotFound indicates a requested muxer binary is not installed on the
// host (or the muxer name is unsupported), which main.go records as SKIP.
var errMuxerNotFound = errors.New("muxer binary not found")

// supportedMuxers lists the muxers qaharness knows how to isolate.
var supportedMuxers = []string{"hc", "rex", "herdr", "tuios"}

func isSupportedMuxer(name string) bool {
	for _, m := range supportedMuxers {
		if m == name {
			return true
		}
	}
	return false
}

// resolveMuxerBinary locates the binary for a supported muxer, returning an
// error wrapping errMuxerNotFound when absent.
//
// Resolution is portable: PATH first, then the user's own ~/.local/bin. rex
// additionally honors a TUNN_QA_REX_BIN override so a host that keeps it
// elsewhere can point the harness at it without a hardcoded path.
func resolveMuxerBinary(name string) (string, error) {
	switch name {
	case "rex", "hc", "herdr", "tuios":
		var fallbacks []string
		if name == "rex" {
			if p := os.Getenv("TUNN_QA_REX_BIN"); p != "" {
				fallbacks = append(fallbacks, p)
			}
		}
		if p := userLocalBin(name); p != "" {
			fallbacks = append(fallbacks, p)
		}
		return findBinary(name, fallbacks...)
	default:
		return "", fmt.Errorf("%w: unsupported muxer %q (want hc|rex|herdr|tuios)", errMuxerNotFound, name)
	}
}

// userLocalBin returns the conventional per-user ~/.local/bin/<name> path, or
// "" when the home directory cannot be resolved.
func userLocalBin(name string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "bin", name)
}

// isolatedMuxer holds a running isolated muxer instance and the env vars
// the tunn node daemon needs in order to talk exclusively to it.
type isolatedMuxer struct {
	Name             string
	ShellCmd         string   // passed to `tunn _daemon --shell`
	Env              []string // KEY=VAL overrides for the node process
	StripEnvPrefixes []string // env var prefixes to remove from inherited env (e.g. "HC_")
	ExtraPath        string   // directory to prepend to PATH
	postRun          func() []string
	cleanup          func()
}

func (m *isolatedMuxer) PostRunSummary() []string {
	if m != nil && m.postRun != nil {
		return m.postRun()
	}
	return nil
}

func (m *isolatedMuxer) Close() {
	if m != nil && m.cleanup != nil {
		m.cleanup()
	}
}

func startIsolatedMuxer(name string) (*isolatedMuxer, error) {
	switch name {
	case "rex":
		return startIsolatedRex()
	case "hc":
		return startIsolatedHC()
	case "herdr":
		return startIsolatedHerdr()
	case "tuios":
		return startIsolatedTuios()
	default:
		return nil, fmt.Errorf("%w: unsupported muxer %q (want hc|rex|herdr|tuios)", errMuxerNotFound, name)
	}
}

func findBinary(name string, fallbacks ...string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, fb := range fallbacks {
		if info, err := os.Stat(fb); err == nil && !info.IsDir() {
			return fb, nil
		}
	}
	return "", fmt.Errorf("%w: %s not found in PATH or fallbacks %v", errMuxerNotFound, name, fallbacks)
}

// xdgSandbox is an isolated /tmp directory tree with standard XDG_* and HOME
// subdirectories so an isolated muxer never touches host user state.
type xdgSandbox struct {
	baseDir  string
	rtDir    string
	stateDir string
	cfgDir   string
	cacheDir string
	dataDir  string
	homeDir  string
}

func newXDGSandbox(label, prefix string) (*xdgSandbox, error) {
	baseDir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp %s: %w", label, err)
	}
	sb := &xdgSandbox{
		baseDir:  baseDir,
		rtDir:    filepath.Join(baseDir, "rt"),
		stateDir: filepath.Join(baseDir, "state"),
		cfgDir:   filepath.Join(baseDir, "cfg"),
		cacheDir: filepath.Join(baseDir, "cache"),
		dataDir:  filepath.Join(baseDir, "data"),
		homeDir:  filepath.Join(baseDir, "home"),
	}
	for _, d := range []string{sb.rtDir, sb.stateDir, sb.cfgDir, sb.cacheDir, sb.dataDir, sb.homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			sb.remove()
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	return sb, nil
}

func (s *xdgSandbox) env(extra ...string) []string {
	out := make([]string, 0, 6+len(extra))
	out = append(out,
		"HOME="+s.homeDir,
		"XDG_RUNTIME_DIR="+s.rtDir,
		"XDG_STATE_HOME="+s.stateDir,
		"XDG_CONFIG_HOME="+s.cfgDir,
		"XDG_CACHE_HOME="+s.cacheDir,
		"XDG_DATA_HOME="+s.dataDir,
	)
	return append(out, extra...)
}

func (s *xdgSandbox) remove() {
	_ = os.RemoveAll(s.baseDir)
}

var errDaemonTimeout = errors.New("daemon readiness timeout")

type daemonExitError struct {
	err error
}

func (e daemonExitError) Error() string {
	return fmt.Sprintf("daemon exited: %v", e.err)
}

func (e daemonExitError) Unwrap() error {
	return e.err
}

// daemonProc owns an isolated muxer daemon subprocess, its log file, its single
// cmd.Wait goroutine, and its temporary working directory.
type daemonProc struct {
	cmd     *exec.Cmd
	logPath string
	logFile *os.File
	dir     string
	done    chan struct{}
	waitErr error
}

func startDaemon(name, label, dir, logPath string, env []string, bin string, args ...string) (*daemonProc, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("open %s log: %w", name, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start %s: %w", label, err)
	}
	d := &daemonProc{
		cmd:     cmd,
		logPath: logPath,
		logFile: logFile,
		dir:     dir,
		done:    make(chan struct{}),
	}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()
	return d, nil
}

// waitReady polls ready every 50ms until it returns true, the daemon exits
// prematurely (daemonExitError), or timeout elapses (errDaemonTimeout).
func (d *daemonProc) waitReady(timeout time.Duration, ready func() bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-d.done:
			return daemonExitError{err: d.waitErr}
		default:
		}
		if ready() {
			return nil
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-d.done:
			timer.Stop()
			return daemonExitError{err: d.waitErr}
		case <-timer.C:
		}
	}
	select {
	case <-d.done:
		return daemonExitError{err: d.waitErr}
	default:
	}
	return errDaemonTimeout
}

func (d *daemonProc) logLines() []string {
	if d.logFile != nil {
		_ = d.logFile.Sync()
	}
	raw, err := os.ReadFile(d.logPath)
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, "[muxer-log] "+l)
		}
	}
	return lines
}

// abort kills the daemon if still running, waits for its Wait goroutine,
// closes the log file, and removes its working directory.
func (d *daemonProc) abort() {
	if d.cmd != nil && d.cmd.Process != nil {
		select {
		case <-d.done:
		default:
			_ = d.cmd.Process.Kill()
			<-d.done
		}
	}
	d.closeAndRemove()
}

// stop runs an optional graceful shutdown hook, then SIGTERMs the daemon,
// waits up to 2s before SIGKILL, closes the log file, and removes its dir.
func (d *daemonProc) stop(graceful func()) {
	if graceful != nil {
		graceful()
	}
	if d.cmd != nil && d.cmd.Process != nil {
		select {
		case <-d.done:
		default:
			_ = d.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-d.done:
			case <-time.After(2 * time.Second):
				_ = d.cmd.Process.Kill()
				<-d.done
			}
		}
	}
	d.closeAndRemove()
}

func (d *daemonProc) closeAndRemove() {
	if d.logFile != nil {
		_ = d.logFile.Close()
		d.logFile = nil
	}
	if d.dir != "" {
		_ = os.RemoveAll(d.dir)
	}
}

// startIsolatedRex starts `rex server run --listen unix:///tmp/<short>/s.sock --exit-empty`
// keeping the socket path well under the 104-byte Unix domain socket limit.
func startIsolatedRex() (*isolatedMuxer, error) {
	rexBin, err := resolveMuxerBinary("rex")
	if err != nil {
		return nil, err
	}
	sb, err := newXDGSandbox("rex", "tqa-rx-*")
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(sb.baseDir, "r.sock")
	if len(sockPath) >= 104 {
		sb.remove()
		return nil, fmt.Errorf("rex socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}

	rexOverrides := sb.env("REX_SERVER=unix://" + sockPath)
	// Strip host REX_* variables (e.g. REX_SERVER, REX_BLOCK, REX_BIN_DIR) so
	// running `make qa` from inside a host rex terminal never leaks the host
	// session/block into the isolated server or node daemon.
	rexEnv := mergeEnv(stripEnvPrefixes(os.Environ(), "REX_"), append(append([]string{}, rexOverrides...),
		"PATH="+filepath.Dir(rexBin)+":"+os.Getenv("PATH"),
	))
	proc, err := startDaemon("rex", "rex server", sb.baseDir, filepath.Join(sb.baseDir, "rex-server.log"), rexEnv,
		rexBin, "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	if err != nil {
		return nil, err
	}

	if err := proc.waitReady(5*time.Second, func() bool {
		info, err := os.Stat(sockPath)
		return err == nil && info.Mode()&os.ModeSocket != 0
	}); err != nil {
		proc.abort()
		var exitErr daemonExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("rex server exited prematurely: %v", exitErr.err)
		}
		return nil, fmt.Errorf("rex server socket %s did not appear within 5s", sockPath)
	}

	return &isolatedMuxer{
		Name:             "rex",
		ShellCmd:         "rex attach",
		ExtraPath:        filepath.Dir(rexBin),
		Env:              rexOverrides,
		StripEnvPrefixes: []string{"REX_"},
		postRun: func() []string {
			var lines []string
			lsCmd := exec.Command(rexBin, "ls", "--json")
			lsCmd.Env = rexEnv
			if out, err := lsCmd.CombinedOutput(); err == nil {
				s := strings.TrimSpace(string(out))
				if len(s) > 240 {
					s = s[:240] + "..."
				}
				if s != "" {
					lines = append(lines, "[muxer-state] rex ls: "+s)
				}
			}
			return append(lines, proc.logLines()...)
		},
		cleanup: func() {
			proc.stop(nil)
		},
	}, nil
}

// startIsolatedHC starts an isolated herdr-core (hc) server under a short /tmp
// directory via XDG_RUNTIME_DIR / XDG_STATE_HOME / XDG_CONFIG_HOME / HOME so it
// never touches the host's default hc instance.
func startIsolatedHC() (*isolatedMuxer, error) {
	hcBin, err := resolveMuxerBinary("hc")
	if err != nil {
		return nil, err
	}
	sb, err := newXDGSandbox("hc", "tqa-hc-*")
	if err != nil {
		return nil, err
	}

	hcOverrides := sb.env()
	// Strip host HC_* variables (e.g. HC_SCOPE, HC_TERMINAL_ID,
	// HC_TERMINAL_SOCKET, HC_SOCKET, HC_SESSION) so running `make qa` from
	// inside a host hc terminal never leaks the host session into the isolated
	// core or node daemon.
	hcBaseEnv := stripEnvPrefixes(os.Environ(), "HC_")
	hcEnv := mergeEnv(hcBaseEnv, append(append([]string{}, hcOverrides...),
		"PATH="+filepath.Dir(hcBin)+":"+os.Getenv("PATH"),
	))

	// `hc server status --json` auto-starts the isolated core and reports its PID.
	statusCmd := exec.Command(hcBin, "server", "status", "--json")
	statusCmd.Env = hcEnv
	out, err := statusCmd.CombinedOutput()
	if err != nil {
		sb.remove()
		return nil, fmt.Errorf("hc server status failed: %w\n%s", err, string(out))
	}
	var st struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(out, &st); err != nil || st.PID <= 0 {
		sb.remove()
		return nil, fmt.Errorf("parse hc server status: %v\n%s", err, string(out))
	}

	sockPath := filepath.Join(sb.rtDir, "herdr-core", "default.sock")
	if info, err := os.Stat(sockPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		_ = syscall.Kill(st.PID, syscall.SIGTERM)
		sb.remove()
		return nil, fmt.Errorf("isolated hc socket %s not created", sockPath)
	}

	return &isolatedMuxer{
		Name:             "hc",
		ShellCmd:         "hc attach",
		ExtraPath:        filepath.Dir(hcBin),
		Env:              hcOverrides,
		StripEnvPrefixes: []string{"HC_"},
		postRun: func() []string {
			var lines []string
			lsCmd := exec.Command(hcBin, "ls", "--all", "--json")
			lsCmd.Env = hcEnv
			if out, err := lsCmd.CombinedOutput(); err == nil {
				var parsed struct {
					Terminals []struct {
						Address string `json:"address"`
						State   string `json:"state"`
					} `json:"terminals"`
				}
				if json.Unmarshal(out, &parsed) == nil {
					var parts []string
					for _, t := range parsed.Terminals {
						parts = append(parts, fmt.Sprintf("%s=%s", t.Address, t.State))
					}
					lines = append(lines, "[muxer-state] hc terminals: "+strings.Join(parts, ", "))
				}
			}
			coreLog := filepath.Join(sb.stateDir, "herdr-core", "default", "core.log")
			if raw, err := os.ReadFile(coreLog); err == nil {
				for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if l = strings.TrimSpace(l); l != "" {
						lines = append(lines, "[muxer-log] "+l)
					}
				}
			}
			return lines
		},
		cleanup: func() {
			stopCmd := exec.Command(hcBin, "server", "stop")
			stopCmd.Env = hcEnv
			_ = stopCmd.Run()
			if st.PID > 0 {
				_ = syscall.Kill(st.PID, syscall.SIGTERM)
				time.Sleep(150 * time.Millisecond)
				_ = syscall.Kill(st.PID, syscall.SIGKILL)
			}
			sb.remove()
		},
	}, nil
}

// startIsolatedHerdr starts a headless `herdr server` owning an isolated socket
// at HERDR_SOCKET_PATH under a short /tmp directory so it never touches the
// host's default herdr session.
func startIsolatedHerdr() (*isolatedMuxer, error) {
	herdrBin, err := resolveMuxerBinary("herdr")
	if err != nil {
		return nil, err
	}
	sb, err := newXDGSandbox("herdr", "tqa-hd-*")
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(sb.baseDir, "h.sock")
	if len(sockPath) >= 104 {
		sb.remove()
		return nil, fmt.Errorf("herdr socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}
	if err := writeHerdrNoOnboardingConfig(sb.cfgDir); err != nil {
		sb.remove()
		return nil, err
	}

	herdrOverrides := sb.env("HERDR_SOCKET_PATH=" + sockPath)
	herdrEnv := mergeEnv(os.Environ(), append(append([]string{}, herdrOverrides...),
		"PATH="+filepath.Dir(herdrBin)+":"+os.Getenv("PATH"),
	))

	proc, err := startDaemon("herdr", "herdr server", sb.baseDir, filepath.Join(sb.baseDir, "herdr-server.log"), herdrEnv,
		herdrBin, "server")
	if err != nil {
		return nil, err
	}

	if err := proc.waitReady(5*time.Second, func() bool {
		info, err := os.Stat(sockPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			return false
		}
		stCmd := exec.Command(herdrBin, "status", "server", "--json")
		stCmd.Env = herdrEnv
		return stCmd.Run() == nil
	}); err != nil {
		proc.abort()
		var exitErr daemonExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("herdr server exited prematurely: %v", exitErr.err)
		}
		return nil, fmt.Errorf("herdr server socket %s did not become healthy within 5s", sockPath)
	}

	return &isolatedMuxer{
		Name:      "herdr",
		ShellCmd:  "herdr",
		ExtraPath: filepath.Dir(herdrBin),
		Env:       herdrOverrides,
		postRun: func() []string {
			var lines []string
			lsCmd := exec.Command(herdrBin, "tab", "list")
			lsCmd.Env = herdrEnv
			if out, err := lsCmd.CombinedOutput(); err == nil {
				s := compactSingleLine(string(out), 240)
				lines = append(lines, "[muxer-state] herdr tabs: "+s)
			} else {
				lines = append(lines, fmt.Sprintf("[muxer-state] herdr tab list err: %v", err))
			}
			return append(lines, proc.logLines()...)
		},
		cleanup: func() {
			proc.stop(func() {
				stopCmd := exec.Command(herdrBin, "server", "stop")
				stopCmd.Env = herdrEnv
				_ = stopCmd.Run()
			})
		},
	}, nil
}

// startIsolatedTuios starts a named tuios daemon (`tuios daemon --server qa-<id> --no-restore`)
// under an isolated XDG_RUNTIME_DIR/HOME so it never touches the host's default
// tuios daemon or saved sessions.
func startIsolatedTuios() (*isolatedMuxer, error) {
	tuiosBin, err := resolveMuxerBinary("tuios")
	if err != nil {
		return nil, err
	}
	sb, err := newXDGSandbox("tuios", "tqa-tu-*")
	if err != nil {
		return nil, err
	}
	if err := writeTuiosTerminalModeConfig(sb.cfgDir); err != nil {
		sb.remove()
		return nil, err
	}

	suffix := strings.TrimPrefix(filepath.Base(sb.baseDir), "tqa-tu-")
	serverName := "qa-" + suffix
	sockPath := filepath.Join(sb.rtDir, "tuios", "servers", serverName, "tuios.sock")
	if len(sockPath) >= 104 {
		sb.remove()
		return nil, fmt.Errorf("tuios socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}

	tuiosOverrides := sb.env(
		"TUIOS_SERVER="+serverName,
		// Neutralize the host's tuios socket. internal/node/muxer_tuios.go's
		// ChildEnv re-exports os.Getenv("TUIOS_SOCKET") verbatim to the
		// `tuios attach` child it spawns, so when `make qa` runs from inside a
		// host tuios pane the host socket would otherwise leak in and the
		// attach would target the host's server. Point it at this run's
		// isolated socket instead (mergeEnv makes the override win over the
		// inherited environment). Observed without this: a host TUIOS_SOCKET
		// in the environment leaks through and the isolated daemon exits 1.
		"TUIOS_SOCKET="+sockPath,
	)
	tuiosEnv := mergeEnv(os.Environ(), append(append([]string{}, tuiosOverrides...),
		"PATH="+filepath.Dir(tuiosBin)+":"+os.Getenv("PATH"),
	))

	proc, err := startDaemon("tuios", "tuios daemon", sb.baseDir, filepath.Join(sb.baseDir, "tuios-daemon.log"), tuiosEnv,
		tuiosBin, "daemon", "--server", serverName, "--no-restore")
	if err != nil {
		return nil, err
	}

	if err := proc.waitReady(5*time.Second, func() bool {
		info, err := os.Stat(sockPath)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			return false
		}
		lsCmd := exec.Command(tuiosBin, "--server", serverName, "ls", "--json")
		lsCmd.Env = tuiosEnv
		return lsCmd.Run() == nil
	}); err != nil {
		proc.abort()
		var exitErr daemonExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("tuios daemon exited prematurely: %v", exitErr.err)
		}
		return nil, fmt.Errorf("tuios daemon socket %s did not become healthy within 5s", sockPath)
	}

	cleanupDaemon := func() {
		proc.stop(func() {
			killCmd := exec.Command(tuiosBin, "--server", serverName, "kill-server")
			killCmd.Env = tuiosEnv
			_ = killCmd.Run()
		})
	}

	newCmd := exec.Command(tuiosBin, "--server", serverName, "new", "--detach")
	newCmd.Dir = sb.homeDir
	newCmd.Env = tuiosEnv
	if out, err := newCmd.CombinedOutput(); err != nil {
		cleanupDaemon()
		return nil, fmt.Errorf("tuios new --detach failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}

	var lastWinOut string
	var lastWinErr error
	if err := proc.waitReady(5*time.Second, func() bool {
		lwCmd := exec.Command(tuiosBin, "--server", serverName, "list-windows", "--all", "--json")
		lwCmd.Env = tuiosEnv
		out, err := lwCmd.CombinedOutput()
		lastWinOut = strings.TrimSpace(string(out))
		lastWinErr = err
		if err != nil {
			return false
		}
		total, perr := parseTuiosWindowTotal(out)
		return perr == nil && total >= 1
	}); err != nil {
		var exitErr daemonExitError
		if errors.As(err, &exitErr) {
			proc.abort()
			return nil, fmt.Errorf("tuios daemon exited while creating session: %v", exitErr.err)
		}
		cleanupDaemon()
		return nil, fmt.Errorf("tuios session window did not become ready within 5s (last err=%v, out=%q)", lastWinErr, compactSingleLine(lastWinOut, 240))
	}

	return &isolatedMuxer{
		Name:      "tuios",
		ShellCmd:  "tuios --server " + serverName + " attach",
		ExtraPath: filepath.Dir(tuiosBin),
		Env:       tuiosOverrides,
		postRun: func() []string {
			var lines []string
			lsCmd := exec.Command(tuiosBin, "--server", serverName, "list-windows", "--all", "--json")
			lsCmd.Env = tuiosEnv
			if out, err := lsCmd.CombinedOutput(); err == nil {
				s := compactSingleLine(string(out), 240)
				lines = append(lines, "[muxer-state] tuios windows: "+s)
			} else {
				lines = append(lines, fmt.Sprintf("[muxer-state] tuios list-windows err: %v", err))
			}
			return append(lines, proc.logLines()...)
		},
		cleanup: cleanupDaemon,
	}, nil
}

// writeHerdrNoOnboardingConfig seeds <cfgDir>/herdr/config.toml so a fresh
// isolated herdr server skips the first-run onboarding modal and hides the
// sidebar/scrollbar chrome so pane output lines are unprefixed in the VT.
// Note: `onboarding` is a top-level key in herdr's config.toml (see
// `herdr --default-config`).
func writeHerdrNoOnboardingConfig(cfgDir string) error {
	dir := filepath.Join(cfgDir, "herdr")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	const cfg = "onboarding = false\n\n[ui]\nsidebar_start_collapsed = true\nsidebar_collapsed_mode = \"hidden\"\npane_scrollbars = false\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", cfgPath, err)
	}
	return nil
}

// writeTuiosTerminalModeConfig seeds <cfgDir>/tuios/config.toml so
// `tuios --server <name> attach` starts in terminal mode (forwarding keystrokes
// directly to the focused shell pane) without border/scrollbar chrome that
// would wrap pane output lines in the VT.
func writeTuiosTerminalModeConfig(cfgDir string) error {
	dir := filepath.Join(cfgDir, "tuios")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	const cfg = "[startup]\nstart_in_terminal_mode = true\ntiled = false\n\n[appearance]\nborder_style = \"hidden\"\nhide_scrollbar = true\nhide_window_buttons = true\ndockbar_position = \"hidden\"\nwindow_title_position = \"hidden\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", cfgPath, err)
	}
	return nil
}

// parseTuiosWindowTotal extracts the "total" window count from
// `tuios list-windows --json` output.
func parseTuiosWindowTotal(raw []byte) (int, error) {
	var parsed struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, err
	}
	return parsed.Total, nil
}

// compactSingleLine collapses whitespace to single spaces and truncates to maxLen.
func compactSingleLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// stripEnvPrefixes returns a copy of base omitting any entry whose key starts
// with one of the given prefixes.
func stripEnvPrefixes(base []string, prefixes ...string) []string {
	if len(prefixes) == 0 {
		return base
	}
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// mergeEnv applies KEY=VAL overrides on top of base, replacing any existing
// entries with the same key.
func mergeEnv(base, overrides []string) []string {
	idx := make(map[string]int, len(base))
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		idx[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range overrides {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := idx[k]; ok {
			out[i] = kv
		} else {
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}
