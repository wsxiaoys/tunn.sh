package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/server"
)

// This file characterizes the herdr pane-switch defect. Switching a herdr
// "tab" (unit) restarts the node's attach child on the session's pty, and the
// field reports (TestFlight build 580) show the client's resume link flapping —
// the embedded dial engine reports `link == down`, which the Flutter client
// renders as the `Reconnecting…` banner — on every switch. The close path is
// the same attach-child restart, plus a way for the listing to read "no unit
// left" and end the session (the reported 3→0→2 blank).
//
// The harness reuses the resume harness (resume_test.go): a real server, a real
// node, and the real `tunn dial` ProxyCommand over the resume path. The node's
// `--shell` is a stand-in herdr on PATH, so a plain login lands in runHerdr and
// drives the real herdrTabAction / runHerdr / attach-loop code. The caller side
// is a real SSH client (x/crypto/ssh) speaking through the dial agent's stdio —
// the same byte stream OpenSSH would use — so the shell session and the
// `tunn.ctrl:0` direct-tcpip channel ride the SAME inner SSH connection (as the
// phone's dartssh2 client does), and the dial agent's own TUNN_DEBUG log is
// readable to watch the resume transport.

// herdrPanesJSON is what the stand-in herdr reports: pane A (term-a) focused,
// pane B (term-b) beside it.
var herdrPanesJSON = `{"result":{"panes":[` +
	`{"pane_id":"pane-a","terminal_id":"term-a","tab_id":"tab-a","workspace_id":"ws-1","focused":true,"cwd":"/tmp"},` +
	`{"pane_id":"pane-b","terminal_id":"term-b","tab_id":"tab-b","workspace_id":"ws-1","focused":false,"cwd":"/tmp"}` +
	`]}}`

// herdrPanesOnlyBJSON is what the stand-in herdr reports after pane A closes.
var herdrPanesOnlyBJSON = `{"result":{"panes":[` +
	`{"pane_id":"pane-b","terminal_id":"term-b","tab_id":"tab-b","workspace_id":"ws-1","focused":true,"cwd":"/tmp"}` +
	`]}}`

var herdrTabsJSON = `{"result":{"tabs":[` +
	`{"tab_id":"tab-a","workspace_id":"ws-1","label":"A","number":1,"focused":true},` +
	`{"tab_id":"tab-b","workspace_id":"ws-1","label":"B","number":2,"focused":false}` +
	`]}}`

var herdrWorkspacesJSON = `{"result":{"workspaces":[{"workspace_id":"ws-1","label":"main"}]}}`

var herdrPaneCurrentJSON = `{"result":{"pane":{"cwd":"/tmp","foreground_cwd":"/tmp"}}}`

