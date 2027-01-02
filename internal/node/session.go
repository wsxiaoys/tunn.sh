package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
	"tunn.sh/pkg/ext"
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
	cs  *connState // owning connection's state (HTTP forwarding identity, SFTP disconnect watch); may be nil

	mu      sync.Mutex
	env     []string
	pty     *ptyRequest
	started bool
	kind    string // action claimed by claimStart, launched after the request is acked
	arg     string
	cmd     *exec.Cmd
	ptmx    ptyHandle
	done    chan struct{}
	sessionPlatform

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
	protoDone   bool
	protoReady  bool
	focused     bool

	// inputCond wakes the single stdin reader goroutine in runProto/runAttach
	// when a new stream/sink is installed or the session ends. Lazily initialized
	// via inputCondLocked() so zero-value session{} structs in tests work without
	// constructor changes. Guarded by mu.
	inputCond *sync.Cond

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
	// ctx/cancel are lazily initialized via sessionCtxLocked() and cancelled on
	// hangup or session exit so bounded probes (e.g. muxer.Active) abort
	// immediately when the caller disconnects. Guarded by mu.
	hangingUp bool
	ctx       context.Context
	cancel    context.CancelFunc

	// Agent forwarding (`ssh -A`): a Unix socket the session's commands find
	// in SSH_AUTH_SOCK, whose connections are spliced back to the caller's
	// agent over the connection. Only one is allowed per session.
	agentLn   net.Listener
	agentDir  string
	agentSock string
	agentOnce sync.Once

	// ptmxMu coordinates the pty's lifetime across concurrent readers (resize,
	// tabAction, live PTY size overlay) and runPty's cleanup, which holds the
	// write lock while it clears and closes ptmx. Kept apart from mu, which must
	// not be held across muxer queries or pty ioctls.
	ptmxMu sync.RWMutex

	// selectedUnit is the unit a client picked for a muxer whose CLI cannot
	// natively focus individual units (e.g. a pane id inside a split tab).
	// The state reports it as the active unit so the app's tab strip — and the
	// Chat view that follows it — move with the pick. Empty means no pick yet.
	// Guarded by mu.
	selectedUnit string

	// keepSize is set when the client requests non-fit mode via TUNN_KEEP_SIZE
	// or the "release-size@tunn.sh" request, and cleared on an explicit
	// window-change. sizeGen increments synchronously under mu on both
	// window-change and release-size@tunn.sh so the async FIFO control worker
	// skips a stale ReleaseSize() RPC if a newer window-change has landed.
	// Guarded by mu.
	keepSize bool
	sizeGen  uint64

	// Per-session FIFO control worker for select@tunn.sh, focus@tunn.sh,
	// blur@tunn.sh, and release-size@tunn.sh. Lazily started on first control
	// request so plain exec/sftp/desktop sessions allocate no extra goroutine.
	ctrlMu            sync.Mutex
	ctrlCond          *sync.Cond
	ctrlQueue         []ctrlTask
	ctrlWorkerStarted bool
	ctrlClosed        bool
	ctrlWorkerDone    chan struct{}

	// Generic TUNN_* SSH env vars captured before start; passed to POST /_shell
	// as tunn_env and never exported to bare child shells. Guarded by mu.
	tunnEnv map[string]string

	// Extension /_shell passthrough state. Guarded by mu.
	extState     extShellState
	extBufReqs   []*ssh.Request
	extStream    *ext.ShellStream
	extCtrlQueue []ext.ShellCtrl
	extCtrlCond  *sync.Cond
	extCtrlDone  chan struct{}
	extCtrlStop  bool
	extNextID    uint64
	extPending   map[uint64]*ssh.Request
}

func newSession(s *innerServer, sc *ssh.ServerConn, ch ssh.Channel, cs *connState) *session {
	return &session{srv: s, sc: sc, ch: ch, cs: cs, done: make(chan struct{})}
}

