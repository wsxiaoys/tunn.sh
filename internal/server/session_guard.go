package server

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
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

	// Per-*gossh.ServerConn concurrent "session" channel caps. Keyless and
	// unpromoted unknown-key connections get a tight limit; known (or promoted)
	// keyed connections get a generous limit to preserve OpenSSH ControlMaster,
	// sftp, and parallel CLI workflows.
	maxKeylessSessionsPerConn = 8
	maxKeyedSessionsPerConn   = 64

	// maxNodeSubsystemsPerConn caps concurrent `tunn.sh` node subsystems on a
	// single SSH connection. A real node opens 1 subsystem per connection;
	// allowing 2 accommodates brief reconnect overlap while capping worst-case
	// unauthorized refusal yamux memory per connection to <=512 KiB.
	maxNodeSubsystemsPerConn = 2

	// defaultPreExecTimeout closes idle "session" channels that never send
	// "shell", "exec", or a recognized "subsystem".
	defaultPreExecTimeout = 20 * time.Second

	// defaultCloseAckTimeout is the grace period after sending
	// SSH_MSG_CHANNEL_CLOSE on a timed-out idle channel before closing the
	// underlying SSH connection if the peer ignores channel close.
	defaultCloseAckTimeout = 2 * time.Second

	// defaultSessionCloseGrace is the grace period after the server exits or
	// closes a handled session channel before closing the underlying SSH
	// connection if the peer ignores SSH_MSG_CHANNEL_CLOSE.
	defaultSessionCloseGrace = 10 * time.Second

	// Per-*gossh.ServerConn concurrent "direct-tcpip" channel caps.
	// Initially-unknown connections get a tight limit until promoted to known
	// (e.g. a ControlMaster after room creation/enrollment), while known
	// connections get a generous cap matching maxKeyedSessionsPerConn.
	maxDirectTCPIPPerConn        = 64
	maxUnknownDirectTCPIPPerConn = 8

	// maxInFlightRejectsPerConn bounds concurrent nc.Reject() calls across all
	// channel handlers on one SSH connection. Exceeding it indicates a stalled
	// zero-window TCP peer blocking handshakeTransport.writePacket, so the
	// server closes the underlying net.Conn directly (without acquiring
	// handshakeTransport.mu) to release stuck goroutines and ExtraData buffers.
	maxInFlightRejectsPerConn = 16

	// defaultUnauthIdleTimeout closes keyless and unknown-key SSH connections
	// that remain at 0 live channels (both right after authentication and after
	// their last live channel closes).
	defaultUnauthIdleTimeout = 15 * time.Second

	// defaultKeylessMaxLifetime enforces a hard ceiling on keyless SSH
	// connections (every keyless command returns an immediate bootstrap or
	// error response).
	defaultKeylessMaxLifetime = 60 * time.Second

	// defaultUnknownKeyMaxLifetime enforces a hard ceiling on unpromoted
	// unknown-key SSH connections so an unauthenticated throwaway key cannot
	// pin an unauth connection slot indefinitely (e.g. via a zero-window
	// channel stall). Legitimate room creation/enrollment promotes the
	// connection to known (canceling this timer), and verified pending invite
	// claims extend it.
	defaultUnknownKeyMaxLifetime = 60 * time.Second
)

var errUnauthCapReached = errors.New("too many unauthenticated connections")

type (
	sessionChannelStateKey struct{}
	sshConnGuardKey        struct{}
)

type connAuthKind int

const (
	connAuthPending connAuthKind = iota
	connAuthKnown
	connAuthUnknown
	connAuthKeyless
)

// sshConnGuard enforces per-connection channel and idle/lifetime defenses
// across the entire lifecycle of an SSH connection (from ConnCallback through
// authentication, session/direct-tcpip channels, and close).
type sshConnGuard struct {
	server    *Server
	closeConn func()
	closeOnce sync.Once
	closed    atomic.Bool

	inFlightRejects atomic.Int32

	mu                   sync.Mutex
	done                 bool
	authKind             connAuthKind
	key                  string
	unauthSlotHeld       bool
	unauthCapRejected    bool
	activeChannels       int
	hadChannel           bool
	sessionsActive       int
	nodeSubsystemsActive int
	directTCPIPActive    int
	idleTimer            *time.Timer
	idleGen              uint64
	maxLifetimeTimer     *time.Timer
	maxLifetimeGen       uint64
}

