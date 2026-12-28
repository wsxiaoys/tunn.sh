package exit

import (
	"bytes"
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
	maxUDPDNSResolves     = 64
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

	dnsMu      sync.Mutex
	dnsCache   map[string]udpDNSCacheEntry
	resolveSem chan struct{}

	wg sync.WaitGroup
}

func newUDPNATManager(srv *Server, conn *quic.Conn, opts ServeOptions) *udpNATManager {
	nowFn := srv.nowFunc()
	initialMax := InitialMaxDatagramSize(opts.PathKind)
	sender := newDatagramSenderWithClock(conn, initialMax, nowFn)
	if opts.MaxDatagramSize > 0 {
		sender.SetMaxSize(opts.MaxDatagramSize)
	}
	return &udpNATManager{
		srv:          srv,
		conn:         conn,
		sender:       sender,
		maxSessions:  srv.maxUDPSessions(),
		idleTimeout:  srv.udpIdleTimeout(),
		dnsCacheTTL:  srv.udpDNSCacheTTL(),
		now:          nowFn,
		sessions:     make(map[uint16]*udpNATSession),
		pendingReasm: make(map[uint16]*udpReassembler),
		dnsCache:     make(map[string]udpDNSCacheEntry),
		resolveSem:   make(chan struct{}, maxUDPDNSResolves),
	}
}

// run reads QUIC Datagrams from conn until ctx is canceled or conn closes,
// then reclaims all UDP NAT sockets before returning.
func (m *udpNATManager) run(ctx context.Context) {
	defer m.CloseAll()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.reapLoop(runCtx)
	}()

	for {
		raw, err := m.conn.ReceiveDatagram(runCtx)
		if err != nil {
			return
		}
		m.handleDatagram(runCtx, raw)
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
	// lazily allocating a UDP NAT socket. IP literals and cached domains run
	// on the fast path with zero extra goroutine hop; uncached AtypDomain
	// lookups run off the ReceiveDatagram loop so slow DNS never stalls other
	// UDP sessions.
	dstIP, resolved, err := m.resolveUDPTargetFast(ctx, target)
	if err != nil {
		if m.srv.onUDPTargetRejected != nil {
			m.srv.onUDPTargetRejected(target, err)
		}
		return
	}
	if !resolved {
		m.resolveAndForwardAsync(ctx, frame.SessionID, target, payload)
		return
	}
	m.forwardToSession(ctx, frame.SessionID, dstIP, target.Port, payload)
}

func (m *udpNATManager) forwardToSession(ctx context.Context, sessionID uint16, dstIP netip.Addr, port uint16, payload []byte) {
	sess, ok := m.getOrCreateSession(ctx, sessionID)
	if !ok {
		return
	}
	sess.touch(m.now())

	dst := &net.UDPAddr{IP: dstIP.AsSlice(), Port: int(port)}
	_, _ = sess.pc.WriteTo(payload, dst)
}

func (m *udpNATManager) resolveAndForwardAsync(ctx context.Context, sessionID uint16, target TargetAddr, payload []byte) {
	select {
	case m.resolveSem <- struct{}{}:
	default:
		// Drop like UDP when async DNS resolver concurrency is saturated.
		return
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.resolveSem
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()

	payloadCopy := bytes.Clone(payload)
	go func() {
		defer m.wg.Done()
		defer func() { <-m.resolveSem }()

		dstIP, err := m.resolveAndCacheDomain(ctx, target)
		if err != nil {
			if m.srv.onUDPTargetRejected != nil {
				m.srv.onUDPTargetRejected(target, err)
			}
			return
		}
		m.forwardToSession(ctx, sessionID, dstIP, target.Port, payloadCopy)
	}()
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

// resolveUDPTargetFast resolves IPv4/IPv6 literals, IP-literal domains, and
// DNS-cached domains synchronously with zero goroutine overhead. When target is
// an uncached AtypDomain that requires a blocking DNS lookup, it returns
// (zero, false, nil) so the caller can dispatch it off the ReceiveDatagram loop.
func (m *udpNATManager) resolveUDPTargetFast(ctx context.Context, target TargetAddr) (netip.Addr, bool, error) {
	if target.Port == 0 {
		return netip.Addr{}, true, ErrAddrNotAllowed
	}
	if target.ATYP != AtypDomain {
		ips, err := resolveAndFilter(ctx, target, m.srv.LookupIP)
		if err != nil {
			return netip.Addr{}, true, err
		}
		return preferIPv4(ips), true, nil
	}

	host := strings.TrimSpace(target.Domain)
	if host == "" {
		return netip.Addr{}, true, ErrAddrNotAllowed
	}
	// IP literals sent as ATYP=Domain bypass DNS cache and go straight through resolveAndFilter.
	unbracketed := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if _, err := netip.ParseAddr(unbracketed); err == nil {
		ips, err := resolveAndFilter(ctx, target, m.srv.LookupIP)
		if err != nil {
			return netip.Addr{}, true, err
		}
		return preferIPv4(ips), true, nil
	}

	cacheKey := strings.ToLower(host)
	now := m.now()
	m.dnsMu.Lock()
	if entry, ok := m.dnsCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		m.dnsMu.Unlock()
		return entry.ip, true, nil
	}
	m.dnsMu.Unlock()

	return netip.Addr{}, false, nil
}

func (m *udpNATManager) resolveAndCacheDomain(ctx context.Context, target TargetAddr) (netip.Addr, error) {
	cacheKey := strings.ToLower(strings.TrimSpace(target.Domain))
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

	now = m.now()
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
