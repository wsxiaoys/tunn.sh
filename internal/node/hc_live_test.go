//go:build unix

package node

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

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
	hcBin, _, hcEnv := muxertest.StartDisposableHCServer(t)
	t.Cleanup(muxer.Close)
	withEnviron(t, hcEnv)
	workDir := t.TempDir()

	ready1 := filepath.Join(workDir, "t1.ready")
	ready2 := filepath.Join(workDir, "t2.ready")
	t1 := hcLiveRunTerminalCLI(t, hcBin, hcEnv, workDir, []string{
		"/bin/sh", "-c",
		fmt.Sprintf(`i=1; while [ "$i" -le 40 ]; do printf "SB_LINE_%%02d\n" "$i"; i=$((i+1)); done; echo T1_READY; : > %q; exec /bin/sh`, ready1),
	})
	t2 := hcLiveRunTerminalCLI(t, hcBin, hcEnv, workDir, []string{
		"/bin/sh", "-c",
		fmt.Sprintf(`echo T2_READY; : > %q; exec /bin/sh`, ready2),
	})
	eventually(t, 3*time.Second, "hc terminals printed ready banners", func() bool {
		_, err1 := os.Stat(ready1)
		_, err2 := os.Stat(ready2)
		return err1 == nil && err2 == nil
	})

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
		eventually(t, 3*time.Second, "runProto to attach to "+want, func() bool {
			s.mu.Lock()
			cur := s.proto
			sel := s.selectedUnit
			s.mu.Unlock()
			if cur != nil && sel == want {
				if u, ok := cur.(muxer.ProtoUnit); ok && u.UnitID() == want {
					return true
				}
			}
			return false
		})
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