func newSSHConnGuard(s *Server, conn net.Conn) *sshConnGuard {
	return &sshConnGuard{
		server: s,
		closeConn: func() {
			if conn != nil {
				_ = conn.Close()
			}
		},
	}
}

func connGuardFromContext(ctx ssh.Context) *sshConnGuard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(sshConnGuardKey{}).(*sshConnGuard)
	return g
}

func promoteSSHConn(ctx ssh.Context) {
	connGuardFromContext(ctx).promoteToKnown()
}

// lookupMemberAndPromote looks up key in the room store and, when the key is an
// enrolled room member (ok == true), promotes ctx's sshConnGuard to known so
// unauthenticated idle/max-lifetime timers are canceled and the unauth slot is
// released immediately.
func (s *Server) lookupMemberAndPromote(ctx ssh.Context, key string) (store.LookupResult, bool, error) {
	res, ok, err := s.Mesh.Store.Lookup(key)
	if err == nil && ok {
		promoteSSHConn(ctx)
	}
	return res, ok, err
}

func (g *sshConnGuard) closeUnderlying(fallback io.Closer) {
	if g != nil {
		g.closed.Store(true)
		g.closeOnce.Do(func() {
			if g.closeConn != nil {
				g.closeConn()
			} else if fallback != nil {
				_ = fallback.Close()
			}
		})
		return
	}
	if fallback != nil {
		_ = fallback.Close()
	}
}

func (g *sshConnGuard) isUnauthCapRejected() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unauthCapRejected
}

func (g *sshConnGuard) markKnown() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.done {
		g.authKind = connAuthKnown
	}
}

func serverConnCloser(conn *gossh.ServerConn) io.Closer {
	if conn == nil {
		return nil
	}
	return conn
}

func (g *sshConnGuard) armKeyless() bool {
	if g == nil {
		return true
	}
	if g.server != nil && !g.server.sshLimiter.admitUnauth() {
		g.mu.Lock()
		g.unauthCapRejected = true
		g.mu.Unlock()
		g.server.metrics.IncSSHConnRejected("unauth_cap")
		g.closeUnderlying(nil)
		return false
	}

	g.mu.Lock()
	if g.done {
		g.mu.Unlock()
		if g.server != nil {
			g.server.sshLimiter.releaseUnauth()
		}
		return false
	}
	if g.unauthSlotHeld {
		g.mu.Unlock()
		if g.server != nil {
			g.server.sshLimiter.releaseUnauth()
		}
		return true
	}
	g.authKind = connAuthKeyless
	g.unauthSlotHeld = g.server != nil
	if g.activeChannels == 0 {
		g.armIdleTimerLocked()
	}
	g.armMaxLifetimeLocked(g.server.keylessMaxLifetime())
	g.mu.Unlock()
	return true
}

func (g *sshConnGuard) armUnknownKey(key string) bool {
	if g == nil {
		return true
	}
	if g.server != nil && !g.server.sshLimiter.admitUnauth() {
		g.mu.Lock()
		g.unauthCapRejected = true
		g.mu.Unlock()
		g.server.metrics.IncSSHConnRejected("unauth_cap")
		g.closeUnderlying(nil)
		return false
	}

	g.mu.Lock()
	if g.done {
		g.mu.Unlock()
		if g.server != nil {
			g.server.sshLimiter.releaseUnauth()
		}
		return false
	}
	if g.unauthSlotHeld {
		g.mu.Unlock()
		if g.server != nil {
			g.server.sshLimiter.releaseUnauth()
		}
		return true
	}
	g.authKind = connAuthUnknown
	g.key = key
	g.unauthSlotHeld = g.server != nil
	if g.activeChannels == 0 {
		g.armIdleTimerLocked()
	}
	g.armMaxLifetimeLocked(g.server.unknownKeyMaxLifetime())
	g.mu.Unlock()
	return true
}

func (g *sshConnGuard) isKnown() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.authKind == connAuthKnown
}

func (g *sshConnGuard) armMaxLifetimeLocked(d time.Duration) {
	if g.done || d <= 0 || (g.authKind != connAuthKeyless && g.authKind != connAuthUnknown) {
		return
	}
	if g.maxLifetimeTimer != nil {
		g.maxLifetimeTimer.Stop()
		g.maxLifetimeTimer = nil
	}
	g.maxLifetimeGen++
	gen := g.maxLifetimeGen
	g.maxLifetimeTimer = time.AfterFunc(d, func() {
		g.onMaxLifetime(gen)
	})
}

