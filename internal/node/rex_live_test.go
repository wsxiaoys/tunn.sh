package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

const (
	liveRexSock    = "/tmp/hermes-runtime/rex/server.sock"
	liveRexSession = "session:01a2455a-b1b6-7016-8f64-bbc0f92f9d0d"
	liveRexBlock   = "block:01a2455a-b1b6-7875-860c-ecc0a09cd956"
)

// resolveRexCaptureDir resolves the output directory for TestRexLiveCapture:
// envDir if non-empty, otherwise mkTemp(). It rejects the committed
// testdata/rex fixtures directory and any path beneath it.
func resolveRexCaptureDir(envDir string, mkTemp func() string) (string, error) {
	dir := strings.TrimSpace(envDir)
	if dir == "" {
		dir = mkTemp()
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve capture dir %q: %w", dir, err)
	}
	absFixtures, err := filepath.Abs(filepath.Join("testdata", "rex"))
	if err != nil {
		return "", fmt.Errorf("resolve fixtures dir: %w", err)
	}
	rel, err := filepath.Rel(absFixtures, absDir)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return "", fmt.Errorf("capture output dir %q must not be inside committed fixtures dir %q", dir, absFixtures)
	}
	return dir, nil
}

// rexCaptureOutputDir returns the directory TestRexLiveCapture writes captured
// frames to: TUNN_REX_CAPTURE_DIR if non-empty, otherwise a fresh t.TempDir().
// It never resolves to the committed testdata/rex fixtures directory.
func rexCaptureOutputDir(t *testing.T) string {
	t.Helper()
	dir, err := resolveRexCaptureDir(os.Getenv("TUNN_REX_CAPTURE_DIR"), t.TempDir)
	if err != nil {
		t.Fatalf("rexCaptureOutputDir: %v", err)
	}
	return dir
}

// writeRexCaptureFixtures creates outDir and writes the captured WELCOME and
// GHOSTSNP snapshot frames into it.
func writeRexCaptureFixtures(outDir string, welcomeBytes, snapRaw []byte) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", outDir, err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "data_welcome.bin"), welcomeBytes, 0o644); err != nil {
		return fmt.Errorf("write data_welcome.bin: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "data_snapshot.bin"), snapRaw, 0o644); err != nil {
		return fmt.Errorf("write data_snapshot.bin: %w", err)
	}
	return nil
}

