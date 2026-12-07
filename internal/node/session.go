package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
)

type ptyRequest struct {
	Term       string
	Cols, Rows uint32
	Width, H   uint32
	Modes      string
}

// session is one inner SSH "session" channel.
type session struct {
	srv *innerServer
	sc  *ssh.ServerConn // owning connection, for forwarding the caller's agent back
	ch  ssh.Channel
	cs  *connState // owning connection's state (active shell for cwd); may be nil

	mu      sync.Mutex
	env     []string
	pty     *ptyRequest
	started bool
	kind    string // action claimed by claimStart, launched after the request is acked
	arg     string
	cmd     *exec.Cmd
	ptmx    *os.File
	done    chan struct{}

	// proto holds the active in-process terminal stream when the session is
	// backed by a protoSource provider (e.g. rex, hc) instead of a child
	// process. protoSwitch carries a newly selected, created, or fallback unit
	// ID from tabAction so runProto restarts the stream on the new unit.
	// protoCancel cancels an in-flight dial or close-wait in runProto when
	// hangup fires. Guarded by mu.
	// focusMu serializes focus()/blur() with runProto's initial Focus() call
	// on a newly opened stream. Lock ordering: focusMu -> mu.
	focusMu     sync.Mutex
	proto       muxer.ProtoStream
	protoSwitch chan string
	protoCancel context.CancelFunc
	focused     bool

	// attachSwitch carries the attach command to re-exec when an
	// AttachRetargeter provider's focus moved via tabAction ("select", "new",
	// or "close"): runAttach re-execs it on the existing PTY so the pipe-a-TUI
	// client repaints to the focused unit without dropping the SSH session.
	// attachRetarget is that provider (nil otherwise). attachIn is the current
	// attach child's input sink (ptmx or stdin pipe) fed by runAttach's single
	// pumpAttachInput goroutine. attachCmd is the command currently running
	// (or about to start) in runAttach, so tabAction skips needless restarts
	// when the focused unit has not changed. All guarded by mu.
	attachSwitch   chan string
	attachRetarget muxer.AttachRetargeter
	attachIn       io.WriteCloser
	attachCmd      string

	// closing and closingDone coordinate tabAction("close") with runProto:
	// killing the active unit can close its stream before CloseTab returns and
	// queues the surviving neighbour on protoSwitch, so the pump waits for
	// closingDone before treating the exit as session end. Guarded by mu.
	closing     int
	closingDone chan struct{}

	// hangingUp is set by hangup when the caller goes away. hangup can run
	// while the command is still being launched — s.cmd not yet recorded — so
	// it cannot signal the process group itself; the flag tells recordCmd to
	// do it the moment the command becomes known (see recordCmd).
	hangingUp bool

	// Agent forwarding (`ssh -A`): a Unix socket the session's commands find
	// in SSH_AUTH_SOCK, whose connections are spliced back to the caller's
	// agent over the connection. Only one is allowed per session.
	agentLn   net.Listener
	agentDir  string
	agentSock string
	agentOnce sync.Once

	// ptmxMu coordinates the pty's lifetime for state queries: a query holds
	// the read lock across termState (which reads the pty's foreground pgid),
	// and runPty holds the write lock while it clears and closes ptmx. Kept
	// apart from mu, which must not be held across the stateTimeout call.
	ptmxMu sync.RWMutex

	// selectedUnit is the unit a client picked for a muxer whose CLI cannot
	// natively focus individual units (e.g. a pane id inside a split tab).
	// The state reports it as the active unit so the app's tab strip — and the
	// Chat view that follows it — move with the pick. Empty means no pick yet.
	// Guarded by mu.
	selectedUnit string

	// lastMuxer and lastTabs retain the most recent successful muxer tab list
	// so a transient muxerTabs error during state() does not flash 0 tabs.
	// Guarded by mu.
	lastMuxer string
	lastTabs  []Tab
}

func newSession(s *innerServer, sc *ssh.ServerConn, ch ssh.Channel, cs *connState) *session {
	return &session{srv: s, sc: sc, ch: ch, cs: cs, done: make(chan struct{})}
}

func (s *session) serve(reqs <-chan *ssh.Request) {
	// Close the forwarded-agent socket and temp dir however this session ends,
	// including when a command never starts (an exec that failed to launch, an
	// sftp session, or a bare channel close).
	defer s.closeAgent()
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			var p ptyRequest
			if s.isStarted() || ssh.Unmarshal(req.Payload, &p) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			if p.Cols == 0 || p.Rows == 0 { // e.g. ssh -tt without a local tty
				p.Cols, p.Rows = 80, 24
			}
			s.mu.Lock()
			s.pty = &p
			s.mu.Unlock()
			_ = req.Reply(true, nil)
		case "env":
			var kv struct{ Name, Value string }
			if ssh.Unmarshal(req.Payload, &kv) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			if kv.Name == initialTabEnvName {
				trimmed := strings.TrimSpace(kv.Value)
				var tab string
				if trimmed != "" {
					var ok bool
					tab, ok = validInitialTab(trimmed)
					if !ok {
						_ = req.Reply(false, nil)
						continue
					}
				}
				s.mu.Lock()
				if s.started {
					s.mu.Unlock()
					_ = req.Reply(false, nil)
					continue
				}
				s.selectedUnit = tab
				s.mu.Unlock()
				_ = req.Reply(true, nil)
				continue
			}
			if !allowedEnv(kv.Name) {
				_ = req.Reply(false, nil)
				continue
			}
			s.mu.Lock()
			s.env = append(s.env, kv.Name+"="+kv.Value)
			s.mu.Unlock()
			_ = req.Reply(true, nil)
		case "window-change":
			var w struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &w) == nil {
				s.resizePixels(w.Cols, w.Rows, w.Width, w.Height)
			}
			_ = req.Reply(true, nil)
		case "signal":
			var sig struct{ Name string }
			if ssh.Unmarshal(req.Payload, &sig) == nil {
				s.signal(sig.Name)
			}
			_ = req.Reply(true, nil)
		case "shell", "exec", "subsystem":
			var arg struct{ Value string }
			if req.Type != "shell" {
				_ = ssh.Unmarshal(req.Payload, &arg)
			}
			if !s.claimStart(req.Type, arg.Value) {
				_ = req.Reply(false, nil)
				continue
			}
			// Acknowledge the request before launching the command it
			// starts: the command runs in its own process, so if it
			// finishes first it sends its exit status and closes the
			// channel ahead of this acknowledgement — and a caller still
			// inside ssh.Session.Start reads that close as a bare EOF, with
			// no output and no exit status. Replying first puts the
			// acknowledgement ahead of everything the command produces.
			_ = req.Reply(true, nil)
			s.launch()
		case "auth-agent-req@openssh.com":
			if s.isStarted() || s.sc == nil || !s.startAgent() {
				_ = req.Reply(false, nil)
				continue
			}
			// Acknowledge before serving so the caller knows the forward is
			// up; the socket is ready by now, so nothing can race to it.
			_ = req.Reply(true, nil)
			go s.serveAgent()
		default:
			_ = req.Reply(false, nil)
		}
	}
	// The caller closed the channel: hang up whatever is still running.
	s.hangup()
}

