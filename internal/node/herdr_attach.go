package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// A herdr session does not run the herdr TUI. herdr's TUI clears OSC 8
// hyperlinks whenever ui.mouse_capture is on (the default), so a link an agent
// prints inside a pane reaches a client as plain text. Attaching one pane
// directly — `herdr terminal attach <terminal_id>` — keeps the sequences
// intact. Because one attach binds one terminal, the client's unit is a pane,
// not a tab: switching units kills the running attach and starts the next on
// the same pty.

// herdrAttachSettle is how long the attach loop waits, after a child exits, for
// the reader to drain the child's last bytes — herdr's "already attached"
// diagnostic arrives there.
const herdrAttachSettle = 250 * time.Millisecond

// diagScanner keeps the tail of a byte stream so a short line (herdr's attach
// diagnostic) can be found in it without buffering the whole session.
type diagScanner struct {
	mu  sync.Mutex
	buf []byte
}

// diagScannerCap bounds the retained tail; herdr's diagnostic is one short
// line, so a few KiB is ample.
const diagScannerCap = 8 << 10

func (d *diagScanner) Write(p []byte) (int, error) {
	d.mu.Lock()
	d.buf = append(d.buf, p...)
	if len(d.buf) > diagScannerCap {
		d.buf = d.buf[len(d.buf)-diagScannerCap:]
	}
	d.mu.Unlock()
	return len(p), nil
}

func (d *diagScanner) reset() {
	d.mu.Lock()
	d.buf = nil
	d.mu.Unlock()
}

func (d *diagScanner) contains(s string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Contains(string(d.buf), s)
}

// herdrAttach is a herdr session's live pane attach: the child currently
// running on the session's pty (if any) and a one-slot channel carrying the
// unit a client asked to switch to.
type herdrAttach struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	switches chan string
}

func newHerdrAttach() *herdrAttach {
	return &herdrAttach{switches: make(chan string, 1)}
}

// set records the running child (nil when none), so a switch can hang it up.
func (a *herdrAttach) set(cmd *exec.Cmd) {
	a.mu.Lock()
	a.cmd = cmd
	a.mu.Unlock()
}

// kill hangs up the running attach child, so the loop's Wait returns and it can
// restart on the pending unit.
func (a *herdrAttach) kill() {
	a.mu.Lock()
	cmd := a.cmd
	a.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		// The child leads its own process group (Setsid), so the negative pid
		// reaches it and anything it spawned.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// switchTo records a pending unit switch, replacing any earlier one, and wakes
// the attach loop by killing its child. A switch that arrives while no child is
// running is picked up by the loop's own check before it spawns.
func (a *herdrAttach) switchTo(unit string) {
	select {
	case a.switches <- unit:
	default:
		select {
		case <-a.switches:
		default:
		}
		select {
		case a.switches <- unit:
		default:
		}
	}
	a.kill()
}

// pending is a switch recorded since the last check, if any.
func (a *herdrAttach) pending() (string, bool) {
	select {
	case u := <-a.switches:
		return u, true
	default:
		return "", false
	}
}

// herdrAttachSpawn starts one attach child on tty. A test replaces it to record
// the argv and control the child.
var herdrAttachSpawn = func(unit string, takeover bool, tty *os.File, env []string, dir string) (*exec.Cmd, error) {
	cmd := exec.Command("herdr", herdrAttachArgv(unit, takeover)...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	return cmd, nil
}

// herdrSession reports whether this session's --shell runs the herdr muxer.
func (s *session) herdrSession() bool {
	return programName(s.srv.shell) == "herdr"
}

// herdrUnit is the unit this session is attached to, "" when none.
func (s *session) herdrAttachedUnit() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.herdrUnit
}

// switchUnit re-attaches the session's pty to another herdr unit: the running
// attach child is killed and the loop restarts on unit. With no child running
// yet the unit is simply recorded, and the loop's own pre-spawn check picks it
// up.
func (s *session) switchUnit(unit string) {
	s.mu.Lock()
	s.herdrUnit = unit
	att := s.att
	s.mu.Unlock()
	if att != nil {
		att.switchTo(unit)
	}
}

// runHerdr runs a herdr session. It resolves the unit to attach (the client's
// selection, else herdr's focused pane), refuses when herdr has no `terminal
// attach` verb, opens the pty once and keeps it for the session, then loops the
// attach child across unit switches.
func (s *session) runHerdr() {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}
	s.mu.Lock()
	p := s.pty
	agentSock := s.agentSock
	unit := s.herdrUnit
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	if !herdrHasTerminalAttach(ctx) {
		s.fail("tunn.sh: herdr terminal attach is unavailable; upgrade herdr\n", 127)
		return
	}
	if unit == "" {
		unit = herdrFocusedUnit(ctx)
	}
	if unit == "" {
		s.fail("tunn.sh: herdr: no pane to attach\n", 1)
		return
	}

	// A session without an owning connection (a test harness) contributes no
	// SSH_CLIENT / SSH_CONNECTION: pass an untyped nil so sshEnv's own guard
	// holds (a typed-nil *ssh.ServerConn would arrive as a non-nil interface).
	var conn addrConn
	if s.sc != nil {
		conn = s.sc
	}
	env := buildEnv(s.env, p, agentSock, conn)
	// buildEnv drops every HERDR_* variable (nestingEnv), so a herdr session
	// re-exports the daemon's socket path explicitly: the CLI reads
	// HERDR_SOCKET_PATH to find the server it belongs to.
	if sock := os.Getenv("HERDR_SOCKET_PATH"); sock != "" {
		env = append(env, "HERDR_SOCKET_PATH="+sock)
	}
	dir := ""
	if home, err := os.UserHomeDir(); err == nil {
		dir = home
	}

	ptmx, tty, err := pty.Open()
	if err != nil {
		s.fail(fmt.Sprintf("tunn.sh: %v\n", err), 127)
		return
	}
	if p != nil && p.Cols != 0 && p.Rows != 0 {
		_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(p.Cols), Rows: uint16(p.Rows)})
	}
	env = append(env, "SSH_TTY="+tty.Name())
	s.mu.Lock()
	s.ptmx, s.herdrTty, s.herdrUnit = ptmx, tty, unit
	s.mu.Unlock()

	err = s.herdrAttachLoop(ptmx, tty, env, dir, unit)

	s.ptmxMu.Lock()
	s.mu.Lock()
	s.ptmx, s.herdrTty = nil, nil
	s.mu.Unlock()
	_ = tty.Close()
	_ = ptmx.Close()
	s.ptmxMu.Unlock()

	s.finish(err)
}