func (s *session) serve(reqs <-chan *ssh.Request) {
	// Close the forwarded-agent socket and temp dir however this session ends,
	// including when a command never starts (an exec that failed to launch, an
	// sftp session, or a bare channel close).
	defer s.closeAgent()
	defer s.cancelSession()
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
				if s.started || !s.recordTunnEnvLocked(kv.Name, kv.Value) {
					s.mu.Unlock()
					_ = req.Reply(false, nil)
					continue
				}
				s.selectedUnit = tab
				s.mu.Unlock()
				_ = req.Reply(true, nil)
				continue
			}
			if kv.Name == keepSizeEnvName {
				enabled, ok := parseKeepSize(kv.Value)
				if !ok {
					_ = req.Reply(false, nil)
					continue
				}
				s.mu.Lock()
				if s.started || !s.recordTunnEnvLocked(kv.Name, kv.Value) {
					s.mu.Unlock()
					_ = req.Reply(false, nil)
					continue
				}
				s.keepSize = enabled
				s.mu.Unlock()
				_ = req.Reply(true, nil)
				continue
			}
			if strings.HasPrefix(kv.Name, "TUNN_") {
				if !validTunnEnvKey(kv.Name) || !validTunnEnvVal(kv.Value) {
					_ = req.Reply(false, nil)
					continue
				}
				s.mu.Lock()
				if s.started || !s.recordTunnEnvLocked(kv.Name, kv.Value) {
					s.mu.Unlock()
					_ = req.Reply(false, nil)
					continue
				}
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
			if s.handleExtShellReq(req) {
				continue
			}
			var w struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &w) == nil {
				s.resizePixels(w.Cols, w.Rows, w.Width, w.Height)
			}
			_ = req.Reply(true, nil)
		case "signal":
			if s.handleExtShellReq(req) {
				continue
			}
			var sig struct{ Name string }
			if ssh.Unmarshal(req.Payload, &sig) == nil {
				s.signal(sig.Name)
			}
			_ = req.Reply(true, nil)
		case "select@tunn.sh":
			if s.handleExtShellReq(req) {
				continue
			}
			var sel struct{ Unit string }
			if ssh.Unmarshal(req.Payload, &sel) != nil || strings.TrimSpace(sel.Unit) == "" {
				_ = req.Reply(false, nil)
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "select", unit: sel.Unit})
		case "focus@tunn.sh":
			if s.handleExtShellReq(req) {
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "focus"})
		case "blur@tunn.sh":
			if s.handleExtShellReq(req) {
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "blur"})
		case "release-size@tunn.sh":
			if s.handleExtShellReq(req) {
				continue
			}
			s.mu.Lock()
			s.keepSize = true
			s.sizeGen++
			gen := s.sizeGen
			s.mu.Unlock()
			s.enqueueCtrl(ctrlTask{req: req, kind: "release-size", sizeGen: gen})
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
			if strings.HasSuffix(req.Type, "@tunn.sh") && s.handleExtShellReq(req) {
				continue
			}
			_ = req.Reply(false, nil)
		}
	}
	// The caller closed the channel: hang up whatever is still running and
	// shut down any per-session FIFO control worker.
	s.hangup()
	s.mu.Lock()
	isSubsystem := s.kind == "subsystem"
	s.mu.Unlock()
	if !isSubsystem {
		// Cancel sessionCtx before stopping the FIFO control worker even if
		// s.done already closed (causing hangup to return early), so any
		// in-flight focus/blur/select RPC aborts promptly on teardown.
		s.cancelSession()
	}
	s.stopCtrlWorker()
	if isSubsystem {
		// Subsystem sessions (sftp) run in-process: close the channel so
		// Serve sees EOF and wait for the goroutine to finish before
		// serve returns. Do not wait on shell/exec child processes, which
		// may ignore SIGHUP.
		_ = s.ch.Close()
		<-s.done
	}
}

func (s *session) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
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
	if kind == "shell" && s.pty != nil && s.srv != nil && s.srv.extHost != nil && s.srv.extHost.HasYamux("app") {
		s.extState = extShellPending
	}
	return true
}

// launch runs the action claimed by claimStart. It must run only after the
// start request has been acknowledged — see serve.
func (s *session) launch() {
	s.mu.Lock()
	kind, arg, hasPty, extPending := s.kind, s.arg, s.pty != nil, s.extState == extShellPending
	s.mu.Unlock()

	switch kind {
	case "subsystem":
		go s.sftp()
	case "exec":
		go s.run(shellCommand(arg)) // --shell is ignored
	default:
		if hasPty {
			if extPending {
				go s.runTrackedPTY(s.runExtShell)
				return
			}
			go s.runTrackedPTY(s.runLocalPTY)
			return
		}
		s.mu.Lock()
		s.selectedUnit = ""
		s.mu.Unlock()
		go s.run(loginShell()) // a mux needs a terminal
	}
}

