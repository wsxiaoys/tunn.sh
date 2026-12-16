package exit

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	maxUDPDNSCacheEntries = 256
	udpDNSResolveTimeout  = 5 * time.Second
)

type udpDNSCacheEntry struct {
	ip        netip.Addr
	expiresAt time.Time
}

type udpNATSession struct {
	id          uint16
	pc          net.PacketConn
	reassembler *udpReassembler
	lastActive  atomic.Int64 // unix nanos from manager's now()
	packetID    atomic.Uint32
	closeOnce   sync.Once
	onClose     func()
}

func (u *udpNATSession) touch(t time.Time) {
	u.lastActive.Store(t.UnixNano())
}

func (u *udpNATSession) nextPacketID() uint16 {
	return uint16(u.packetID.Add(1) - 1)
}

func (u *udpNATSession) close() {
	u.closeOnce.Do(func() {
		_ = u.pc.Close()
		if u.onClose != nil {
			u.onClose()
		}
	})
}

// udpNATManager manages per-connection lazy Full-Cone NAT UDP sockets,
// per-session reassemblers, 30s public-IP DNS cache, and idle/close/revocation
// reclamation for one authenticated exit QUIC connection.
type udpNATManager struct {
	srv         *Server
	conn        *quic.Conn
	sender      *datagramSender
	maxSessions int
	idleTimeout time.Duration
	dnsCacheTTL time.Duration
	now         func() time.Time

	mu           sync.Mutex
	closed       bool
	sessions     map[uint16]*udpNATSession
	pendingReasm map[uint16]*udpReassembler

	dnsMu    sync.Mutex
	dnsCache map[string]udpDNSCacheEntry

	wg sync.WaitGroup
}

func newUDPNATManager(srv *Server, conn *quic.Conn, opts ServeOptions) *udpNATManager {
	initialMax := opts.MaxDatagramSize
	if initialMax <= 0 {
		initialMax = InitialMaxDatagramSize(opts.PathKind)
	}
	nowFn := srv.nowFunc()
	return &udpNATManager{
		srv:          srv,
		conn:         conn,
		sender:       newDatagramSender(conn, initialMax),
		maxSessions:  srv.maxUDPSessions(),
		idleTimeout:  srv.udpIdleTimeout(),
		dnsCacheTTL:  srv.udpDNSCacheTTL(),
		now:          nowFn,
		sessions:     make(map[uint16]*udpNATSession),
		pendingReasm: make(map[uint16]*udpReassembler),
		dnsCache:     make(map[string]udpDNSCacheEntry),
	}
}

// run reads QUIC Datagrams from conn until ctx is canceled or conn closes,
// then reclaims all UDP NAT sockets before returning.
func (m *udpNATManager) run(ctx context.Context) {
	defer m.CloseAll()

	reapCtx, cancelReap := context.WithCancel(ctx)
	defer cancelReap()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.reapLoop(reapCtx)
	}()

	for {
		raw, err := m.conn.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		m.handleDatagram(ctx, raw)
	}
}

func (m *udpNATManager) handleDatagram(ctx context.Context, raw []byte) {
	frame, err := DecodeUDPFrame(raw)
	if err != nil {
		return
	}

	var (
		target  TargetAddr
		payload []byte
	)
	if frame.FragTotal == 1 && frame.FragID == 0 {
		// Fast path: bypass reassembler completely.
		target = frame.Target
		payload = frame.Payload
	} else {
		var ok bool
		target, payload, ok = m.pushFragment(frame)
		if !ok {
			return
		}
	}

	// Strictly validate target with card 1's public-only egress guard BEFORE
	// lazily allocating a UDP NAT socket.
	dstIP, err := m.resolveUDPTarget(ctx, target)
	if err != nil {
		return
	}

	sess, ok := m.getOrCreateSession(ctx, frame.SessionID)
	if !ok {
		return
	}
	sess.touch(m.now())

	dst := &net.UDPAddr{IP: dstIP.AsSlice(), Port: int(target.Port)}
	_, _ = sess.pc.WriteTo(payload, dst)
}

func (m *udpNATManager) pushFragment(frame UDPFrame) (TargetAddr, []byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return TargetAddr{}, nil, false
	}
	if sess := m.sessions[frame.SessionID]; sess != nil {
		return sess.reassembler.Push(frame)
	}
	if len(m.sessions) >= m.maxSessions {
		return TargetAddr{}, nil, false
	}
	r := m.pendingReasm[frame.SessionID]
	if r == nil {
		if len(m.pendingReasm) >= m.maxSessions {
			m.prunePendingLocked()
			if len(m.pendingReasm) >= m.maxSessions {
				return TargetAddr{}, nil, false
			}
		}
		r = newUDPReassembler(m.now)
		m.pendingReasm[frame.SessionID] = r
	}
	target, payload, ok := r.Push(frame)
	if ok && r.Len() == 0 {
		delete(m.pendingReasm, frame.SessionID)
	}
	return target, payload, ok
}

func (m *udpNATManager) getOrCreateSession(ctx context.Context, sessionID uint16) (*udpNATSession, bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false
	}
	if sess := m.sessions[sessionID]; sess != nil {
		m.mu.Unlock()
		return sess, true
	}
	if len(m.sessions) >= m.maxSessions {
		m.mu.Unlock()
		return nil, false
	}
	m.mu.Unlock()

	// Create the UDP socket outside m.mu.
	pc, err := m.srv.listenUDP()
	if err != nil {
		return nil, false
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = pc.Close()
		return nil, false
	}
	if existing := m.sessions[sessionID]; existing != nil {
		m.mu.Unlock()
		_ = pc.Close()
		return existing, true
	}
	if len(m.sessions) >= m.maxSessions {
		m.mu.Unlock()
		_ = pc.Close()
		return nil, false
	}

	reasm := m.pendingReasm[sessionID]
	delete(m.pendingReasm, sessionID)
	if reasm == nil {
		reasm = newUDPReassembler(m.now)
	}

	m.srv.activeUDPSessions.Add(1)
	sess := &udpNATSession{
		id:          sessionID,
		pc:          pc,
		reassembler: reasm,
		onClose: func() {
			m.srv.activeUDPSessions.Add(-1)
		},
	}
	sess.touch(m.now())
	m.sessions[sessionID] = sess
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		m.readLoop(ctx, sess)
	}()
	return sess, true
}

