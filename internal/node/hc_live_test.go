package node

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
)

func findHCBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("hc"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, ".local", "bin", "hc")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	t.Skip("hc binary not found in PATH or ~/.local/bin/hc")
	return ""
}

func startDisposableHCServer(t *testing.T) (hcBin string, hcEnv []string) {
	t.Helper()
	hcBin = findHCBinary(t)

	tmpDir, err := os.MkdirTemp("/tmp", "hc-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	runDir := filepath.Join(tmpDir, "run")
	stateDir := filepath.Join(tmpDir, "state")
	cfgDir := filepath.Join(tmpDir, "cfg")
	for _, d := range []string{runDir, stateDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(tmpDir)
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	sockPath := filepath.Join(tmpDir, "s.sock")
	sessName := "tunn-live-" + filepath.Base(tmpDir)

	var baseEnv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HC_") || k == "XDG_RUNTIME_DIR" || k == "XDG_STATE_HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	hcEnv = append(baseEnv,
		"HC_SESSION="+sessName,
		"HC_SOCKET="+sockPath,
		"XDG_RUNTIME_DIR="+runDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CONFIG_HOME="+cfgDir,
	)

	startCmd := exec.Command(hcBin, "server", "start")
	startCmd.Env = hcEnv
	if out, err := startCmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatalf("hc server start failed: %v\n%s", err, string(out))
	}

	t.Cleanup(func() {
		muxer.Close()
		stopCmd := exec.Command(hcBin, "server", "stop")
		stopCmd.Env = hcEnv
		_ = stopCmd.Run()
		_ = os.RemoveAll(tmpDir)
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info, err := os.Stat(sockPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("hc server socket %s did not appear", sockPath)
	}

	withEnviron(t, hcEnv)
	return hcBin, hcEnv
}

func hcLiveRunTerminalCLI(t *testing.T, hcBin string, hcEnv []string, cwd string, argv []string) string {
	t.Helper()
	args := []string{"run", "--json", "--cwd", cwd}
	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
	}
	cmd := exec.Command(hcBin, args...)
	cmd.Env = hcEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hc run failed: %v\n%s", err, string(out))
	}
	var res struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Address == "" {
		t.Fatalf("decode hc run: %v (%s)", err, string(out))
	}
	return res.Address
}

func TestHCLiveStreamAndRunProto(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	hcBin, hcEnv := startDisposableHCServer(t)
	workDir := t.TempDir()

	t1 := hcLiveRunTerminalCLI(t, hcBin, hcEnv, workDir, []string{
		"/bin/sh", "-c",
		`i=1; while [ "$i" -le 40 ]; do printf "SB_LINE_%02d\n" "$i"; i=$((i+1)); done; echo T1_READY; exec /bin/sh`,
	})
	t2 := hcLiveRunTerminalCLI(t, hcBin, hcEnv, workDir, []string{
		"/bin/sh", "-c",
		`echo T2_READY; exec /bin/sh`,
	})
	time.Sleep(300 * time.Millisecond)

	ch := newFakeSSHChannel()
	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24, Width: 640, H: 384},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})

	src := s.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for hc attach")
	}
	go s.runProto(src)

	waitOutput(t, ch, "SB_LINE_01")
	waitOutput(t, ch, "T1_READY")
	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != t1 {
		t.Fatalf("initial selectedUnit = %q, want %q", selected, t1)
	}

	ch.feedInput("echo LIVE_PING_1\n")
	waitOutput(t, ch, "LIVE_PING_1")

	if err := s.tabAction(muxer.TabRequest{Action: "select", ID: t2}); err != nil {
		t.Fatalf("tabAction(select, %s): %v", t2, err)
	}
	waitOutput(t, ch, protoSwitchReset)
	waitOutput(t, ch, "T2_READY")
	ch.feedInput("echo LIVE_PING_2\n")
	waitOutput(t, ch, "LIVE_PING_2")

	if err := s.tabAction(muxer.TabRequest{Action: "close", ID: t2}); err != nil {
		t.Fatalf("tabAction(close, %s): %v", t2, err)
	}
	waitAttachedUnit := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			s.mu.Lock()
			cur := s.proto
			sel := s.selectedUnit
			s.mu.Unlock()
			if cur != nil && sel == want {
				if u, ok := cur.(muxer.ProtoUnit); ok && u.UnitID() == want {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for runProto to attach to %s (selected=%q)", want, sel)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitAttachedUnit(t1)
	ch.feedInput("echo BACK_ON_T1\n")
	waitOutput(t, ch, "BACK_ON_T1")
	select {
	case <-s.done:
		t.Fatal("session dropped after closing active tab while t1 survived")
	default:
	}

	if err := s.tabAction(muxer.TabRequest{Action: "new", Cwd: workDir}); err != nil {
		t.Fatalf("tabAction(new): %v", err)
	}
	s.mu.Lock()
	t3 := s.selectedUnit
	s.mu.Unlock()
	if t3 == "" || t3 == t1 || t3 == t2 {
		t.Fatalf("tabAction(new) selectedUnit = %q, want fresh terminal id", t3)
	}
	waitAttachedUnit(t3)
	ch.feedInput("exit\n")
	waitAttachedUnit(t1)
	ch.feedInput("echo AFTER_FALLBACK\n")
	waitOutput(t, ch, "AFTER_FALLBACK")

	ch.feedInput("exit\n")
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not exit cleanly after last shell exited")
	}
}