func (g *sshConnGuard) extendMaxLifetime(d time.Duration) {
	if g == nil || d <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done || g.authKind != connAuthUnknown {
		return
	}
	g.armMaxLifetimeLocked(d)
}

func (g *sshConnGuard) promoteToKnown() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.done || g.authKind == connAuthKnown {
		g.mu.Unlock()
		return
	}
	g.authKind = connAuthKnown
	g.idleGen++
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
	g.maxLifetimeGen++
	if g.maxLifetimeTimer != nil {
		g.maxLifetimeTimer.Stop()
		g.maxLifetimeTimer = nil
	}
	releaseSlot := g.unauthSlotHeld
	g.unauthSlotHeld = false
	g.mu.Unlock()

	if releaseSlot && g.server != nil {
		g.server.sshLimiter.releaseUnauth()
	}
}

func (g *sshConnGuard) armIdleTimerLocked() {
	if g.done || (g.authKind != connAuthKeyless && g.authKind != connAuthUnknown) {
		return
	}
	timeout := g.server.unauthIdleTimeout()
	if timeout <= 0 {
		return
	}
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
	g.idleGen++
	gen := g.idleGen
	g.idleTimer = time.AfterFunc(timeout, func() {
		g.onIdleTimeout(gen)
	})
}

func (g *sshConnGuard) onIdleTimeout(gen uint64) {
	g.mu.Lock()
	if g.done || g.idleGen != gen || g.activeChannels > 0 {
		g.mu.Unlock()
		return
	}
	authKind := g.authKind
	hadChannel := g.hadChannel
	key := g.key
	g.mu.Unlock()

	if authKind == connAuthUnknown && hadChannel && key != "" && g.server != nil && g.server.Mesh != nil && g.server.Mesh.Store != nil {
		if _, ok, err := g.server.Mesh.Store.Lookup(key); err == nil && ok {
			g.promoteToKnown()
			return
		}
	}

	g.mu.Lock()
	stillIdle := !g.done && g.idleGen == gen && g.activeChannels == 0 && g.authKind != connAuthKnown
	g.mu.Unlock()
	if stillIdle {
		g.closeUnderlying(nil)
	}
}

func (g *sshConnGuard) onMaxLifetime(gen uint64) {
	g.mu.Lock()
	if g.done || g.maxLifetimeGen != gen || (g.authKind != connAuthKeyless && g.authKind != connAuthUnknown) {
		g.mu.Unlock()
		return
	}
	authKind := g.authKind
	hadChannel := g.hadChannel
	key := g.key
	g.mu.Unlock()

	if authKind == connAuthUnknown && hadChannel && key != "" && g.server != nil && g.server.Mesh != nil && g.server.Mesh.Store != nil {
		if _, ok, err := g.server.Mesh.Store.Lookup(key); err == nil && ok {
			g.promoteToKnown()
			return
		}
	}

	g.mu.Lock()
	shouldClose := !g.done && g.maxLifetimeGen == gen && g.authKind != connAuthKnown
	g.mu.Unlock()
	if shouldClose {
		g.closeUnderlying(nil)
	}
}

func (g *sshConnGuard) channelOpened() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return
	}
	g.activeChannels++
	g.hadChannel = true
	g.idleGen++
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
}

func (g *sshConnGuard) channelClosed() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeChannels > 0 {
		g.activeChannels--
	}
	if g.activeChannels == 0 && !g.done && (g.authKind == connAuthKeyless || g.authKind == connAuthUnknown) {
		g.armIdleTimerLocked()
	}
}

func (g *sshConnGuard) acquireSession(hasPublicKey bool) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	limit := maxKeylessSessionsPerConn
	if hasPublicKey && g.authKind == connAuthKnown {
		limit = maxKeyedSessionsPerConn
	}
	if g.sessionsActive >= limit {
		return false
	}
	g.sessionsActive++
	if g.server != nil {
		g.server.activeSessions.Add(1)
	}
	return true
}

func (g *sshConnGuard) releaseSession() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessionsActive > 0 {
		g.sessionsActive--
		if g.server != nil {
			g.server.activeSessions.Add(-1)
		}
	}
}