func (m *udpNATManager) readLoop(ctx context.Context, sess *udpNATSession) {
	defer func() {
		m.removeAndClose(sess)
	}()

	buf := make([]byte, maxReassembledPacketBytes+1)
	for {
		n, raddr, err := sess.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		sess.touch(m.now())

		ua, ok := raddr.(*net.UDPAddr)
		if !ok {
			continue
		}
		srcTarget, err := TargetAddrFromUDPAddr(ua)
		if err != nil {
			continue
		}
		if err := m.sender.Send(sess.id, sess.nextPacketID, srcTarget, buf[:n]); err != nil {
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// CloseSession immediately closes and removes the UDP NAT session for sessionID
// (invoked on Stream 0 CtrlCloseUDP).
func (m *udpNATManager) CloseSession(sessionID uint16) {
	m.mu.Lock()
	sess := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	delete(m.pendingReasm, sessionID)
	m.mu.Unlock()

	if sess != nil {
		sess.close()
	}
}

func (m *udpNATManager) removeAndClose(sess *udpNATSession) {
	m.mu.Lock()
	if m.sessions[sess.id] == sess {
		delete(m.sessions, sess.id)
	}
	m.mu.Unlock()
	sess.close()
}

// CloseAll closes every active UDP NAT session and waits for all read loops
// and the idle reaper to exit.
func (m *udpNATManager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	toClose := make([]*udpNATSession, 0, len(m.sessions))
	for id, s := range m.sessions {
		toClose = append(toClose, s)
		delete(m.sessions, id)
	}
	clear(m.pendingReasm)
	m.mu.Unlock()

	for _, s := range toClose {
		s.close()
	}
	m.wg.Wait()
}

func (m *udpNATManager) reapLoop(ctx context.Context) {
	interval := m.idleTimeout / 4
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reapIdle()
		}
	}
}

func (m *udpNATManager) reapIdle() {
	now := m.now()
	var expired []*udpNATSession

	m.mu.Lock()
	for id, s := range m.sessions {
		last := time.Unix(0, s.lastActive.Load())
		if now.Sub(last) >= m.idleTimeout {
			expired = append(expired, s)
			delete(m.sessions, id)
		} else {
			s.reassembler.Prune()
		}
	}
	m.prunePendingLocked()
	m.mu.Unlock()

	for _, s := range expired {
		s.close()
	}
}

func (m *udpNATManager) prunePendingLocked() {
	for id, r := range m.pendingReasm {
		r.Prune()
		if r.Len() == 0 {
			delete(m.pendingReasm, id)
		}
	}
}

func (m *udpNATManager) resolveUDPTarget(ctx context.Context, target TargetAddr) (netip.Addr, error) {
	if target.Port == 0 {
		return netip.Addr{}, ErrAddrNotAllowed
	}
	if target.ATYP != AtypDomain {
		ips, err := resolveAndFilter(ctx, target, m.srv.LookupIP)
		if err != nil {
			return netip.Addr{}, err
		}
		return preferIPv4(ips), nil
	}

	host := strings.TrimSpace(target.Domain)
	if host == "" {
		return netip.Addr{}, ErrAddrNotAllowed
	}
	// IP literals sent as ATYP=Domain bypass DNS cache and go straight through resolveAndFilter.
	unbracketed := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if _, err := netip.ParseAddr(unbracketed); err == nil {
		ips, err := resolveAndFilter(ctx, target, m.srv.LookupIP)
		if err != nil {
			return netip.Addr{}, err
		}
		return preferIPv4(ips), nil
	}

	cacheKey := strings.ToLower(host)
	now := m.now()
	m.dnsMu.Lock()
	if entry, ok := m.dnsCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		m.dnsMu.Unlock()
		return entry.ip, nil
	}
	m.dnsMu.Unlock()

	resolveTimeout := m.srv.dialTimeout()
	if resolveTimeout > udpDNSResolveTimeout {
		resolveTimeout = udpDNSResolveTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	ips, err := resolveAndFilter(rctx, target, m.srv.LookupIP)
	cancel()
	if err != nil {
		return netip.Addr{}, err
	}
	chosen := preferIPv4(ips)

	m.dnsMu.Lock()
	if len(m.dnsCache) >= maxUDPDNSCacheEntries {
		for k, v := range m.dnsCache {
			if !now.Before(v.expiresAt) {
				delete(m.dnsCache, k)
			}
		}
		if len(m.dnsCache) >= maxUDPDNSCacheEntries {
			for k := range m.dnsCache {
				delete(m.dnsCache, k)
				break
			}
		}
	}
	m.dnsCache[cacheKey] = udpDNSCacheEntry{
		ip:        chosen,
		expiresAt: now.Add(m.dnsCacheTTL),
	}
	m.dnsMu.Unlock()

	return chosen, nil
}

// preferIPv4 selects the first IPv4 address from ips, falling back to ips[0]
// (IPv6) when no IPv4 address is present.
func preferIPv4(ips []netip.Addr) netip.Addr {
	for _, ip := range ips {
		if ip.Is4() {
			return ip
		}
	}
	return ips[0]
}