func (s *session) runLocalPTY() {
	if src := s.protoSource(); src != nil {
		s.runProtoEnsure(src)
		return
	}
	if s.srv != nil && s.srv.shell != "" {
		s.runShellAttach()
		return
	}
	s.mu.Lock()
	s.selectedUnit = ""
	s.mu.Unlock()
	s.run(loginShell())
}

// runTrackedPTY registers this interactive PTY shell on innerServer.ptySessions
// for its entire lifetime (covering run, runProto, and runAttach in one place).
func (s *session) runTrackedPTY(fn func()) {
	if s.srv != nil {
		s.srv.registerPTYSession(s)
		defer s.srv.unregisterPTYSession(s)
	}
	fn()
}

func (s *session) fail(msg string, code int) {
	_, _ = io.WriteString(s.ch.Stderr(), msg)
	s.exit(code)
}

func (s *session) exit(code int) {
	_, _ = s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = s.ch.Close()
}

// finish reports a terminal command's outcome on the session channel: a clean
// exit, a signaled one, or the command's own exit code (an error that is not
// an exit is a launch failure). Shared by the run and herdr paths.
func (s *session) finish(err error) {
	if err == nil {
		s.exit(0)
		return
	}
	code, sig, coreDump, isExit := exitStatus(err)
	if !isExit {
		s.fail(fmt.Sprintf("tunn.sh: %v\n", err), 127)
		return
	}
	if sig != "" {
		_, _ = s.ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{sig, coreDump, "", ""}))
		_ = s.ch.Close()
		return
	}
	s.exit(code)
}

// inputCondLocked returns the lazily initialized condition variable used to
// coordinate stdin delivery across runProto/runAttach retargets. Caller must
// hold s.mu.
func (s *session) inputCondLocked() *sync.Cond {
	if s.inputCond == nil {
		s.inputCond = sync.NewCond(&s.mu)
	}
	return s.inputCond
}

// broadcastInputLocked wakes any goroutine waiting on inputCond. Caller must
// hold s.mu.
func (s *session) broadcastInputLocked() {
	if s.inputCond != nil {
		s.inputCond.Broadcast()
	}
}

// sessionCtxLocked returns a context that is cancelled when hangup fires (or
// already cancelled if s.hangingUp is true). Lazily initialized so zero-value
// session{} structs in tests work without constructor changes. Caller must
// hold s.mu.
func (s *session) sessionCtxLocked() context.Context {
	if s.ctx == nil {
		parent := context.Background()
		if s.srv != nil && s.srv.ctx != nil {
			parent = s.srv.ctx
		}
		s.ctx, s.cancel = context.WithCancel(parent)
		if s.hangingUp {
			s.cancel()
		}
	}
	return s.ctx
}

// boundedCtx returns a context derived from the session's lifecycle context
// with timeout d. It cancels when d elapses or when the session hangs up.
func (s *session) boundedCtx(d time.Duration) (context.Context, context.CancelFunc) {
	s.mu.Lock()
	parent := s.sessionCtxLocked()
	s.mu.Unlock()
	return context.WithTimeout(parent, d)
}

func (s *session) cancelSession() {
	s.mu.Lock()
	s.hangingUp = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// hangup terminates a still-running child process tree after the caller
// went away (SIGHUP/SIGTERM on Unix; ConPTY + Job Object close on Windows).
func (s *session) hangup() {
	select {
	case <-s.done:
		return
	default:
	}
	s.mu.Lock()
	s.hangingUp = true
	s.broadcastInputLocked()
	stopChild := s.prepareChildHangupLocked()
	ps := s.proto
	extStream := s.extStream
	cancel := s.protoCancel
	sessCancel := s.cancel
	s.mu.Unlock()
	if sessCancel != nil {
		sessCancel()
	}
	if cancel != nil {
		cancel()
	}
	if stopChild != nil {
		stopChild()
	}
	if ps != nil {
		_ = ps.Close()
	}
	if extStream != nil {
		_ = extStream.Close()
	}
}