func (s *session) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

// startAgent sets up `ssh -A` forwarding: a private 0700 temp dir holding a
// 0600 Unix socket the session's commands dial through SSH_AUTH_SOCK. It
// returns false (without touching the filesystem) if this session already has
// one, so a repeated auth-agent-req is rejected rather than leaking a second
// socket.
func (s *session) startAgent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentLn != nil {
		return false
	}
	dir, err := os.MkdirTemp("", "tunn-agent-*")
	if err != nil {
		return false
	}
	// MkdirTemp honours umask; enforce 0700 so only the login user can reach
	// the socket, whatever the daemon's umask.
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return false
	}
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		return false
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(dir)
		return false
	}
	s.agentDir, s.agentSock, s.agentLn = dir, sock, ln
	return true
}

// serveAgent splices every connection the session's commands open on the
// forwarded socket back to the caller's SSH agent, until the listener closes
// (session end).
func (s *session) serveAgent() {
	s.mu.Lock()
	ln := s.agentLn
	s.mu.Unlock()
	if ln == nil {
		return
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go s.spliceAgent(c)
	}
}

// spliceAgent opens an auth-agent@openssh.com reverse channel to the caller
// and copies bytes both ways between it and the local Unix connection. A
// failed open (the client refuses or the connection is gone) closes the local
// connection; serveAgent keeps accepting.
func (s *session) spliceAgent(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	sc := s.sc
	s.mu.Unlock()
	if sc == nil {
		return
	}
	ch, reqs, err := sc.OpenChannel("auth-agent@openssh.com", nil)
	if err != nil {
		return
	}
	defer ch.Close()
	go ssh.DiscardRequests(reqs)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, c)
		_ = ch.CloseWrite() // EOF to the agent without closing the read side
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, ch)
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()
}

// closeAgent tears down the forwarded-agent socket and its temp dir exactly
// once, for whichever of serve or run ends first.
func (s *session) closeAgent() {
	s.agentOnce.Do(func() {
		s.mu.Lock()
		ln, dir := s.agentLn, s.agentDir
		s.agentLn, s.agentDir, s.agentSock = nil, "", ""
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	})
}

// claimStart takes the session's single start request (shell/exec/subsystem),
// recording what to run but launching nothing; false rejects the request. serve
// acknowledges the request and only then calls launch, so the acknowledgement
// is written before the command can produce output, an exit status or a channel
// close: the command is a separate process, and one that exits at once on a
// loaded host can otherwise close the channel while the caller is still waiting
// for the acknowledgement — which the caller reads as a bare EOF.
func (s *session) claimStart(kind, arg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return false
	}
	s.started = true
	// A subsystem other than sftp is rejected — and, as before, still
	// consumes the session's one start request.
	if kind == "subsystem" && arg != "sftp" {
		return false
	}
	s.kind, s.arg = kind, arg
	return true
}

// launch runs the action claimed by claimStart. It must run only after the
// start request has been acknowledged — see serve.
func (s *session) launch() {
	s.mu.Lock()
	kind, arg, hasPty := s.kind, s.arg, s.pty != nil
	s.mu.Unlock()

	switch kind {
	case "subsystem":
		go s.sftp()
	case "exec":
		go s.run(shellCommand(arg)) // --shell is ignored
	default:
		if s.cs != nil {
			s.cs.setShell(s) // this login answers the connection's cwd queries
		}
		if hasPty {
			if src := s.protoSource(); src != nil {
				go s.runProtoEnsure(src)
				return
			}
		}
		switch {
		case hasPty && s.srv.shell != "":
			go s.runShellAttach()
		default:
			s.mu.Lock()
			s.selectedUnit = ""
			s.mu.Unlock()
			go s.run(loginShell()) // a mux needs a terminal
		}
	}
}

// attachCommand is the command the node execs for an interactive login whose
// --shell names a muxer. A provider with an ensure step may return an
// id-qualified attach (creating a unit first when the target has none); otherwise
// the configured shell is used unchanged.
func attachCommand(ctx context.Context, shell string) string {
	if shell == "" {
		return shell
	}
	q := muxer.Query{Shell: shell}
	if m := muxer.Active(ctx, q); m != nil {
		if cmd := muxer.EnsureAttachUnit(ctx, m, q); cmd != "" {
			return cmd
		}
	}
	return shell
}

