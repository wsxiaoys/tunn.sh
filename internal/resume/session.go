package resume

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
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
	// ReapInterval is how often a Manager scans for expired detached sessions.
	ReapInterval time.Duration
	// Backoff is the client's reconnect schedule; the last entry repeats.
	Backoff []time.Duration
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

	mu   sync.Mutex
	wake chan struct{}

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
	detachedAt time.Time

	// lastPingSent is when the most recent PING frame was written; a PONG
	// completing it yields an RTT sample (used by the caller's background path
	// upgrade). rtt/haveRTT hold the latest sample and rttCh fans each new
	// sample out to SampleRTT waiters.
	lastPingSent time.Time
	rtt          time.Duration
	haveRTT      bool
	rttCh        chan time.Duration

	// frozen implements the live-swap freeze: while frozen the read loop parks
	// at a frame boundary (holding the frame it read) so a handoff can read a
	// stable receive offset.
	frozen bool

	owner string

	readDeadline  time.Time
	writeDeadline time.Time

	wmu  sync.Mutex
	done chan struct{}

	onClose func(*session)
}

func newSession(id SID, secret []byte, cfg Config, r role) *session {
	if r == roleClient {
		cfg = cfg.merge(ClientDefaults())
	} else {
		cfg = cfg.merge(ServerDefaults())
	}
	return &session{
		sid:    id,
		secret: secret,
		cfg:    cfg,
		wake:   make(chan struct{}),
		done:   make(chan struct{}),
		rttCh:  make(chan time.Duration, 1),
	}
}

// broadcastLocked wakes every waiter. mu must be held.
func (s *session) broadcastLocked() {
	close(s.wake)
	s.wake = make(chan struct{})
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
	tr := s.tr
	s.tr = nil
	s.broadcastLocked()
	s.mu.Unlock()

	close(s.done)
	if tr != nil {
		tr.Close()
	}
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
	closing := s.closeSent
	s.connected = false
	s.detachedAt = time.Now()
	tr := s.tr
	s.tr = nil
	s.broadcastLocked()
	s.mu.Unlock()
	if tr != nil {
		tr.Close()
	}
	if closing {
		s.terminate(net.ErrClosed)
	}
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

// sendFrame writes one frame to tr under the write mutex, refusing to write to
// a transport that has been superseded by a newer generation.
func (s *session) sendFrame(tr net.Conn, gen uint64, typ byte, payload []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	stale := s.gen != gen || (typ != frameClose && s.closed)
	s.mu.Unlock()
	if stale {
		return errStaleGen
	}
	return writeFrame(tr, typ, payload)
}

// readLoop consumes frames from one transport until it fails or the session
// ends, then detaches. br is shared with the handshake so buffered bytes are not
// lost. While the session is frozen for a live transport swap it parks at a
// frame boundary, holding the frame it has read unprocessed so the receive
// offset the swap reports is exactly the offset the read loop will resume from.
func (s *session) readLoop(tr net.Conn, br *bufio.Reader, gen uint64) {
	defer s.detach(gen)
	for {
		typ, payload, err := readFrame(br)
		if err != nil {
			return
		}
		s.mu.Lock()
		// Park at a frame boundary while a live swap holds the receive offset
		// stable; park on incoming backpressure while a frameData payload would
		// push the incoming queue past its cap. Either way, if the generation
		// was superseded while parked the held frame is dropped (the peer
		// replays it on the new transport) and the loop returns.
		if !s.parkLocked(gen, typ == frameData) {
			s.mu.Unlock()
			return
		}
		s.lastRecv = time.Now()
		switch typ {
		case frameData:
			s.inc.push(payload)
			s.recvOffset += uint64(len(payload))
			s.broadcastLocked()
			s.mu.Unlock()
		case framePing:
			s.queueLocked(frame{typ: framePong})
			s.mu.Unlock()
		case framePong:
			s.notePongLocked()
			s.mu.Unlock()
		case frameClose:
			s.mu.Unlock()
			s.terminate(io.EOF)
			return
		default:
			s.mu.Unlock()
		}
	}
}

// parkLocked blocks the read loop while it must hold at a frame boundary
// (frozen, for a live transport swap that reads a stable receive offset) or
// while the incoming queue is at its cap and the frame about to be accepted is
// frameData (receive backpressure). It returns false when the session ended or
// the generation was superseded while parked, in which case the caller must
// drop the frame it is holding and return. mu must be held and is held on
// return. On the backpressure path it refreshes lastRecv on each wake so a
// drain that unparks the loop is not mistaken for silence by the watchdog.
func (s *session) parkLocked(gen uint64, backpressure bool) bool {
	waiting := func() bool {
		if s.closed || s.gen != gen {
			return false
		}
		if s.frozen {
			return true
		}
		return backpressure && s.cfg.MaxInbuf > 0 && s.inc.len() >= s.cfg.MaxInbuf
	}
	for waiting() {
		if backpressure {
			s.lastRecv = time.Now()
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-s.done:
		}
		s.mu.Lock()
	}
	return !s.closed && s.gen == gen
}

// backpressured reports whether the incoming queue is at its cap, i.e. the read
// loop is parked (or about to park) waiting for the local consumer to catch up.
// While parked, no frame is read, so a peer's silence watchdog must not treat
// the stall as a dead transport: the transport is alive, we are deliberately
// not draining it.
func (s *session) backpressured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.MaxInbuf <= 0 || s.closed || !s.connected {
		return false
	}
	return s.inc.len() >= s.cfg.MaxInbuf
}

