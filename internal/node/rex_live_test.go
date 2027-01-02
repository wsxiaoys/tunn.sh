//go:build unix

package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

func startDisposableRexServer(t *testing.T) (sockPath string, rexCLI func(args ...string) []byte) {
	t.Helper()
	sockPath, rexCLI = muxertest.StartDisposableRexServer(t)
	t.Cleanup(muxer.Close)
	return sockPath, rexCLI
}

// TestRexLiveSessionPath drives rex through tunn.sh's own session.launch ->
// runProto -> SSH channel path against a disposable rex server.
func TestRexLiveSessionPath(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	_, bid := muxertest.RexNewSessionCLI(t, rexCLI, "/bin/sh")
	withEnviron(t, []string{"REX_SERVER=unix://" + sockPath, "REX_BLOCK=" + bid})

	srv := newInnerServer(hostKey(t), "rex attach")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})
	client, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if err := sess.RequestPty("xterm-256color", 25, 88, nil); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}

	outCh := make(chan string, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				outCh <- string(buf[:n])
			}
			if err != nil {
				close(outCh)
				return
			}
		}
	}()

	var got strings.Builder
	waitFor := func(needle string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			if strings.Contains(got.String(), needle) {
				return
			}
			select {
			case chunk, ok := <-outCh:
				if !ok {
					t.Fatalf("ssh stdout closed before %q; got:\n%s", needle, got.String())
				}
				got.WriteString(chunk)
			case <-deadline:
				t.Fatalf("timeout waiting for %q; got:\n%s", needle, got.String())
			}
		}
	}

	_, _ = fmt.Fprint(stdin, "echo tunn-session-rex-ok && stty size\r")
	waitFor("tunn-session-rex-ok")
	waitFor("25 88")

	if err := sess.WindowChange(30, 110); err != nil {
		t.Fatalf("WindowChange: %v", err)
	}
	_, _ = stdin.Write([]byte("until [ \"$(stty size)\" = \"30 110\" ]; do sleep 0.01; done; printf 'SIZE_%d_%d\\n' 30 110\r"))
	waitFor("SIZE_30_110")
}

// TestRexLiveReplayAndSwitch spawns an isolated rex server and verifies that
// session.runProto replays existing screen contents of idle blocks (normal and
// alt-screen) on initial attach and tab switches without emitting the fallback
// attach notice.
func TestRexLiveReplayAndSwitch(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)

	ready1 := filepath.Join(t.TempDir(), "ready1")
	ready2 := filepath.Join(t.TempDir(), "ready2")
	sid, bid1 := muxertest.RexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", fmt.Sprintf(`printf '\033[31mBLOCK_ONE_PRIOR\033[0m\r\nready> '; : > %q; sleep 15`, ready1))
	bid2 := muxertest.RexNewWindowCLI(t, rexCLI, sid, "/bin/sh", "-c", fmt.Sprintf(`printf '\033[?1049h\033[2J\033[3;4HBLOCK_TWO_ALT'; : > %q; sleep 15`, ready2))
	eventually(t, 3*time.Second, "rex blocks printed initial output", func() bool {
		_, err1 := os.Stat(ready1)
		_, err2 := os.Stat(ready2)
		return err1 == nil && err2 == nil
	})

	withEnviron(t, []string{"REX_SERVER=unix://" + sockPath})
	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:          srv,
		ch:           ch,
		pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done:         make(chan struct{}),
		selectedUnit: bid1,
	}
	src := sess.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for rex attach")
	}
	go sess.runProto(src)

	waitOutput(t, ch, "BLOCK_ONE_PRIOR")
	out1 := ch.output()
	if !strings.HasPrefix(out1, protoAttachReset) {
		t.Fatalf("initial output did not start with protoAttachReset: %q", out1)
	}
	if strings.Contains(out1, muxer.RexAttachNotice) {
		t.Fatalf("unexpected fallback notice on initial attach: %q", out1)
	}

	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: bid2}); err != nil {
		t.Fatalf("select bid2: %v", err)
	}
	waitOutput(t, ch, "BLOCK_TWO_ALT")
	out2 := ch.output()[len(out1):]
	if !strings.Contains(out2, protoSwitchReset) {
		t.Fatalf("switch to bid2 missing protoSwitchReset: %q", out2)
	}
	if !strings.Contains(out2, "\x1b[?1049h") {
		t.Fatalf("switch to alt-screen bid2 missing ?1049h mode replay: %q", out2)
	}
	if strings.Contains(out2, muxer.RexAttachNotice) {
		t.Fatalf("unexpected fallback notice on switch to bid2: %q", out2)
	}

	prevLen := len(ch.output())
	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: bid1}); err != nil {
		t.Fatalf("select bid1: %v", err)
	}
	eventually(t, 3*time.Second, "BLOCK_ONE_PRIOR replay on switch back to bid1", func() bool {
		return strings.Contains(ch.output()[prevLen:], "BLOCK_ONE_PRIOR")
	})
	out3 := ch.output()[prevLen:]
	if !strings.Contains(out3, protoSwitchReset) || !strings.Contains(out3, "BLOCK_ONE_PRIOR") {
		t.Fatalf("switch back to bid1 missing reset or replay: %q", out3)
	}
	if strings.Contains(out3, muxer.RexAttachNotice) {
		t.Fatalf("unexpected fallback notice on switch back to bid1: %q", out3)
	}

	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