// shellAttach resolves the active muxer for s.srv.shell and runs its
// attach-time ensure step under a bounded context, returning the muxer (if any)
// and the attach command to exec. When the client supplied TUNN_INITIAL_TAB
// before starting the shell, it selects that tab up front and retargets any
// AttachRetargeter before exec, falling back cleanly if the tab is stale.
func (s *session) shellAttach() (muxer.Muxer, string) {
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	q := s.term().muxQuery(false)
	if q.Shell == "" {
		return nil, ""
	}
	initial := q.Unit
	m := muxer.Active(ctx, q)
	if m == nil {
		if initial != "" {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
		}
		return nil, q.Shell
	}
	ensureCmd := muxer.EnsureAttachUnit(ctx, m, q)
	if initial != "" {
		selQ := q
		selQ.Unit = ""
		next, err := m.SelectTab(ctx, selQ, initial)
		if err == nil {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = next
			}
			s.mu.Unlock()
			q.Unit = next
			if r, ok := m.(muxer.AttachRetargeter); ok {
				if cmd := r.RetargetCmd(ctx, q); cmd != "" {
					return m, cmd
				}
			}
		} else {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
		}
	}
	if ensureCmd != "" {
		return m, ensureCmd
	}
	return m, q.Shell
}

// runShellAttach runs the bounded attach-time ensure off the serve(reqs)
// goroutine, then hands off to run — or to runAttach for a pipe-a-TUI provider
// that opts into in-session attach retargeting (see muxer.AttachRetargeter).
func (s *session) runShellAttach() {
	m, cmd := s.shellAttach()
	r, _ := m.(muxer.AttachRetargeter)
	if r == nil {
		s.run(customShell(cmd))
		return
	}
	s.mu.Lock()
	s.attachRetarget = r
	s.mu.Unlock()
	s.runAttach(cmd)
}

// runProtoEnsure runs the provider's attach-time ensure step under a bounded
// context off the serve(reqs) goroutine before handing off to runProto.
func (s *session) runProtoEnsure(src muxer.ProtoSource) {
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	q := s.term().muxQuery(false)
	if m := muxer.Active(ctx, q); m != nil {
		_ = muxer.EnsureAttachUnit(ctx, m, q)
	}
	cancel()
	s.runProto(src)
}

func (s *session) fail(msg string, code int) {
	_, _ = io.WriteString(s.ch.Stderr(), msg)
	s.exit(code)
}

func (s *session) exit(code int) {
	_, _ = s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = s.ch.Close()
}

func (s *session) sftp() {
	defer close(s.done)
	// sftp closes its conn when done; keep the channel open until we've
	// sent the exit status.
	if err := serveSFTP(noClose{s.ch}); err != nil {
		s.exit(1)
		return
	}
	s.exit(0)
}