// freeze stops the read loop from consuming further incoming frames, so the
// receive offset a live reattach reports is stable and matches the offset the
// read loop resumes from: the peer replays from it with no gap and no
// duplication. It returns false when the generation is already superseded or the
// session ended. The write loop keeps running: the outgoing offset is reconciled
// by the reattach's peer receive offset, so only the incoming direction freezes.
func (s *session) freeze(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.gen != gen || !s.connected {
		return false
	}
	s.frozen = true
	s.lastRecv = time.Now() // keep the watchdog from severing the frozen transport
	s.broadcastLocked()
	return true
}

// unfreeze resumes a frozen read loop (a no-op when it is not frozen). It is
// called on both the success and failure exits of a live swap.
func (s *session) unfreeze() {
	s.mu.Lock()
	s.frozen = false
	s.broadcastLocked()
	s.mu.Unlock()
}

// notePongLocked records the round-trip of the outstanding PING (mu must be
// held) and fans the sample out to any SampleRTT waiter.
func (s *session) notePongLocked() {
	if s.lastPingSent.IsZero() {
		return
	}
	d := time.Since(s.lastPingSent)
	s.lastPingSent = time.Time{}
	s.rtt = d
	s.haveRTT = true
	select {
	case s.rttCh <- d:
	default:
	}
}

// writeLoop drains queued control frames and the outgoing replay buffer to one
// transport until it fails or the session ends.
func (s *session) writeLoop(tr net.Conn, gen uint64) {
	for {
		s.mu.Lock()
		for s.gen == gen && !s.closed && s.connected && len(s.pending) == 0 && s.sentOffset >= s.sendOffset {
			wake := s.wake
			s.mu.Unlock()
			<-wake
			s.mu.Lock()
		}
		if s.gen != gen || s.closed || !s.connected {
			s.mu.Unlock()
			return
		}
		// Prefer control frames so a PONG is not stuck behind bulk data.
		if len(s.pending) > 0 {
			f := s.pending[0]
			s.pending = s.pending[1:]
			if f.typ == framePing {
				s.lastPingSent = time.Now()
			}
			s.mu.Unlock()
			err := s.sendFrame(tr, gen, f.typ, f.payload)
			if f.typ == frameClose {
				// CLOSE was delivered (or was undeliverable); either way the
				// session is over.
				s.terminate(net.ErrClosed)
				return
			}
			if err != nil {
				s.detach(gen)
				return
			}
			continue
		}
		avail := s.out.at(s.sentOffset)
		n := len(avail)
		if n > maxDataChunk {
			n = maxDataChunk
		}
		chunk := make([]byte, n)
		copy(chunk, avail[:n])
		s.mu.Unlock()

		if err := s.sendFrame(tr, gen, frameData, chunk); err != nil {
			s.detach(gen)
			return
		}

		s.mu.Lock()
		if s.gen != gen {
			// A live swap superseded this transport while the chunk was in
			// flight; the new generation owns sentOffset now, so do not advance
			// it (doing so would skip bytes the peer still needs replayed).
			s.mu.Unlock()
			return
		}
		s.sentOffset += uint64(n)
		s.trimLocked()
		s.broadcastLocked()
		s.mu.Unlock()
	}
}

// serve runs both loops for one transport generation and returns when the
// transport detaches (or the session ends). br is the handshake's buffered
// reader, reused so no bytes are lost.
func (s *session) serve(tr net.Conn, br *bufio.Reader, gen uint64) {
	done := make(chan struct{}, 2)
	go func() { s.readLoop(tr, br, gen); done <- struct{}{} }()
	go func() { s.writeLoop(tr, gen); done <- struct{}{} }()
	<-done
	tr.Close() // unblock the sibling loop
	<-done
}

// write appends local bytes to the outgoing buffer, blocking while the buffer
// is at its backpressure cap (DisconnectBuf) so bytes are never dropped.
func (s *session) write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for len(p) > 0 {
		// The buffer (retained replay window + not-yet-sent bytes) is bounded by
		// DisconnectBuf in both states; when it is reached, writes block rather
		// than drop bytes. MaxBackup only governs how much sent history the
		// replay window retains, so it is always the smaller of the two.
		lim := s.cfg.DisconnectBuf
		if lim <= 0 {
			lim = 1
		}
		for {
			if s.closed {
				if total > 0 {
					return total, nil
				}
				return 0, net.ErrClosed
			}
			if s.out.size() < lim {
				break
			}
			wake := s.wake
			wd := s.writeDeadline
			s.mu.Unlock()
			if !wd.IsZero() {
				if d := time.Until(wd); d <= 0 {
					s.mu.Lock()
					return total, os.ErrDeadlineExceeded
				} else if err := s.sleepUntil(wake, d); err {
					s.mu.Lock()
					return total, os.ErrDeadlineExceeded
				}
				s.mu.Lock()
				continue
			}
			<-wake
			s.mu.Lock()
		}
		room := lim - s.out.size()
		if room <= 0 {
			room = 1
		}
		n := len(p)
		if n > room {
			n = room
		}
		if n > maxDataChunk {
			n = maxDataChunk
		}
		s.out.append(p[:n])
		s.sendOffset += uint64(n)
		total += n
		p = p[n:]
		s.broadcastLocked()
	}
	return total, nil
}

