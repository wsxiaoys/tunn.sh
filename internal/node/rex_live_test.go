package node

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
)

func startDisposableRexServer(t *testing.T) (sockPath string, rexCLI func(args ...string) []byte) {
	t.Helper()
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex binary not in PATH")
	}

	sockDir, err := os.MkdirTemp("/tmp", "rex-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath = filepath.Join(sockDir, "s.sock")

	serverCmd := exec.Command("rex", "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start rex server: %v", err)
	}
	t.Cleanup(func() {
		muxer.Close()
		_ = serverCmd.Process.Kill()
		_ = serverCmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info, err := os.Stat(sockPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("rex server socket %s did not appear", sockPath)
	}

	rexCLI = func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("rex", args...)
		cmd.Env = append(os.Environ(), "REX_SERVER=unix://"+sockPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rex %v failed: %v\n%s", args, err, string(out))
		}
		return out
	}
	return sockPath, rexCLI
}

func rexNewSessionCLI(t *testing.T, rexCLI func(...string) []byte, command ...string) (sid, bid string) {
	t.Helper()
	args := []string{"new", "--json"}
	if len(command) > 0 {
		args = append(args, "--")
		args = append(args, command...)
	}
	out := rexCLI(args...)
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.SessionID == "" || len(created.InitialWindows) == 0 || len(created.InitialWindows[0].BlockIDs) == 0 {
		t.Fatalf("parse rex new output: %v\n%s", err, string(out))
	}
	return created.SessionID, created.InitialWindows[0].BlockIDs[0]
}

func rexNewWindowCLI(t *testing.T, rexCLI func(...string) []byte, sid string, command ...string) string {
	t.Helper()
	args := []string{"window", "new", "-s", sid, "--json", "--focus=false"}
	if len(command) > 0 {
		args = append(args, "--")
		args = append(args, command...)
	}
	out := rexCLI(args...)
	var created struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &created); err != nil || len(created.BlockIDs) == 0 {
		t.Fatalf("parse rex window new output: %v\n%s", err, string(out))
	}
	return created.BlockIDs[0]
}

// TestRexLiveSessionPath drives rex through tunn.sh's own session.launch ->
// runProto -> SSH channel path against a disposable rex server.
func TestRexLiveSessionPath(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	_, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh")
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

	time.Sleep(200 * time.Millisecond)
	_, _ = fmt.Fprint(stdin, "echo tunn-session-rex-ok && stty size\r")
	waitFor("tunn-session-rex-ok")
	waitFor("25 88")

	if err := sess.WindowChange(30, 110); err != nil {
		t.Fatalf("WindowChange: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	_, _ = fmt.Fprint(stdin, "stty size\r")
	waitFor("30 110")
}

// TestRexLiveReplayAndSwitch spawns an isolated rex server and verifies that
// session.runProto replays existing screen contents of idle blocks (normal and
// alt-screen) on initial attach and tab switches without emitting the fallback
// attach notice.
func TestRexLiveReplayAndSwitch(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	const rexAttachNotice = "\x1b[2m[tunn.sh: attached to existing rex block — press Enter for a fresh prompt]\x1b[0m\r\n"
	sockPath, rexCLI := startDisposableRexServer(t)

	sid, bid1 := rexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", `printf '\033[31mBLOCK_ONE_PRIOR\033[0m\r\nready> '; sleep 15`)
	bid2 := rexNewWindowCLI(t, rexCLI, sid, "/bin/sh", "-c", `printf '\033[?1049h\033[2J\033[3;4HBLOCK_TWO_ALT'; sleep 15`)
	time.Sleep(300 * time.Millisecond)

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
	if strings.Contains(out1, rexAttachNotice) {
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
	if strings.Contains(out2, rexAttachNotice) {
		t.Fatalf("unexpected fallback notice on switch to bid2: %q", out2)
	}

	prevLen := len(ch.output())
	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: bid1}); err != nil {
		t.Fatalf("select bid1: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(ch.output()[prevLen:], "BLOCK_ONE_PRIOR") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out3 := ch.output()[prevLen:]
	if !strings.Contains(out3, protoSwitchReset) || !strings.Contains(out3, "BLOCK_ONE_PRIOR") {
		t.Fatalf("switch back to bid1 missing reset or replay: %q", out3)
	}
	if strings.Contains(out3, rexAttachNotice) {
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

	sid, bid1 := rexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", `printf 'LIVE_TAB_ONE\r\n'; sleep 20`)
	bid2 := rexNewWindowCLI(t, rexCLI, sid, "/bin/sh", "-c", `printf 'LIVE_TAB_TWO\r\n'; sleep 20`)
	time.Sleep(300 * time.Millisecond)

	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	cs := &connState{}
	sess := &session{
		srv:  srv,
		ch:   ch,
		cs:   cs,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	cs.setShell(sess)
	src := sess.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for rex attach")
	}
	go sess.runProto(src)
	t.Cleanup(func() {
		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(3 * time.Second):
		}
	})

	waitOutput(t, ch, "LIVE_TAB_ONE")

	stBefore := cs.state()
	if len(stBefore.Tabs) != 2 {
		t.Fatalf("state before close: len(Tabs) = %d, want 2 (%+v)", len(stBefore.Tabs), stBefore.Tabs)
	}
	sess.mu.Lock()
	gotInitial := sess.selectedUnit
	sess.mu.Unlock()
	if gotInitial != bid1 {
		t.Fatalf("initial selectedUnit = %q, want %q", gotInitial, bid1)
	}

	if err := cs.tabAction(muxer.TabRequest{Action: "close", ID: bid1}); err != nil {
		t.Fatalf("tabAction(close, bid1): %v", err)
	}

	select {
	case <-sess.done:
		t.Fatal("SSH session closed after closing active tab while bid2 remained")
	default:
	}

	stAfter := cs.state()
	if len(stAfter.Tabs) != 1 || stAfter.Tabs[0].ID != bid2 || !stAfter.Tabs[0].Active {
		t.Fatalf("state after close: Tabs = %+v, want single active tab %q", stAfter.Tabs, bid2)
	}

	waitOutput(t, ch, "LIVE_TAB_TWO")
	select {
	case <-sess.done:
		t.Fatal("SSH session closed after retargeting to bid2")
	default:
	}
}