// TestRexLiveCloseTabKeepsSessionAlive verifies against a real throwaway rex
// server that closing the currently attached block when another block remains
// keeps the SSH session alive, retargets onto the surviving block with its
// screen replayed, and keeps reporting the remaining tab.
func TestRexLiveCloseTabKeepsSessionAlive(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	withEnviron(t, []string{"REX_SERVER=unix://" + sockPath})

	ready1 := filepath.Join(t.TempDir(), "ready1")
	ready2 := filepath.Join(t.TempDir(), "ready2")
	sid, bid1 := muxertest.RexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", fmt.Sprintf(`printf 'LIVE_TAB_ONE\r\n'; : > %q; sleep 20`, ready1))
	bid2 := muxertest.RexNewWindowCLI(t, rexCLI, sid, "/bin/sh", "-c", fmt.Sprintf(`printf 'LIVE_TAB_TWO\r\n'; : > %q; sleep 20`, ready2))
	eventually(t, 3*time.Second, "rex close-tab blocks ready", func() bool {
		_, err1 := os.Stat(ready1)
		_, err2 := os.Stat(ready2)
		return err1 == nil && err2 == nil
	})

	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	src := sess.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for rex attach")
	}
	go sess.runTrackedPTY(func() { sess.runProto(src) })
	t.Cleanup(func() {
		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(3 * time.Second):
		}
	})

	waitOutput(t, ch, "LIVE_TAB_ONE")

	getTabs := func() MuxerTabsResponse {
		req := httptest.NewRequest(http.MethodGet, "http://daemon/v1/muxer/tabs", nil)
		rec := httptest.NewRecorder()
		WithUnixSocketContext(srv.controlHandler()).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/muxer/tabs = %d: %s", rec.Code, rec.Body.String())
		}
		var out MuxerTabsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal tabs: %v", err)
		}
		return out
	}

	stBefore := getTabs()
	if len(stBefore.Tabs) != 2 {
		t.Fatalf("tabs before close: len = %d, want 2 (%+v)", len(stBefore.Tabs), stBefore.Tabs)
	}
	sess.mu.Lock()
	gotInitial := sess.selectedUnit
	sess.mu.Unlock()
	if gotInitial != bid1 {
		t.Fatalf("initial selectedUnit = %q, want %q", gotInitial, bid1)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/"+bid1, nil)
	delRec := httptest.NewRecorder()
	WithUnixSocketContext(srv.controlHandler()).ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /v1/muxer/tabs/%s = %d: %s", bid1, delRec.Code, delRec.Body.String())
	}

	select {
	case <-sess.done:
		t.Fatal("SSH session closed after closing active tab while bid2 remained")
	default:
	}

	stAfter := getTabs()
	if len(stAfter.Tabs) != 1 || stAfter.Tabs[0].ID != bid2 {
		t.Fatalf("tabs after close = %+v, want single tab %q", stAfter.Tabs, bid2)
	}

	waitOutput(t, ch, "LIVE_TAB_TWO")
	select {
	case <-sess.done:
		t.Fatal("SSH session closed after retargeting to bid2")
	default:
	}
}

func hcLiveRunTerminalCLI(t *testing.T, hcBin string, hcEnv []string, cwd string, argv []string) string {
	t.Helper()
	args := []string{"run", "--bg", "--json", "--cwd", cwd, "--label", "herdr.space=sp00000000000000000000000000000001"}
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
