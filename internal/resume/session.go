package resume

import (
	"errors"
	"net"
	"sync"
	"time"
)

// Exported lifecycle errors. A Read returns the error a session was closed
// with; a Write returns net.ErrClosed once the session is closed.
var (
	// ErrInvalidSession means the peer's session is unknown or expired: the
	// replay window is gone, the grace TTL elapsed, or the id was never opened.
	ErrInvalidSession = errors.New("resume: invalid or expired session")
	// ErrClosed means the session was closed locally (its VirtualConn.Close, a
	// Manager.CloseByOwner, or a Manager shutdown).
	ErrClosed = errors.New("resume: session closed")
	// ErrGraceExpired means the session outlived its reattach grace window
	// while detached, so it was reaped.
	ErrGraceExpired = errors.New("resume: reattach grace period expired")
	// ErrSessionLimit means the session table rejected a new OPEN.
	ErrSessionLimit = errors.New("resume: session limit reached")
	// errStaleGen is internal: a writer's transport was superseded by a reattach.
	errStaleGen = errors.New("resume: stale transport generation")
)

// Config tunes one side of the engine. Both sides use the same struct; the
// direction-dependent buffer caps are chosen by the default constructors,
// because each side owns exactly one outgoing replay buffer:
//
//	Client                → its outgoing buffer is client→node traffic
//	Server (node)         → its outgoing buffer is node→client traffic
//
// A negative or zero numeric field falls back to the corresponding default.
type Config struct {
	// MaxBackup bounds the outgoing replay buffer while the transport is up.
	MaxBackup int
	// DisconnectBuf bounds it while the transport is down; past it, writes
	// block (backpressure) rather than dropping bytes.
	DisconnectBuf int
	// MaxInbuf bounds the incoming byte queue (peer→local app bytes received
	// but not yet read) while the transport is up: past it the read loop parks
	// until the local consumer catches up, so a fast sender into a slow reader
	// backpressures the transport instead of growing heap without bound.
	MaxInbuf int
	// GraceTTL is how long a detached session is kept before it is reaped.
	GraceTTL time.Duration
	// MaxSessions caps active+detached sessions in a Manager.
	MaxSessions int
	// MaxPendingHandshakes caps concurrent REATTACH handshakes.
	MaxPendingHandshakes int
	// HandshakeTimeout bounds a handshake's read/write I/O.
	HandshakeTimeout time.Duration
	// PingInterval is how often the client sends PING.
	PingInterval time.Duration
	// DeadTimeout is how long the client tolerates silence before it severs the
	// transport and reconnects.
	DeadTimeout time.Duration
	// ProbeTimeout bounds a network-change/wake liveness probe: after ProbeNow a
	// PING is sent and, if no frame is received within this window, the
	// transport is severed so Run reconnects immediately instead of waiting out
	// DeadTimeout. It must stay well under DeadTimeout.
	ProbeTimeout time.Duration
	// WriteProbeDelay is how long after sending a DATA frame with no peer
	// frame received in response the client triggers an active liveness probe
	// (ProbeNow) to detect silent blackholes without waiting for DeadTimeout.
	WriteProbeDelay time.Duration
	// WriteProbeCooldown is the minimum interval between consecutive
	// write-triggered probes on a healthy one-way stream. When <= 0, it is
	// derived automatically as max(2*effectiveWriteProbeDelay,
	// effectiveProbeTimeout) so fast tests scale down without hardcoding.
	WriteProbeCooldown time.Duration
	// ReapInterval is how often a Manager scans for expired detached sessions.
	ReapInterval time.Duration
	// Backoff is the client's reconnect schedule; the last entry repeats.
	Backoff []time.Duration
	// OnRTT, when set, is called with each fresh end-to-end RTT sample
	// measured to the peer (initial OPEN/OK, reconnect REATTACH/CHALLENGE,
	// and periodic keepalive PING/PONG). It is not called for SwapTransport
	// handoffs, which return the measured RTT directly so the caller can
	// publish the new route kind alongside it. It must not block.
	OnRTT func(time.Duration)
	// OnReconnect, when set, is called with the client's reattach progress
	// while an already-opened session is detached and redialing ("dial",
	// "reattach", "backoff"), and with a zero ReconnectState once reattached.
	// It must not block.
	OnReconnect func(ReconnectState)
	// now, when non-nil, overrides the engine's time source (a test seam for
	// deterministic elapsed-time decisions). nil means time.Now.
	now func() time.Time
}

