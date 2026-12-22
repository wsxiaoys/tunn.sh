package exit

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	udpBindRetryAttempts = 256
	udpBindRetryDeadline = 2 * time.Second
	maxSOCKS5UDPPacket   = 65535
	stunUDPPort          = 3478
)

var listenPacket = net.ListenPacket

// listenLoopbackTCPAndUDP binds a loopback TCP listener and a UDP socket on
// the exact same loopback host:port. When addr requests an ephemeral port (:0),
// it retries if the kernel-assigned TCP port happens to be occupied or
// blocked (e.g. Windows Hyper-V/WinNAT excluded port ranges) on UDP.
func listenLoopbackTCPAndUDP(addr string) (net.Listener, *net.UDPConn, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	attempts := 1
	var deadline time.Time
	if port == "0" {
		attempts = udpBindRetryAttempts
		deadline = time.Now().Add(udpBindRetryDeadline)
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 && !deadline.IsZero() && !time.Now().Before(deadline) {
			break
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, nil, err
		}
		pc, err := listenPacket("udp", ln.Addr().String())
		if err == nil {
			udpConn, ok := pc.(*net.UDPConn)
			if !ok {
				_ = pc.Close()
				_ = ln.Close()
				return nil, nil, errors.New("exit: udp listener is not *net.UDPConn")
			}
			return ln, udpConn, nil
		}
		_ = ln.Close()
		lastErr = err
	}
	return nil, nil, fmt.Errorf("exit: bind matching loopback udp socket for %s: %w", addr, lastErr)
}

// socks5UDPAssoc represents one active RFC 1928 SOCKS5 UDP ASSOCIATE session
// bound to a TCP control connection and a card-2 ExitUDPSession.
type socks5UDPAssoc struct {
	server     *MixedServer
	tcpConn    net.Conn
	udpSess    ExitUDPSession
	expectedIP netip.Addr // optional IP constraint when client passed 127.0.0.1:0 or [::1]:0

	mu         sync.Mutex
	clientAddr netip.AddrPort
	directPC   net.PacketConn
	closed     bool

	lastActive atomic.Int64 // unix nanos

	ctx       context.Context
	cancel    context.CancelFunc
	closedCh  chan struct{}
	recvDone  chan struct{}
	closeOnce sync.Once
}

func (a *socks5UDPAssoc) touch() {
	a.lastActive.Store(time.Now().UnixNano())
}

func (a *socks5UDPAssoc) idleDuration() time.Duration {
	last := a.lastActive.Load()
	if last == 0 {
		return 0
	}
	return time.Since(time.Unix(0, last))
}

func (a *socks5UDPAssoc) getClientAddr() netip.AddrPort {
	a.mu.Lock()
	ap := a.clientAddr
	a.mu.Unlock()
	return ap
}

func (a *socks5UDPAssoc) isClosed() bool {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	return closed
}

func (a *socks5UDPAssoc) close() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		directPC := a.directPC
		a.directPC = nil
		a.mu.Unlock()
		close(a.closedCh)
		a.cancel()
		a.server.unregisterUDPAssoc(a)
		if directPC != nil {
			_ = directPC.Close()
		}
		_ = a.udpSess.Close()
		_ = a.tcpConn.Close()
	})
}

func (a *socks5UDPAssoc) getOrOpenDirectPC(udpConn *net.UDPConn) net.PacketConn {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	if a.directPC != nil {
		pc := a.directPC
		a.mu.Unlock()
		return pc
	}
	a.mu.Unlock()

	var (
		pc  net.PacketConn
		err error
	)
	if a.server.cfg.ListenDirectUDP != nil {
		pc, err = a.server.cfg.ListenDirectUDP()
	} else {
		pc, err = net.ListenPacket("udp", "")
	}
	if err != nil {
		return nil
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = pc.Close()
		return nil
	}
	if a.directPC != nil {
		existing := a.directPC
		a.mu.Unlock()
		_ = pc.Close()
		return existing
	}
	if !a.server.tryAddWG() {
		a.mu.Unlock()
		_ = pc.Close()
		return nil
	}
	a.directPC = pc
	a.mu.Unlock()

	go func() {
		defer a.server.wg.Done()
		a.server.udpAssocDirectRecvLoop(a, pc, udpConn)
	}()
	return pc
}