// sleepUntil waits on wake or for d to elapse; it returns true if it timed out.
// It does not hold mu.
func (s *session) sleepUntil(wake <-chan struct{}, d time.Duration) (timedOut bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-wake:
		return false
	case <-t.C:
		return true
	}
}

// read returns bytes received from the peer, blocking until data, session
// close, or the read deadline.
func (s *session) read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.inc.len() > 0 {
			n := s.inc.read(p)
			// Wake a read loop parked on receive backpressure: the consumer
			// just made room (or, if the queue is still at its cap, the loop
			// re-evaluates and parks again).
			s.broadcastLocked()
			return n, nil
		}
		if s.closed {
			return 0, s.closeErr
		}
		if !s.readDeadline.IsZero() && !time.Now().Before(s.readDeadline) {
			return 0, os.ErrDeadlineExceeded
		}
		wake := s.wake
		rd := s.readDeadline
		s.mu.Unlock()
		if !rd.IsZero() {
			_ = s.sleepUntil(wake, time.Until(rd))
		} else {
			<-wake
		}
		s.mu.Lock()
	}
}

// setReattach installs a freshly authenticated transport generation, resets the
// send position to replayStart, trims the retained replay window back to
// MaxBackup (revive), and returns the installed generation plus whether
// replayStart is recoverable from the retained window.
func (s *session) setReattach(tr net.Conn, replayStart uint64) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || replayStart < s.out.start || replayStart > s.sendOffset {
		return 0, false
	}
	old := s.tr
	s.gen++
	gen := s.gen
	s.tr = tr
	s.connected = true
	s.sentOffset = replayStart
	s.trimLocked()
	s.lastRecv = time.Now()
	s.detachedAt = time.Time{}
	s.broadcastLocked()
	if old != nil {
		go old.Close()
	}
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
	s.lastRecv = time.Now()
	s.broadcastLocked()
	s.mu.Unlock()
	return gen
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

// armProbe reports the current transport generation and whether a probe may be
// armed on it. It returns false when the session is not connected (already
// detached or closed), in which case the reconnect loop already owns recovery.
func (s *session) armProbe() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected {
		return 0, false
	}
	return s.gen, true
}

// receivedSince reports whether any frame has been received since t. A probe
// whose PING was answered (any frame, not just the PONG) observes true.
func (s *session) receivedSince(t time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRecv.After(t)
}

// severTransport severs the transport of generation gen, detaching the session
// so the reconnect loop replaces it. It is a no-op once the generation has been
// superseded or the session has ended.
func (s *session) severTransport(gen uint64) {
	s.detach(gen)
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

// ownerOf returns the owner tag.
func (s *session) ownerOf() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner
}

// addr is a minimal net.Addr for a VirtualConn.
type addr struct{ network, address string }

func (a addr) Network() string { return a.network }
func (a addr) String() string  { return a.address }

// VirtualConn is the net.Conn view of a session: the stable local handle to the
// logical byte stream whose transport may come and go.
type VirtualConn struct {
	s *session
}

func newVirtualConn(s *session) *VirtualConn { return &VirtualConn{s: s} }

// SID returns the session id, for logging and owner tagging.
func (v *VirtualConn) SID() SID { return v.s.sid }

// Read implements net.Conn.
func (v *VirtualConn) Read(p []byte) (int, error) { return v.s.read(p) }

// Write implements net.Conn.
func (v *VirtualConn) Write(p []byte) (int, error) { return v.s.write(p) }

// Close implements net.Conn: it sends a CLOSE frame and terminates the session.
func (v *VirtualConn) Close() error {
	v.s.closeGraceful()
	return nil
}

// LocalAddr implements net.Conn.
func (v *VirtualConn) LocalAddr() net.Addr {
	return addr{"resume", v.s.sid.String()}
}

// RemoteAddr implements net.Conn.
func (v *VirtualConn) RemoteAddr() net.Addr {
	return addr{"resume-peer", v.s.sid.String()}
}

// SetDeadline implements net.Conn.
func (v *VirtualConn) SetDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.readDeadline = t
	v.s.writeDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

// SetReadDeadline implements net.Conn.
func (v *VirtualConn) SetReadDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.readDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

// SetWriteDeadline implements net.Conn.
func (v *VirtualConn) SetWriteDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.writeDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

var _ net.Conn = (*VirtualConn)(nil)