// ReconnectState describes the client's current reattach progress while a
// previously opened session is detached and redialing. All fields are zero
// once the session is connected.
type ReconnectState struct {
	Phase   string // "dial", "reattach", "backoff", or "" when connected
	Attempt int    // 1-based attempt count since detach (0 when connected)
	LastErr string // most recent non-fatal error (single-line, truncated <= 160 chars)
}

// Default caps, matching EternalTerminal's asymmetric dual-buffer model.
const (
	DefaultClientMaxBackup     = 2 << 20  // 2 MiB: client→node keystrokes
	DefaultClientDisconnectBuf = 4 << 20  // 4 MiB
	DefaultServerMaxBackup     = 8 << 20  // 8 MiB: node→client PTY output
	DefaultServerDisconnectBuf = 32 << 20 // 32 MiB
)

// DefaultMaxInbuf bounds the incoming byte queue on both sides. It is
// direction-independent: whichever side's local consumer stalls (a paused
// terminal, a slow disk write) parks its read loop once this much peer data is
// queued, letting transport flow control backpressure the sender.
const DefaultMaxInbuf = 4 << 20 // 4 MiB

// DefaultGraceTTL is how long a detached session survives awaiting a reattach.
const DefaultGraceTTL = 15 * time.Minute

// maxPendingPings caps the FIFO of in-flight PING send timestamps so a
// pathological peer that never replies cannot grow the slice without bound.
const maxPendingPings = 16

// ClientDefaults returns the config for the caller side (its outgoing buffer is
// client→node).
func ClientDefaults() Config {
	return Config{
		MaxBackup:            DefaultClientMaxBackup,
		DisconnectBuf:        DefaultClientDisconnectBuf,
		MaxInbuf:             DefaultMaxInbuf,
		GraceTTL:             DefaultGraceTTL,
		MaxSessions:          64,
		MaxPendingHandshakes: 32,
		HandshakeTimeout:     10 * time.Second,
		PingInterval:         5 * time.Second,
		DeadTimeout:          15 * time.Second,
		ProbeTimeout:         2 * time.Second,
		WriteProbeDelay:      1500 * time.Millisecond,
		ReapInterval:         time.Minute,
		Backoff:              []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second},
	}
}

// ServerDefaults returns the config for the node side (its outgoing buffer is
// node→client).
func ServerDefaults() Config {
	c := ClientDefaults()
	c.MaxBackup = DefaultServerMaxBackup
	c.DisconnectBuf = DefaultServerDisconnectBuf
	return c
}

// merge fills zero/negative fields of c from d and returns the result.
func (c Config) merge(d Config) Config {
	if c.MaxBackup <= 0 {
		c.MaxBackup = d.MaxBackup
	}
	if c.DisconnectBuf <= 0 {
		c.DisconnectBuf = d.DisconnectBuf
	}
	if c.DisconnectBuf <= c.MaxBackup {
		// The buffer holds the replay window (MaxBackup sent bytes) plus any
		// not-yet-sent bytes, so the backpressure cap must exceed the window or
		// a fully-drained buffer could never fall below the write gate.
		c.DisconnectBuf = c.MaxBackup + 1
	}
	if c.MaxInbuf <= 0 {
		c.MaxInbuf = d.MaxInbuf
	}
	if c.GraceTTL <= 0 {
		c.GraceTTL = d.GraceTTL
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = d.MaxSessions
	}
	if c.MaxPendingHandshakes <= 0 {
		c.MaxPendingHandshakes = d.MaxPendingHandshakes
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = d.HandshakeTimeout
	}
	if c.PingInterval <= 0 {
		c.PingInterval = d.PingInterval
	}
	if c.DeadTimeout <= 0 {
		c.DeadTimeout = d.DeadTimeout
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = d.ProbeTimeout
	}
	if c.WriteProbeDelay <= 0 {
		c.WriteProbeDelay = d.WriteProbeDelay
	}
	if c.WriteProbeCooldown <= 0 {
		c.WriteProbeCooldown = d.WriteProbeCooldown
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = d.ReapInterval
	}
	if len(c.Backoff) == 0 {
		c.Backoff = append([]time.Duration(nil), d.Backoff...)
	}
	return c
}

