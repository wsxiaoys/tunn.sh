package resume

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

// Manager is the node-side session table. It accepts incoming resume transports
// (one per node stream that begins with the resume magic), opens or reattaches
// the logical session they name, and hands a stable VirtualConn to the node's
// consumer. A session survives the loss of its transport: the Manager keeps its
// replay buffers and a detached session is reaped only after Config.GraceTTL.
//
// A Manager is safe for concurrent use. Serve may be called from many
// goroutines; each call blocks for the life of that transport (returning when it
// detaches), while the session persists.
type Manager struct {
	cfg Config

	mu       sync.Mutex
	sessions map[SID]*session

	accept    chan *VirtualConn
	done      chan struct{}
	closeOnce sync.Once
	sem       chan struct{} // bounds concurrent REATTACH handshakes
}

// NewManager returns a Manager with the given config (ServerDefaults fills any
// unset field, so ServerDefaults() is the usual argument).
func NewManager(cfg Config) *Manager {
	cfg = cfg.merge(ServerDefaults())
	m := &Manager{
		cfg:      cfg,
		sessions: make(map[SID]*session),
		accept:   make(chan *VirtualConn),
		done:     make(chan struct{}),
		sem:      make(chan struct{}, cfg.MaxPendingHandshakes),
	}
	go m.reapLoop()
	return m
}

// Accept returns the next newly opened session as a net.Conn. It blocks until a
// client OPENs a session or the Manager is closed.
func (m *Manager) Accept() (*VirtualConn, error) {
	select {
	case v := <-m.accept:
		return v, nil
	case <-m.done:
		return nil, ErrClosed
	}
}

// Close ends the Manager: it stops accepting, terminates every session, and
// unblocks Accept.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		close(m.done)
		m.mu.Lock()
		victims := make([]*session, 0, len(m.sessions))
		for _, s := range m.sessions {
			victims = append(victims, s)
		}
		m.mu.Unlock()
		for _, s := range victims {
			s.terminate(ErrClosed)
		}
	})
	return nil
}

// AttachOwner tags a session with an owner key (a caller fingerprint), so a
// later CloseByOwner can revoke it.
func (m *Manager) AttachOwner(id SID, owner string) bool {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return false
	}
	s.setOwner(owner)
	return true
}

// CloseByOwner terminates every active or detached session tagged with owner,
// and reports how many it closed.
func (m *Manager) CloseByOwner(owner string) int {
	m.mu.Lock()
	var victims []*session
	for _, s := range m.sessions {
		if s.ownerOf() == owner {
			victims = append(victims, s)
		}
	}
	m.mu.Unlock()
	for _, s := range victims {
		s.closeGraceful()
	}
	return len(victims)
}

// CloseGracefulAll gracefully closes every active or detached session in the
// table (sending a CLOSE frame on connected sessions and terminating detached
// sessions immediately) and reports how many sessions were closed.
func (m *Manager) CloseGracefulAll() int {
	m.mu.Lock()
	victims := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		victims = append(victims, s)
	}
	m.mu.Unlock()
	for _, s := range victims {
		s.closeGraceful()
	}
	return len(victims)
}

// SessionCount reports the number of live (active + detached) sessions.
func (m *Manager) SessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// BusySessions reports the number of sessions whose transport is live and that
// carried a data frame within window, plus the most recent such frame time (the
// zero time when none). Control frames (PING/PONG) do not refresh the activity
// clock, and a detached session has no transport, so neither blocks a deferred
// node self-upgrade.
func (m *Manager) BusySessions(window time.Duration) (int, time.Time) {
	m.mu.Lock()
	live := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		live = append(live, s)
	}
	m.mu.Unlock()
	now := time.Now()
	n := 0
	var last time.Time
	for _, s := range live {
		if !s.isConnected() {
			continue
		}
		t := s.lastDataTime()
		if now.Sub(t) >= window {
			continue
		}
		n++
		if t.After(last) {
			last = t
		}
	}
	return n, last
}

// forget removes a terminated session from the table.
func (m *Manager) forget(s *session) {
	m.mu.Lock()
	if cur, ok := m.sessions[s.sid]; ok && cur == s {
		delete(m.sessions, s.sid)
	}
	m.mu.Unlock()
}

