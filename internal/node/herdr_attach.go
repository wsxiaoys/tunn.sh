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

// herdrActionWindow is how long the attach loop waits for the replacement unit
// a tab action in flight will set, after the attach child herdr ended. A close
// resolves its replacement with further CLI round trips, which can outlast
// herdrAttachSettle; the session must survive that window (the pane is being
// replaced, not gone).
const herdrActionWindow = 5 * time.Second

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

// dump returns the bytes captured so far (temporary probe diagnostic).
func (d *diagScanner) dump() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(d.buf)
}

// herdrAttachPoll is how often the attach loop checks a running child's output
// for herdr's refusal diagnostic. A refused attach prints the line and then
// stays alive, so the loop cannot wait for the child to exit; ~50ms bounds how
// long the refusal sits before the --takeover retry fires.
const herdrAttachPoll = 50 * time.Millisecond

// herdrDetachGrace is how long an attach child gets to honour a SIGTERM and
// detach cleanly before it is killed outright. herdr releases a terminal's
// "already has an attached client" record only on its own detach path, so a
// SIGKILL leaves the terminal claimed and the next attach refused.
const herdrDetachGrace = 150 * time.Millisecond

// killAttach hangs up an attach child and its process group, politely first:
// SIGTERM so herdr can detach and release the terminal, then SIGKILL once
// herdrDetachGrace has passed and the group is still there. The child leads its
// own group (Setsid), so the negative pid reaches it and anything it spawned.
func killAttach(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	go func() {
		t := time.NewTimer(herdrDetachGrace)
		defer t.Stop()
		<-t.C
		// Probe the group first so the SIGKILL does not land on a pid the OS
		// has already recycled.
		if err := syscall.Kill(-pid, syscall.Signal(0)); err == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
}

// herdrAttachRefusal reports whether the child exited on its own with a
// non-zero status — how a refused attach reports itself on current herdr. An
// older herdr printed the refusal and stayed alive, which the diagnostic tap
// caught; this one prints and exits, so the tap can miss it and the --takeover
// retry would never arm. A switch's own kill arrives as a signal, not an exit.
func herdrAttachRefusal(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.Exited() && ee.ExitCode() != 0
}

// probeTail bounds what the temporary probe log prints of a child's output.
func probeTail(s string) string {
	if len(s) > 300 {
		return s[len(s)-300:]
	}
	return s
}

// watchAttach hangs cmd up the moment any of three things happens: herdr's
// refusal diagnostic appears in diag, the caller goes away (clientGone closes),
// or the resume transport detaches (transportDown closes), and returns a stop
// that ends the watch once Wait has returned for any reason.
//
// Each event means the running child can no longer do useful work: the refused
// client prints the line and then stays alive, so Wait alone would never return
// and the --takeover retry would be unreachable; an attach child that outlives
// its session keeps holding the terminal for every later client; and a detached
// session has no viewer, so its child must release the pane's exclusive terminal
// rather than keeping it claimed for the whole reattach grace window. Any of the
// three kills the child so the loop's Wait returns promptly.
//
// transportDown may be nil (no resume transport, or a test): a nil channel never
// fires.
//
// refusal is checked only while a --takeover retry is still available: the
// diagnostic is a substring, and once takeover has been tried a stray match in
// the pane's own output must not fail a working session. The caller-gone and
// transport-down kills are armed unconditionally.
func watchAttach(diag *diagScanner, cmd *exec.Cmd, clientGone, transportDown <-chan struct{}, watchRefusal bool) (stop func()) {
	stopc := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(herdrAttachPoll)
		defer t.Stop()
		for {
			select {
			case <-stopc:
				return
			case <-clientGone:
				killAttach(cmd)
				return
			case <-transportDown:
				killAttach(cmd)
				return
			case <-t.C:
				if watchRefusal && diag.contains(herdrTerminalAttachDiagnostic) {
					killAttach(cmd)
					return
				}
			}
		}
	}()
	return func() {
		close(stopc)
		<-stopped
	}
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
	killAttach(cmd)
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

// waitSwitch blocks until the client asks to switch unit, or the session ends
// (clientGone or drained fires). It reports the pending unit and true, or ""
// and false when there is nothing left to attach. A parked loop uses it after a
// failed attach spawn so the pane stays claimed by the session, not by a dead
// child, until the client asks for another unit.
func (a *herdrAttach) waitSwitch(clientGone, drained <-chan struct{}) (string, bool) {
	select {
	case u := <-a.switches:
		return u, true
	case <-clientGone:
		return "", false
	case <-drained:
		return "", false
	}
}

// waitSwitchFor is waitSwitch with a deadline: it blocks until a switch is
// pending, the session ends, or d elapses. It reports the pending unit and
// true, or "" and false when none arrived in time.
func (a *herdrAttach) waitSwitchFor(clientGone, drained <-chan struct{}, d time.Duration) (string, bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case u := <-a.switches:
		return u, true
	case <-clientGone:
		return "", false
	case <-drained:
		return "", false
	case <-t.C:
		return "", false
	}
}