func (a *socks5UDPAssoc) sendDirectIP(ip netip.Addr, port uint16, payload []byte, udpConn *net.UDPConn) {
	if !ip.IsValid() || ip.Zone() != "" {
		return
	}
	u := ip.Unmap()
	atyp := byte(AtypIPv6)
	if u.Is4() {
		atyp = AtypIPv4
	}
	if a.server.isSelfUDPTarget(TargetAddr{ATYP: atyp, IP: u, Port: port}) {
		return
	}
	pc := a.getOrOpenDirectPC(udpConn)
	if pc == nil {
		return
	}
	dst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(u, port))
	if _, err := pc.WriteTo(payload, dst); err == nil {
		a.touch()
	}
}

func (a *socks5UDPAssoc) sendDirect(target TargetAddr, payload []byte, udpConn *net.UDPConn) {
	switch target.ATYP {
	case AtypIPv4, AtypIPv6:
		a.sendDirectIP(target.IP, target.Port, payload, udpConn)
	case AtypDomain:
		host := stripBrackets(target.Domain)
		if host == "" {
			return
		}
		if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
			a.sendDirectIP(ip, target.Port, payload, udpConn)
			return
		}
		select {
		case a.server.directUDPResolveSem <- struct{}{}:
		default:
			return
		}
		cp := append([]byte(nil), payload...)
		if !a.server.tryAddWG() {
			<-a.server.directUDPResolveSem
			return
		}
		go func() {
			defer a.server.wg.Done()
			defer func() { <-a.server.directUDPResolveSem }()
			rctx, cancel := context.WithTimeout(a.ctx, 3*time.Second)
			addrs, err := a.server.resolveDirect(rctx, host)
			cancel()
			if err != nil || len(addrs) == 0 {
				return
			}
			var chosen netip.Addr
			for _, addr := range addrs {
				if !addr.IsValid() || addr.Zone() != "" {
					continue
				}
				u := addr.Unmap()
				if u.Is4() {
					chosen = u
					break
				}
				if !chosen.IsValid() {
					chosen = u
				}
			}
			if !chosen.IsValid() {
				return
			}
			a.sendDirectIP(chosen, target.Port, cp, udpConn)
		}()
	}
}

func (s *MixedServer) handleSOCKS5UDPAssociate(conn net.Conn, br *bufio.Reader, atyp byte, host string, port uint16) {
	// Validate the association request target:
	// - Reject *.tunn targets cleanly.
	// - Reject non-public literal targets (while allowing RFC 1928 wildcard
	//   0.0.0.0 / :: and client loopback 127.0.0.1 / ::1 addresses).
	var (
		pinnedAddr netip.AddrPort
		expectedIP netip.Addr
	)
	switch atyp {
	case AtypIPv4, AtypIPv6:
		ip, err := netip.ParseAddr(host)
		if err != nil {
			_ = writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
			return
		}
		ip = ip.Unmap()
		if ip.IsUnspecified() {
			// RFC 1928 wildcard: client UDP address learned on first loopback datagram.
		} else if ip.IsLoopback() {
			if port != 0 {
				pinnedAddr = netip.AddrPortFrom(ip, port)
			} else {
				expectedIP = ip
			}
		} else if !IsAllowedExitIP(ip) {
			_ = writeSOCKS5Reply(conn, socks5RepConnectionNotAllowed)
			return
		}
	case AtypDomain:
		trimmed := strings.TrimSpace(host)
		if trimmed == "" {
			_ = writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
			return
		}
		if hasTunnSuffix(trimmed) {
			_ = writeSOCKS5Reply(conn, socks5RepConnectionNotAllowed)
			return
		}
		lower := strings.TrimSuffix(strings.ToLower(trimmed), ".")
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
			_ = writeSOCKS5Reply(conn, socks5RepConnectionNotAllowed)
			return
		}
		unbracketed := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
		if ip, err := netip.ParseAddr(unbracketed); err == nil {
			if !IsAllowedExitIP(ip) {
				_ = writeSOCKS5Reply(conn, socks5RepConnectionNotAllowed)
				return
			}
		}
	default:
		_ = writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
		return
	}

	s.mu.Lock()
	udpConn := s.udpConn
	s.mu.Unlock()
	if udpConn == nil {
		_ = writeSOCKS5Reply(conn, socks5RepGeneralFailure)
		return
	}
	bndAddr, ok := udpAddrToAddrPort(udpConn.LocalAddr())
	if !ok {
		_ = writeSOCKS5Reply(conn, socks5RepGeneralFailure)
		return
	}

	dialCtx, dialCancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
	udpSess, err := s.cfg.Client.OpenUDP(dialCtx)
	dialCancel()
	if err != nil {
		_ = writeSOCKS5Reply(conn, socks5ReplyForErr(err))
		return
	}

	assocCtx, assocCancel := context.WithCancel(s.ctx)
	assoc := &socks5UDPAssoc{
		server:     s,
		tcpConn:    conn,
		udpSess:    udpSess,
		expectedIP: expectedIP,
		clientAddr: pinnedAddr,
		ctx:        assocCtx,
		cancel:     assocCancel,
		closedCh:   make(chan struct{}),
		recvDone:   make(chan struct{}),
	}
	assoc.touch()

	if !s.registerUDPAssoc(assoc) {
		assocCancel()
		_ = udpSess.Close()
		_ = writeSOCKS5Reply(conn, socks5RepGeneralFailure)
		return
	}

	if err := writeSOCKS5ReplyAddr(conn, socks5RepSuccess, bndAddr); err != nil {
		assoc.close()
		return
	}

	// Start reply pump from the exit UDP session back to the client's UDP socket.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(assoc.recvDone)
		s.udpAssocRecvLoop(assoc, udpConn)
	}()

	// Optional idle timeout watcher matching node's 60s UDP NAT idle window.
	if s.udpIdleTimeout > 0 {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.udpAssocIdleLoop(assoc)
		}()
	}

	// Per RFC 1928 §6, the UDP association terminates when the TCP control
	// connection closes. Drain any bytes until EOF/error.
	var discard [64]byte
	for {
		if _, err := br.Read(discard[:]); err != nil {
			break
		}
	}

	assoc.close()
	<-assoc.recvDone
}