// serveSFTP serves one SFTP session on rw, from the home directory, until
// the client goes away. Both `sftp -J` and the web app's files come here.
func serveSFTP(rw io.ReadWriteCloser) error {
	opts := []sftp.ServerOption{}
	if home, err := os.UserHomeDir(); err == nil {
		opts = append(opts, sftp.WithServerWorkingDirectory(home))
	}
	srv, err := sftp.NewServer(rw, opts...)
	if err != nil {
		return err
	}
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

type noClose struct{ io.ReadWriter }

func (noClose) Close() error { return nil }

// protoSource returns the protoSource provider for this interactive shell when
// --shell names one (e.g. "rex attach"), or when the session is hosted inside
// a protoSource core with an explicitly selected unit. Returning non-nil causes
// launch to open an in-process stream instead of exec'ing a child (critical
// for rex, whose CLI `rex attach` is print-only).
func (s *session) protoSource() muxer.ProtoSource {
	q := s.term().muxQuery(false)
	if q.Shell != "" {
		prog := muxer.ProgramName(q.Shell)
		for _, m := range muxer.All() {
			if m.Name() == prog {
				ps, _ := m.Muxer.(muxer.ProtoSource)
				return ps
			}
		}
		return nil
	}
	if q.Unit != "" {
		if m := muxer.Active(context.Background(), q); m != nil {
			ps, _ := m.(muxer.ProtoSource)
			return ps
		}
	}
	return nil
}

const (
	// protoResetModes restores common terminal modes that a previously viewed
	// unit or TUI may have altered (alt screen, mouse/focus/paste/sync-output/
	// keypad/origin modes, cursor visibility, autowrap, scroll margins, SGR)
	// before replaying a target screen. Every sequence is handled by both
	// standard xterm-like terminals and tunn.sh's embedded conduit_vt.
	protoResetModes = "\x1b[?1049l\x1b[?1047l" +
		"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1007l\x1b[?2004l\x1b[?2026l" +
		"\x1b[?1l\x1b[?6l\x1b[?7h\x1b[?25h\x1b[?66l\x1b[4l" +
		"\x1b[r\x1b[0m"

	// protoAttachReset clears the visible screen and homes the cursor on first
	// attach without wiping a desktop SSH client's pre-attach scrollback.
	protoAttachReset = protoResetModes + "\x1b[2J\x1b[H"

	// protoSwitchReset also clears scrollback (CSI 3 J) when switching units so
	// the previous unit's scrollback never bleeds into the newly selected unit.
	protoSwitchReset = protoResetModes + "\x1b[2J\x1b[3J\x1b[H"
)

// beginClose marks a tabAction("close") in flight so runProto waits for its
// retarget decision instead of ending the session on the dying unit's EOF.
// Must be paired with endCloseLocked under s.mu.
func (s *session) beginClose() {
	s.mu.Lock()
	if s.closing == 0 {
		s.closingDone = make(chan struct{})
	}
	s.closing++
	s.mu.Unlock()
}

// endCloseLocked finishes one in-flight tabAction("close"). Caller must hold
// s.mu; closingDone is closed only after any retarget has been queued so a
// waking pump observes it immediately.
func (s *session) endCloseLocked() {
	s.closing--
	if s.closing == 0 && s.closingDone != nil {
		close(s.closingDone)
		s.closingDone = nil
	}
}

// awaitRetarget drains any queued retarget from switchCh under s.mu. If a
// tabAction("close") is currently in flight (and the session is not hanging up
// and no retarget is already queued), it waits until that close finishes (or
// ctx is cancelled) and re-checks switchCh — closing the race where killing
// the active unit closes its stream before CloseTab returns the surviving
// neighbour.
func (s *session) awaitRetarget(ctx context.Context, switchCh <-chan string) (nextUnit string, retarget, hangingUp bool) {
	for {
		s.mu.Lock()
		hangingUp = s.hangingUp
		if !hangingUp {
			select {
			case nextUnit = <-switchCh:
				s.mu.Unlock()
				return nextUnit, true, false
			default:
			}
		}
		wait := s.closingDone
		s.mu.Unlock()

		if hangingUp || wait == nil {
			return "", false, hangingUp
		}
		select {
		case <-wait:
		case <-ctx.Done():
			s.mu.Lock()
			hangingUp = s.hangingUp
			s.mu.Unlock()
			return "", false, hangingUp
		}
	}
}

// runProto pumps an in-process protoSource terminal stream onto the SSH
// session channel without exec'ing a child process. Selecting, creating, or
// closing a unit retargets the stream onto the next unit without dropping the
// SSH session.
func (s *session) runProto(src muxer.ProtoSource) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	switchCh := make(chan string, 1)
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		s.finish(nil)
		return
	}
	s.protoSwitch = switchCh
	s.protoCancel = cancel
	unit := s.selectedUnit
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		ps := s.proto
		s.proto = nil
		s.protoSwitch = nil
		s.protoCancel = nil
		s.mu.Unlock()
		if ps != nil {
			_ = ps.Close()
		}
	}()

	// Single reader goroutine for client keystrokes -> active protoStream.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := s.ch.Read(buf)
			if n > 0 {
				s.mu.Lock()
				ps := s.proto
				s.mu.Unlock()
				if ps != nil {
					_, _ = ps.Write(buf[:n])
				}
			}
			if err != nil {
				s.hangup()
				return
			}
		}
	}()

	switched := false
	initialFallbackPending := unit != ""
	for {
		q := s.term().muxQuery(false)
		s.mu.Lock()
		if s.pty != nil && s.pty.Cols > 0 && s.pty.Rows > 0 {
			q.Cols, q.Rows = uint16(s.pty.Cols), uint16(s.pty.Rows)
			q.CellW, q.CellH = cellPixelSize(s.pty.Cols, s.pty.Rows, s.pty.Width, s.pty.H)
		}
		s.mu.Unlock()
		stream, err := src.Source(ctx, q, unit)
		if err != nil && initialFallbackPending && unit != "" && ctx.Err() == nil {
			// A client-requested TUNN_INITIAL_TAB may be stale or closed; clear
			// it and fall back to the default unit instead of dropping the SSH
			// session.
			stale := unit
			s.mu.Lock()
			var queued string
			var hasQueued bool
			if !s.hangingUp {
				select {
				case queued = <-switchCh:
					hasQueued = true
				default:
				}
			}
			hangingUp := s.hangingUp
			if !hasQueued && !hangingUp && s.selectedUnit == stale {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
			if hangingUp {
				s.finish(nil)
				return
			}
			initialFallbackPending = false
			if hasQueued {
				unit = queued
				continue
			}
			unit = ""
			q.Unit = ""
			stream, err = src.Source(ctx, q, "")
		}
		if err != nil {
			nextUnit, retarget, hangingUp := s.awaitRetarget(ctx, switchCh)
			if retarget {
				initialFallbackPending = false
				unit = nextUnit
				continue
			}
			if hangingUp {
				s.finish(nil)
				return
			}
			s.finish(err)
			return
		}

		s.mu.Lock()
		if s.hangingUp {
			s.mu.Unlock()
			_ = stream.Close()
			s.finish(nil)
			return
		}
		select {
		case nextUnit := <-switchCh:
			s.mu.Unlock()
			_ = stream.Close()
			initialFallbackPending = false
			unit = nextUnit
			continue
		default:
		}
		initialFallbackPending = false
		s.proto = stream
		if u, ok := stream.(muxer.ProtoUnit); ok {
			if resolved := u.UnitID(); resolved != "" {
				unit = resolved
				if s.selectedUnit == "" {
					s.selectedUnit = resolved
				}
			}
		}
		var cols, rows, cellW, cellH uint16
		if s.pty != nil && s.pty.Cols > 0 && s.pty.Rows > 0 {
			cols, rows = uint16(s.pty.Cols), uint16(s.pty.Rows)
			cellW, cellH = cellPixelSize(s.pty.Cols, s.pty.Rows, s.pty.Width, s.pty.H)
		}
		s.mu.Unlock()

		if cols > 0 && rows > 0 {
			if pr, ok := stream.(muxer.ProtoPixelResizer); ok && cellW > 0 && cellH > 0 {
				_ = pr.ResizePixels(cols, rows, cellW, cellH)
			} else {
				_ = stream.Resize(cols, rows)
			}
		}
		s.focusMu.Lock()
		s.mu.Lock()
		applyFocus := s.focused && s.proto == stream
		s.mu.Unlock()
		if applyFocus {
			if f, ok := stream.(muxer.ProtoFocuser); ok {
				_ = f.Focus()
			}
		}
		s.focusMu.Unlock()

		// Build any attach/switch preamble (terminal reset + screen replay)
		// before pumping live output. Combining reset + replay into one write
		// avoids a blank flash while a client's tab-switch scrim waits for the
		// first stdout bytes.
		var preamble []byte
		if replayer, ok := stream.(muxer.ProtoReplayer); ok {
			replay, rerr := replayer.Replay(ctx)
			reset := protoAttachReset
			if switched {
				reset = protoSwitchReset
			}
			if rerr == nil {
				preamble = make([]byte, 0, len(reset)+len(replay))
				preamble = append(preamble, reset...)
				preamble = append(preamble, replay...)
			} else {
				s.mu.Lock()
				aborted := s.hangingUp || len(switchCh) > 0
				s.mu.Unlock()
				if !aborted {
					preamble = append(preamble, reset...)
				}
			}
		} else if switched {
			preamble = append(preamble, protoSwitchReset...)
		}
		if len(preamble) > 0 {
			s.mu.Lock()
			aborted := s.hangingUp || len(switchCh) > 0
			s.mu.Unlock()
			if !aborted {
				_, _ = s.ch.Write(preamble)
			}
		}

		_, copyErr := io.Copy(s.ch, stream)

		s.mu.Lock()
		if s.proto == stream {
			s.proto = nil
		}
		s.mu.Unlock()
		_ = stream.Close()

		// Drain any queued retarget (waiting for an in-flight tabAction("close")
		// to finish first so a dying block's EOF cannot race ahead of CloseTab).
		nextUnit, retarget, hangingUp := s.awaitRetarget(ctx, switchCh)
		if retarget {
			unit = nextUnit
			switched = true
			continue
		}

		// If the attached block exited on its own (e.g. `exit` in the shell)
		// while other blocks remain, switch to a surviving block instead of
		// dropping the SSH session.
		if !hangingUp && (copyErr == nil || errors.Is(copyErr, io.EOF)) {
			if fb, ok := src.(muxer.UnitFallbacker); ok {
				fbCtx, fbCancel := context.WithTimeout(ctx, stateTimeout)
				fallback := fb.FallbackUnit(fbCtx, s.term().muxQuery(false), unit)
				fbCancel()
				nextUnit, retarget, hangingUp = s.awaitRetarget(ctx, switchCh)
				if retarget {
					unit = nextUnit
					switched = true
					continue
				}
				if !hangingUp && fallback != "" && fallback != unit {
					s.mu.Lock()
					if !s.hangingUp {
						s.selectedUnit = fallback
						unit = fallback
						switched = true
						s.mu.Unlock()
						continue
					}
					s.mu.Unlock()
					hangingUp = true
				}
			}
		}

		if hangingUp || copyErr == nil || errors.Is(copyErr, io.EOF) {
			s.finish(nil)
			return
		}
		s.finish(copyErr)
		return
	}
}