// merge fills zero/negative fields of c from d and returns the result.

type role int

const (
	roleServer role = iota
	roleClient
)

// frame is a queued control/data frame awaiting the writer.
type frame struct {
	typ     byte
	payload []byte
}

// session is one side of a logical resumed stream. Both the node (server) and
// the caller (client) use it; a Manager keeps server sessions across transports
// and a Client keeps a client session across dials. All mutable state is guarded
// by mu.
type session struct {
	sid    SID
	secret []byte
	cfg    Config
	now    func() time.Time

	mu       sync.Mutex
	wake     chan struct{}
	recvWake chan struct{}

	// write-triggered liveness probe state (client only; writeProbeCh is nil on server).
	writeProbeCh   chan struct{}
	awaitingPeer   bool
	awaitingSince  time.Time
	lastWriteProbe time.Time

	// outgoing (local app → peer): bytes the app has written, retained for
	// replay, in offset range [out.start, sendOffset).
	out        replayBuffer
	sendOffset uint64 // total bytes the app has enqueued
	sentOffset uint64 // bytes of `out` already written to the current transport

	// incoming (peer → local app): accepted bytes awaiting the app's Read.
	inc        inbuf
	recvOffset uint64 // total bytes accepted from the peer

	tr        net.Conn
	gen       uint64
	connected bool
	closed    bool
	closeErr  error
	closeSent bool

	// pending holds control (and, via queueing, ordering-sensitive) frames
	// awaiting the writer.
	pending []frame

	lastRecv   time.Time
	recvSeq    uint64
	lastData   time.Time
	detachedAt time.Time

	// pingSent records the send timestamps of in-flight PING frames in FIFO
	// order (bounded to maxPendingPings); matching PONGs pop the oldest entry
	// so overlapping PINGs yield accurate RTT samples. rtt/haveRTT hold the
	// latest sample and rttCh fans each new sample out to SampleRTT waiters.
	pingSent []time.Time
	rtt      time.Duration
	haveRTT  bool
	rttCh    chan time.Duration

	// frozen implements the live-swap freeze: while frozen the read loop parks
	// at a frame boundary (holding the frame it read) so a handoff can read a
	// stable receive offset. detachPendingGen defers a detach(gen) observed
	// while frozen (e.g. the server closing the old leg right as REATTACH auth
	// succeeds) until either setReattach supersedes gen or unfreeze reveals
	// the swap failed.
	frozen           bool
	detachPendingGen uint64

	owner string

	readDeadline  time.Time
	writeDeadline time.Time

	done chan struct{}

	onClose func(*session)
	// onConnMu serializes onConn registration, unregistration, and delivery so
	// concurrent detach/reattach/terminate/OnTransport calls can never deliver
	// an out-of-order state or invoke a callback after OnTransport(nil) returns.
	// Lock hierarchy is strictly onConnMu -> mu (never acquire onConnMu while
	// holding mu; release mu before invoking onConn).
	onConnMu sync.Mutex
	// onConn, when non-nil, observes transport up/down transitions: it is
	// called with true whenever a transport is installed (OPEN or REATTACH)
	// and false when the session detaches or terminates. It runs without mu
	// held and must not call back into the session. A consumer uses it to
	// release a resource the session holds only while a viewer is present
	// (e.g. an exclusive terminal a detached session should not keep).
	onConn func(up bool)
}