// TestRexLiveCapture captures real WELCOME and GHOSTSNP snapshot frames from
// the live rex server when TUNN_REX_CAPTURE=1 is set, and inspects any raw APC
// metadata frames emitted on resize. Captured files are written to
// TUNN_REX_CAPTURE_DIR when set or to a per-run temp dir otherwise, never to
// the committed testdata/rex/ fixtures.
func TestRexLiveCapture(t *testing.T) {
	if os.Getenv("TUNN_REX_CAPTURE") != "1" {
		t.Skip("set TUNN_REX_CAPTURE=1 to capture fixtures from live rex server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ctrl, err := rexConnectControl(ctx, liveRexSock)
	if err != nil {
		t.Fatalf("rexConnectControl: %v", err)
	}
	defer ctrl.Close()
	t.Logf("negotiated control api_revision = %d", ctrl.apiRevision)

	if _, err := ctrl.Call(ctx, "session.attach", map[string]any{"session_id": liveRexSession}); err != nil {
		t.Fatalf("session.attach: %v", err)
	}
	defer func() {
		_, _ = ctrl.Call(context.Background(), "session.detach", map[string]any{"session_id": liveRexSession})
	}()

	ticketRaw, err := ctrl.Call(ctx, "data.connect", map[string]any{
		"session_id":  liveRexSession,
		"block_id":    liveRexBlock,
		"data_ref_id": "terminal",
		"subprotocol": rexDataSubprotocol,
	})
	if err != nil {
		t.Fatalf("data.connect: %v", err)
	}
	var tr struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(ticketRaw, &tr); err != nil {
		t.Fatalf("decode ticket: %v", err)
	}

	dataConn, err := rexDialWS(ctx, liveRexSock, rexDataRoute, rexDataSubprotocol)
	if err != nil {
		t.Fatalf("rexDialWS data: %v", err)
	}
	defer dataConn.CloseNow()
	dataConn.SetReadLimit(rexDataReadLimit)

	hello, err := rexEncodeDataHello(tr.Ticket)
	if err != nil {
		t.Fatalf("rexEncodeDataHello: %v", err)
	}
	if err := dataConn.Write(ctx, websocket.MessageBinary, hello); err != nil {
		t.Fatalf("write data hello: %v", err)
	}
	_, welcomeBytes, err := dataConn.Read(ctx)
	if err != nil {
		t.Fatalf("read data welcome: %v", err)
	}
	nonce, err := rexParseDataWelcome(welcomeBytes)
	if err != nil {
		t.Fatalf("rexParseDataWelcome: %v", err)
	}
	t.Logf("WELCOME len=%d nonce=0x%016x (%d)", len(welcomeBytes), nonce, nonce)

	// Read snapshot frames until FINISH.
	var skipper rexSnapshotSkipper
	var snapRaw []byte
	for !skipper.Done() {
		_, frame, err := dataConn.Read(ctx)
		if err != nil {
			t.Fatalf("read snapshot frame: %v", err)
		}
		snapRaw = append(snapRaw, frame...)
		trailing, done, err := skipper.Push(frame)
		if err != nil {
			t.Fatalf("skipper.Push: %v", err)
		}
		if done {
			t.Logf("snapshot complete: total=%d bytes, trailing=%d bytes", len(snapRaw), len(trailing))
		}
	}

	outDir := rexCaptureOutputDir(t)
	if err := writeRexCaptureFixtures(outDir, welcomeBytes, snapRaw); err != nil {
		t.Fatalf("writeRexCaptureFixtures: %v", err)
	}
	t.Logf("wrote captured rex fixtures to %s", outDir)

	// Claim ownership and trigger a resize to inspect Rex's live APC format.
	if _, err := ctrl.Call(ctx, "session.own_block", map[string]any{
		"session_id": liveRexSession,
		"block_ids":  []string{liveRexBlock},
		"mode":       "take",
	}); err != nil {
		t.Fatalf("session.own_block: %v", err)
	}
	if _, err := ctrl.Call(ctx, "com.superlogical.terminal.resize", map[string]any{
		"session_id": liveRexSession,
		"block_id":   liveRexBlock,
		"args":       map[string]any{"columns": 92, "rows": 28},
	}); err != nil {
		t.Fatalf("resize: %v", err)
	}

	rctx, rcancel := context.WithTimeout(ctx, 1*time.Second)
	defer rcancel()
	for {
		_, msg, err := dataConn.Read(rctx)
		if err != nil {
			break
		}
		t.Logf("post-resize raw frame (%d bytes): %q", len(msg), string(msg))
	}
}

// TestRexLiveInteractive drives openRexStream end-to-end against the real rex
// server: keys IN, output OUT, RESIZE taking effect, and clean session.detach.
func TestRexLiveInteractive(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stream, err := openRexStream(ctx, liveRexSock, liveRexSession, liveRexBlock)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	t.Logf("connected: api_revision=%d nonce=0x%016x session=%s block=%s",
		stream.apiRevision, stream.nonce, stream.sessionID, stream.blockID)

	var outBuf bytes.Buffer
	outCh := make(chan string, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := stream.Read(buf)
			if n > 0 {
				outCh <- string(buf[:n])
			}
			if err != nil {
				close(outCh)
				return
			}
		}
	}()

	waitFor := func(needle string) string {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			if strings.Contains(outBuf.String(), needle) {
				return outBuf.String()
			}
			select {
			case chunk, ok := <-outCh:
				if !ok {
					t.Fatalf("stream closed before seeing %q; got:\n%s", needle, outBuf.String())
				}
				outBuf.WriteString(chunk)
			case <-deadline:
				t.Fatalf("timed out waiting for %q; got:\n%s", needle, outBuf.String())
			}
		}
	}

	// 1. Keys IN -> Output OUT
	if _, err := stream.Write([]byte("echo rex-attach-ok\r")); err != nil {
		t.Fatalf("Write echo: %v", err)
	}
	waitFor("rex-attach-ok")
	t.Logf("observed echo output containing rex-attach-ok")

	// 2. Resize to 100x33 -> verify with stty size
	if err := stream.Resize(100, 33); err != nil {
		t.Fatalf("Resize(100, 33): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := stream.Write([]byte("stty size\r")); err != nil {
		t.Fatalf("Write stty size: %v", err)
	}
	waitFor("33 100")
	t.Logf("observed resize 100x33 -> stty size = 33 100")

	// 3. Resize to 80x24 -> verify with stty size
	if err := stream.Resize(80, 24); err != nil {
		t.Fatalf("Resize(80, 24): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := stream.Write([]byte("stty size\r")); err != nil {
		t.Fatalf("Write stty size 2: %v", err)
	}
	waitFor("24 80")
	t.Logf("observed resize 80x24 -> stty size = 24 80")

	t.Logf("raw stream transcript:\n%s", outBuf.String())

	if err := stream.Close(); err != nil {
		t.Fatalf("Close (session.detach): %v", err)
	}
	t.Logf("clean session.detach + close succeeded")
}

// TestRexLiveSessionPath drives rex through tunn.sh's own session.launch ->
// runProto -> SSH channel path against the real rex server.
func TestRexLiveSessionPath(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	withEnviron(t, []string{"REX_SERVER=" + liveRexSock, "REX_BLOCK=" + liveRexBlock})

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

	// Verify initial PTY size (25 rows x 88 cols) and command round-trip.
	time.Sleep(200 * time.Millisecond)
	_, _ = fmt.Fprint(stdin, "echo tunn-session-rex-ok && stty size\r")
	waitFor("tunn-session-rex-ok")
	waitFor("25 88")

	// Verify window-change propagates through session.resize -> stream.Resize.
	if err := sess.WindowChange(30, 110); err != nil {
		t.Fatalf("WindowChange: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	_, _ = fmt.Fprint(stdin, "stty size\r")
	waitFor("30 110")

	t.Logf("tunn.sh session path transcript:\n%s", got.String())
}

// TestRexLiveReplayAndSwitch spawns an isolated rex server and verifies that
// session.runProto replays existing screen contents of idle blocks (normal and
// alt-screen) on initial attach and tab switches without emitting the fallback
// attach notice.
func TestRexLiveReplayAndSwitch(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex binary not in PATH")
	}

	// Keep the Unix socket path short (<104 bytes) by placing it under /tmp.
	sockDir, err := os.MkdirTemp("/tmp", "rex-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")

	serverCmd := exec.Command("rex", "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start rex server: %v", err)
	}
	t.Cleanup(func() {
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

	rexCLI := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("rex", args...)
		cmd.Env = append(os.Environ(), "REX_SERVER=unix://"+sockPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rex %v failed: %v\n%s", args, err, string(out))
		}
		return out
	}

	// Block 1: normal screen with prior content, then idle.
	newOut := rexCLI("new", "--json", "--", "/bin/sh", "-c", `printf '\033[31mBLOCK_ONE_PRIOR\033[0m\r\nready> '; sleep 15`)
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(newOut, &created); err != nil || created.SessionID == "" || len(created.InitialWindows) == 0 || len(created.InitialWindows[0].BlockIDs) == 0 {
		t.Fatalf("parse rex new output: %v\n%s", err, string(newOut))
	}
	sid := created.SessionID
	bid1 := created.InitialWindows[0].BlockIDs[0]

	// Block 2: alt-screen with prior content, then idle.
	winOut := rexCLI("window", "new", "-s", sid, "--json", "--focus=false", "--", "/bin/sh", "-c", `printf '\033[?1049h\033[2J\033[3;4HBLOCK_TWO_ALT'; sleep 15`)
	var createdWin struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(winOut, &createdWin); err != nil || len(createdWin.BlockIDs) == 0 {
		t.Fatalf("parse rex window new output: %v\n%s", err, string(winOut))
	}
	bid2 := createdWin.BlockIDs[0]

	// Wait briefly for both shells to finish their printf before attaching.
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
	go sess.runProto(rexMuxer{})

	// 1. Initial attach replays idle block 1 with protoAttachReset and no notice.
	waitOutput(t, ch, "BLOCK_ONE_PRIOR")
	out1 := ch.output()
	if !strings.HasPrefix(out1, protoAttachReset) {
		t.Fatalf("initial output did not start with protoAttachReset: %q", out1)
	}
	if strings.Contains(out1, rexAttachNotice) {
		t.Fatalf("unexpected fallback notice on initial attach: %q", out1)
	}

	// 2. Switch to idle alt-screen block 2: resets screen+scrollback and replays alt-screen.
	if err := sess.tabAction("select", bid2, "", ""); err != nil {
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

	// 3. Switch back to idle block 1: leaves alt-screen via protoSwitchReset and replays block 1.
	prevLen := len(ch.output())
	if err := sess.tabAction("select", bid1, "", ""); err != nil {
		t.Fatalf("select bid1: %v", err)
	}
	waitOutput(t, ch, "BLOCK_TWO_ALT")
	deadline = time.Now().Add(3 * time.Second)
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
// screen replayed, and keeps reporting the remaining tab (never dropping to 0
// tabs or triggering a reconnect).
func TestRexLiveCloseTabKeepsSessionAlive(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex binary not in PATH")
	}

	sockDir, err := os.MkdirTemp("/tmp", "rex-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")

	serverCmd := exec.Command("rex", "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start rex server: %v", err)
	}
	t.Cleanup(func() {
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

	t.Setenv("REX_SERVER", "unix://"+sockPath)
	withEnviron(t, []string{"REX_SERVER=unix://" + sockPath})

	rexCLI := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("rex", args...)
		cmd.Env = append(os.Environ(), "REX_SERVER=unix://"+sockPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rex %v failed: %v\n%s", args, err, string(out))
		}
		return out
	}

	newOut := rexCLI("new", "--json", "--", "/bin/sh", "-c", `printf 'LIVE_TAB_ONE\r\n'; sleep 20`)
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(newOut, &created); err != nil || created.SessionID == "" || len(created.InitialWindows) == 0 || len(created.InitialWindows[0].BlockIDs) == 0 {
		t.Fatalf("parse rex new output: %v\n%s", err, string(newOut))
	}
	sid := created.SessionID
	bid1 := created.InitialWindows[0].BlockIDs[0]

	winOut := rexCLI("window", "new", "-s", sid, "--json", "--focus=false", "--", "/bin/sh", "-c", `printf 'LIVE_TAB_TWO\r\n'; sleep 20`)
	var createdWin struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(winOut, &createdWin); err != nil || len(createdWin.BlockIDs) == 0 {
		t.Fatalf("parse rex window new output: %v\n%s", err, string(winOut))
	}
	bid2 := createdWin.BlockIDs[0]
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
	go sess.runProto(rexMuxer{})
	t.Cleanup(func() {
		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(3 * time.Second):
		}
	})

	waitOutput(t, ch, "LIVE_TAB_ONE")

	// Initial attach must record bid1 as selectedUnit and report 2 tabs.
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

	// Close the active tab bid1 while bid2 remains.
	if err := cs.tabAction("close", bid1, "", ""); err != nil {
		t.Fatalf("tabAction(close, bid1): %v", err)
	}

	// Session must stay alive and immediately report 1 remaining active tab (never 0).
	select {
	case <-sess.done:
		t.Fatal("SSH session closed after closing active tab while bid2 remained")
	default:
	}

	stAfter := cs.state()
	if len(stAfter.Tabs) != 1 || stAfter.Tabs[0].ID != bid2 || !stAfter.Tabs[0].Active {
		t.Fatalf("state after close: Tabs = %+v, want single active tab %q", stAfter.Tabs, bid2)
	}

	// Terminal stream must retarget onto bid2 and replay its screen.
	waitOutput(t, ch, "LIVE_TAB_TWO")
	select {
	case <-sess.done:
		t.Fatal("SSH session closed after retargeting to bid2")
	default:
	}
}
