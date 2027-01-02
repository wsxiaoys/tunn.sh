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

	// hangingUp is set by hangup when the caller goes away. hangup can run
	// while the command is still being launched — s.cmd not yet recorded — so
	// it cannot signal the process group itself; the flag tells recordCmd to
	// do it the moment the command becomes known (see recordCmd).
	// ctx/cancel are lazily initialized via sessionCtxLocked() and cancelled on
	// hangup or session exit. Guarded by mu.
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

	// ptmxMu coordinates the pty's lifetime across concurrent readers (resize)
	// and runPty's cleanup, which holds the write lock while closing ptmx.
	ptmxMu sync.RWMutex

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
		case "shell", "exec", "subsystem":
			var arg struct{ Value string }
			if req.Type != "shell" {
				_ = ssh.Unmarshal(req.Payload, &arg)
			}
			if !s.claimStart(req.Type, arg.Value) {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			s.launch()
		case "auth-agent-req@openssh.com":
			if s.isStarted() || s.sc == nil || !s.startAgent() {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			go s.serveAgent()
		default:
			if strings.HasSuffix(req.Type, "@tunn.sh") && s.handleExtShellReq(req) {
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
	s.hangup()
	if s.isStarted() {
		<-s.done
	}
}

func (s *session) isStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *session) claimStart(kind, arg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return false
	}
	s.started = true
	if kind == "subsystem" && arg != "sftp" {
		return false
	}
	s.kind, s.arg = kind, arg
	if kind == "shell" && s.pty != nil && s.srv != nil && s.srv.extHost != nil && s.srv.extHost.HasYamux("app") {
		s.extState = extShellPending
	}
	return true
}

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
				go s.runExtShell()
				return
			}
			go s.runLocalPTY()
			return
		}
		go s.run(loginShell())
	}
}

func (s *session) runLocalPTY() {
	if s.srv != nil && s.srv.shell != "" {
		s.run(customShell(s.srv.shell))
		return
	}
	s.run(loginShell())
}

func (s *session) fail(msg string, code int) {
	_, _ = io.WriteString(s.ch.Stderr(), msg)
	s.exit(code)
}

func (s *session) exit(code int) {
	_, _ = s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = s.ch.Close()
}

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

func (s *session) hangup() {
	select {
	case <-s.done:
		return
	default:
	}
	s.mu.Lock()
	s.hangingUp = true
	stopChild := s.prepareChildHangupLocked()
	extStream := s.extStream
	sessCancel := s.cancel
	s.mu.Unlock()
	if sessCancel != nil {
		sessCancel()
	}
	if stopChild != nil {
		stopChild()
	}
	if extStream != nil {
		_ = extStream.Close()
	}
}