func newSession(id SID, secret []byte, cfg Config, r role) *session {
	if r == roleClient {
		cfg = cfg.merge(ClientDefaults())
	} else {
		cfg = cfg.merge(ServerDefaults())
	}
	var writeProbeCh chan struct{}
	if r == roleClient {
		writeProbeCh = make(chan struct{}, 1)
	}
	return &session{
		sid:          id,
		secret:       secret,
		cfg:          cfg,
		now:          cfg.now,
		wake:         make(chan struct{}),
		recvWake:     make(chan struct{}),
		writeProbeCh: writeProbeCh,
		done:         make(chan struct{}),
		rttCh:        make(chan time.Duration, 1),
	}
}

func (s *session) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// broadcastLocked wakes every waiter. mu must be held.
func (s *session) broadcastLocked() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// broadcastRecvLocked wakes every waiter listening for peer frame arrival or
// transport lifecycle changes. mu must be held.
func (s *session) broadcastRecvLocked() {
	close(s.recvWake)
	s.recvWake = make(chan struct{})
}

// resetWriteProbeLocked clears pending write-triggered probe state and drains
// any buffered notification. mu must be held.
func (s *session) resetWriteProbeLocked() {
	s.awaitingPeer = false
	s.awaitingSince = time.Time{}
	s.lastWriteProbe = time.Time{}
	if s.writeProbeCh != nil {
		select {
		case <-s.writeProbeCh:
		default:
		}
	}
}

// rotateWriteProbeLocked resets write-triggered probe state and allocates a
// fresh notification channel for a newly installed transport generation so an
// exiting previous generation's watchdog cannot steal a wakeup from the new
// generation. mu must be held.
func (s *session) rotateWriteProbeLocked() {
	s.awaitingPeer = false
	s.awaitingSince = time.Time{}
	s.lastWriteProbe = time.Time{}
	if s.writeProbeCh != nil {
		s.writeProbeCh = make(chan struct{}, 1)
	}
}

// queueLocked appends a control frame for the writer. mu must be held.
func (s *session) queueLocked(f frame) {
	s.pending = append(s.pending, f)
	s.broadcastLocked()
}

// isClosed reports whether the session has terminated.
func (s *session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// closeErrOf returns the error the session terminated with (or nil).
func (s *session) closeErrOf() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeErr
}

// terminate ends the session with err. It is idempotent and safe to call from
// any goroutine. It does not send a CLOSE frame; use closeGraceful for that.
func (s *session) terminate(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.closeErr = err
	s.connected = false
	s.detachPendingGen = 0
	tr := s.tr
	s.tr = nil
	s.resetWriteProbeLocked()
	s.broadcastLocked()
	s.broadcastRecvLocked()
	s.mu.Unlock()

	close(s.done)
	if tr != nil {
		tr.Close()
	}
	s.notifyConn()
	if s.onClose != nil {
		s.onClose(s)
	}
}

// closeGraceful sends a CLOSE frame (which the writer delivers before it
// terminates the session with net.ErrClosed). If the session is not connected
// the session is terminated immediately.
func (s *session) closeGraceful() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.connected && !s.closeSent {
		s.closeSent = true
		s.queueLocked(frame{typ: frameClose})
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.terminate(net.ErrClosed)
}

// detachLocked transitions a connected session to detached while mu is held
// and returns the old transport and whether a graceful close was pending.
func (s *session) detachLocked() (tr net.Conn, closing bool) {
	closing = s.closeSent
	s.connected = false
	s.detachedAt = s.clockNow()
	tr = s.tr
	s.tr = nil
	s.resetWriteProbeLocked()
	s.broadcastLocked()
	s.broadcastRecvLocked()
	return tr, closing
}

// finishDetach completes post-unlock cleanup for a detach transition.
func (s *session) finishDetach(tr net.Conn, closing bool) {
	if tr != nil {
		tr.Close()
	}
	s.notifyConn()
	if closing {
		s.terminate(net.ErrClosed)
	}
}