func (g *sshConnGuard) acquireNodeSubsystem() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nodeSubsystemsActive >= maxNodeSubsystemsPerConn {
		return false
	}
	g.nodeSubsystemsActive++
	if g.server != nil {
		g.server.activeNodeSubsystems.Add(1)
	}
	return true
}

func (g *sshConnGuard) releaseNodeSubsystem() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nodeSubsystemsActive > 0 {
		g.nodeSubsystemsActive--
		if g.server != nil {
			g.server.activeNodeSubsystems.Add(-1)
		}
	}
}

func (g *sshConnGuard) acquireDirectTCPIP() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	limit := maxDirectTCPIPPerConn
	if g.authKind == connAuthUnknown {
		limit = maxUnknownDirectTCPIPPerConn
	}
	if g.directTCPIPActive >= limit {
		return false
	}
	g.directTCPIPActive++
	return true
}

func (g *sshConnGuard) releaseDirectTCPIP() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.directTCPIPActive > 0 {
		g.directTCPIPActive--
	}
}

func (g *sshConnGuard) cleanup() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.done = true
	g.idleGen++
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
	g.maxLifetimeGen++
	if g.maxLifetimeTimer != nil {
		g.maxLifetimeTimer.Stop()
		g.maxLifetimeTimer = nil
	}
	releaseSlot := g.unauthSlotHeld
	g.unauthSlotHeld = false
	g.mu.Unlock()

	if releaseSlot && g.server != nil {
		g.server.sshLimiter.releaseUnauth()
	}
}

// rejectChannelBounded rejects nc while enforcing the per-connection
// inFlightRejects circuit-breaker. Once too many rejections are blocked
// concurrently (e.g. against a zero-window TCP peer stalling
// handshakeTransport.writePacket), it closes the underlying connection
// immediately instead of calling nc.Reject.
func rejectChannelBounded(g *sshConnGuard, conn io.Closer, nc gossh.NewChannel, reason gossh.RejectionReason, msg string) {
	if g != nil {
		if g.closed.Load() {
			return
		}
		n := g.inFlightRejects.Add(1)
		defer g.inFlightRejects.Add(-1)
		if n > maxInFlightRejectsPerConn {
			g.closeUnderlying(conn)
			return
		}
	}
	_ = nc.Reject(reason, msg)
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

type closeAckSessionChannel struct {
	gossh.Channel
	onClose func()
}

func (c *closeAckSessionChannel) SendRequest(name string, wantReply bool, payload []byte) (bool, error) {
	if name == "exit-status" && c.onClose != nil {
		c.onClose()
	}
	return c.Channel.SendRequest(name, wantReply, payload)
}

func (c *closeAckSessionChannel) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.Channel.Close()
}

type filteredSessionNewChannel struct {
	gossh.NewChannel
	srv              *ssh.Server
	conn             io.Closer
	guard            *sshConnGuard
	state            *sessionChannelState
	done             <-chan struct{}
	preExecTimeout   time.Duration
	onPreExecTimeout func()
	closeAckTimeout  time.Duration
	closeGrace       time.Duration

	ch             gossh.Channel
	pumpDone       chan struct{}
	opened         bool
	closeMu        sync.Mutex
	pumpExited     bool
	postCloseTimer *time.Timer
}

func (f *filteredSessionNewChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	ch, rawReqs, err := f.NewChannel.Accept()
	if err != nil {
		return nil, nil, err
	}
	f.ch = ch
	if f.guard != nil {
		f.guard.channelOpened()
		f.opened = true
	}
	filteredReqs := make(chan *gossh.Request)
	pumpDone := make(chan struct{})
	f.pumpDone = pumpDone
	go func() {
		defer close(pumpDone)
		f.pumpRequests(rawReqs, filteredReqs)
	}()
	return &closeAckSessionChannel{
		Channel: ch,
		onClose: f.armPostCloseGrace,
	}, filteredReqs, nil
}

func (f *filteredSessionNewChannel) effectivePostCloseGrace() time.Duration {
	if f.closeGrace > 0 {
		return f.closeGrace
	}
	return defaultSessionCloseGrace
}

