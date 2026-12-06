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
func resolveMuxerBinary(name string) (string, error) {
	switch name {
	case "rex":
		return findBinary("rex", "/opt/data/cache/scratch/rexbin/rex")
	case "hc":
		return findBinary("hc", "/opt/data/.local/bin/hc")
	case "herdr":
		return findBinary("herdr", "/opt/data/.local/bin/herdr")
	case "tuios":
		return findBinary("tuios", "/opt/data/.local/bin/tuios")
	default:
		return "", fmt.Errorf("%w: unsupported muxer %q (want hc|rex|herdr|tuios)", errMuxerNotFound, name)
	}
}

// isolatedMuxer holds a running isolated muxer instance and the env vars
// the tunn node daemon needs in order to talk exclusively to it.
type isolatedMuxer struct {
	Name             string
	ShellCmd         string   // passed to `tunn daemon --shell`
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

// startIsolatedRex starts `rex server run --listen unix:///tmp/<short>/s.sock --exit-empty`
// keeping the socket path well under the 104-byte Unix domain socket limit.
func startIsolatedRex() (*isolatedMuxer, error) {
	rexBin, err := findBinary("rex", "/opt/data/cache/scratch/rexbin/rex")
	if err != nil {
		return nil, err
	}
	sockDir, err := os.MkdirTemp("/tmp", "tqa-rex-*")
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp rex: %w", err)
	}
	sockPath := filepath.Join(sockDir, "s.sock")
	if len(sockPath) >= 104 {
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("rex socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}

	homeDir := filepath.Join(sockDir, "home")
	_ = os.MkdirAll(homeDir, 0o700)

	rexLogPath := filepath.Join(sockDir, "rex-server.log")
	rexLogFile, err := os.OpenFile(rexLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("open rex log: %w", err)
	}

	rexEnv := mergeEnv(os.Environ(), []string{
		"HOME=" + homeDir,
		"REX_SERVER=unix://" + sockPath,
		"PATH=" + filepath.Dir(rexBin) + ":" + os.Getenv("PATH"),
	})
	cmd := exec.Command(rexBin, "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	cmd.Env = rexEnv
	cmd.Stdout = rexLogFile
	cmd.Stderr = rexLogFile
	if err := cmd.Start(); err != nil {
		_ = rexLogFile.Close()
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("start rex server: %w", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(sockDir)
		return nil, fmt.Errorf("rex server socket %s did not appear within 5s", sockPath)
	}

	return &isolatedMuxer{
		Name:      "rex",
		ShellCmd:  "rex attach",
		ExtraPath: filepath.Dir(rexBin),
		Env: []string{
			"REX_SERVER=unix://" + sockPath,
			"HOME=" + homeDir,
		},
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
			_ = rexLogFile.Sync()
			if raw, err := os.ReadFile(rexLogPath); err == nil {
				for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if l = strings.TrimSpace(l); l != "" {
						lines = append(lines, "[muxer-log] "+l)
					}
				}
			}
			return lines
		},
		cleanup: func() {
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				done := make(chan struct{})
				go func() {
					_ = cmd.Wait()
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					_ = cmd.Process.Kill()
					<-done
				}
			}
			_ = rexLogFile.Close()
			_ = os.RemoveAll(sockDir)
		},
	}, nil
}

// startIsolatedHC starts an isolated herdr-core (hc) server under a short /tmp
// directory via XDG_RUNTIME_DIR / XDG_STATE_HOME / XDG_CONFIG_HOME / HOME so it
// never touches the host's default hc instance.
func startIsolatedHC() (*isolatedMuxer, error) {
	hcBin, err := findBinary("hc", "/opt/data/.local/bin/hc")
	if err != nil {
		return nil, err
	}
	baseDir, err := os.MkdirTemp("/tmp", "tqa-hc-*")
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp hc: %w", err)
	}
	rtDir := filepath.Join(baseDir, "rt")
	stateDir := filepath.Join(baseDir, "state")
	cfgDir := filepath.Join(baseDir, "cfg")
	dataDir := filepath.Join(baseDir, "data")
	homeDir := filepath.Join(baseDir, "home")
	for _, d := range []string{rtDir, stateDir, cfgDir, dataDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	hcOverrides := []string{
		"HOME=" + homeDir,
		"XDG_RUNTIME_DIR=" + rtDir,
		"XDG_STATE_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + cfgDir,
		"XDG_DATA_HOME=" + dataDir,
	}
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
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("hc server status failed: %w\n%s", err, string(out))
	}
	var st struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(out, &st); err != nil || st.PID <= 0 {
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("parse hc server status: %v\n%s", err, string(out))
	}

	sockPath := filepath.Join(rtDir, "herdr-core", "default.sock")
	if info, err := os.Stat(sockPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		_ = syscall.Kill(st.PID, syscall.SIGTERM)
		_ = os.RemoveAll(baseDir)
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
			coreLog := filepath.Join(stateDir, "herdr-core", "default", "core.log")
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
			_ = os.RemoveAll(baseDir)
		},
	}, nil
}