// herdrAttachLoop runs the attach children for one pty: it spawns the child for
// unit, retries once with --takeover when herdr reports the terminal is already
// claimed, and restarts whenever a switch is pending. It returns the last
// child's wait error.
func (s *session) herdrAttachLoop(ptmx, tty *os.File, env []string, dir, unit string) error {
	diag := &diagScanner{}
	drained := make(chan struct{})
	go func() {
		// pty -> client, tapping the bytes for the attach diagnostic.
		_, _ = io.Copy(s.ch, io.TeeReader(tapReader{r: ptmx, s: s.status}, diag))
		close(drained)
	}()
	go func() { _, _ = io.Copy(ptmx, s.ch) }() // client keys -> pty

	takeover := false
	for {
		// A switch that arrived while no child was running.
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
		}
		diag.reset()
		// The client's unit id is a pane id; `herdr terminal attach` takes the
		// terminal id, so resolve it here (and again on every switch).
		cmd, err := herdrAttachSpawn(herdrAttachTargetFor(unit), takeover, tty, env, dir)
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		trackChild(cmd)
		s.att.set(cmd)
		s.mu.Lock()
		s.cmd = cmd
		s.mu.Unlock()

		// A switch that arrived during spawn/start (before the child was
		// recorded): hang the fresh child up already.
		if next, ok := s.att.pending(); ok {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			untrackChild(cmd)
			s.att.set(nil)
			s.mu.Lock()
			s.cmd = nil
			s.mu.Unlock()
			unit, takeover = next, false
			continue
		}

		werr := cmd.Wait()
		untrackChild(cmd)
		s.att.set(nil)
		s.mu.Lock()
		s.cmd = nil
		s.mu.Unlock()

		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
			continue
		}
		select { // let the reader drain the child's last bytes
		case <-drained:
			return werr // the pty closed under us: nothing left to attach
		case <-time.After(herdrAttachSettle):
		}
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
			continue
		}
		if !takeover && diag.contains(herdrTerminalAttachDiagnostic) {
			takeover = true
			continue
		}
		return werr
	}
}

// herdrTabAction drives a herdr session's units. Unlike tmux / zellij, whose
// tab command reaches a muxer that keeps its own client attached, a herdr unit
// is attached directly on this session's pty: select and new re-attach the pty
// child to the chosen unit, and closing the attached unit moves to another.
func (s *session) herdrTabAction(ctx context.Context, action, id, workspace, harness string) error {
	switch action {
	case "select":
		if id == "" {
			return errors.New("tab id required")
		}
		tab := herdrUnitTab(ctx, id)
		if tab == "" {
			return fmt.Errorf("herdr: unknown unit %q", id)
		}
		if err := runMuxer(ctx, "herdr", "tab", "focus", tab); err != nil {
			return err
		}
		s.switchUnit(id)
		return nil
	case "new":
		unit, err := herdrCreateTab(ctx, workspace, harness)
		if err != nil {
			return err
		}
		if unit == "" {
			return errors.New("herdr: tab create reported no pane")
		}
		s.switchUnit(unit)
		return nil
	case "close":
		if id == "" {
			return errors.New("tab id required")
		}
		pane := herdrUnitPaneID(ctx, id)
		if pane == "" {
			return fmt.Errorf("herdr: unknown unit %q", id)
		}
		if err := runMuxer(ctx, "herdr", "pane", "close", pane); err != nil {
			return err
		}
		if s.herdrAttachedUnit() == id {
			if next := herdrFirstUnit(ctx); next != "" {
				s.switchUnit(next)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown tab action %q", action)
}