// run executes cmd attached to the channel (through a PTY if requested) and
// reports its exit status.
func (s *session) run(cmd *exec.Cmd) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}
	s.finish(s.serveCmd(cmd, true))
}

// serveCmd wires one child command's environment and start directory, then runs
// it on the session PTY (or pipes) until it exits. It is the body of both run
// and each iteration of runAttach (which re-execs the attach child on the same
// SSH channel). When readInput is true, runPty/runPipes start their own
// s.ch -> child reader goroutine; when false, the caller (runAttach) owns a
// single session-lifetime input pump writing to s.attachIn.
func (s *session) serveCmd(cmd *exec.Cmd, readInput bool) error {
	s.mu.Lock()
	var p *ptyRequest
	if s.pty != nil {
		cp := *s.pty
		p = &cp
	}
	agentSock := s.agentSock
	cmd.Env = buildEnv(s.env, p, agentSock, s.addrConn())
	s.mu.Unlock()
	if m := muxer.Active(context.Background(), muxer.Query{Shell: s.srv.shell}); m != nil {
		cmd.Env = append(cmd.Env, m.ChildEnv()...)
	}
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	if p != nil {
		return s.runPty(cmd, p, readInput)
	}
	return s.runPipes(cmd, readInput)
}

// pumpAttachInput forwards client keystrokes from the SSH channel to the
// current attach child's input, for the whole runAttach loop. One reader for
// the session's life: a per-restart reader would accumulate on s.ch and
// steal keystrokes (see runProto).
func (s *session) pumpAttachInput() {
	buf := make([]byte, 4096)
	for {
		n, err := s.ch.Read(buf)
		if n > 0 {
			s.mu.Lock()
			w := s.attachIn
			s.mu.Unlock()
			if w != nil {
				_, _ = w.Write(buf[:n])
			}
		}
		if err != nil {
			s.hangup()
			return
		}
	}
}

// runAttach runs a pipe-a-TUI attach child and restarts it on the same SSH
// channel whenever tabAction queues a new attach command — so a tab select,
// new, or close repaints the client to the focused unit while the SSH session
// and the muxer's own server stay up. The session only reaches here for a
// provider that opts into attachRetargeter; each iteration execs the command
// tabAction handed it (the muxer's focus has already moved, so the fresh child
// paints the focused unit) and a run with no queued command ends the session.
func (s *session) runAttach(cmdStr string) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}

	switchCh := make(chan string, 1)
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		s.finish(nil)
		return
	}
	s.attachSwitch = switchCh
	s.attachCmd = cmdStr
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.attachSwitch = nil
		s.attachRetarget = nil
		s.attachIn = nil
		s.attachCmd = ""
		s.mu.Unlock()
	}()

	go s.pumpAttachInput()

	switched := false
	for {
		// Clear the previous client's screen on a restart so its chrome never
		// bleeds into the newly painted unit — the same reset runProto writes
		// on a protoSource switch.
		if switched {
			_, _ = s.ch.Write([]byte(protoSwitchReset))
		}

		err := s.serveCmd(customShell(cmdStr), false)

		next, retarget, hangingUp := s.awaitAttachRetarget(switchCh)
		if hangingUp {
			s.finish(nil)
			return
		}
		if !retarget {
			s.finish(err)
			return
		}
		cmdStr = next
		switched = true
	}
}

// awaitAttachRetarget drains a queued attach command from switchCh under s.mu.
// If a tabAction("close") is currently in flight (and the session is not
// hanging up and no retarget is already queued), it waits until that close
// finishes so a dying pane-view child cannot race ahead of CloseTab/retargetCmd
// and end the session prematurely. An empty queue after any in-flight close
// means the child exited on its own and the session ends.
func (s *session) awaitAttachRetarget(switchCh <-chan string) (next string, retarget, hangingUp bool) {
	for {
		s.mu.Lock()
		hangingUp = s.hangingUp
		if !hangingUp {
			select {
			case next = <-switchCh:
				s.attachCmd = next
				s.mu.Unlock()
				return next, true, false
			default:
			}
		}
		wait := s.closingDone
		s.mu.Unlock()

		if hangingUp || wait == nil {
			return "", false, hangingUp
		}
		<-wait
	}
}

// finish reports a terminal command's outcome on the session channel: a clean
// exit, a signaled one, or the command's own exit code (an error that is not
// an exit is a launch failure). Shared by the run and herdr paths.
func (s *session) finish(err error) {
	if err == nil {
		s.exit(0)
		return
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		s.fail(fmt.Sprintf("tunn.sh: %v\n", err), 127)
		return
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := strings.TrimPrefix(signalName(ws.Signal()), "SIG")
		_, _ = s.ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{sig, ws.CoreDump(), "", ""}))
		_ = s.ch.Close()
		return
	}
	s.exit(ee.ExitCode())
}

