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

// herdrAttachPoll is how often the attach loop checks a running child's output
// for herdr's refusal diagnostic. A refused attach prints the line and then
// stays alive, so the loop cannot wait for the child to exit; ~50ms bounds how
// long the refusal sits before the --takeover retry fires.
const herdrAttachPoll = 50 * time.Millisecond

// killAttach hangs up an attach child and its process group. The child leads
// its own group (Setsid), so the negative pid reaches it and anything it
// spawned.
func killAttach(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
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
// running on the session's pty (if any), a one-slot channel carrying the unit
// a client asked to switch to, and coordination channels for delay-takeover
// while observing a pane owned by another client.
type herdrAttach struct {
	mu           sync.Mutex
	cmd          *exec.Cmd
	observing    bool
	attachedCh   chan struct{}
	switches     chan string
	observeInput chan []byte
	takeoverReq  chan struct{}
}

func newHerdrAttach() *herdrAttach {
	return &herdrAttach{
		switches:     make(chan string, 1),
		observeInput: make(chan []byte, 16),
		takeoverReq:  make(chan struct{}, 1),
	}
}

func (a *herdrAttach) setObserving(v bool) {
	a.mu.Lock()
	a.observing = v
	a.mu.Unlock()
}

func (a *herdrAttach) isObserving() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.observing
}

