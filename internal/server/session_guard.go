package server

import (
	"encoding/binary"
	"io"
	"sync"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
)

const (
	// maxSessionEnvVars and maxSessionEnvBytes bound pre-exec "env" requests
	// per session channel so a single keyless connection cannot OOM the server
	// by appending unbounded entries to charm.land/ssh's sess.env, while still
	// letting legitimate terminal env vars (COLORTERM, TERM_PROGRAM, LC_*,
	// LANG, NO_COLOR, etc.) reach sess.Environ() and Bubble Tea.
	maxSessionEnvVars  = 64
	maxSessionEnvBytes = 16 * 1024

	// maxSessionSignalQueue bounds buffered RFC 4254 "signal" requests per
	// session channel.
	maxSessionSignalQueue = 16

	// Per-*gossh.ServerConn concurrent "session" channel caps. Keyless
	// connections get a tight limit; keyed connections get a generous limit to
	// preserve OpenSSH ControlMaster, sftp, and parallel CLI workflows.
	maxKeylessSessionsPerConn = 8
	maxKeyedSessionsPerConn   = 64

	// defaultPreExecTimeout closes idle "session" channels that never send
	// "shell", "exec", or a recognized "subsystem".
	defaultPreExecTimeout = 20 * time.Second

	// defaultCloseAckTimeout is the grace period after sending
	// SSH_MSG_CHANNEL_CLOSE on a timed-out idle channel before closing the
	// underlying SSH connection if the peer ignores channel close.
	defaultCloseAckTimeout = 2 * time.Second
)

type sessionChannelStateKey struct{}

// connSessionTracker counts live "session" channels per *gossh.ServerConn.
// Entries are deleted as soon as the last session channel on a connection
// exits, so closed connections leave no residual state.
type connSessionTracker struct {
	mu     sync.Mutex
	active map[*gossh.ServerConn]int
}

func (t *connSessionTracker) acquire(conn *gossh.ServerConn, limit int) bool {
	if conn == nil || limit <= 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = make(map[*gossh.ServerConn]int)
	}
	if t.active[conn] >= limit {
		return false
	}
	t.active[conn]++
	return true
}

func (t *connSessionTracker) release(conn *gossh.ServerConn) {
	if conn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.active[conn]
	if n <= 1 {
		delete(t.active, conn)
	} else {
		t.active[conn] = n - 1
	}
}

func (t *connSessionTracker) count(conn *gossh.ServerConn) int {
	if conn == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[conn]
}

func (t *connSessionTracker) total() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.active {
		n += c
	}
	return n
}

// sessionChannelState holds per-channel PTY dimensions, a non-blocking
// latest-wins window-change channel, and a bounded non-blocking signal queue.
//
// It replaces charm.land/ssh's internal sess.winch and sess.sigCh sends, both
// of which perform unconditional blocking sends (and for "signal", under
// sess.Lock(), which deadlocks sess.Exit).
//
// Invariants:
//   - winch is pre-buffered with the initial ssh.Window on valid "pty-req"
//     (required by charm.land/wish/v2/bubbletea, which discards the returned
//     Pty and reads the initial size from windowChanges) and is NEVER closed
//     (wish/v2/bubbletea reads `case w := <-windowChanges:` without comma-ok,
//     so closing winch while the connection context is alive would spin).
//   - signals is pre-allocated with fixed capacity and is NEVER closed or sent
//     to under any lock.
type sessionChannelState struct {
	mu      sync.Mutex
	hasPty  bool
	win     ssh.Window
	winch   chan ssh.Window
	signals chan ssh.Signal
}

func newSessionChannelState() *sessionChannelState {
	return &sessionChannelState{
		signals: make(chan ssh.Signal, maxSessionSignalQueue),
	}
}

func (st *sessionChannelState) setPty(win ssh.Window) {
	if st == nil {
		return
	}
	ch := make(chan ssh.Window, 1)
	ch <- win
	st.mu.Lock()
	st.hasPty = true
	st.win = win
	st.winch = ch
	st.mu.Unlock()
}

func (st *sessionChannelState) updateWindow(win ssh.Window) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.hasPty || st.winch == nil {
		return
	}
	st.win = win
	// Latest-wins non-blocking coalescing into cap-1 buffer.
	select {
	case st.winch <- win:
	default:
		select {
		case <-st.winch:
		default:
		}
		select {
		case st.winch <- win:
		default:
		}
	}
}