// herdrAttachSpawn starts one attach child on tty. A test replaces it to record
// the argv and control the child.
//
// It resolves the two paths a later Start can fail on before it runs anything:
// Go renders every fork failure as `fork/exec <argv[0]>: <errno>`, naming the
// binary even when the child's working directory is what is missing, so an
// unresolvable binary and a bad directory would arrive indistinguishable. It
// reports which of the two failed and with which path, and stat's the resolved
// directory so a stale cwd is refused by name rather than by a misleading
// fork errno.
var herdrAttachSpawn = func(unit string, takeover bool, tty *os.File, env []string, dir string) (*exec.Cmd, error) {
	if dir != "" {
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("herdr: working directory %s: %v", dir, err)
		}
	}
	bin, err := exec.LookPath("herdr")
	if err != nil {
		return nil, fmt.Errorf("herdr: %v", err)
	}
	cmd := exec.Command(bin, herdrAttachArgv(unit, takeover)...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	return cmd, nil
}

// herdrWorkDir is an attach child's starting directory: the user's home when it
// resolves to a directory that exists, else "/". The home directory is only a
// starting cwd, so a missing or unreadable one must not stop an attach — and a
// blank dir would let Start report its failure against argv[0], the wrong
// object.
func herdrWorkDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "/"
	}
	if st, err := os.Stat(home); err != nil || !st.IsDir() {
		return "/"
	}
	return home
}

// herdrAttachSpawnError names the path component an attach child's Start
// actually failed on. Go's own message points at the binary (`fork/exec
// <argv[0]>`) whatever the real cause, so re-check the two paths the child is
// built from and say which one is absent; only then fall back to the errno.
func herdrAttachSpawnError(cmd *exec.Cmd, err error) error {
	if _, statErr := os.Stat(cmd.Path); statErr != nil {
		return fmt.Errorf("herdr: attach binary %s: %v", cmd.Path, statErr)
	}
	if cmd.Dir != "" {
		if _, statErr := os.Stat(cmd.Dir); statErr != nil {
			return fmt.Errorf("herdr: attach working directory %s: %v", cmd.Dir, statErr)
		}
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Errorf("herdr: attach spawn: %v", errno.Error())
	}
	return fmt.Errorf("herdr: attach spawn: %v", err)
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

// herdrActionInFlight reports whether a tab action is currently resolving for
// this session (the attach loop waits for its replacement unit rather than
// ending the session).
func (s *session) herdrActionInFlight() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.herdrBusy > 0
}

// herdrActionStart and herdrActionEnd bracket a tab action, so the attach loop
// can tell a pane being replaced from a session that is really done.
func (s *session) herdrActionStart() {
	s.mu.Lock()
	s.herdrBusy++
	s.mu.Unlock()
}

func (s *session) herdrActionEnd() {
	s.mu.Lock()
	if s.herdrBusy > 0 {
		s.herdrBusy--
	}
	s.mu.Unlock()
}