func (f *filteredSessionNewChannel) closeUnderlying() {
	if f.guard != nil {
		f.guard.closeUnderlying(f.conn)
		return
	}
	if f.conn != nil {
		_ = f.conn.Close()
	}
}

func (f *filteredSessionNewChannel) armPostCloseGrace() {
	f.closeMu.Lock()
	defer f.closeMu.Unlock()
	if f.pumpExited || f.postCloseTimer != nil {
		return
	}
	wait := f.effectivePostCloseGrace()
	if wait <= 0 {
		return
	}
	f.postCloseTimer = time.AfterFunc(wait, func() {
		f.closeMu.Lock()
		exited := f.pumpExited
		f.closeMu.Unlock()
		if exited {
			return
		}
		f.closeUnderlying()
	})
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
			if hook := f.onPreExecTimeout; hook != nil {
				timerMu.Unlock()
				hook()
				timerMu.Lock()
				if exited {
					timerMu.Unlock()
					return
				}
			}
			wait := f.effectiveCloseAckTimeout()
			closeAckTimer = time.AfterFunc(wait, func() {
				timerMu.Lock()
				if exited {
					timerMu.Unlock()
					return
				}
				timerMu.Unlock()
				f.closeUnderlying()
			})
			timerMu.Unlock()
		})
	}

	defer func() {
		f.closeMu.Lock()
		f.pumpExited = true
		if f.postCloseTimer != nil {
			f.postCloseTimer.Stop()
			f.postCloseTimer = nil
		}
		f.closeMu.Unlock()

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
				f.closeUnderlying()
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

func hasSessionPublicKey(ctx ssh.Context) bool {
	if ctx == nil {
		return false
	}
	pk, ok := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey)
	return ok && pk != nil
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

func (s *Server) sessionCloseGraceTimeout() time.Duration {
	if s != nil && s.sessionCloseGrace > 0 {
		return s.sessionCloseGrace
	}
	return defaultSessionCloseGrace
}

func (s *Server) unauthIdleTimeout() time.Duration {
	if s != nil && s.sshUnauthIdleTimeout > 0 {
		return s.sshUnauthIdleTimeout
	}
	return defaultUnauthIdleTimeout
}

func (s *Server) keylessMaxLifetime() time.Duration {
	if s != nil && s.sshKeylessMaxLifetime > 0 {
		return s.sshKeylessMaxLifetime
	}
	return defaultKeylessMaxLifetime
}

func (s *Server) unknownKeyMaxLifetime() time.Duration {
	if s != nil && s.sshUnknownMaxLifetime > 0 {
		return s.sshUnknownMaxLifetime
	}
	return defaultUnknownKeyMaxLifetime
}

// handleSessionChannel wraps ssh.DefaultSessionHandler with the per-connection
// concurrent session channel cap, per-channel PTY/signal state, bounded "env"
// filtering, pre-exec idle timeout, post-close ACK grace timer, and
// non-blocking "window-change"/"signal" handling.
func (s *Server) handleSessionChannel(srv *ssh.Server, conn *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
	guard := connGuardFromContext(ctx)
	closer := serverConnCloser(conn)
	if !guard.acquireSession(hasSessionPublicKey(ctx)) {
		rejectChannelBounded(guard, closer, newChan, gossh.ResourceShortage, "too many open sessions")
		return
	}
	defer guard.releaseSession()

	state := newSessionChannelState()
	chanCtx := &sessionChannelContext{
		Context: ctx,
		state:   state,
	}
	done := make(chan struct{})
	wrapped := &filteredSessionNewChannel{
		NewChannel:       newChan,
		srv:              srv,
		conn:             closer,
		guard:            guard,
		state:            state,
		done:             done,
		preExecTimeout:   s.preExecTimeout(),
		onPreExecTimeout: s.sessionPreExecTimeoutHook,
		closeAckTimeout:  s.closeAckTimeout(),
		closeGrace:       s.sessionCloseGraceTimeout(),
	}
	defer func() {
		close(done)
		wrapped.waitPump()
		if wrapped.opened {
			guard.channelClosed()
		}
	}()
	ssh.DefaultSessionHandler(srv, conn, wrapped, chanCtx)
}

func (s *Server) handleUnknownChannel(_ *ssh.Server, conn *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
	rejectChannelBounded(connGuardFromContext(ctx), serverConnCloser(conn), nc, gossh.UnknownChannelType, "unsupported channel type")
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
