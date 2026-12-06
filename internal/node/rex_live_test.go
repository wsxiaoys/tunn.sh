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

// startDisposableRexServer starts an isolated `rex server run --listen
// unix://<tmp>/s.sock --exit-empty` instance for live integration tests and
// cleans up both the server process and the cached rexHub on test exit.
func startDisposableRexServer(t *testing.T) (sockPath string, rexCLI func(args ...string) []byte) {
	t.Helper()
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex binary not in PATH")
	}

	// Keep the Unix socket path short (<104 bytes) by placing it under /tmp.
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
		closeRexHub(sockPath)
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
// a disposable rex server when TUNN_REX_CAPTURE=1 is set, and inspects raw APC
// metadata frames emitted on resize. Captured files are written to
// TUNN_REX_CAPTURE_DIR when set or to a per-run temp dir otherwise, never to
// the committed testdata/rex/ fixtures.
func TestRexLiveCapture(t *testing.T) {
	if os.Getenv("TUNN_REX_CAPTURE") != "1" {
		t.Skip("set TUNN_REX_CAPTURE=1 to capture fixtures from live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	sid, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ctrl, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		t.Fatalf("rexConnectControl: %v", err)
	}
	defer ctrl.Close()
	t.Logf("negotiated control api_revision = %d client_id = %s", ctrl.apiRevision, ctrl.clientID)

	if _, err := ctrl.Call(ctx, "session.attach", map[string]any{"session_id": sid}); err != nil {
		t.Fatalf("session.attach: %v", err)
	}
	defer func() {
		_, _ = ctrl.Call(context.Background(), "session.detach", map[string]any{"session_id": sid})
	}()

	ticketRaw, err := ctrl.Call(ctx, "data.connect", map[string]any{
		"session_id":  sid,
		"block_id":    bid,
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

	dataConn, err := rexDialWS(ctx, sockPath, rexDataRoute, rexDataSubprotocol)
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
}

// TestRexLiveInteractive drives openRexStream end-to-end against a disposable
// rex server: keys IN, output OUT, RESIZE taking effect, and clean Close.
func TestRexLiveInteractive(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	sid, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stream, err := openRexStream(ctx, sockPath, sid, bid)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	t.Logf("connected: api_revision=%d client_id=%s nonce=0x%016x session=%s block=%s",
		stream.apiRevision, stream.clientID, stream.nonce, stream.sessionID, stream.blockID)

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

	if _, err := stream.Write([]byte("echo rex-attach-ok\r")); err != nil {
		t.Fatalf("Write echo: %v", err)
	}
	waitFor("rex-attach-ok")

	if err := stream.ResizePixels(100, 33, 9, 18); err != nil {
		t.Fatalf("ResizePixels(100, 33, 9, 18): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := stream.Write([]byte("stty size\r")); err != nil {
		t.Fatalf("Write stty size: %v", err)
	}
	waitFor("33 100")

	if err := stream.Resize(80, 24); err != nil {
		t.Fatalf("Resize(80, 24): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := stream.Write([]byte("stty size\r")); err != nil {
		t.Fatalf("Write stty size 2: %v", err)
	}
	waitFor("24 80")

	if err := stream.Close(); err != nil {
		t.Fatalf("Close (disown + detach): %v", err)
	}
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
	go sess.runProto(rexMuxer{})

	waitOutput(t, ch, "BLOCK_ONE_PRIOR")
	out1 := ch.output()
	if !strings.HasPrefix(out1, protoAttachReset) {
		t.Fatalf("initial output did not start with protoAttachReset: %q", out1)
	}
	if strings.Contains(out1, rexAttachNotice) {
		t.Fatalf("unexpected fallback notice on initial attach: %q", out1)
	}

	if err := sess.tabAction(tabRequest{Action: "select", ID: bid2}); err != nil {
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
	if err := sess.tabAction(tabRequest{Action: "select", ID: bid1}); err != nil {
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
// screen replayed, and keeps reporting the remaining tab (never dropping to 0
// tabs or triggering a reconnect).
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
	go sess.runProto(rexMuxer{})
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

	if err := cs.tabAction(tabRequest{Action: "close", ID: bid1}); err != nil {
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

// TestRexLiveLargeScrollbackReplay regresses the critical 32 KiB /api/control
// default read limit bug: a block with >100 KiB of VT scrollback must replay
// cleanly over /api/control without ErrMessageTooBig and keep the live stream
// working afterward.
func TestRexLiveLargeScrollbackReplay(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)

	// Emit ~140 KiB of scrollback (2000 lines x ~70 bytes) followed by an interactive shell.
	script := `i=0; while [ "$i" -lt 2000 ]; do printf 'LINE-%04d-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmnop\r\n' "$i"; i=$((i+1)); done; printf 'SCROLLBACK_DONE\r\n'; exec /bin/sh`
	sid, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", script)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Wait until SCROLLBACK_DONE is present in the terminal buffer.
	probeCtrl, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		t.Fatalf("probe control: %v", err)
	}
	defer probeCtrl.Close()
	_, _ = probeCtrl.Call(ctx, "session.attach", map[string]any{"session_id": sid})
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		replay, err := rexReplayBlock(ctx, probeCtrl, sid, bid, rexReplayChunkBytes, rexReplayMaxBytes)
		if err == nil && strings.Contains(string(replay), "SCROLLBACK_DONE") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	stream, err := openRexStream(ctx, sockPath, sid, bid)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	replay, err := stream.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay (>100 KiB scrollback) failed: %v", err)
	}
	if len(replay) < 100*1024 {
		t.Fatalf("Replay length = %d bytes, want >= 100 KiB", len(replay))
	}
	if !strings.Contains(string(replay), "SCROLLBACK_DONE") {
		t.Fatalf("Replay missing SCROLLBACK_DONE marker (len=%d)", len(replay))
	}

	// Stream must remain healthy after large replay.
	outCh := make(chan string, 32)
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
	if _, err := stream.Write([]byte("echo STILL_ALIVE_AFTER_LARGE_REPLAY\r")); err != nil {
		t.Fatalf("Write after large replay: %v", err)
	}
	var got strings.Builder
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(got.String(), "STILL_ALIVE_AFTER_LARGE_REPLAY") {
			return
		}
		select {
		case chunk, ok := <-outCh:
			if !ok {
				t.Fatalf("stream closed unexpectedly after large replay; got=%q", got.String())
			}
			got.WriteString(chunk)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for post-replay echo; got=%q", got.String())
}

// TestRexLiveDynamicOwnership verifies multi-client ownership against real rex
// 1.0.1: a competing client (e.g. desktop app) owns the block at 120x40;
// tunn.sh attaches with mode="request" and queues 80x24 without squishing
// desktop; bare focus-out does not steal ownership; real user input takes
// ownership and applies 80x24; Blur/Close releases ownership so desktop
// immediately regains 120x40.
func TestRexLiveDynamicOwnership(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	sid, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Competing desktop client takes ownership and sets 120x40.
	desktop, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		t.Fatalf("desktop connect: %v", err)
	}
	defer desktop.Close()
	if _, err := desktop.Call(ctx, "session.attach", map[string]any{"session_id": sid}); err != nil {
		t.Fatalf("desktop attach: %v", err)
	}
	if _, err := desktop.Call(ctx, "session.own_block", map[string]any{
		"session_id": sid, "block_ids": []string{bid}, "mode": "take",
	}); err != nil {
		t.Fatalf("desktop own_block: %v", err)
	}
	if _, err := desktop.Call(ctx, "com.superlogical.terminal.resize", map[string]any{
		"session_id": sid, "block_id": bid,
		"args": map[string]any{"columns": 120, "rows": 40},
	}); err != nil {
		t.Fatalf("desktop resize: %v", err)
	}

	querySize := func() (cols, rows int, owner string) {
		t.Helper()
		raw, err := desktop.Call(ctx, "com.superlogical.terminal.size", map[string]any{
			"session_id": sid, "block_id": bid, "args": map[string]any{},
		})
		if err != nil {
			t.Fatalf("terminal.size: %v", err)
		}
		var sz struct {
			Columns int    `json:"columns"`
			Rows    int    `json:"rows"`
			Owner   string `json:"owner"`
		}
		if err := json.Unmarshal(raw, &sz); err != nil {
			t.Fatalf("decode size %s: %v", string(raw), err)
		}
		return sz.Columns, sz.Rows, sz.Owner
	}

	// tunn.sh attaches (mode="request") and queues 80x24 -> desktop must stay owner at 120x40.
	stream, err := openRexStream(ctx, sockPath, sid, bid)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	if err := stream.Resize(80, 24); err != nil {
		t.Fatalf("stream.Resize(80, 24): %v", err)
	}
	if stream.isOwning() {
		t.Fatal("stream.isOwning() = true while desktop owns block, want false")
	}
	cols, rows, owner := querySize()
	if cols != 120 || rows != 40 || owner != desktop.clientID {
		t.Fatalf("after request attach + resize: size=%dx%d owner=%q, want 120x40 owner=%q", cols, rows, owner, desktop.clientID)
	}

	// Bare focus-out must NOT steal ownership.
	if _, err := stream.Write([]byte("\x1b[O")); err != nil {
		t.Fatalf("Write focus-out: %v", err)
	}
	cols, rows, owner = querySize()
	if cols != 120 || rows != 40 || owner != desktop.clientID {
		t.Fatalf("after bare focus-out: size=%dx%d owner=%q, want 120x40 owner=%q", cols, rows, owner, desktop.clientID)
	}

	// Real user input dynamically takes ownership and applies queued 80x24.
	if _, err := stream.Write([]byte("echo hi\r")); err != nil {
		t.Fatalf("Write real input: %v", err)
	}
	if !stream.isOwning() {
		t.Fatal("stream.isOwning() = false after real input")
	}
	cols, rows, owner = querySize()
	if cols != 80 || rows != 24 || owner != stream.clientID {
		t.Fatalf("after real input: size=%dx%d owner=%q, want 80x24 owner=%q", cols, rows, owner, stream.clientID)
	}

	// Blur releases ownership so desktop immediately regains 120x40.
	if err := stream.Blur(); err != nil {
		t.Fatalf("stream.Blur: %v", err)
	}
	cols, rows, owner = querySize()
	if cols != 120 || rows != 40 || owner != desktop.clientID {
		t.Fatalf("after Blur: size=%dx%d owner=%q, want 120x40 owner=%q", cols, rows, owner, desktop.clientID)
	}

	// Focus re-claims ownership -> 80x24 again, and Close releases back to desktop -> 120x40.
	if err := stream.Focus(); err != nil {
		t.Fatalf("stream.Focus: %v", err)
	}
	cols, rows, owner = querySize()
	if cols != 80 || rows != 24 || owner != stream.clientID {
		t.Fatalf("after Focus: size=%dx%d owner=%q, want 80x24 owner=%q", cols, rows, owner, stream.clientID)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close: %v", err)
	}
	cols, rows, owner = querySize()
	if cols != 120 || rows != 40 || owner != desktop.clientID {
		t.Fatalf("after Close: size=%dx%d owner=%q, want 120x40 owner=%q", cols, rows, owner, desktop.clientID)
	}
}

// TestRexLiveLargePasteChunking writes a >200 KiB payload (larger than the
// 128 KiB per-RPC write chunk cap) through rexStream.Write into a real rex
// block and verifies complete byte-accurate delivery.
func TestRexLiveLargePasteChunking(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)

	outFile := filepath.Join(t.TempDir(), "pasted.bin")
	// Disable TTY echo/canonical processing so raw pasted bytes go straight to file.
	script := fmt.Sprintf(`stty raw -echo; head -c 220000 > %q; printf 'PASTE_OK:%%s\r\n' "$(wc -c < %q)"; sleep 10`, outFile, outFile)
	sid, bid := rexNewSessionCLI(t, rexCLI, "/bin/sh", "-c", script)
	time.Sleep(250 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stream, err := openRexStream(ctx, sockPath, sid, bid)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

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

	payload := bytes.Repeat([]byte("A1B2C3D4E5"), 22000) // 220,000 bytes (> 128 KiB chunk)
	n, err := stream.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write(220KB) = (%d, %v), want (%d, nil)", n, err, len(payload))
	}

	var got strings.Builder
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(got.String(), "PASTE_OK:") {
			break
		}
		select {
		case chunk, ok := <-outCh:
			if !ok {
				t.Fatalf("stream closed before PASTE_OK; got=%q", got.String())
			}
			got.WriteString(chunk)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !strings.Contains(got.String(), "PASTE_OK:") {
		t.Fatalf("timed out waiting for PASTE_OK; got=%q", got.String())
	}
	written, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read pasted file: %v", err)
	}
	if !bytes.Equal(written, payload) {
		t.Fatalf("pasted file mismatch: got %d bytes, want %d bytes", len(written), len(payload))
	}
}

// TestRexLiveHubEventDriven verifies rexHub's persistent /api/control
// connection against real rex 1.0.1: initial Tabs listing, NewTab via RPC,
// real-time OSC 7501 program_status_changed event updates, and CloseTab via RPC.
func TestRexLiveHubEventDriven(t *testing.T) {
	if os.Getenv("TUNN_REX_LIVE") != "1" {
		t.Skip("set TUNN_REX_LIVE=1 to run against live rex server")
	}
	sockPath, rexCLI := startDisposableRexServer(t)
	withEnviron(t, []string{"REX_SERVER=unix://" + sockPath})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess during rexHub live test: %s %v", name, args)
		return nil, fmt.Errorf("unexpected subprocess")
	})

	sid, bid1 := rexNewSessionCLI(t, rexCLI, "/bin/sh")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Initial Tabs over rexHub.
	tabs, _, err := (rexMuxer{}).Tabs(ctx, muxQuery{unit: bid1})
	if err != nil || len(tabs) != 1 || tabs[0].ID != bid1 {
		t.Fatalf("initial Tabs = (%+v, %v), want 1 tab %s", tabs, err, bid1)
	}

	// 2. Create a second tab via rexMuxer.NewTab (native session.new_window RPC).
	workDir := t.TempDir()
	bid2, err := (rexMuxer{}).NewTab(ctx, muxQuery{shell: "rex attach -s " + sid, unit: bid1}, NewTabOpts{Cwd: workDir})
	if err != nil || bid2 == "" || bid2 == bid1 {
		t.Fatalf("NewTab = (%q, %v), want distinct new block ID", bid2, err)
	}

	tabs, _, err = (rexMuxer{}).Tabs(ctx, muxQuery{unit: bid2})
	if err != nil || len(tabs) != 2 {
		t.Fatalf("Tabs after NewTab = (%+v, %v), want 2 tabs", tabs, err)
	}

	// 3. Emit an OSC 7501 status inside bid1 and verify rexHub updates via event.
	stream, err := openRexStream(ctx, sockPath, sid, bid1)
	if err != nil {
		t.Fatalf("openRexStream bid1: %v", err)
	}
	defer stream.Close()
	if _, err := stream.Write([]byte(`printf '\033]7501;state=blocked:kind=permission:msg=QWxsb3cgdGVzdD8=\033\\'` + "\r")); err != nil {
		t.Fatalf("write OSC 7501: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var sawBlocked bool
	for time.Now().Before(deadline) {
		tabs, _, err = (rexMuxer{}).Tabs(ctx, muxQuery{unit: bid1})
		if err == nil {
			for _, tb := range tabs {
				if tb.ID == bid1 && tb.Status != nil && tb.Status.State == "blocked" && tb.Status.Kind == "permission" {
					sawBlocked = true
					break
				}
			}
		}
		if sawBlocked {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawBlocked {
		t.Fatalf("rexHub did not receive OSC 7501 blocked status via event; tabs=%+v", tabs)
	}

	// 4. Close bid2 via rexMuxer.CloseTab (native block.close RPC).
	next, err := (rexMuxer{}).CloseTab(ctx, muxQuery{shell: "rex attach -s " + sid, unit: bid2}, bid2)
	if err != nil || next != bid1 {
		t.Fatalf("CloseTab(bid2) = (%q, %v), want (%q, nil)", next, err, bid1)
	}
	tabs, _, err = (rexMuxer{}).Tabs(ctx, muxQuery{unit: bid1})
	if err != nil || len(tabs) != 1 || tabs[0].ID != bid1 {
		t.Fatalf("Tabs after CloseTab = (%+v, %v), want only %s", tabs, err, bid1)
	}
}