// startIsolatedHerdr starts a headless `herdr server` owning an isolated socket
// at HERDR_SOCKET_PATH under a short /tmp directory so it never touches the
// host's default herdr session.
func startIsolatedHerdr() (*isolatedMuxer, error) {
	herdrBin, err := findBinary("herdr", "/opt/data/.local/bin/herdr")
	if err != nil {
		return nil, err
	}
	baseDir, err := os.MkdirTemp("/tmp", "tqa-hd-*")
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp herdr: %w", err)
	}
	sockPath := filepath.Join(baseDir, "h.sock")
	if len(sockPath) >= 104 {
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("herdr socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}

	rtDir := filepath.Join(baseDir, "rt")
	stateDir := filepath.Join(baseDir, "state")
	cfgDir := filepath.Join(baseDir, "cfg")
	dataDir := filepath.Join(baseDir, "data")
	homeDir := filepath.Join(baseDir, "home")
	for _, d := range []string{rtDir, stateDir, cfgDir, dataDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	if err := writeHerdrNoOnboardingConfig(cfgDir); err != nil {
		_ = os.RemoveAll(baseDir)
		return nil, err
	}

	herdrLogPath := filepath.Join(baseDir, "herdr-server.log")
	herdrLogFile, err := os.OpenFile(herdrLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("open herdr log: %w", err)
	}

	herdrOverrides := []string{
		"HOME=" + homeDir,
		"HERDR_SOCKET_PATH=" + sockPath,
		"XDG_RUNTIME_DIR=" + rtDir,
		"XDG_STATE_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + cfgDir,
		"XDG_DATA_HOME=" + dataDir,
	}
	herdrEnv := mergeEnv(os.Environ(), append(append([]string{}, herdrOverrides...),
		"PATH="+filepath.Dir(herdrBin)+":"+os.Getenv("PATH"),
	))

	cmd := exec.Command(herdrBin, "server")
	cmd.Env = herdrEnv
	cmd.Stdout = herdrLogFile
	cmd.Stderr = herdrLogFile
	if err := cmd.Start(); err != nil {
		_ = herdrLogFile.Close()
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("start herdr server: %w", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case err := <-waitDone:
			_ = herdrLogFile.Close()
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("herdr server exited prematurely: %v", err)
		default:
		}
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			stCmd := exec.Command(herdrBin, "status", "server", "--json")
			stCmd.Env = herdrEnv
			if stCmd.Run() == nil {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		<-waitDone
		_ = herdrLogFile.Close()
		_ = os.RemoveAll(baseDir)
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
			_ = herdrLogFile.Sync()
			if raw, err := os.ReadFile(herdrLogPath); err == nil {
				for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if l = strings.TrimSpace(l); l != "" {
						lines = append(lines, "[muxer-log] "+l)
					}
				}
			}
			return lines
		},
		cleanup: func() {
			stopCmd := exec.Command(herdrBin, "server", "stop")
			stopCmd.Env = herdrEnv
			_ = stopCmd.Run()
			if cmd.Process != nil {
				select {
				case <-waitDone:
				default:
					_ = cmd.Process.Signal(syscall.SIGTERM)
					select {
					case <-waitDone:
					case <-time.After(2 * time.Second):
						_ = cmd.Process.Kill()
						<-waitDone
					}
				}
			}
			_ = herdrLogFile.Close()
			_ = os.RemoveAll(baseDir)
		},
	}, nil
}

// startIsolatedTuios starts a named tuios daemon (`tuios daemon --server qa-<id> --no-restore`)
// under an isolated XDG_RUNTIME_DIR/HOME so it never touches the host's default
// tuios daemon or saved sessions.
func startIsolatedTuios() (*isolatedMuxer, error) {
	tuiosBin, err := findBinary("tuios", "/opt/data/.local/bin/tuios")
	if err != nil {
		return nil, err
	}
	baseDir, err := os.MkdirTemp("/tmp", "tqa-tu-*")
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp tuios: %w", err)
	}

	rtDir := filepath.Join(baseDir, "rt")
	stateDir := filepath.Join(baseDir, "state")
	cfgDir := filepath.Join(baseDir, "cfg")
	dataDir := filepath.Join(baseDir, "data")
	homeDir := filepath.Join(baseDir, "home")
	for _, d := range []string{rtDir, stateDir, cfgDir, dataDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	if err := writeTuiosTerminalModeConfig(cfgDir); err != nil {
		_ = os.RemoveAll(baseDir)
		return nil, err
	}

	suffix := strings.TrimPrefix(filepath.Base(baseDir), "tqa-tu-")
	serverName := "qa-" + suffix
	sockPath := filepath.Join(rtDir, "tuios", "servers", serverName, "tuios.sock")
	if len(sockPath) >= 104 {
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("tuios socket path too long (%d bytes): %s", len(sockPath), sockPath)
	}

	tuiosLogPath := filepath.Join(baseDir, "tuios-daemon.log")
	tuiosLogFile, err := os.OpenFile(tuiosLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("open tuios log: %w", err)
	}

	tuiosOverrides := []string{
		"HOME=" + homeDir,
		"XDG_RUNTIME_DIR=" + rtDir,
		"XDG_STATE_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + cfgDir,
		"XDG_DATA_HOME=" + dataDir,
		"TUIOS_SERVER=" + serverName,
		// Neutralize the host's tuios socket. internal/node/muxer_tuios.go's
		// ChildEnv re-exports os.Getenv("TUIOS_SOCKET") verbatim to the
		// `tuios attach` child it spawns, so when `make qa` runs from inside a
		// host tuios pane the host socket would otherwise leak in and the
		// attach would target the host's server. Point it at this run's
		// isolated socket instead (mergeEnv makes the override win over the
		// inherited environment). Observed without this: a host TUIOS_SOCKET
		// in the environment leaks through and the isolated daemon exits 1.
		"TUIOS_SOCKET=" + sockPath,
	}
	tuiosEnv := mergeEnv(os.Environ(), append(append([]string{}, tuiosOverrides...),
		"PATH="+filepath.Dir(tuiosBin)+":"+os.Getenv("PATH"),
	))

	cmd := exec.Command(tuiosBin, "daemon", "--server", serverName, "--no-restore")
	cmd.Env = tuiosEnv
	cmd.Stdout = tuiosLogFile
	cmd.Stderr = tuiosLogFile
	if err := cmd.Start(); err != nil {
		_ = tuiosLogFile.Close()
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("start tuios daemon: %w", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case err := <-waitDone:
			_ = tuiosLogFile.Close()
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("tuios daemon exited prematurely: %v", err)
		default:
		}
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			lsCmd := exec.Command(tuiosBin, "--server", serverName, "ls", "--json")
			lsCmd.Env = tuiosEnv
			if lsCmd.Run() == nil {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		<-waitDone
		_ = tuiosLogFile.Close()
		_ = os.RemoveAll(baseDir)
		return nil, fmt.Errorf("tuios daemon socket %s did not become healthy within 5s", sockPath)
	}

	cleanupDaemon := func() {
		killCmd := exec.Command(tuiosBin, "--server", serverName, "kill-server")
		killCmd.Env = tuiosEnv
		_ = killCmd.Run()
		if cmd.Process != nil {
			select {
			case <-waitDone:
			default:
				_ = cmd.Process.Signal(syscall.SIGTERM)
				select {
				case <-waitDone:
				case <-time.After(2 * time.Second):
					_ = cmd.Process.Kill()
					<-waitDone
				}
			}
		}
		_ = tuiosLogFile.Close()
		_ = os.RemoveAll(baseDir)
	}

	newCmd := exec.Command(tuiosBin, "--server", serverName, "new", "--detach")
	newCmd.Env = tuiosEnv
	if out, err := newCmd.CombinedOutput(); err != nil {
		cleanupDaemon()
		return nil, fmt.Errorf("tuios new --detach failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}

	winDeadline := time.Now().Add(5 * time.Second)
	winReady := false
	var lastWinOut string
	var lastWinErr error
	for time.Now().Before(winDeadline) {
		select {
		case err := <-waitDone:
			_ = tuiosLogFile.Close()
			_ = os.RemoveAll(baseDir)
			return nil, fmt.Errorf("tuios daemon exited while creating session: %v", err)
		default:
		}
		lwCmd := exec.Command(tuiosBin, "--server", serverName, "list-windows", "--all", "--json")
		lwCmd.Env = tuiosEnv
		out, err := lwCmd.CombinedOutput()
		lastWinOut = strings.TrimSpace(string(out))
		lastWinErr = err
		if err == nil {
			if total, perr := parseTuiosWindowTotal(out); perr == nil && total >= 1 {
				winReady = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !winReady {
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
			_ = tuiosLogFile.Sync()
			if raw, err := os.ReadFile(tuiosLogPath); err == nil {
				for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if l = strings.TrimSpace(l); l != "" {
						lines = append(lines, "[muxer-log] "+l)
					}
				}
			}
			return lines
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