func (s *MixedServer) registerUDPAssoc(assoc *socks5UDPAssoc) bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return false
	}

	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	s.udpAssocs[assoc] = struct{}{}
	if assoc.clientAddr.IsValid() {
		// Reject duplicate association for the exact same pinned client UDP addr?
		// Overwrite cleanly if a previous stale entry existed, or store directly.
		s.udpByClient[assoc.clientAddr] = assoc
	} else {
		s.udpUnbound = append(s.udpUnbound, assoc)
	}
	return true
}

func (s *MixedServer) unregisterUDPAssoc(assoc *socks5UDPAssoc) {
	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	delete(s.udpAssocs, assoc)

	assoc.mu.Lock()
	ap := assoc.clientAddr
	assoc.mu.Unlock()
	if ap.IsValid() && s.udpByClient[ap] == assoc {
		delete(s.udpByClient, ap)
	}
	for i, u := range s.udpUnbound {
		if u == assoc {
			s.udpUnbound = append(s.udpUnbound[:i], s.udpUnbound[i+1:]...)
			break
		}
	}
}

func (s *MixedServer) closeAllUDPAssocs() {
	s.udpMu.Lock()
	assocs := make([]*socks5UDPAssoc, 0, len(s.udpAssocs))
	for a := range s.udpAssocs {
		assocs = append(assocs, a)
	}
	s.udpMu.Unlock()
	for _, a := range assocs {
		a.close()
	}
}

func (s *MixedServer) lookupUDPAssoc(src netip.AddrPort) *socks5UDPAssoc {
	// Only accept datagrams from loopback sources.
	srcAddr := src.Addr().Unmap()
	if !srcAddr.IsLoopback() {
		return nil
	}
	src = netip.AddrPortFrom(srcAddr, src.Port())

	s.udpMu.Lock()
	defer s.udpMu.Unlock()
	if assoc := s.udpByClient[src]; assoc != nil {
		return assoc
	}
	// Claim the oldest matching unbound association.
	for i, assoc := range s.udpUnbound {
		if assoc.expectedIP.IsValid() && assoc.expectedIP != srcAddr {
			continue
		}
		s.udpUnbound = append(s.udpUnbound[:i], s.udpUnbound[i+1:]...)
		assoc.mu.Lock()
		if assoc.closed {
			assoc.mu.Unlock()
			continue
		}
		assoc.clientAddr = src
		assoc.mu.Unlock()
		s.udpByClient[src] = assoc
		return assoc
	}
	return nil
}