func (s *session) runPipes(cmd *exec.Cmd, readInput bool) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = s.ch
	cmd.Stderr = s.ch.Stderr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	trackChild(cmd)
	var attachIn io.WriteCloser
	if !readInput {
		attachIn = stdin
	}
	s.recordCmd(cmd, nil, attachIn)
	if readInput {
		go func() {
			_, _ = io.Copy(stdin, s.ch)
			_ = stdin.Close()
		}()
	}
	err = cmd.Wait()
	untrackChild(cmd)
	s.mu.Lock()
	s.cmd = nil
	if !readInput && s.attachIn == stdin {
		s.attachIn = nil
	}
	s.mu.Unlock()
	if !readInput {
		_ = stdin.Close()
	}
	return err
}

func (s *session) runPty(cmd *exec.Cmd, p *ptyRequest, readInput bool) error {
	ptmx, err := startPty(cmd, &pty.Winsize{Cols: uint16(p.Cols), Rows: uint16(p.Rows)})
	if err != nil {
		return err
	}
	var attachIn io.WriteCloser
	if !readInput {
		attachIn = ptmx
	}
	s.recordCmd(cmd, ptmx, attachIn)
	if readInput {
		go func() { _, _ = io.Copy(ptmx, s.ch) }()
	}
	out := make(chan struct{})
	go func() {
		_, _ = io.Copy(s.ch, ptmx)
		close(out)
	}()
	err = cmd.Wait()
	untrackChild(cmd)
	// Drain what the process wrote before exiting, then hang up the PTY.
	select {
	case <-out:
	case <-time.After(300 * time.Millisecond):
	}
	// Clear ptmx, cmd, and attachIn under mu so no later state query or input
	// pump write touches a closed fd and no retarget/signal hits a dead/reusable
	// pgid, and hold ptmxMu so a query already inside termState finishes before
	// the close.
	s.ptmxMu.Lock()
	s.mu.Lock()
	s.ptmx = nil
	s.cmd = nil
	if !readInput && s.attachIn == ptmx {
		s.attachIn = nil
	}
	s.mu.Unlock()
	_ = ptmx.Close()
	s.ptmxMu.Unlock()
	return err
}

// term is what this session's process is: its PTY, the process the node
// started there, and the --shell command, read under mu.
func (s *session) term() term {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pid int
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	return term{ptmx: s.ptmx, pid: pid, shell: s.srv.shell, unit: s.selectedUnit}
}

// state is this session's TermState, for the control channel's "state"
// request: the status sample, the working directory, and the muxer's tabs. A
// fresh session that has not started yet reports just the sample. termState
// may run for up to the muxer's sampling budget, so ptmxMu (not mu) is held
// across it to keep runPty from closing the pty fd underneath.
func (s *session) state() TermState {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	t := s.term()
	ctx, cancel := context.WithTimeout(context.Background(), termSampleBudget(t))
	defer cancel()
	st, tabsOK := termStateResult(ctx, t)
	s.mu.Lock()
	if tabsOK {
		s.lastMuxer = st.Muxer
		s.lastTabs = cloneTabs(st.Tabs)
	} else if st.Muxer != "" && st.Muxer == s.lastMuxer && len(s.lastTabs) > 0 {
		cached := cloneTabs(s.lastTabs)
		if t.unit != "" {
			for i := range cached {
				cached[i].Active = cached[i].ID == t.unit
			}
		}
		st.Tabs = cached
	}
	s.mu.Unlock()
	return st
}

func cloneTabs(tabs []Tab) []Tab {
	if len(tabs) == 0 {
		return nil
	}
	out := make([]Tab, len(tabs))
	copy(out, tabs)
	for i := range out {
		if out[i].Status != nil {
			st := *out[i].Status
			out[i].Status = &st
		}
	}
	return out
}

// ctrlFocusTimeout bounds control-channel focus/blur RPCs so a slow muxer core
// cannot wedge serveCtrl past the client's request timeout.
var ctrlFocusTimeout = 3 * time.Second

func (s *session) focus() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = true
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := context.WithTimeout(context.Background(), ctrlFocusTimeout)
		defer cancel()
		return f.FocusContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Focus()
	}
	return nil
}

func (s *session) blur() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = false
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := context.WithTimeout(context.Background(), ctrlFocusTimeout)
		defer cancel()
		return f.BlurContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Blur()
	}
	return nil
}