// effectiveReapInterval returns the ticker cadence for reapLoop. It respects
// m.cfg.ReapInterval while bounding it to a fraction of the effective pre-auth
// grace window so unowned detached sessions leave m.sessions within the
// pre-auth window even under ServerDefaults() (where ReapInterval is 1m).
func (m *Manager) effectiveReapInterval() time.Duration {
	interval := m.cfg.ReapInterval
	if pre := min(m.cfg.GraceTTL, m.cfg.PreAuthGraceTTL); pre > 0 {
		if cap := max(50*time.Millisecond, pre/4); cap < interval {
			interval = cap
		}
	}
	return interval
}

// reapLoop terminates detached sessions whose grace window has elapsed.
func (m *Manager) reapLoop() {
	t := time.NewTicker(m.effectiveReapInterval())
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
			now := time.Now()
			var expired []*session
			m.mu.Lock()
			for _, s := range m.sessions {
				s.mu.Lock()
				grace := m.cfg.GraceTTL
				if s.owner == "" {
					grace = min(m.cfg.GraceTTL, m.cfg.PreAuthGraceTTL)
				}
				bad := !s.closed && !s.connected && !s.detachedAt.IsZero() && now.Sub(s.detachedAt) > grace
				s.mu.Unlock()
				if bad {
					expired = append(expired, s)
				}
			}
			m.mu.Unlock()
			for _, s := range expired {
				s.terminate(ErrGraceExpired)
			}
		}
	}
}

// Serve handles one incoming transport. It reads the fixed prefix, optionally
// answers at most one leading PING RTT probe, dispatches to OPEN or REATTACH,
// and (on success) blocks until the transport detaches or the session ends. A
// rejected handshake is answered with a frameInvalid; the caller closes the
// transport.
func (m *Manager) Serve(tr net.Conn) error {
	if m.cfg.HandshakeTimeout > 0 {
		_ = tr.SetDeadline(time.Now().Add(m.cfg.HandshakeTimeout))
	}
	br := bufio.NewReader(tr)
	if err := readMagic(br); err != nil {
		m.reject(tr, codeBadFrame)
		return err
	}
	typ, payload, err := readFrame(br)
	if err != nil {
		tr.Close()
		return err
	}
	if typ == framePing {
		if len(payload) > maxPreHandshakePingPayload {
			m.reject(tr, codeBadFrame)
			return errBadFrame
		}
		if err := writeFrame(tr, framePong, payload); err != nil {
			tr.Close()
			return err
		}
		typ, payload, err = readFrame(br)
		if err != nil {
			tr.Close()
			return err
		}
	}
	switch typ {
	case frameOpen:
		return m.serveOpen(tr, br, payload)
	case frameReattach:
		return m.serveReattach(tr, br, payload)
	default:
		m.reject(tr, codeBadFrame)
		return errBadFrame
	}
}

// reject answers a handshake with a frameInvalid reason and closes the
// transport. It never touches a live session.
func (m *Manager) reject(tr net.Conn, code byte) {
	_ = writeFrame(tr, frameInvalid, []byte{code})
	tr.Close()
}

// pickDetachedEvictionVictimLocked selects a detached session to evict when
// m.sessions is at MaxSessions. It prefers unowned (pre-auth) detached sessions
// over owned detached sessions, and within the same tier chooses the oldest
// detached session (earliest detachedAt, tie-broken by SID). Active (connected)
// sessions are never selected. Caller must hold m.mu.
func (m *Manager) pickDetachedEvictionVictimLocked() *session {
	var (
		victim        *session
		victimUnowned bool
		victimAt      time.Time
	)
	for _, s := range m.sessions {
		s.mu.Lock()
		detached := !s.closed && !s.connected && !s.detachedAt.IsZero()
		unowned := s.owner == ""
		detachedAt := s.detachedAt
		s.mu.Unlock()
		if !detached {
			continue
		}
		if victim == nil ||
			(unowned && !victimUnowned) ||
			(unowned == victimUnowned && (detachedAt.Before(victimAt) ||
				(detachedAt.Equal(victimAt) && bytes.Compare(s.sid[:], victim.sid[:]) < 0))) {
			victim = s
			victimUnowned = unowned
			victimAt = detachedAt
		}
	}
	return victim
}