func (s *MixedServer) isSelfUDPTarget(target TargetAddr) bool {
	if target.Port == 0 {
		return false
	}
	var host string
	switch target.ATYP {
	case AtypIPv4, AtypIPv6:
		host = target.IP.String()
	case AtypDomain:
		host = target.Domain
	default:
		return false
	}
	if s.isSelfTarget(host, target.Port) {
		return true
	}
	s.mu.Lock()
	udpConn := s.udpConn
	s.mu.Unlock()
	if udpConn == nil {
		return false
	}
	ap, ok := udpAddrToAddrPort(udpConn.LocalAddr())
	if !ok || ap.Port() != target.Port {
		return false
	}
	h := strings.TrimRight(strings.ToLower(stripBrackets(host)), ".")
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.EqualFold(h, ap.Addr().String()) {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func (s *MixedServer) udpReadLoop(udpConn *net.UDPConn) {
	buf := make([]byte, maxSOCKS5UDPPacket)
	for {
		n, src, err := udpConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		target, payload, err := parseSOCKS5UDPRequest(buf[:n])
		if err != nil {
			continue
		}
		assoc := s.lookupUDPAssoc(src)
		if assoc == nil {
			continue
		}
		if target.Port == 0 || (target.ATYP == AtypDomain && hasTunnSuffix(target.Domain)) {
			continue
		}
		if s.isSelfUDPTarget(target) {
			continue
		}
		var targetHost string
		switch target.ATYP {
		case AtypIPv4, AtypIPv6:
			targetHost = target.IP.String()
		case AtypDomain:
			targetHost = target.Domain
		default:
			continue
		}
		// Always send STUN probes (UDP/3478) directly so NAT detection and P2P
		// hole-punching measure the real WAN mapping instead of the exit node's
		// IP, even when the target host (e.g. tunn.sh) routes through the exit.
		if target.Port == stunUDPPort || s.shouldRouteDirect(targetHost) {
			assoc.sendDirect(target, payload, udpConn)
			continue
		}
		if !isAllowedSOCKS5UDPTarget(target) {
			continue
		}
		if err := assoc.udpSess.SendTarget(target, payload); err != nil {
			if errors.Is(err, ErrSessionClosed) {
				assoc.close()
			}
			continue
		}
		assoc.touch()
	}
}

func (s *MixedServer) udpAssocDirectRecvLoop(assoc *socks5UDPAssoc, directPC net.PacketConn, udpConn *net.UDPConn) {
	buf := make([]byte, maxSOCKS5UDPPacket)
	for {
		n, from, err := directPC.ReadFrom(buf)
		if err != nil {
			if assoc.isClosed() || assoc.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		srcAP, ok := udpAddrToAddrPort(from)
		if !ok {
			continue
		}
		src := TargetAddr{Port: srcAP.Port()}
		if srcAP.Addr().Is4() {
			src.ATYP = AtypIPv4
			src.IP = srcAP.Addr()
		} else {
			src.ATYP = AtypIPv6
			src.IP = srcAP.Addr()
		}
		clientAddr := assoc.getClientAddr()
		if !clientAddr.IsValid() {
			continue
		}
		pkt, err := encodeSOCKS5UDPResponse(src, buf[:n])
		if err != nil {
			continue
		}
		assoc.touch()
		_, _ = udpConn.WriteToUDPAddrPort(pkt, clientAddr)
	}
}

func (s *MixedServer) udpAssocRecvLoop(assoc *socks5UDPAssoc, udpConn *net.UDPConn) {
	for {
		src, payload, err := assoc.udpSess.Receive(assoc.ctx)
		if err != nil {
			// Upstream exit UDP session closed (e.g. QUIC drop, Clear, or node
			// switch): tear down the association and close the SOCKS5 TCP
			// control connection so the client is notified promptly.
			assoc.close()
			return
		}
		clientAddr := assoc.getClientAddr()
		if !clientAddr.IsValid() {
			continue
		}
		pkt, err := encodeSOCKS5UDPResponse(src, payload)
		if err != nil {
			continue
		}
		assoc.touch()
		_, _ = udpConn.WriteToUDPAddrPort(pkt, clientAddr)
	}
}

func (s *MixedServer) udpAssocIdleLoop(assoc *socks5UDPAssoc) {
	interval := s.udpIdleTimeout / 4
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-assoc.closedCh:
			return
		case <-s.ctx.Done():
			assoc.close()
			return
		case <-ticker.C:
			if assoc.idleDuration() >= s.udpIdleTimeout {
				assoc.close()
				return
			}
		}
	}
}

// parseSOCKS5UDPRequest parses an RFC 1928 §7 UDP request packet:
// [RSV 2B (0x0000)][FRAG 1B (0x00)][ATYP 1B][DST.ADDR var][DST.PORT 2B][DATA].
func parseSOCKS5UDPRequest(pkt []byte) (TargetAddr, []byte, error) {
	if len(pkt) < 4 {
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	if pkt[0] != 0x00 || pkt[1] != 0x00 {
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	if pkt[2] != 0x00 {
		// Fragmentation (FRAG != 0) is not supported.
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	atyp := pkt[3]
	off := 4
	t := TargetAddr{ATYP: atyp}
	switch atyp {
	case AtypIPv4:
		if len(pkt) < off+4+2 {
			return TargetAddr{}, nil, ErrInvalidUDPFrame
		}
		var raw [4]byte
		copy(raw[:], pkt[off:off+4])
		t.IP = netip.AddrFrom4(raw)
		off += 4
	case AtypIPv6:
		if len(pkt) < off+16+2 {
			return TargetAddr{}, nil, ErrInvalidUDPFrame
		}
		var raw [16]byte
		copy(raw[:], pkt[off:off+16])
		t.IP = netip.AddrFrom16(raw)
		off += 16
	case AtypDomain:
		if len(pkt) < off+1 {
			return TargetAddr{}, nil, ErrInvalidUDPFrame
		}
		dlen := int(pkt[off])
		off++
		if dlen == 0 || len(pkt) < off+dlen+2 {
			return TargetAddr{}, nil, ErrInvalidUDPFrame
		}
		t.Domain = string(pkt[off : off+dlen])
		off += dlen
	default:
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	t.Port = binary.BigEndian.Uint16(pkt[off : off+2])
	off += 2
	return t, pkt[off:], nil
}

// encodeSOCKS5UDPResponse encodes an RFC 1928 §7 UDP response packet:
// [RSV 0x0000][FRAG 0x00][ATYP][ADDR][PORT][PAYLOAD].
func encodeSOCKS5UDPResponse(src TargetAddr, payload []byte) ([]byte, error) {
	addrBytes, err := encodeTargetAddr(src)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 3+len(addrBytes)+len(payload))
	out = append(out, 0x00, 0x00, 0x00)
	out = append(out, addrBytes...)
	out = append(out, payload...)
	return out, nil
}

// isAllowedSOCKS5UDPTarget enforces client-side target filtering on SOCKS5 UDP
// datagrams: reject port 0, *.tunn domains, and non-public IP literals. Public
// domains pass through for remote resolution on the exit node (which also
// enforces IsAllowedExitIP on resolved IPs).
func isAllowedSOCKS5UDPTarget(t TargetAddr) bool {
	if t.Port == 0 {
		return false
	}
	switch t.ATYP {
	case AtypIPv4, AtypIPv6:
		return IsAllowedExitIP(t.IP)
	case AtypDomain:
		dom := strings.TrimSpace(t.Domain)
		if dom == "" {
			return false
		}
		if hasTunnSuffix(dom) {
			return false
		}
		lower := strings.TrimSuffix(strings.ToLower(dom), ".")
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
			return false
		}
		unbracketed := strings.TrimSuffix(strings.TrimPrefix(dom, "["), "]")
		if ip, err := netip.ParseAddr(unbracketed); err == nil {
			return IsAllowedExitIP(ip)
		}
		return true
	default:
		return false
	}
}

func udpAddrToAddrPort(a net.Addr) (netip.AddrPort, bool) {
	ua, ok := a.(*net.UDPAddr)
	if !ok || ua == nil {
		return netip.AddrPort{}, false
	}
	ap := ua.AddrPort()
	if !ap.IsValid() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

func writeSOCKS5ReplyAddr(w io.Writer, rep byte, ap netip.AddrPort) error {
	addr := ap.Addr().Unmap()
	var buf []byte
	if addr.Is4() {
		a4 := addr.As4()
		buf = make([]byte, 0, 10)
		buf = append(buf, socks5Ver, rep, 0x00, AtypIPv4)
		buf = append(buf, a4[:]...)
	} else {
		a16 := addr.As16()
		buf = make([]byte, 0, 22)
		buf = append(buf, socks5Ver, rep, 0x00, AtypIPv6)
		buf = append(buf, a16[:]...)
	}
	buf = binary.BigEndian.AppendUint16(buf, ap.Port())
	_, err := w.Write(buf)
	return err
}