// notifyAttached wakes any caller waiting in requestHerdrTakeover for a live
// writable pty.
func (a *herdrAttach) notifyAttached() {
	a.mu.Lock()
	ch := a.attachedCh
	a.attachedCh = nil
	a.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// requestTakeover asks an observing attach loop to upgrade to --takeover and
// returns a channel that closes once the writable pty is live.
func (a *herdrAttach) requestTakeover() <-chan struct{} {
	a.mu.Lock()
	if a.attachedCh == nil {
		a.attachedCh = make(chan struct{})
	}
	ch := a.attachedCh
	a.mu.Unlock()
	select {
	case a.takeoverReq <- struct{}{}:
	default:
	}
	return ch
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

// requestHerdrTakeover upgrades an observing herdr session to a writable
// --takeover attach (delay takeover) and waits for the writable pty to come up.
// Returns true if the session now has a live pty.
func (s *session) requestHerdrTakeover(ctx context.Context) bool {
	if s.att == nil || !s.att.isObserving() {
		return false
	}
	ready := s.att.requestTakeover()
	select {
	case <-ready:
		return true
	case <-s.done:
		return false
	case <-ctx.Done():
		return false
	}
}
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
// attach` verb, then loops attach children across unit switches. Each attach
// child gets its own fresh pty pair: on macOS (XNU), when a Setsid+Setctty
// session leader exits, the kernel revokes its controlling slave tty even while
// the parent still holds the slave fd open, causing reads on the master to hit
// EOF and any subsequent child's TIOCSCTTY on that tty to fail with ENOENT.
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

	s.mu.Lock()
	s.herdrUnit = unit
	s.mu.Unlock()

	err := s.herdrAttachLoop(env, dir, unit)
	s.finish(err)
}

// herdrAttachFailed reports one attach-child failure on the client's terminal
// and parks the loop until the client asks for another unit or goes away. A
// failed attach spawn is a pane-level diagnostic, not the end of the session,
// so a later (successful) switch still attaches. It returns the unit the switch
// asked for, or ok=false when the caller is gone for good.
func (s *session) herdrAttachFailed(err error, clientGone <-chan struct{}) (string, bool) {
	_, _ = fmt.Fprintf(s.ch.Stderr(), "tunn.sh: %v\n", err)
	return s.att.waitSwitch(clientGone, nil)
}

// herdrAttachLoop runs the attach children for a herdr session, opening a fresh
// pty pair for each child. It spawns the child for unit, retries once with
// --takeover when herdr reports the terminal is already claimed, and restarts
// whenever a switch is pending. A refused attach prints its diagnostic and then
// stays alive, so the loop watches the running child's output and hangs it up
// itself (see watchAttach). It returns the last child's wait error.
func (s *session) herdrAttachLoop(baseEnv []string, dir, unit string) error {
	// clientGone closes when the caller's channel ends. Keystrokes are routed
	// to whichever child pty is currently attached; an attach child that
	// outlives its session keeps holding the terminal for every later client,
	// so the loop reaps it (below) rather than letting it linger.
	clientGone := make(chan struct{})
	go func() {
		defer close(clientGone)
		buf := make([]byte, 32<<10)
		for {
			n, err := s.ch.Read(buf)
			if n > 0 {
				s.mu.Lock()
				ptmx := s.ptmx
				s.mu.Unlock()
				if ptmx != nil {
					_, _ = ptmx.Write(buf[:n])
				} else if s.att.isObserving() {
					cp := append([]byte(nil), buf[:n]...)
					select {
					case s.att.observeInput <- cp:
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	closeChildPty := func(ptmx, tty *os.File, childDrained <-chan struct{}) {
		_ = tty.Close()
		if childDrained != nil {
			select {
			case <-childDrained:
			case <-clientGone:
			case <-time.After(herdrAttachSettle):
			}
		}
		s.ptmxMu.Lock()
		s.mu.Lock()
		if s.ptmx == ptmx {
			s.ptmx = nil
		}
		s.mu.Unlock()
		_ = ptmx.Close()
		s.ptmxMu.Unlock()
		if childDrained != nil {
			<-childDrained
		}
	}

	takeover := false
	var pendingInput []byte
	for {
		// A switch that arrived while no child was running.
		if next, ok := s.att.pending(); ok {
			unit, takeover, pendingInput = next, false, nil
		}
		// A detached session has no viewer, so it must not keep holding the
		// pane's exclusive terminal (a later client's attach would be refused
		// for the whole reattach grace window). Park here until the transport
		// is back, then attach again on a fresh pty. waitUp reports false when
		// the caller is gone for good, in which case there is nothing left to
		// attach.
		if !s.ts.waitUp(clientGone, nil) {
			return nil
		}

		ptmx, tty, err := pty.Open()
		if err != nil {
			next, ok := s.herdrAttachFailed(err, clientGone)
			if !ok {
				return nil
			}
			unit, takeover = next, false
			continue
		}
		s.mu.Lock()
		if s.pty != nil && s.pty.Cols != 0 && s.pty.Rows != 0 {
			_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(s.pty.Cols), Rows: uint16(s.pty.Rows)})
		}
		s.ptmx = ptmx
		s.herdrUnit = unit
		s.mu.Unlock()

		diag := &diagScanner{}
		childDrained := make(chan struct{})
		go func() {
			// pty -> client, tapping the bytes for the attach diagnostic.
			_, _ = io.Copy(s.ch, io.TeeReader(tapReader{r: ptmx, s: s.status}, diag))
			close(childDrained)
		}()

		env := append(append([]string(nil), baseEnv...), "SSH_TTY="+tty.Name())
		// The client's unit id is a pane id; `herdr terminal attach` takes the
		// terminal id, so resolve it here (and again on every switch).
		// down fires if the transport drops while this child is running, so the
		// watch below can hang the child up and release the terminal.
		down := s.ts.down()
		cmd, err := herdrAttachSpawn(herdrAttachTargetFor(unit), takeover, tty, env, dir)
		if err != nil {
			closeChildPty(ptmx, tty, childDrained)
			// A failed attach spawn is a pane-level failure, not the end of
			// the session: report it and park until the client asks for
			// another unit. Returning here is what turns a pane switch into
			// the client's "Reconnecting…" — a switch is not a reconnect.
			next, ok := s.herdrAttachFailed(err, clientGone)
			if !ok {
				return nil
			}
			unit, takeover = next, false
			continue
		}
		if err := cmd.Start(); err != nil {
			closeChildPty(ptmx, tty, childDrained)
			// Same handling: name the failing path component (Go's own
			// `fork/exec <argv[0]>` points at the binary whatever the cause),
			// report it as a pane-level diagnostic, and park rather than end
			// the session.
			next, ok := s.herdrAttachFailed(herdrAttachSpawnError(cmd, err), clientGone)
			if !ok {
				return nil
			}
			unit, takeover = next, false
			continue
		}
		trackChild(cmd)
		s.att.set(cmd)
		s.mu.Lock()
		s.cmd = cmd
		s.mu.Unlock()
		s.att.notifyAttached()
		if len(pendingInput) > 0 {
			_, _ = ptmx.Write(pendingInput)
			pendingInput = nil
		}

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
			closeChildPty(ptmx, tty, childDrained)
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
		stopWatch()
		untrackChild(cmd)
		s.att.set(nil)
		s.mu.Lock()
		s.cmd = nil
		s.mu.Unlock()
		closeChildPty(ptmx, tty, childDrained)

		// The transport detached while the child ran (or the child exited just
		// as it did): park at the top and re-attach the same unit on a fresh
		// pty once the client is back — the pane outlives a flaky link.
		if !s.ts.isUp() {
			continue
		}
		if next, ok := s.att.pending(); ok {
			unit, takeover = next, false
			continue
		}
		select {
		case <-clientGone:
			return werr // the caller went away: nothing left to attach
		default:
		}
		if !takeover && diag.contains(herdrTerminalAttachDiagnostic) {
			// Delay takeover: another client owns this pane's writable slot.
			// Watch read-only via `herdr terminal session observe` until the
			// user sends input or a Chat prompt, then upgrade to --takeover.
			outcome, nextUnit, input := s.runObserve(unit, baseEnv, dir, clientGone, down)
			switch outcome {
			case observeUnavailable:
				takeover = true
				continue
			case observeTakeover:
				takeover = true
				pendingInput = input
				continue
			case observeSwitch:
				unit, takeover, pendingInput = nextUnit, false, nil
				continue
			case observeStreamClosed, observeTransportDown:
				takeover, pendingInput = false, nil
				continue
			case observeGone:
				return werr
			}
		}
		// A detach while draining must park too, not end the session:
		// the pane survives a flaky link.
		if !s.ts.isUp() {
			continue
		}
		// A tab action of this session (a close) resolves its replacement unit
		// with further herdr CLI round trips, which can outlast the child's
		// exit. While one is in flight, wait for the switch it will set rather
		// than ending the session: the pane is being replaced, not gone.
		if s.herdrActionInFlight() {
			if next, ok := s.att.waitSwitchFor(clientGone, nil, herdrActionWindow); ok {
				unit, takeover = next, false
				continue
			}
		}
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