// serveOpen creates a new session. The client picks the sid and secret.
func (m *Manager) serveOpen(tr net.Conn, br *bufio.Reader, payload []byte) error {
	if len(payload) != openPayloadLen {
		m.reject(tr, codeBadFrame)
		return errBadFrame
	}
	var id SID
	copy(id[:], payload[:SidLen])
	secret := append([]byte(nil), payload[SidLen:SidLen+SecretLen]...)
	peerMaxBackup := uint64(binary.BigEndian.Uint32(payload[SidLen+SecretLen:]))

	m.mu.Lock()
	if _, ok := m.sessions[id]; ok {
		m.mu.Unlock()
		m.reject(tr, codeBadFrame)
		return errors.New("resume: session id already open")
	}
	var evicted *session
	if len(m.sessions) >= m.cfg.MaxSessions {
		evicted = m.pickDetachedEvictionVictimLocked()
		if evicted == nil {
			m.mu.Unlock()
			m.reject(tr, codeFull)
			return ErrSessionLimit
		}
		delete(m.sessions, evicted.sid)
	}
	sess := newSession(id, secret, m.cfg, roleServer)
	sess.peerMaxBackup = peerMaxBackup
	sess.onClose = m.forget
	m.sessions[id] = sess
	m.mu.Unlock()
	if evicted != nil {
		// Terminate outside m.mu to preserve lock order (m.mu -> s.mu;
		// s.terminate calls s.onClose = m.forget which acquires m.mu).
		evicted.terminate(ErrGraceExpired)
	}

	okPayload := encodeOKPayload(0, sess.cfg.MaxBackup)
	if err := writeFrame(tr, frameOK, okPayload[:]); err != nil {
		_ = tr.Close()
		sess.terminate(err)
		return err
	}
	_ = tr.SetDeadline(time.Time{})
	gen := sess.setOpen(tr)

	select {
	case m.accept <- newVirtualConn(sess):
	case <-m.done:
		sess.terminate(ErrClosed)
		return ErrClosed
	}
	sess.serve(tr, br, gen)
	return nil
}

// serveReattach resumes an existing session in 1 RTT after authenticating the
// client's HMAC and monotonic epoch. It never disturbs the live transport
// before those checks pass.
func (m *Manager) serveReattach(tr net.Conn, br *bufio.Reader, payload []byte) error {
	if len(payload) != reattachPayloadLen {
		m.reject(tr, codeBadFrame)
		return errBadFrame
	}
	var id SID
	copy(id[:], payload[:SidLen])
	epoch := binary.BigEndian.Uint64(payload[SidLen : SidLen+8])
	peerRecv := binary.BigEndian.Uint64(payload[SidLen+8 : SidLen+16])
	tag := payload[SidLen+16:]

	// Bound concurrent handshakes; a full table is a benign rejection.
	select {
	case m.sem <- struct{}{}:
	default:
		m.reject(tr, codeBusy)
		return ErrSessionLimit
	}
	semHeld := true
	releaseSem := func() {
		if semHeld {
			semHeld = false
			<-m.sem
		}
	}
	defer releaseSem()

	m.mu.Lock()
	sess := m.sessions[id]
	m.mu.Unlock()
	if sess == nil {
		m.reject(tr, codeUnknownSid)
		return ErrInvalidSession
	}

	// Authenticated and monotonic: supersede any live transport atomically.
	gen, serverRecv, rejectCode := sess.reattachWithEpoch(tr, peerRecv, epoch, tag)
	if rejectCode != 0 {
		m.reject(tr, rejectCode)
		return ErrInvalidSession
	}
	okPayload := encodeOKPayload(serverRecv, sess.cfg.MaxBackup)
	if err := writeFrame(tr, frameOK, okPayload[:]); err != nil {
		sess.detach(gen)
		return err
	}
	_ = tr.SetDeadline(time.Time{})
	releaseSem()
	sess.serve(tr, br, gen)
	return nil
}