// writeFakeHerdr lays down a stand-in `herdr` on a fresh dir and returns it, so
// a test can prepend it to PATH. The script implements the verbs the node's
// herdr path uses: `terminal attach <id> [--takeover]` (holds the pty and
// prints an ATTACHED marker), `terminal attach --help` (the
// herdrHasTerminalAttach probe), `pane list` / `pane current` / `pane close`,
// `tab list` / `tab focus` / `tab close` / `tab create`, and `workspace list`.
//
// Its state lives under the returned dir, read at call time:
//   - panes.json is what `pane list` reports; a test may rewrite it.
//   - panes-after-close.json, when present, replaces panes.json on `pane close`.
//   - arm-fail-after-close makes `pane close` arm fail-next-pane-list.
//   - fail-next-pane-list makes the very next `pane list` exit non-zero.
func writeFakeHerdr(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"panes.json":        herdrPanesJSON,
		"tabs.json":         herdrTabsJSON,
		"workspaces.json":   herdrWorkspacesJSON,
		"pane-current.json": herdrPaneCurrentJSON,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(fakeHerdrScript(dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fakeHerdrScript renders the stand-in herdr with its state dir baked in (the
// session child does not inherit HERDR_* — buildEnv drops nested-muxer vars).
func fakeHerdrScript(dir string) string {
	return fmt.Sprintf(`#!/bin/sh
DIR=%s
panes() {
  if [ -f "$DIR/fail-next-pane-list" ]; then
    rm -f "$DIR/fail-next-pane-list"
    exit 1
  fi
  cat "$DIR/panes.json"
}
case "$1" in
  terminal)
    case "$2" in
      attach)
        if [ "$3" = "--help" ]; then
          echo "usage: herdr terminal attach <terminal_id> [--takeover]"
          exit 0
        fi
        echo $$ > "$DIR/attach.pid"
        printf 'ATTACHED:%%s\n' "$3"
        while :; do sleep 0.2; done
        ;;
    esac
    ;;
  pane)
    case "$2" in
      list) panes ;;
      current) cat "$DIR/pane-current.json" ;;
      close)
        : > "$DIR/closed"
        # herdr ends the running attach itself when the attached pane goes.
        if [ -f "$DIR/attach.pid" ]; then kill "$(cat "$DIR/attach.pid")" 2>/dev/null; rm -f "$DIR/attach.pid"; fi
        if [ -f "$DIR/panes-after-close.json" ]; then cp "$DIR/panes-after-close.json" "$DIR/panes.json"; fi
        # The node's next-unit lookup is another CLI round trip; delay it past
        # the attach loop's settle window (herdrAttachSettle).
        if [ -f "$DIR/close-list-delay" ]; then sleep "$(cat "$DIR/close-list-delay")"; fi
        if [ -f "$DIR/arm-fail-after-close" ]; then : > "$DIR/fail-next-pane-list"; fi
        exit 0
        ;;
      run) exit 0 ;;
    esac
    ;;
  tab)
    case "$2" in
      list) cat "$DIR/tabs.json" ;;
      focus) exit 0 ;;
      close) exit 0 ;;
      create) echo '{"result":{"root_pane":{"pane_id":"pane-new","terminal_id":"term-new"}}}' ;;
    esac
    ;;
  workspace) cat "$DIR/workspaces.json" ;;
esac
exit 0
`, shQuote(dir))
}

// stdioConn makes a spawned `tunn dial` agent's stdio a net.Conn, so an
// x/crypto/ssh client can speak SSH through the real dial agent's resume
// transport — exactly the byte stream OpenSSH's ProxyCommand would carry.
type stdioConn struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (c *stdioConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }
func (c *stdioConn) Close() error {
	_ = c.stdin.Close()
	return c.stdout.Close()
}
func (c *stdioConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (c *stdioConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (c *stdioConn) SetDeadline(time.Time) error      { return nil }
func (c *stdioConn) SetReadDeadline(time.Time) error  { return nil }
func (c *stdioConn) SetWriteDeadline(time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "tunn-dial" }
func (pipeAddr) String() string  { return "tunn-dial" }

// herdrClient is a caller holding a herdr session through the dial agent: the
// SSH client, the shell session (its pty bytes land in out), the dial agent's
// stderr (errb — TUNN_DEBUG), and the dial agent process.
type herdrClient struct {
	cl     *ssh.Client
	sess   *ssh.Session
	out    *syncBuf
	errb   *syncBuf
	stdinW io.WriteCloser
	cancel context.CancelFunc
	cmd    *exec.Cmd
}

// startHerdrClient spawns the real `tunn dial` agent as the ProxyCommand and
// speaks SSH to the node through it, opens a pty shell (the node's --shell
// runs), and leaves the ctrl channel to the test.
func (m *directMesh) startHerdrClient(home string) *herdrClient {
	m.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := boundedCmd(ctx, clientBin, "dial", "--relay", "tunn.sh", "tunn.sh+gpu", "22")
	env := append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=",
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"XDG_RUNTIME_DIR="+m.runtimeDir(),
		"TUNN_SIGNAL_IDLE=60s",
		// The banner is driven by the dial agent's resume link state; TUNN_DEBUG
		// makes the engine print the drop it is reacting to.
		"TUNN_DEBUG=1",
	)
	cmd.Env = append(env, signalEnv(home)...)
	var errb syncBuf
	cmd.Stderr = &errb
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		m.t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		m.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		m.t.Fatal(err)
	}

	signer, err := loadSigner(m.adminKey)
	if err != nil {
		cancel()
		m.t.Fatal(err)
	}
	cc := &ssh.ClientConfig{
		User:            "tunn.sh+gpu",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         20 * time.Second,
	}
	tr := &stdioConn{stdin: stdin, stdout: stdout}
	conn, chans, reqs, err := ssh.NewClientConn(tr, "tunn.sh+gpu", cc)
	if err != nil {
		cancel()
		m.t.Fatalf("ssh handshake through the dial agent: %v\n--- dial stderr ---\n%s", err, errb.String())
	}
	client := ssh.NewClient(conn, chans, reqs)

	sess, err := client.NewSession()
	if err != nil {
		cancel()
		m.t.Fatalf("new session: %v", err)
	}
	// The node reads the caller as gone the moment the session's stdin closes;
	// hold it open for the test's life (see the pty-session pitfall).
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		cancel()
		m.t.Fatal(err)
	}
	sess.Stdin = stdinR
	var out syncBuf
	// The pty's output is binary (ANSI), but the markers we watch for are
	// plain text, so a byte sink is enough.
	outR, outW, err := os.Pipe()
	if err != nil {
		cancel()
		m.t.Fatal(err)
	}
	sess.Stdout = outW
	sess.Stderr = outW
	if err := sess.RequestPty("xterm-256color", 40, 120, ssh.TerminalModes{}); err != nil {
		cancel()
		m.t.Fatalf("request pty: %v", err)
	}
	if err := sess.Shell(); err != nil {
		cancel()
		m.t.Fatalf("request shell: %v", err)
	}
	go func() { _, _ = io.Copy(&out, outR) }()

	m.t.Cleanup(func() {
		_ = stdinW.Close()
		_ = outW.Close()
		_ = client.Close()
		cancel()
		_ = cmd.Wait()
	})
	return &herdrClient{cl: client, sess: sess, out: &out, errb: &errb, stdinW: stdinW, cancel: cancel, cmd: cmd}
}

// ctrl opens a fresh direct-tcpip channel to tunn.ctrl:0 through the client
// (as the phone's control client does), sends one request line, and returns the
// reply line.
func (hc *herdrClient) ctrl(t *testing.T, req string) string {
	t.Helper()
	c, err := hc.cl.Dial("tcp", "tunn.ctrl:0")
	if err != nil {
		t.Fatalf("open tunn.ctrl:0: %v", err)
	}
	defer c.Close()
	if _, err := fmt.Fprintf(c, "%s\n", req); err != nil {
		t.Fatalf("write ctrl %q: %v", req, err)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(c)
	if err != nil {
		t.Fatalf("read ctrl reply to %q: %v", req, err)
	}
	return line
}

// readLine returns one newline-terminated line from r (trailing newline
// trimmed).
func readLine(r io.Reader) (string, error) {
	var b []byte
	tmp := make([]byte, 1)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			if tmp[0] == '\n' {
				return strings.TrimSpace(string(b)), nil
			}
			b = append(b, tmp[0])
		}
		if err != nil {
			if len(b) > 0 {
				return strings.TrimSpace(string(b)), nil
			}
			return "", err
		}
	}
}

// waitFor polls b until it contains sub or the deadline passes. errb, when
// non-nil, is included in the failure message (the dial agent's log).
func waitFor(t *testing.T, b, errb *syncBuf, sub string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if strings.Contains(b.String(), sub) {
			return
		}
		if time.Now().After(deadline) {
			extra := ""
			if errb != nil {
				extra = "\n--- dial stderr ---\n" + errb.String()
			}
			t.Fatalf("waited %s for %q; got:\n%s%s", d, sub, b.String(), extra)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestHerdrPaneSelectKeepsSessionAlive switches a herdr unit over the node's
// tunn.ctrl:0 channel and records what the resume transport does. The switch
// must re-attach the pty child on the SAME session without the dial agent's
// resume transport detaching — the banner is bound to that link state, so a
// drop here is exactly the field symptom.
func TestHerdrPaneSelectKeepsSessionAlive(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	fake := writeFakeHerdr(t)
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	m.nodeShell = "herdr"
	m.startNode()

	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	hc := m.startHerdrClient(home)
	// The initial attach lands on pane A (herdr's focused pane).
	waitFor(t, hc.out, hc.errb, "ATTACHED:term-a", 30*time.Second)

	reply := hc.ctrl(t, `{"op":"tab","action":"select","id":"pane-b"}`)
	if strings.Contains(reply, `"error"`) {
		t.Fatalf("tab select was refused: %s", reply)
	}
	if !strings.Contains(reply, "tabs") {
		t.Fatalf("tab select state reply had no tabs: %s", reply)
	}
	// The pty re-attached to pane B on the same session.
	waitFor(t, hc.out, hc.errb, "ATTACHED:term-b", 30*time.Second)

	if got := hc.errb.String(); strings.Contains(got, "transport dropped") {
		t.Fatalf("a pane switch detached the resume transport:\n%s", got)
	}

	// Prove the detector is not vacuous: the pane switch above must not drop
	// the transport, but a real relay drop must still be observable. Kill the
	// relay child the shim recorded and require the dial agent to log the drop.
	pid := waitPID(t, pidFile, 15*time.Second)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill relay child: %v", err)
	}
	waitFor(t, hc.errb, nil, "transport dropped", 20*time.Second)
}

// TestHerdrPaneCloseKeepsSessionAlive closes the attached herdr pane over
// tunn.ctrl:0 under the field's ordering: herdr ends the attach child itself
// when the pane goes, and the node's next-unit lookup is a later CLI round trip
// that misses the attach loop's 250 ms settle window. The session must survive
// the close and re-attach a neighbour, and the control channel must still
// answer with the remaining unit.
func TestHerdrPaneCloseKeepsSessionAlive(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	fake := writeFakeHerdr(t)
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	// After the close the stand-in reports only pane B; `pane close` rewrites
	// panes.json from this.
	if err := os.WriteFile(filepath.Join(fake, "panes-after-close.json"), []byte(herdrPanesOnlyBJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Delay the pane listing the close path does after `pane close`, so the
	// replacement switch lands after herdrAttachSettle — the ordering race.
	if err := os.WriteFile(filepath.Join(fake, "close-list-delay"), []byte("0.6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.nodeShell = "herdr"
	m.startNode()

	home := m.resumeCallerHome(t, "", filepath.Join(t.TempDir(), "relay-pids"))

	hc := m.startHerdrClient(home)
	waitFor(t, hc.out, hc.errb, "ATTACHED:term-a", 30*time.Second)

	reply := hc.ctrl(t, `{"op":"tab","action":"close","id":"pane-a"}`)
	if !strings.Contains(reply, "tabs") {
		t.Fatalf("after close the control channel did not answer with tabs: %s", reply)
	}
	// The session re-attached a neighbour (the attach child herdr ended was
	// replaced on the same session).
	waitFor(t, hc.out, hc.errb, "ATTACHED:term-b", 30*time.Second)

	// The session must still be alive and answering after the close, with the
	// remaining unit present.
	state := hc.ctrl(t, `{"op":"state"}`)
	if strings.Contains(state, `"error"`) {
		t.Fatalf("session did not survive the close: %s", state)
	}
	if !strings.Contains(state, "pane-b") {
		t.Fatalf("state after close did not list the remaining unit: %s", state)
	}
}

// loadSigner reads an SSH private key.
func loadSigner(path string) (ssh.Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}