func (st *sessionChannelState) snapshot() (ssh.Window, <-chan ssh.Window, bool) {
	if st == nil {
		return ssh.Window{}, nil, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.hasPty {
		return ssh.Window{}, nil, false
	}
	return st.win, st.winch, true
}

// sendSignal enqueues sig non-blockingly into the bounded per-channel queue.
// When the queue is full, excess non-termination signals are dropped; a
// termination signal (SIGINT/SIGTERM) evicts the oldest queued entry so a
// burst of non-termination signals cannot starve a trailing Ctrl-C/TERM, while
// subsequent non-termination signals cannot evict a queued SIGINT/SIGTERM.
func (st *sessionChannelState) sendSignal(sig ssh.Signal) {
	if st == nil || st.signals == nil {
		return
	}
	select {
	case st.signals <- sig:
		return
	default:
	}
	if sig != ssh.SIGINT && sig != ssh.SIGTERM {
		return
	}
	select {
	case <-st.signals:
	default:
	}
	select {
	case st.signals <- sig:
	default:
	}
}

// sessionSignals returns a non-blocking signal channel for sess backed by the
// per-channel ingress guard queue. When sess does not carry a
// sessionChannelContext (for example in unit tests using testSSHSession), it
// falls back to sess.Signals.
func sessionSignals(sess ssh.Session) <-chan ssh.Signal {
	if ctx := sess.Context(); ctx != nil {
		if st, ok := ctx.Value(sessionChannelStateKey{}).(*sessionChannelState); ok && st != nil && st.signals != nil {
			return st.signals
		}
	}
	sigCh := make(chan ssh.Signal, 4)
	sess.Signals(sigCh)
	return sigCh
}

// sessionChannelContext attaches per-channel *sessionChannelState without
// mutating the connection-scoped ssh.Context via SetValue (which is shared
// across concurrent "session" channels on the same SSH connection).
type sessionChannelContext struct {
	ssh.Context
	state *sessionChannelState
}

func (c *sessionChannelContext) Value(key any) any {
	if key == (sessionChannelStateKey{}) {
		return c.state
	}
	return c.Context.Value(key)
}

type filteredSessionNewChannel struct {
	gossh.NewChannel
	srv             *ssh.Server
	conn            io.Closer
	state           *sessionChannelState
	done            <-chan struct{}
	preExecTimeout  time.Duration
	closeAckTimeout time.Duration

	ch       gossh.Channel
	pumpDone chan struct{}
}

func (f *filteredSessionNewChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	ch, rawReqs, err := f.NewChannel.Accept()
	if err != nil {
		return nil, nil, err
	}
	f.ch = ch
	filteredReqs := make(chan *gossh.Request)
	pumpDone := make(chan struct{})
	f.pumpDone = pumpDone
	go func() {
		defer close(pumpDone)
		f.pumpRequests(rawReqs, filteredReqs)
	}()
	return ch, filteredReqs, nil
}

func (f *filteredSessionNewChannel) waitPump() {
	if f.pumpDone != nil {
		<-f.pumpDone
	}
}

func (f *filteredSessionNewChannel) effectiveCloseAckTimeout() time.Duration {
	if f.closeAckTimeout > 0 {
		return f.closeAckTimeout
	}
	if f.preExecTimeout > 0 && f.preExecTimeout < defaultCloseAckTimeout {
		return f.preExecTimeout
	}
	return defaultCloseAckTimeout
}

// pumpRequests enforces the complete SSH session channel ingress guard in
// front of charm.land/ssh.DefaultSessionHandler:
//   - "window-change" is handled locally with non-blocking latest-wins
//     coalescing and NEVER forwarded.
//   - "signal" is parsed and delivered non-blockingly into the per-channel
//     signal queue and NEVER forwarded (avoiding charm.land/ssh's blocking
//     sess.sigCh <- under sess.Lock()).
//   - "env" is bounded by count and total byte size before handled, and
//     rejected directly once over limit, malformed, or post-handled.
//   - Idle channels that never send "shell", "exec", or a recognized
//     "subsystem" time out after preExecTimeout: ch.Close() is sent, further
//     requests are rejected, and if the peer ignores SSH_MSG_CHANNEL_CLOSE
//     past closeAckTimeout, the underlying connection is closed. Meanwhile
//     filteredReqs stays open until rawReqs closes so the per-connection slot
//     cannot be bypassed by ignoring channel close.
//   - All other request types ("break", "auth-agent-req@openssh.com", unknown)
//     are rejected directly.
func (f *filteredSessionNewChannel) pumpRequests(rawReqs <-chan *gossh.Request, filteredReqs chan<- *gossh.Request) {
	defer close(filteredReqs)

	var (
		hasPty       bool
		localHandled bool
		envCount     int
		envBytes     int

		timerMu       sync.Mutex
		handled       bool
		timedOut      bool
		exited        bool
		preExecTimer  *time.Timer
		closeAckTimer *time.Timer
		closeDone     chan struct{}
	)

	if f.preExecTimeout > 0 {
		preExecTimer = time.AfterFunc(f.preExecTimeout, func() {
			timerMu.Lock()
			if handled || exited {
				timerMu.Unlock()
				return
			}
			timedOut = true
			if f.ch != nil {
				cd := make(chan struct{})
				closeDone = cd
				ch := f.ch
				go func() {
					defer close(cd)
					_ = ch.Close()
				}()
			}
			wait := f.effectiveCloseAckTimeout()
			closeAckTimer = time.AfterFunc(wait, func() {
				timerMu.Lock()
				if exited {
					timerMu.Unlock()
					return
				}
				timerMu.Unlock()
				if f.conn != nil {
					_ = f.conn.Close()
				}
			})
			timerMu.Unlock()
		})
	}

	defer func() {
		timerMu.Lock()
		exited = true
		if preExecTimer != nil {
			preExecTimer.Stop()
			preExecTimer = nil
		}
		if closeAckTimer != nil {
			closeAckTimer.Stop()
			closeAckTimer = nil
		}
		cd := closeDone
		timerMu.Unlock()

		if cd != nil {
			select {
			case <-cd:
			case <-time.After(f.effectiveCloseAckTimeout()):
				if f.conn != nil {
					_ = f.conn.Close()
				}
				<-cd
			}
		}
	}()

	isTimedOut := func() bool {
		timerMu.Lock()
		t := timedOut
		timerMu.Unlock()
		return t
	}

	markHandled := func() bool {
		timerMu.Lock()
		defer timerMu.Unlock()
		if timedOut || handled {
			return false
		}
		handled = true
		if preExecTimer != nil {
			preExecTimer.Stop()
			preExecTimer = nil
		}
		return true
	}

	for {
		select {
		case <-f.done:
			return
		default:
		}
		var (
			req *gossh.Request
			ok  bool
		)
		select {
		case req, ok = <-rawReqs:
			if !ok {
				return
			}
		case <-f.done:
			return
		}

		if isTimedOut() {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}

		switch req.Type {
		case "pty-req":
			if localHandled || hasPty {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			win, valid := parsePtyRequestWindow(req.Payload)
			if !valid {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			hasPty = true
			f.state.setPty(win)
		case "window-change":
			if !hasPty {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			win, _, valid := parseSSHWindow(req.Payload)
			if !valid {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			f.state.updateWindow(win)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		case "env":
			if localHandled {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			var kv struct{ Key, Value string }
			if err := gossh.Unmarshal(req.Payload, &kv); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			entryBytes := len(kv.Key) + 1 + len(kv.Value)
			if envCount >= maxSessionEnvVars || entryBytes > maxSessionEnvBytes-envBytes {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			envCount++
			envBytes += entryBytes
		case "signal":
			sig, valid := parseSignalRequest(req.Payload)
			if !valid {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			f.state.sendSignal(sig)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		case "shell", "exec":
			if localHandled || f.srv == nil || f.srv.Handler == nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			if !markHandled() {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			localHandled = true
		case "subsystem":
			if localHandled || f.srv == nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			var payload struct{ Value string }
			if err := gossh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			if f.srv.SubsystemHandlers[payload.Value] == nil && f.srv.SubsystemHandlers["default"] == nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			if !markHandled() {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			localHandled = true
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}

		select {
		case filteredReqs <- req:
		case <-f.done:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
	}
}

func sessionLimitForContext(ctx ssh.Context) int {
	if ctx != nil {
		if pk, ok := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok && pk != nil {
			return maxKeyedSessionsPerConn
		}
	}
	return maxKeylessSessionsPerConn
}

func (s *Server) preExecTimeout() time.Duration {
	if s != nil && s.sessionPreExecTimeout > 0 {
		return s.sessionPreExecTimeout
	}
	return defaultPreExecTimeout
}

func (s *Server) closeAckTimeout() time.Duration {
	if s != nil && s.sessionCloseAckTimeout > 0 {
		return s.sessionCloseAckTimeout
	}
	if pre := s.preExecTimeout(); pre < defaultCloseAckTimeout {
		return pre
	}
	return defaultCloseAckTimeout
}

// handleSessionChannel wraps ssh.DefaultSessionHandler with the per-connection
// concurrent session channel cap, per-channel PTY/signal state, bounded "env"
// filtering, pre-exec idle timeout, and non-blocking "window-change"/"signal"
// handling.
func (s *Server) handleSessionChannel(srv *ssh.Server, conn *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
	limit := sessionLimitForContext(ctx)
	if !s.sessionTracker.acquire(conn, limit) {
		_ = newChan.Reject(gossh.ResourceShortage, "too many open sessions")
		return
	}
	defer s.sessionTracker.release(conn)

	state := newSessionChannelState()
	chanCtx := &sessionChannelContext{
		Context: ctx,
		state:   state,
	}
	done := make(chan struct{})
	wrapped := &filteredSessionNewChannel{
		NewChannel:      newChan,
		srv:             srv,
		conn:            conn,
		state:           state,
		done:            done,
		preExecTimeout:  s.preExecTimeout(),
		closeAckTimeout: s.closeAckTimeout(),
	}
	defer func() {
		close(done)
		wrapped.waitPump()
	}()
	ssh.DefaultSessionHandler(srv, conn, wrapped, chanCtx)
}

// parseSignalRequest validates an RFC 4254 §6.9 "signal" payload (single SSH
// string containing the signal name without the "SIG" prefix).
func parseSignalRequest(payload []byte) (ssh.Signal, bool) {
	var p struct{ Signal string }
	if err := gossh.Unmarshal(payload, &p); err != nil || p.Signal == "" || len(p.Signal) > 32 {
		return "", false
	}
	return ssh.Signal(p.Signal), true
}

// parsePtyRequestWindow validates an RFC 4254 §6.2 "pty-req" payload using the
// exact same grammar as charm.land/ssh@v0.4.3/util.go and returns its initial
// ssh.Window.
func parsePtyRequestWindow(payload []byte) (ssh.Window, bool) {
	rem, ok := skipSSHString(payload)
	if !ok {
		return ssh.Window{}, false
	}
	win, rem, ok := parseSSHWindow(rem)
	if !ok {
		return ssh.Window{}, false
	}
	if !validateTerminalModes(rem) {
		return ssh.Window{}, false
	}
	return win, true
}

func validateTerminalModes(in []byte) bool {
	_, rem, ok := parseSSHUint32(in)
	if !ok {
		return false
	}
	const ttyOpEnd = 0
	for len(rem) > 0 {
		code := rem[0]
		rem = rem[1:]
		if code == ttyOpEnd || code > 160 {
			break
		}
		_, rem, ok = parseSSHUint32(rem)
		if !ok {
			return false
		}
	}
	return true
}

func parseSSHWindow(in []byte) (ssh.Window, []byte, bool) {
	wCols, rem, ok := parseSSHUint32(in)
	if !ok {
		return ssh.Window{}, nil, false
	}
	hRows, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	wPixels, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	hPixels, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	return ssh.Window{
		Width:        int(wCols),
		Height:       int(hRows),
		WidthPixels:  int(wPixels),
		HeightPixels: int(hPixels),
	}, rem, true
}

func skipSSHString(in []byte) ([]byte, bool) {
	length, rem, ok := parseSSHUint32(in)
	if !ok || uint64(len(rem)) < uint64(length) {
		return nil, false
	}
	return rem[length:], true
}

func parseSSHUint32(in []byte) (uint32, []byte, bool) {
	if len(in) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(in), in[4:], true
}