// tabAction drives the tab action on this session's muxer, or fails when
// there is none. Like state, it holds ptmxMu across the muxer query.
func (s *session) tabAction(req tabRequest) error {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	if req.Action == "close" {
		s.beginClose()
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	q := s.term().muxQuery(false)
	next, err := muxer.DoTabAction(ctx, q, req)
	if err != nil {
		if req.Action == "close" {
			s.mu.Lock()
			s.endCloseLocked()
			s.mu.Unlock()
		}
		return err
	}
	// Resolve any pipe-a-TUI attach retarget BEFORE taking s.mu: retargetCmd
	// may exec the muxer CLI (bounded by stateTimeout), and s.mu must never be
	// held across external calls. Retarget on select, new, and close because
	// after the first select the child is a single-pane view pinned to one unit.
	var attachCmd string
	if req.Action == "select" || req.Action == "new" || req.Action == "close" {
		s.mu.Lock()
		r := s.attachRetarget
		hasAttachSwitch := s.attachSwitch != nil
		s.mu.Unlock()
		if r != nil && hasAttachSwitch {
			attachCmd = r.RetargetCmd(ctx, q)
		}
	}
	s.mu.Lock()
	prev := s.selectedUnit
	s.selectedUnit = next
	var retarget muxer.ProtoStream
	if next != "" && (req.Action == "select" || ((req.Action == "new" || req.Action == "close") && next != prev)) {
		if s.protoSwitch != nil {
			// Replace any queued target and close the active stream so runProto
			// immediately re-opens on the newly picked, created, or fallback unit.
			select {
			case <-s.protoSwitch:
			default:
			}
			s.protoSwitch <- next
			retarget = s.proto
		}
	}
	queuedAttach := false
	if attachCmd != "" && s.attachSwitch != nil {
		// Only restart when the resolved attach target actually changed or a
		// restart is already in flight. Skipping no-op restarts (e.g. closing
		// a non-active tab or selecting the already-focused tab) avoids
		// tearing down and re-attaching tuios pane-view, which would trigger a
		// shrink/grow SIGWINCH cycle that makes readline erase recent output.
		if len(s.attachSwitch) > 0 || attachCmd != s.attachCmd {
			// Replace any pending restart so runAttach wakes with an empty PTY
			// and re-execs the attach command on the newly focused unit.
			select {
			case <-s.attachSwitch:
			default:
			}
			s.attachSwitch <- attachCmd
			queuedAttach = true
		}
	}
	cmd := s.cmd
	if req.Action == "close" {
		s.endCloseLocked()
	}
	s.mu.Unlock()
	if retarget != nil {
		_ = retarget.Close()
	}
	if queuedAttach && cmd != nil && cmd.Process != nil {
		// Hang up the running attach child (its process group). A pipe-a-TUI
		// attach client may install a SIGHUP handler and survive a terminal
		// hangup (tuios attach does), so end it with SIGTERM to guarantee the
		// retarget actually restarts it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	return nil
}

// startPty runs cmd on a fresh pseudo-terminal and returns the master. It
// mirrors pty.StartWithSize (new session, controlling terminal) but opens the
// terminal itself so it can name the slave and export SSH_TTY — the terminal
// device path — the way OpenSSH's sshd does when a PTY is allocated. Without
// it, a script that keys on SSH_TTY to detect an interactive login takes the
// wrong branch through tunn.
func startPty(cmd *exec.Cmd, ws *pty.Winsize) (*os.File, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tty.Close() }() // best effort; the child holds its own fd
	if ws != nil && ws.Cols != 0 && ws.Rows != 0 {
		if err := pty.Setsize(ptmx, ws); err != nil {
			_ = ptmx.Close()
			return nil, err
		}
	}
	if cmd.Stdout == nil {
		cmd.Stdout = tty
	}
	if cmd.Stderr == nil {
		cmd.Stderr = tty
	}
	if cmd.Stdin == nil {
		cmd.Stdin = tty
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	cmd.Env = append(cmd.Env, "SSH_TTY="+tty.Name())
	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	trackChild(cmd)
	return ptmx, nil
}

func cellPixelSize(cols, rows, width, height uint32) (uint16, uint16) {
	if cols == 0 || rows == 0 || width == 0 || height == 0 {
		return 0, 0
	}
	cw := width / cols
	ch := height / rows
	if cw == 0 || ch == 0 || cw > 0xffff || ch > 0xffff {
		return 0, 0
	}
	return uint16(cw), uint16(ch)
}

func (s *session) resize(cols, rows uint32) {
	s.resizePixels(cols, rows, 0, 0)
}

func (s *session) resizePixels(cols, rows, width, height uint32) {
	if cols == 0 || rows == 0 {
		return
	}
	s.ptmxMu.RLock()
	s.mu.Lock()
	if s.pty != nil {
		s.pty.Cols, s.pty.Rows = cols, rows
		s.pty.Width, s.pty.H = width, height
	}
	ptmx := s.ptmx
	ps := s.proto
	s.mu.Unlock()
	if ptmx != nil {
		_ = pty.Setsize(ptmx, &pty.Winsize{
			Cols: uint16(cols),
			Rows: uint16(rows),
			X:    uint16(width),
			Y:    uint16(height),
		})
	}
	s.ptmxMu.RUnlock()
	if ps != nil {
		cellW, cellH := cellPixelSize(cols, rows, width, height)
		if pr, ok := ps.(muxer.ProtoPixelResizer); ok && cellW > 0 && cellH > 0 {
			_ = pr.ResizePixels(uint16(cols), uint16(rows), cellW, cellH)
		} else {
			_ = ps.Resize(uint16(cols), uint16(rows))
		}
	}
}

var signals = map[string]syscall.Signal{
	"ABRT": syscall.SIGABRT, "ALRM": syscall.SIGALRM, "FPE": syscall.SIGFPE,
	"HUP": syscall.SIGHUP, "ILL": syscall.SIGILL, "INT": syscall.SIGINT,
	"KILL": syscall.SIGKILL, "PIPE": syscall.SIGPIPE, "QUIT": syscall.SIGQUIT,
	"SEGV": syscall.SIGSEGV, "TERM": syscall.SIGTERM, "USR1": syscall.SIGUSR1,
	"USR2": syscall.SIGUSR2,
}

func signalName(sig syscall.Signal) string {
	for n, s := range signals {
		if s == sig {
			return n
		}
	}
	return "KILL"
}

// signal delivers a caller's signal to the process group.
func (s *session) signal(name string) {
	sig, ok := signals[name]
	if !ok {
		return
	}
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

// recordCmd publishes the session's running command (and its pty, if any) for
// the state queries and signal(). If the caller already hung up while the
// command was still being launched — hangup ran before s.cmd was set, so it
// could not signal the group — the group is signalled here instead. A command
// must not outlive the caller that started it; the next hangup would never
// come, because the caller is already gone.
func (s *session) recordCmd(cmd *exec.Cmd, ptmx *os.File, attachIn io.WriteCloser) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	if attachIn != nil {
		s.attachIn = attachIn
	}
	pending := s.hangingUp
	if s.attachRetarget != nil && len(s.attachSwitch) > 0 {
		// A retarget landed while this attach child was still launching; end it
		// so runAttach restarts on the queued (newly focused) command.
		pending = true
	}
	sig := s.childEndSignalLocked()
	s.mu.Unlock()
	if pending && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

// childEndSignalLocked returns the signal that ends this session's child. A
// plain shell dies on SIGHUP (the terminal-hangup signal), so it keeps that
// behaviour; a session whose child is a pipe-a-TUI attach client that installs
// its own SIGHUP handler (tuios attach) is ended with SIGTERM instead, so a
// caller hangup never leaks an orphan attach process. Caller must hold s.mu.
func (s *session) childEndSignalLocked() syscall.Signal {
	if s.attachRetarget != nil {
		return syscall.SIGTERM
	}
	return syscall.SIGHUP
}

// hangup sends SIGHUP to a still-running process group after the caller
// went away (like a closing terminal would).
func (s *session) hangup() {
	select {
	case <-s.done:
		return
	default:
	}
	s.mu.Lock()
	s.hangingUp = true
	cmd := s.cmd
	ps := s.proto
	cancel := s.protoCancel
	sig := s.childEndSignalLocked()
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
	if ps != nil {
		_ = ps.Close()
	}
}

// initialTabEnvName is the SSH "env" request variable a client may send before
// starting a shell to attach directly to a specific muxer tab/unit without a
// follow-up control-channel selectTab round-trip. It is consumed by the session
// and never exported to child shells.
const initialTabEnvName = "TUNN_INITIAL_TAB"

func validInitialTab(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) == 0 || len(v) > 256 {
		return "", false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return "", false
		}
	}
	return v, true
}

// allowedEnv mirrors sshd's usual AcceptEnv: locale and terminal hints only.
func allowedEnv(name string) bool {
	return name == "LANG" || strings.HasPrefix(name, "LC_") ||
		name == "COLORTERM" || strings.HasPrefix(name, "TERM_PROGRAM")
}

// addrConn is the address information buildEnv needs from a session's owning
// connection: the caller's endpoint (RemoteAddr) and the node's (LocalAddr).
// A closed *ssh.ServerConn and the TCP/UDP/yamux net.Addr carriers all satisfy
// it.
type addrConn interface {
	RemoteAddr() net.Addr
	LocalAddr() net.Addr
}

func (s *session) addrConn() addrConn {
	if s.sc == nil {
		return nil
	}
	return s.sc
}

// sshEnv returns the standard OpenSSH SSH_CLIENT and SSH_CONNECTION variables
// for a session's owning connection. Both are exported on every session —
// interactive shell and non-interactive exec alike — so remote-aware tools
// (shell prompts, editors, clipboards) recognize the session. The values come
// from the connection's own endpoints; when they are not a routable IP:port
// (a relayed yamux stream carries no host:port, an in-memory pipe none at
// all), a valid OpenSSH-format sentinel stands in, so the variables are still
// set and non-empty wherever `if [ -n "$SSH_CONNECTION" ]` is the check. A nil
// conn (no SSH session, e.g. a browser terminal) exports neither.
func sshEnv(conn addrConn) []string {
	if conn == nil {
		return nil
	}
	clientIP, clientPort := sshEndpoint(conn.RemoteAddr(), "127.0.0.1", "0")
	serverIP, serverPort := sshEndpoint(conn.LocalAddr(), "127.0.0.1", "22")
	return []string{
		"SSH_CLIENT=" + clientIP + " " + clientPort + " " + serverPort,
		"SSH_CONNECTION=" + clientIP + " " + clientPort + " " + serverIP + " " + serverPort,
	}
}

// sshEndpoint returns the IP and port of a net.Addr, unmapping a v4-in-v6
// address, or (defIP, defPort) when the address is absent or is not an IP:port
// (a yamux stream, an in-memory pipe).
func sshEndpoint(a net.Addr, defIP, defPort string) (string, string) {
	if a != nil {
		if host, port, err := net.SplitHostPort(a.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil {
				return ip.String(), port
			}
		}
	}
	return defIP, defPort
}

// buildEnv starts from the node's environment (minus our own, nesting, and
// session-scoped SSH markers) and applies the caller's accepted variables and
// terminal type, resolving an unknown type to one the node can drive
// (resolveTerm). When agentSock is non-empty the session forwards the caller's
// SSH agent: the node's own SSH_AUTH_SOCK is dropped so the forwarded socket
// wins unambiguously, and agentSock is exported as SSH_AUTH_SOCK. conn is the
// session's owning connection, from which SSH_CLIENT and SSH_CONNECTION are
// derived (nil for a non-SSH session such as a browser terminal).
func buildEnv(extra []string, p *ptyRequest, agentSock string, conn addrConn) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		// SSH_TTY is set per-session: startPty adds it when a PTY is
		// allocated, and a non-PTY exec must not inherit the node's own
		// (as with OpenSSH). SSH_CLIENT/SSH_CONNECTION are likewise
		// re-derived below: a daemon started from an SSH shell must never
		// leak its own parent's endpoints into a child session.
		if k == "SSH_TTY" || k == "SSH_CLIENT" || k == "SSH_CONNECTION" || muxer.NestingEnv(k) {
			continue
		}
		// ssh -A: the forwarded socket must be the only SSH_AUTH_SOCK the
		// child sees, so the node's own agent never shadows it.
		if k == "SSH_AUTH_SOCK" && agentSock != "" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extra...)
	if agentSock != "" {
		env = append(env, "SSH_AUTH_SOCK="+agentSock)
	}
	if p != nil && p.Term != "" {
		env = append(env, "TERM="+resolveTerm(p.Term))
	}
	env = append(env, sshEnv(conn)...)
	return env
}

func userShell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	return "/bin/sh"
}

// loginShell is the user's shell as a login shell ("-bash").
func loginShell() *exec.Cmd {
	sh := userShell()
	cmd := exec.Command(sh)
	cmd.Args = []string{"-" + filepath.Base(sh)}
	return cmd
}

// customShell runs the node's --shell command through a login shell, so the
// login PATH applies (~/.local/bin/herdr resolves): $SHELL -l -c 'exec <cmd>'.
func customShell(c string) *exec.Cmd {
	return exec.Command(userShell(), "-l", "-c", "exec "+c)
}

// shellCommand runs a caller's command through the user's shell, like sshd.
func shellCommand(c string) *exec.Cmd {
	return exec.Command(userShell(), "-c", c)
}
