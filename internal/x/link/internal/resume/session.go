package resume

import (
	"context"
	"crypto/hmac"
	"encoding/binary"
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
	// ErrSessionTableFull means the peer rejected OPEN because its session
	// table is full (codeFull). Unlike transient busy rejections, the client
	// fails fast instead of retrying.
	ErrSessionTableFull = errors.New("resume: server session table full")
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
	// PreAuthGraceTTL bounds how long a detached session with no attached owner
	// (i.e. before inner SSH authentication completes) is kept before it is
	// reaped. The effective pre-auth grace is min(GraceTTL, PreAuthGraceTTL).
	PreAuthGraceTTL time.Duration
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
	// HedgeDelay is how long ProbeNow waits without seeing any peer frame before
	// speculatively starting a single parallel dial for that transport
	// generation, so blackholed links recover via SwapTransport (or handoff to
	// Run) without waiting the full ProbeTimeout. It is adapted upward to at
	// least 1.5× measured RTT so healthy high-RTT links answer PING before
	// hedging fires. It is active only when 0 < effectiveHedgeDelay <
	// effectiveProbeTimeout; a negative value disables hedging while 0 inherits
	// ClientDefaults().HedgeDelay.
	HedgeDelay time.Duration
	// HedgeDial, when set, is called by ProbeNow's speculative hedged dial
	// instead of the client's primary DialFunc. It must be non-destructive to
	// the currently active transport (e.g. dialing a fallback relay without
	// rebinding or closing the live UDP socket). commit, if non-nil, is invoked
	// only once the hedged transport has been authenticated, strictly before
	// OnTransport(true) notifies callers of the new transport (via live swap or
	// Run's reattach); if the hedged transport is discarded (because the old
	// transport recovered, handshake failed, or the session closed), tr is
	// closed and commit is never called. ctx is cancelled if the session closes
	// or the probe resolves while the dial is in flight.
	HedgeDial func(ctx context.Context) (tr net.Conn, commit func(), err error)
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
	// measured to the peer (initial OPEN/OK, reconnect REATTACH/OK,
	// and periodic keepalive PING/PONG). It is not called for SwapTransport
	// handoffs, which return the measured RTT directly so the caller can
	// publish the new route kind alongside it. It must not block.
	OnRTT func(time.Duration)
	// OnReconnect, when set, is called with the client's reattach progress
	// while an already-opened session is detached and redialing ("dial",
	// "reattach", "backoff"), and with a zero ReconnectState once reattached.
	// It must not block.
	OnReconnect func(ReconnectState)
	// OnProbe, when set, is called synchronously at the start of ProbeNow.
	// It must not block.
	OnProbe func()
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

// Default caps, matching EternalTerminal's asymmetric dual-buffer model while
// giving high-BDP client->node uploads (scp, rsync, git push, port-forwards) a
// 4 MiB in-flight window without excessive memory.
const (
	DefaultClientMaxBackup     = 4 << 20  // 4 MiB: client→node in-flight window
	DefaultClientDisconnectBuf = 8 << 20  // 8 MiB
	DefaultServerMaxBackup     = 8 << 20  // 8 MiB: node→client in-flight window
	DefaultServerDisconnectBuf = 32 << 20 // 32 MiB
)

// maxAckThreshold caps the number of received bytes between coalesced frameAck
// control frames so bulk transfers promptly advance the sender's window.
const maxAckThreshold = 256 << 10 // 256 KiB

// DefaultMaxInbuf bounds the incoming byte queue on both sides. It is
// direction-independent: whichever side's local consumer stalls (a paused
// terminal, a slow disk write) parks its read loop once this much peer data is
// queued, letting transport flow control backpressure the sender.
const DefaultMaxInbuf = 4 << 20 // 4 MiB

// DefaultGraceTTL is how long a detached session survives awaiting a reattach.
const DefaultGraceTTL = 15 * time.Minute

// DefaultPreAuthGraceTTL bounds how long a detached session without an
// attached owner (pre-SSH authentication) survives before being reaped.
const DefaultPreAuthGraceTTL = 5 * time.Second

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
		PreAuthGraceTTL:      DefaultPreAuthGraceTTL,
		MaxSessions:          64,
		MaxPendingHandshakes: 32,
		HandshakeTimeout:     10 * time.Second,
		PingInterval:         5 * time.Second,
		DeadTimeout:          15 * time.Second,
		ProbeTimeout:         2 * time.Second,
		HedgeDelay:           400 * time.Millisecond,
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
	if c.PreAuthGraceTTL <= 0 {
		c.PreAuthGraceTTL = d.PreAuthGraceTTL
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
	if c.HedgeDelay == 0 {
		c.HedgeDelay = d.HedgeDelay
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
	out             replayBuffer
	sendOffset      uint64 // total bytes the app has enqueued
	sentOffset      uint64 // bytes of `out` already written to the current transport
	wireOffset      uint64 // highest `out` offset handed to writeAll on current gen
	peerAckedOffset uint64 // highest peer recvOffset confirmed via frameAck or REATTACH/OK

	// incoming (peer → local app): accepted bytes awaiting the app's Read.
	inc           inbuf
	recvOffset    uint64 // total bytes accepted from the peer
	lastAckedRecv uint64 // highest local recvOffset queued/reported to the peer
	peerMaxBackup uint64 // peer's advertised MaxBackup (used to size ackThreshold)

	tr                net.Conn
	gen               uint64
	lastReattachEpoch uint64 // server-side monotonic epoch anti-replay watermark
	connected         bool
	openPending       bool // client-side 0-RTT OPEN written, awaiting frameOK
	closed            bool
	closeErr          error
	closeSent         bool
	closeWaitPeer     bool

	// pending holds control (and, via queueing, ordering-sensitive) frames
	// awaiting the writer.
	pending []frame

	lastRecv         time.Time
	recvSeq          uint64
	steadyRecvFrames uint64 // count of post-handshake frames received in readLoop
	lastData         time.Time
	detachedAt       time.Time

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
	lastDropErr      error

	owner string

	route string
	// onRouteMu serializes onRoute registration, unregistration, and async
	// delivery (mirroring onConnMu). Lock hierarchy: onRouteMu -> mu.
	onRouteMu         sync.Mutex
	onRoute           func(route string)
	lastNotifiedRoute string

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

// ackThresholdLocked returns the byte delta between coalesced frameAck frames.
// It scales to peerMaxBackup/4 (clamped to [1, maxAckThreshold]) so asymmetric
// sender/receiver MaxBackup configs never stall waiting for an ACK. mu must be
// held.
func (s *session) ackThresholdLocked() uint64 {
	limit := s.peerMaxBackup
	if limit == 0 {
		limit = uint64(s.cfg.MaxBackup)
	}
	t := limit / 4
	if t > maxAckThreshold {
		t = maxAckThreshold
	}
	if t == 0 {
		t = 1
	}
	return t
}

// queueAckLocked enqueues or updates in-place a coalesced frameAck(off) control
// frame, ensuring at most one frameAck is ever queued in s.pending. mu must be
// held.
func (s *session) queueAckLocked(off uint64) {
	if !s.connected || s.closed || s.openPending || s.closeSent {
		return
	}
	if off <= s.lastAckedRecv {
		return
	}
	s.lastAckedRecv = off
	for i := range s.pending {
		if s.pending[i].typ == frameAck {
			binary.BigEndian.PutUint64(s.pending[i].payload, off)
			s.broadcastLocked()
			return
		}
	}
	pl := make([]byte, ackPayloadLen)
	binary.BigEndian.PutUint64(pl, off)
	s.pending = append(s.pending, frame{typ: frameAck, payload: pl})
	s.broadcastLocked()
}

// pruneAckLocked removes any queued frameAck whose offset is already superseded
// by upTo (e.g. because upTo was just reported in REATTACH or frameOK). mu must
// be held.
func (s *session) pruneAckLocked(upTo uint64) {
	if len(s.pending) == 0 {
		return
	}
	dst := s.pending[:0]
	for _, f := range s.pending {
		if f.typ == frameAck && len(f.payload) == ackPayloadLen && binary.BigEndian.Uint64(f.payload) <= upTo {
			continue
		}
		dst = append(dst, f)
	}
	for i := len(dst); i < len(s.pending); i++ {
		s.pending[i] = frame{}
	}
	s.pending = dst
}

// inflightRoomLocked returns how many more outgoing data bytes writeLoop may
// emit before hitting the unacknowledged in-flight cap (MaxBackup). Because
// trimLocked never trims past peerAckedOffset, gating (sentOffset -
// peerAckedOffset) <= MaxBackup guarantees s.out.start <= peer.recvOffset
// unconditionally even over transports with 4-16+ MiB stream windows. mu must
// be held.
func (s *session) inflightRoomLocked() uint64 {
	if s.sentOffset >= s.sendOffset {
		return 0
	}
	maxInflight := uint64(s.cfg.MaxBackup)
	if maxInflight == 0 {
		maxInflight = 1
	}
	var inflight uint64
	if s.sentOffset > s.peerAckedOffset {
		inflight = s.sentOffset - s.peerAckedOffset
	}
	if inflight >= maxInflight {
		return 0
	}
	return maxInflight - inflight
}

// hasNextCtrlLocked reports whether s.pending contains a control frame eligible
// to send right now (holding back frameClose while closeWaitPeer is draining
// queued outgoing data). mu must be held.
func (s *session) hasNextCtrlLocked() bool {
	if len(s.pending) == 0 {
		return false
	}
	if s.pending[0].typ != frameClose || !s.closeWaitPeer || s.sentOffset >= s.sendOffset {
		return true
	}
	for i := 1; i < len(s.pending); i++ {
		if s.pending[i].typ != frameClose {
			return true
		}
	}
	return false
}

// popNextCtrlLocked pops the next eligible control frame from s.pending. While
// closeWaitPeer is draining queued outgoing data ahead of frameClose,
// frameClose stays queued while other control frames (PING/PONG/ACK) are sent
// immediately. mu must be held.
func (s *session) popNextCtrlLocked() (frame, bool) {
	if len(s.pending) == 0 {
		return frame{}, false
	}
	deferClose := s.closeWaitPeer && s.sentOffset < s.sendOffset
	idx := -1
	for i := range s.pending {
		if deferClose && s.pending[i].typ == frameClose {
			continue
		}
		idx = i
		break
	}
	if idx < 0 {
		return frame{}, false
	}
	f := s.pending[idx]
	copy(s.pending[idx:], s.pending[idx+1:])
	s.pending[len(s.pending)-1] = frame{}
	s.pending = s.pending[:len(s.pending)-1]
	return f, true
}

// steadyRecvFramesOf returns the number of post-handshake frames received by
// readLoop so far.
func (s *session) steadyRecvFramesOf() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steadyRecvFrames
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
	s.openPending = false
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

// defaultCloseFlushTimeout is used by closeGracefulWait when the caller passes
// a non-positive timeout.
const defaultCloseFlushTimeout = 250 * time.Millisecond

// closePeerAckTimeout bounds how long writeLoop waits after writing frameClose
// for the peer to process it and close its transport when closeWaitPeer is set.
const closePeerAckTimeout = 250 * time.Millisecond

func (s *session) waitForPeerClose() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeWaitPeer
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

// closeGracefulWait queues a CLOSE frame if connected and waits up to timeout
// for the writer to deliver it and the peer to close its transport (ending the
// session). If the session is not connected it terminates immediately without
// waiting. If closeSent is already set it still waits for the in-flight flush
// instead of terminating early. On timeout, it forces termination so callers
// can tear down the transport promptly.
func (s *session) closeGracefulWait(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultCloseFlushTimeout
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if !s.connected {
		s.mu.Unlock()
		s.terminate(net.ErrClosed)
		return
	}
	s.closeWaitPeer = true
	if !s.closeSent {
		s.closeSent = true
		s.queueLocked(frame{typ: frameClose})
	}
	s.mu.Unlock()

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
		s.terminate(net.ErrClosed)
	}
}

// detachLocked transitions a connected session to detached while mu is held
// and returns the old transport and whether a graceful close was pending.
func (s *session) detachLocked() (tr net.Conn, closing bool) {
	closing = s.closeSent
	s.connected = false
	s.openPending = false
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
	s.detachWithReason(gen, nil)
}

func (s *session) detachWithReason(gen uint64, reason error) {
	s.mu.Lock()
	if s.gen != gen || s.closed || !s.connected {
		s.mu.Unlock()
		return
	}
	if reason != nil && s.lastDropErr == nil {
		s.lastDropErr = reason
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

// trimLocked drops outgoing bytes that the peer has confirmed receiving into
// its recvOffset (via frameAck or REATTACH/OK), never trimming past
// peerAckedOffset or sentOffset. While detached or awaiting initial frameOK,
// trimming is frozen (the buffer grows to DisconnectBuf and the write gate then
// blocks). Because peerAckedOffset <= peer.recvOffset always holds, s.out.start
// <= peer.recvOffset is a hard protocol invariant. mu must be held.
func (s *session) trimLocked() {
	if !s.connected || s.openPending {
		return
	}
	floor := s.peerAckedOffset
	if floor > s.sentOffset {
		floor = s.sentOffset
	}
	s.out.trim(floor)
}

// reattachWithEpoch validates the client's 1-RTT HMAC and monotonic epoch,
// then installs tr as the new transport generation if peerRecv is within the
// retained replay window. On any failure it leaves the live transport and
// lastReattachEpoch untouched and returns a non-zero rejection code.
func (s *session) reattachWithEpoch(tr net.Conn, peerRecv, epoch uint64, mac []byte) (gen, serverRecv uint64, rejectCode byte) {
	want := reattachMAC(s.secret, s.sid[:], epoch, peerRecv)
	if !hmac.Equal(mac, want) {
		return 0, 0, codeAuthFail
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, 0, codeClosed
	}
	if epoch <= s.lastReattachEpoch {
		s.mu.Unlock()
		return 0, 0, codeAuthFail
	}
	if peerRecv < s.out.start || peerRecv > s.sendOffset {
		s.mu.Unlock()
		return 0, 0, codeUnrecov
	}
	s.lastReattachEpoch = epoch
	old := s.tr
	s.gen++
	gen = s.gen
	s.tr = tr
	var routeChanged bool
	if r := connRouteKind(tr); r != "" && r != s.route {
		s.route = r
		routeChanged = true
	}
	s.connected = true
	s.detachPendingGen = 0
	s.lastDropErr = nil
	if peerRecv > s.peerAckedOffset {
		s.peerAckedOffset = peerRecv
	}
	s.sentOffset = peerRecv
	s.wireOffset = peerRecv
	s.trimLocked()
	now := s.clockNow()
	s.lastRecv = now
	s.lastData = now
	s.pingSent = nil
	s.detachedAt = time.Time{}
	s.rotateWriteProbeLocked()
	serverRecv = s.recvOffset
	if serverRecv > s.lastAckedRecv {
		s.lastAckedRecv = serverRecv
	}
	s.pruneAckLocked(s.lastAckedRecv)
	s.broadcastLocked()
	s.broadcastRecvLocked()
	s.mu.Unlock()
	if old != nil {
		go old.Close()
	}
	if routeChanged {
		go s.notifyRouteChange()
	}
	s.notifyConn()
	return gen, serverRecv, 0
}

// setReattach installs a freshly authenticated transport generation, resets the
// send position to replayStart, trims acknowledged bytes, and returns the
// installed generation plus whether replayStart is recoverable from the
// retained window.
func (s *session) setReattach(tr net.Conn, replayStart uint64) (uint64, bool) {
	return s.setReattachHook(tr, replayStart, 0, 0, nil)
}

// setReattachHook is setReattach with the reported receive offset (sentRecv),
// peer's advertised MaxBackup, and an optional beforeNotify callback invoked
// after s.mu is released (only when reattach succeeded) and strictly before
// notifyConn() fires OnTransport(true), allowing callers to commit/park the
// new route atomically ahead of link-up notification.
func (s *session) setReattachHook(tr net.Conn, replayStart, sentRecv, peerMaxBackup uint64, beforeNotify func()) (uint64, bool) {
	s.mu.Lock()
	if s.closed || replayStart < s.out.start || replayStart > s.sendOffset {
		s.mu.Unlock()
		return 0, false
	}
	old := s.tr
	s.gen++
	gen := s.gen
	s.tr = tr
	var routeChanged bool
	if r := connRouteKind(tr); r != "" && r != s.route {
		s.route = r
		routeChanged = true
	}
	s.connected = true
	s.detachPendingGen = 0
	s.lastDropErr = nil
	if peerMaxBackup > 0 {
		s.peerMaxBackup = peerMaxBackup
	}
	if replayStart > s.peerAckedOffset {
		s.peerAckedOffset = replayStart
	}
	s.sentOffset = replayStart
	s.wireOffset = replayStart
	s.trimLocked()
	if sentRecv > s.lastAckedRecv {
		s.lastAckedRecv = sentRecv
	}
	s.pruneAckLocked(s.lastAckedRecv)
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
	if routeChanged {
		go s.notifyRouteChange()
	}
	if beforeNotify != nil {
		beforeNotify()
	}
	s.notifyConn()
	return gen, true
}

// setOpen installs the first transport generation for a new session (already
// confirmed, e.g. server side).
func (s *session) setOpen(tr net.Conn) uint64 {
	return s.installOpen(tr, false)
}

// setOpenPending installs the first transport generation optimistically after
// writing frameOpen and before frameOK has arrived (client 0-RTT pipeline).
// While openPending is true, out is not trimmed below offset 0 so an
// unconfirmed transport drop can rotate the SID and replay all pipelined bytes.
func (s *session) setOpenPending(tr net.Conn) uint64 {
	return s.installOpen(tr, true)
}

func (s *session) installOpen(tr net.Conn, pending bool) uint64 {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	s.tr = tr
	if r := connRouteKind(tr); r != "" {
		s.route = r
	}
	s.connected = true
	s.openPending = pending
	s.lastDropErr = nil
	s.sentOffset = 0
	s.wireOffset = 0
	now := s.clockNow()
	s.lastRecv = now
	s.lastData = now
	s.pingSent = nil
	s.rotateWriteProbeLocked()
	s.broadcastLocked()
	s.broadcastRecvLocked()
	s.mu.Unlock()
	s.notifyConn()
	return gen
}

// confirmOpen completes an optimistic 0-RTT OPEN once frameOK arrives on gen,
// recording the peer's MaxBackup, releasing send-buffer trimming, and waking
// any waiters (e.g. SwapTransport).
func (s *session) confirmOpen(gen uint64, peerMaxBackup uint64) bool {
	s.mu.Lock()
	if s.closed || !s.connected || s.gen != gen || !s.openPending {
		s.mu.Unlock()
		return false
	}
	if peerMaxBackup > 0 {
		s.peerMaxBackup = peerMaxBackup
	}
	s.openPending = false
	s.trimLocked()
	now := s.clockNow()
	s.lastRecv = now
	s.recvSeq++
	s.awaitingPeer = false
	s.awaitingSince = time.Time{}
	s.broadcastLocked()
	s.broadcastRecvLocked()
	s.mu.Unlock()
	return true
}

// clampRTT ensures a completed round-trip measurement is strictly positive even
// when a coarse monotonic clock (e.g. Windows loopback / net.Pipe) reports 0s.
func clampRTT(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}

// setRTT records an end-to-end RTT sample measured on the current transport
// (e.g. OPEN → OK or REATTACH → OK), fans it out to any SampleRTT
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

// connectedAndGen reports whether the session is connected, whether its initial
// OPEN is still awaiting frameOK, and its current generation.
func (s *session) connectedAndGen() (bool, bool, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected, s.openPending, s.gen
}

// heartbeatState reports whether the session is connected, whether its initial
// OPEN is still awaiting frameOK, whether it is currently frozen for a live
// swap, and its current generation.
func (s *session) heartbeatState() (connected, openPending, frozen bool, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected, s.openPending, s.frozen, s.gen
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
// sequence counter at probe start, whether the initial 0-RTT OPEN is still
// awaiting frameOK, and whether a probe may be armed on it. It returns ok=false
// when the session is not connected (already detached or closed), in which case
// the reconnect loop already owns recovery.
func (s *session) armProbe() (gen, recvSeq uint64, openPending, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected {
		return 0, 0, false, false
	}
	return s.gen, s.recvSeq, s.openPending, true
}

// receivedSince reports whether any frame has been received since (t, seq). A
// probe whose PING was answered (any frame, not just the PONG) observes true.
func (s *session) receivedSince(t time.Time, seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvSeq > seq || s.lastRecv.After(t)
}

type probeOutcome int

const (
	probePending probeOutcome = iota
	probeAlive
	probeEnded
)

// probeStatus checks whether a probe started at (since, sinceSeq) on generation
// gen is still pending, resolved alive (any frame received on gen since), or
// ended (session closed, detached, or generation superseded). When pending it
// returns the current recvWake channel to select on.
func (s *session) probeStatus(gen uint64, since time.Time, sinceSeq uint64) (probeOutcome, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected || s.gen != gen {
		return probeEnded, nil
	}
	if s.recvSeq > sinceSeq || s.lastRecv.After(since) {
		return probeAlive, nil
	}
	return probePending, s.recvWake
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
	if s.lastDropErr == nil {
		s.lastDropErr = errors.New("probe timeout")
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

// effectiveHedgeDelay returns the delay before ProbeNow starts a speculative
// parallel dial, adapted upward to at least 1.5× measured RTT so a healthy
// high-RTT link's PONG returns before hedging triggers, and capped at
// probeTimeout/2 so hedging still has enough time to complete before
// probeTimeout severs the link. Returns 0 when hedging is disabled
// (HedgeDelay <= 0 or base HedgeDelay >= probeTimeout).
func (s *session) effectiveHedgeDelay(probeTimeout time.Duration) time.Duration {
	d := s.cfg.HedgeDelay
	if d <= 0 || d >= probeTimeout {
		return 0
	}
	s.mu.Lock()
	rtt, haveRTT := s.rtt, s.haveRTT
	s.mu.Unlock()
	if haveRTT && rtt > 0 {
		if maxDelay := probeTimeout / 2; maxDelay > d {
			if rttBound := rtt + rtt/2; rttBound > d {
				if rttBound > maxDelay {
					d = maxDelay
				} else {
					d = rttBound
				}
			}
		}
	}
	return d
}

// shouldHedge reports whether generation gen is still connected, unresolved
// since (since, sinceSeq), and neither frozen nor backpressured — i.e. eligible
// to launch a speculative hedged dial.
func (s *session) shouldHedge(gen uint64, since time.Time, sinceSeq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected || s.openPending || s.gen != gen || s.recvSeq > sinceSeq || s.lastRecv.After(since) || s.frozen || s.backpressuredLocked() {
		return false
	}
	return true
}

type hedgeAction int

const (
	hedgeClosed   hedgeAction = iota // session closed: discard hedged conn
	hedgeResolved                    // gen recovered or newer gen connected: discard hedged conn
	hedgeDetached                    // session detached: hand off hedged conn to Run
	hedgeSwap                        // gen still connected and unresolved: live SwapTransport
)

// hedgeState classifies what a completed hedged dial for generation gen should
// do with its freshly dialed transport.
func (s *session) hedgeState(gen uint64, since time.Time, sinceSeq uint64) hedgeAction {
	act, _ := s.hedgeStateWait(gen, since, sinceSeq)
	return act
}

// hedgeStateWait classifies the current hedge action for generation gen and
// returns the current recvWake channel to wait on when the action is still
// pending (hedgeSwap or hedgeDetached).
func (s *session) hedgeStateWait(gen uint64, since time.Time, sinceSeq uint64) (hedgeAction, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return hedgeClosed, nil
	}
	if !s.connected {
		return hedgeDetached, s.recvWake
	}
	if s.gen != gen || s.recvSeq > sinceSeq || s.lastRecv.After(since) {
		return hedgeResolved, nil
	}
	return hedgeSwap, s.recvWake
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
	if !s.connected || s.closed || s.gen != gen || s.openPending {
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
