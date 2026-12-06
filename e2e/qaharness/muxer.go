package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// isolatedMuxer holds a running isolated hc or rex instance and the env vars
// the tunn node daemon needs in order to talk exclusively to it.
type isolatedMuxer struct {
	Name      string
	ShellCmd  string   // passed to `tunn daemon --shell`
	Env       []string // KEY=VAL overrides for the node process
	ExtraPath string   // directory to prepend to PATH
	postRun   func() []string
	cleanup   func()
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
	default:
		return nil, fmt.Errorf("unsupported muxer %q (want hc|rex)", name)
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
	return "", fmt.Errorf("%s binary not found in PATH or fallbacks %v", name, fallbacks)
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
	hcEnv := mergeEnv(os.Environ(), append(append([]string{}, hcOverrides...),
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
		Name:      "hc",
		ShellCmd:  "hc attach",
		ExtraPath: filepath.Dir(hcBin),
		Env:       hcOverrides,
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