// switchUnit re-attaches the session's pty to another herdr unit: the running
// attach child is killed and the loop restarts on unit. With no child running
// yet the unit is simply recorded, and the loop's own pre-spawn check picks it
// up.
func (s *session) switchUnit(unit string) {
	fmt.Fprintf(os.Stderr, "[probe] switchUnit -> %q\n", unit)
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
	// The home directory is only a starting cwd; a missing one falls back to
	// "/" rather than leaving dir blank (which makes Start report its failure
	// against the binary).
	dir := herdrWorkDir()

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

// herdrAttachFailed reports one attach-child failure on the client's terminal
// and parks the loop until the client asks for another unit or goes away. A
// failed attach spawn is a pane-level diagnostic, not the end of the session —
// the pty is kept, exactly as the loop keeps it across a transport drop, so a
// later (successful) switch still attaches. It returns the unit the switch
// asked for, or ok=false when the caller is gone for good.
func (s *session) herdrAttachFailed(err error, clientGone, drained <-chan struct{}) (string, bool) {
	_, _ = fmt.Fprintf(s.ch.Stderr(), "tunn.sh: %v\n", err)
	return s.att.waitSwitch(clientGone, drained)
}

// herdrAttachLoop runs the attach children for one pty: it spawns the child for
// unit, retries once with --takeover when herdr reports the terminal is already
// claimed, and restarts whenever a switch is pending. A refused attach prints
// its diagnostic and then stays alive, so the loop watches the running child's
// output and hangs it up itself (see watchAttach). It returns the last child's
// wait error.
func (s *session) herdrAttachLoop(ptmx, tty *os.File, env []string, dir, unit string) error {
	diag := &diagScanner{}
	drained := make(chan struct{})
	go func() {
		// pty -> client, tapping the bytes for the attach diagnostic.
		_, _ = io.Copy(s.ch, io.TeeReader(tapReader{r: ptmx, s: s.status}, diag))
		close(drained)
	}()
	// clientGone closes when the caller's channel ends. An attach child that
	// outlives its session keeps holding the terminal for every later client,
	// so the loop reaps it (below) rather than letting it linger.
	clientGone := make(chan struct{})
	go func() {
		_, _ = io.Copy(ptmx, s.ch) // client keys -> pty
		close(clientGone)
	}()

	takeover := false
	// herdrAttachHeldRetry is how long a session holds before re-attempting a
	// pane another client has attached.
	const herdrAttachHeldRetry = 3 * time.Second
	for {
		// A switch that arrived while no child was running.
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
		}
		// A detached session has no viewer, so it must not keep holding the
		// pane's exclusive terminal (a later client's attach would be refused
		// for the whole reattach grace window). Park here until the transport
		// is back, then attach again on the same pty. waitUp reports false when
		// the caller is gone for good, in which case there is nothing left to
		// attach.
		if !s.ts.waitUp(clientGone, drained) {
			why := "clientGone"
			select {
			case <-drained:
				why = "drained"
			default:
			}
			fmt.Fprintf(os.Stderr, "[probe] loop: waitUp false (%s) -> returning nil\n", why)
			return nil
		}
		diag.reset()
		// The client's unit id is a pane id; `herdr terminal attach` takes the
		// terminal id, so resolve it here (and again on every switch).
		// down fires if the transport drops while this child is running, so the
		// watch below can hang the child up and release the terminal.
		down := s.ts.down()
		fmt.Fprintf(os.Stderr, "[probe] attach spawn unit=%q target=%q takeover=%v\n", unit, herdrAttachTargetFor(unit), takeover)
		cmd, err := herdrAttachSpawn(herdrAttachTargetFor(unit), takeover, tty, env, dir)
		if err != nil {
			// A failed attach spawn is a pane-level failure, not the end of
			// the session: report it and park on the pty until the client
			// asks for another unit. Returning here is what turns a pane
			// switch into the client's "Reconnecting…" — a switch is not a
			// reconnect.
			next, ok := s.herdrAttachFailed(err, clientGone, drained)
			if !ok {
				return nil
			}
			unit, takeover = next, false
			continue
		}
		if err := cmd.Start(); err != nil {
			// Same handling: name the failing path component (Go's own
			// `fork/exec <argv[0]>` points at the binary whatever the cause),
			// report it as a pane-level diagnostic, and park rather than end
			// the session.
			next, ok := s.herdrAttachFailed(herdrAttachSpawnError(cmd, err), clientGone, drained)
			if !ok {
				return nil
			}
			unit, takeover = next, false
			continue
		}
		trackChild(cmd)
		fmt.Fprintf(os.Stderr, "[probe] attach child started unit=%q pid=%d takeover=%v\n", unit, cmd.Process.Pid, takeover)
		s.att.set(cmd)
		s.mu.Lock()
		s.cmd = cmd
		s.mu.Unlock()

		// A switch that arrived during spawn/start (before the child was
		// recorded): hang the fresh child up already.
		if next, ok := s.att.pending(); ok {
			killAttach(cmd)
			_ = cmd.Wait()
			untrackChild(cmd)
			s.att.set(nil)
			s.mu.Lock()
			s.cmd = nil
			s.mu.Unlock()
			unit, takeover = next, false
			continue
		}

		// While the child runs, watch for the ways it can stop being useful
		// without exiting on its own: herdr's refusal diagnostic (a refused
		// attach prints the line and then stays alive, so Wait alone would
		// never return and the --takeover retry below would be unreachable), a
		// caller that went away, and a resume transport that detached while the
		// session waits out its reattach grace window. Each kills the child so
		// Wait returns.
		stopWatch := watchAttach(diag, cmd, clientGone, down, !takeover)
		werr := cmd.Wait()
		fmt.Fprintf(os.Stderr, "[probe] attach child exited unit=%q err=%v diagRefusal=%v refusalExit=%v tsUp=%v takeover=%v seen=%q\n", unit, werr, diag.contains(herdrTerminalAttachDiagnostic), herdrAttachRefusal(werr), s.ts.isUp(), takeover, probeTail(diag.dump()))
		stopWatch()
		untrackChild(cmd)
		s.att.set(nil)
		s.mu.Lock()
		s.cmd = nil
		s.mu.Unlock()

		// A refused attach reports itself by exiting non-zero on its own (a
		// switch's own kill arrives as a signal, not an exit), and by then the
		// transport is usually already down — so handle it before the transport
		// check, or the loop respawns into the same refusal and the client
		// redials forever.
		// herdr gives a terminal's writable owner slot to one client only, so a
		// refusal means another client owns the pane. Do NOT preempt it: that
		// makes two clients kick each other in a loop (B takes over, A is
		// displaced and redials, A takes over, B is displaced). Fall back to
		// herdr's read-only observer instead — any number of observers may watch
		// a pane without taking the slot — so this client still shows the pane
		// and the session survives, and try to take the slot back when the
		// observer's stream ends. Only a human's explicit takeover preempts.
		if diag.contains(herdrTerminalAttachDiagnostic) {
			fmt.Fprintf(os.Stderr, "[probe] loop: pane held by another client, observing %s\n", unit)
			next, ok := s.runObserve(unit, tty, env, dir, clientGone, drained)
			if !ok {
				return nil
			}
			if next != "" {
				unit = next
			}
			continue
		}

		// The transport detached while the child ran (or the child exited just
		// as it did): park at the top, keeping the pty, and re-attach the same
		// unit once the client is back — the pane outlives a flaky link.
		if !s.ts.isUp() {
			continue
		}
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
			continue
		}
		select { // let the reader drain the child's last bytes
		case <-clientGone:
			return werr // the caller went away: nothing left to attach
		case <-drained:
			return werr // the pty closed under us: nothing left to attach
		case <-time.After(herdrAttachSettle):
		}
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
			continue
		}
		// (the refusal case is handled above, before the transport check)
		// A detach during the settle window must park too, not end the session:
		// the pane survives a flaky link.
		if !s.ts.isUp() {
			continue
		}
		// A tab action of this session (a close) resolves its replacement unit
		// with further herdr CLI round trips, which can outlast the settle
		// window above. While one is in flight, wait for the switch it will set
		// rather than ending the session: the pane is being replaced, not gone.
		if s.herdrActionInFlight() {
			if next, ok := s.att.waitSwitchFor(clientGone, drained, herdrActionWindow); ok {
				unit, takeover = next, false
				continue
			}
		}
		fmt.Fprintf(os.Stderr, "[probe] loop: returning -> session ends (err=%v)\n", werr)
		return werr
	}
}

// herdrTabAction drives a herdr session's units. Unlike tmux / zellij, whose
// tab command reaches a muxer that keeps its own client attached, a herdr unit
// is attached directly on this session's pty: select and new re-attach the pty
// child to the chosen unit, and closing the attached unit moves to another.
func (s *session) herdrTabAction(ctx context.Context, action, id, workspace, harness string) error {
	s.herdrActionStart()
	defer s.herdrActionEnd()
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
			next := herdrFirstUnit(ctx)
			if next == "" {
				// A listing that names nothing for a moment after the close
				// must not read as "no unit left": fall back to herdr's focused
				// pane so the loop still gets a switch instead of ending the
				// session.
				next = herdrFocusedUnit(ctx)
			}
			if next != "" {
				s.switchUnit(next)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown tab action %q", action)
}