// detach marks the current transport dead but keeps the session alive. It is a
// no-op if the generation is stale or the session already terminated. If a
// graceful CLOSE was already requested before the transport dropped, terminate
// immediately so Close() does not linger until GraceTTL.
func (s *session) detach(gen uint64) {
	s.mu.Lock()
	if s.gen != gen || s.closed || !s.connected {
		s.mu.Unlock()
		return
	}
	if s.frozen && !s.closeSent {
		// A live transport swap is in flight; defer detaching until unfreeze
		// unless setReattach supersedes gen first. Otherwise the server
		// closing old on reattach before frameOK reaches us causes a spurious
		// OnTransport(false) -> OnTransport(true) glitch.
		s.detachPendingGen = gen
		tr := s.tr
		s.tr = nil
		s.broadcastLocked()
		s.mu.Unlock()
		if tr != nil {
			tr.Close()
		}
		return
	}
	tr, closing := s.detachLocked()
	s.detachPendingGen = 0
	s.mu.Unlock()
	s.finishDetach(tr, closing)
}

// trimLocked caps the outgoing replay buffer while connected: the retained
// window is the last MaxBackup bytes that have actually been written to the
// transport (never dropping bytes the writer has not sent), so a reattach can
// replay from any peer offset that is within MaxBackup of what we sent. While
// detached, trimming is frozen (the buffer grows to DisconnectBuf and the write
// gate then blocks). mu must be held.
func (s *session) trimLocked() {
	if !s.connected {
		return
	}
	var floor uint64
	if s.sentOffset > uint64(s.cfg.MaxBackup) {
		floor = s.sentOffset - uint64(s.cfg.MaxBackup)
	}
	s.out.trim(floor)
}

// setReattach installs a freshly authenticated transport generation, resets the
// send position to replayStart, trims the retained replay window back to
// MaxBackup (revive), and returns the installed generation plus whether
// replayStart is recoverable from the retained window.
func (s *session) setReattach(tr net.Conn, replayStart uint64) (uint64, bool) {
	s.mu.Lock()
	if s.closed || replayStart < s.out.start || replayStart > s.sendOffset {
		s.mu.Unlock()
		return 0, false
	}
	old := s.tr
	s.gen++
	gen := s.gen
	s.tr = tr
	s.connected = true
	s.detachPendingGen = 0
	s.sentOffset = replayStart
	s.trimLocked()
	now := s.clockNow()
	s.lastRecv = now
	s.lastData = now
	s.pingSent = nil
	s.detachedAt = time.Time{}
	s.rotateWriteProbeLocked()
	s.broadcastLocked()
	s.broadcastRecvLocked()
	s.mu.Unlock()
	if old != nil {
		go old.Close()
	}
	s.notifyConn()
	return gen, true
}

// setOpen installs the first transport generation for a new session.
func (s *session) setOpen(tr net.Conn) uint64 {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	s.tr = tr
	s.connected = true
	s.sentOffset = s.sendOffset
	now := s.clockNow()
	s.lastRecv = now
	s.lastData = now
	s.pingSent = nil
	s.rotateWriteProbeLocked()
	s.broadcastLocked()
	s.mu.Unlock()
	s.notifyConn()
	return gen
}

// setRTT records an end-to-end RTT sample measured on the current transport
// (e.g. OPEN → OK or REATTACH → CHALLENGE), fans it out to any SampleRTT
// waiter, and — when notify is true — invokes Config.OnRTT outside s.mu.
func (s *session) setRTT(d time.Duration, notify bool) {
	s.mu.Lock()
	s.rtt = d
	s.haveRTT = true
	select {
	case s.rttCh <- d:
	default:
	}
	s.mu.Unlock()
	if notify && s.cfg.OnRTT != nil {
		s.cfg.OnRTT(d)
	}
}

// genOf returns the current transport generation.
func (s *session) genOf() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// offsets returns (outStart, sendOffset, recvOffset) for handshake bookkeeping.
func (s *session) offsets() (outStart, sendEnd, recv uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.start, s.sendOffset, s.recvOffset
}

// connectedAndGen reports whether the session is connected and returns its gen.
func (s *session) connectedAndGen() (bool, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected, s.gen
}

// isConnected reports whether the session currently has a live transport.
func (s *session) isConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.closed
}

// rttOf returns the most recent PING/PONG round-trip sample and whether one has
// been recorded yet.
func (s *session) rttOf() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rtt, s.haveRTT
}

// lastRecvTime returns the time the last frame was received.
func (s *session) lastRecvTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRecv
}

// lastDataTime returns the time the last data frame was received (or the
// transport was installed).
func (s *session) lastDataTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastData
}

// armProbe reports the current transport generation, the frame-receive
// sequence counter at probe start, and whether a probe may be armed on it. It
// returns false when the session is not connected (already detached or closed),
// in which case the reconnect loop already owns recovery.
func (s *session) armProbe() (uint64, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected {
		return 0, 0, false
	}
	return s.gen, s.recvSeq, true
}

// receivedSince reports whether any frame has been received since (t, seq). A
// probe whose PING was answered (any frame, not just the PONG) observes true.
func (s *session) receivedSince(t time.Time, seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvSeq > seq || s.lastRecv.After(t)
}

// probeStatus checks whether a probe started at (since, sinceSeq) on generation
// gen is already resolved (any frame received since, or generation no longer
// active). When unresolved it returns the current recvWake channel to select on.
func (s *session) probeStatus(gen uint64, since time.Time, sinceSeq uint64) (resolved bool, recvWake <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected || s.gen != gen || s.recvSeq > sinceSeq || s.lastRecv.After(since) {
		return true, nil
	}
	return false, s.recvWake
}

// backpressuredLocked reports whether the incoming byte queue is at its cap.
// mu must be held.
func (s *session) backpressuredLocked() bool {
	return s.cfg.MaxInbuf > 0 && s.inc.len() >= s.cfg.MaxInbuf
}

// severIfStale atomically checks whether generation gen is still connected,
// has received no frame since (since, sinceSeq), and is neither frozen nor
// backpressured, and if so detaches it so Run immediately enters redial.
func (s *session) severIfStale(gen uint64, since time.Time, sinceSeq uint64) {
	s.mu.Lock()
	if s.closed || !s.connected || s.gen != gen || s.recvSeq > sinceSeq || s.lastRecv.After(since) || s.frozen || s.backpressuredLocked() {
		s.mu.Unlock()
		return
	}
	tr, closing := s.detachLocked()
	s.mu.Unlock()
	s.finishDetach(tr, closing)
}

// adaptTimeoutForRTT scales a base liveness timeout upward on high-latency
// links to 2*rtt, capped at deadTimeout/2 (only when deadTimeout/2 exceeds
// base, so explicit small DeadTimeout values in tests are never shrunk below
// base or exceeded).
func adaptTimeoutForRTT(base, deadTimeout, rtt time.Duration, haveRTT bool) time.Duration {
	d := base
	if haveRTT && rtt > 0 && deadTimeout > d {
		if capD := deadTimeout / 2; capD > d {
			if rttBound := 2 * rtt; rttBound > d {
				if rttBound > capD {
					d = capD
				} else {
					d = rttBound
				}
			}
		}
	}
	return d
}

// effectiveProbeTimeoutLocked returns the liveness probe timeout adapted to
// measured RTT. mu must be held.
func (s *session) effectiveProbeTimeoutLocked() time.Duration {
	return adaptTimeoutForRTT(s.cfg.ProbeTimeout, s.cfg.DeadTimeout, s.rtt, s.haveRTT)
}

// effectiveProbeTimeout returns the RTT-adapted probe timeout.
func (s *session) effectiveProbeTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveProbeTimeoutLocked()
}

// effectiveWriteProbeTimingLocked returns the RTT-adapted write-probe delay
// and cooldown. mu must be held.
func (s *session) effectiveWriteProbeTimingLocked() (delay, cooldown time.Duration) {
	delay = adaptTimeoutForRTT(s.cfg.WriteProbeDelay, s.cfg.DeadTimeout, s.rtt, s.haveRTT)
	cooldown = s.cfg.WriteProbeCooldown
	if cooldown <= 0 {
		cooldown = 2 * delay
		if pt := s.effectiveProbeTimeoutLocked(); pt > cooldown {
			cooldown = pt
		}
	}
	return delay, cooldown
}

// writeProbeDue reports, on the injected clock, whether the write-triggered
// liveness probe is due for the current transport generation. A probe is
// pending once a DATA frame has been sent with no peer frame received since;
// while the transport is frozen or backpressured the silence is the local
// reader's fault, not the link's, so the pending window is cleared and nothing
// probes. When the probe is due it clears the pending window and stamps the
// last-probe time (so the cooldown restarts) and the caller fires ProbeNow.
// When it is not due but pending, wait is the remaining time until it is.
func (s *session) writeProbeDue(gen uint64) (due bool, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeProbeDueLocked(gen)
}

func (s *session) writeProbeDueLocked(gen uint64) (due bool, wait time.Duration) {
	if !s.connected || s.closed || s.gen != gen {
		return false, 0
	}
	if !s.awaitingPeer {
		return false, 0
	}
	if s.frozen || s.backpressuredLocked() {
		s.awaitingPeer = false
		s.awaitingSince = time.Time{}
		return false, 0
	}
	delay, cooldown := s.effectiveWriteProbeTimingLocked()
	fireAt := s.awaitingSince.Add(delay)
	if !s.lastWriteProbe.IsZero() {
		if cd := s.lastWriteProbe.Add(cooldown); cd.After(fireAt) {
			fireAt = cd
		}
	}
	now := s.clockNow()
	if !now.Before(fireAt) {
		s.awaitingPeer = false
		s.awaitingSince = time.Time{}
		s.lastWriteProbe = now
		return true, 0
	}
	return false, fireAt.Sub(now)
}

// isDetached reports whether the session is alive but has no transport.
func (s *session) isDetached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.connected
}

// queuePing queues a PING frame.
func (s *session) queuePing() {
	s.mu.Lock()
	if !s.closed && s.connected {
		s.queueLocked(frame{typ: framePing})
	}
	s.mu.Unlock()
}

// setOwner tags the session owner (a caller key fingerprint).
func (s *session) setOwner(owner string) {
	s.mu.Lock()
	s.owner = owner
	s.mu.Unlock()
}

// notifyConn delivers the session's current authoritative transport state to
// onConn under onConnMu (re-reading s.connected && !s.closed under s.mu) so
// concurrent transitions can never be observed out of order.
func (s *session) notifyConn() {
	s.onConnMu.Lock()
	defer s.onConnMu.Unlock()
	s.mu.Lock()
	cb := s.onConn
	up := s.connected && !s.closed
	s.mu.Unlock()
	if cb != nil {
		cb(up)
	}
}

// setConnCallback registers f to observe transport up/down transitions. When
// the session already has a live transport at registration f is called with
// true at once, so a consumer that registers after OPEN does not miss the
// initial "up". Passing nil clears the registration and fences any in-flight
// callback before returning. f runs without s.mu held.
func (s *session) setConnCallback(f func(up bool)) {
	s.setConnCallbackMode(f, false)
}

// setConnCallbackWithState registers f like setConnCallback, except that
// whenever f is non-nil it always invokes f synchronously under onConnMu with
// the session's current authoritative transport state (both true and false).
// Passing nil clears the registration and fences any in-flight callback.
func (s *session) setConnCallbackWithState(f func(up bool)) {
	s.setConnCallbackMode(f, true)
}

func (s *session) setConnCallbackMode(f func(up bool), alwaysNotify bool) {
	s.onConnMu.Lock()
	defer s.onConnMu.Unlock()
	s.mu.Lock()
	s.onConn = f
	up := s.connected && !s.closed
	s.mu.Unlock()
	if f != nil && (alwaysNotify || up) {
		f(up)
	}
}

// ownerOf returns the owner tag.
func (s *session) ownerOf() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner
}
