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

	"tunn.sh/internal/proxyutil"
)

const (
	udpBindRetryAttempts = 256
	udpBindRetryDeadline = 2 * time.Second
	maxSOCKS5UDPPacket   = 65535
	stunUDPPort          = 3478

	// socks5MaxIPHeaderLen is the worst-case RFC 1928 §7 IP header size:
	// [RSV 2B][FRAG 1B][ATYP 1B][IPv6 16B][PORT 2B] = 22 bytes.
	socks5MaxIPHeaderLen = 3 + 1 + 16 + 2

	// socks5UDPRecvBufMaxKeepCap caps the per-association reusable SOCKS5 UDP
	// response buffer so idle associations never pin 64 KiB on iOS.
	socks5UDPRecvBufMaxKeepCap = 4096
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
	ap := netip.AddrPortFrom(ip.Unmap(), port)
	if a.server.isSelfUDPTarget(targetAddrFromAddrPort(ap)) {
		return
	}
	pc := a.getOrOpenDirectPC(udpConn)
	if pc == nil {
		return
	}
	if _, err := pc.WriteTo(payload, net.UDPAddrFromAddrPort(ap)); err == nil {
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
		if !isAllowedSOCKS5Domain(trimmed) {
			_ = writeSOCKS5Reply(conn, socks5RepConnectionNotAllowed)
			return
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
	if s.cfg.Client == nil {
		_ = writeSOCKS5Reply(conn, socks5ReplyForErr(ErrNoExitNode))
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
	host, ok := target.host()
	if !ok {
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
	if !ok {
		return false
	}
	return proxyutil.IsSelfTarget(host, int(target.Port), ap.Addr().String(), int(ap.Port()))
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
		targetHost, ok := target.host()
		if !ok {
			continue
		}
		// Always send STUN probes (UDP/3478) directly so NAT detection and P2P
		// hole-punching measure the real WAN mapping instead of the exit node's
		// IP, even when the target host (e.g. tunn.sh) routes through the exit.
		if target.Port == stunUDPPort || s.ShouldRouteDirect(targetHost) {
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

// prependSOCKS5UDPHeaderInPlace writes the RFC 1928 §7 IPv4 (10 B) or IPv6 (22 B)
// SOCKS5 UDP response header immediately before buf[payloadOff : payloadOff+payloadLen]
// and returns the full packet slice with zero allocations and zero payload copies.
func prependSOCKS5UDPHeaderInPlace(buf []byte, payloadOff, payloadLen int, srcAP netip.AddrPort) ([]byte, bool) {
	if !srcAP.IsValid() || payloadOff < socks5MaxIPHeaderLen || payloadLen < 0 || payloadOff+payloadLen > len(buf) {
		return nil, false
	}
	ip := srcAP.Addr().Unmap()
	var start int
	if ip.Is4() {
		const hdrLen = 3 + 1 + 4 + 2 // 10 bytes
		start = payloadOff - hdrLen
		a4 := ip.As4()
		buf[start] = 0x00
		buf[start+1] = 0x00
		buf[start+2] = 0x00
		buf[start+3] = AtypIPv4
		copy(buf[start+4:start+8], a4[:])
		binary.BigEndian.PutUint16(buf[start+8:start+10], srcAP.Port())
	} else if ip.Is6() {
		const hdrLen = 3 + 1 + 16 + 2 // 22 bytes
		start = payloadOff - hdrLen
		a16 := ip.As16()
		buf[start] = 0x00
		buf[start+1] = 0x00
		buf[start+2] = 0x00
		buf[start+3] = AtypIPv6
		copy(buf[start+4:start+20], a16[:])
		binary.BigEndian.PutUint16(buf[start+20:start+22], srcAP.Port())
	} else {
		return nil, false
	}
	return buf[start : payloadOff+payloadLen], true
}

func (s *MixedServer) udpAssocDirectRecvLoop(assoc *socks5UDPAssoc, directPC net.PacketConn, udpConn *net.UDPConn) {
	buf := make([]byte, socks5MaxIPHeaderLen+maxSOCKS5UDPPacket)
	for {
		n, from, err := directPC.ReadFrom(buf[socks5MaxIPHeaderLen:])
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
		clientAddr := assoc.getClientAddr()
		if !clientAddr.IsValid() {
			continue
		}
		pkt, ok := prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen, n, srcAP)
		if !ok {
			continue
		}
		assoc.touch()
		_, _ = udpConn.WriteToUDPAddrPort(pkt, clientAddr)
	}
}

func (s *MixedServer) udpAssocRecvLoop(assoc *socks5UDPAssoc, udpConn *net.UDPConn) {
	var respBuf []byte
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
		pkt, err := appendSOCKS5UDPResponse(respBuf[:0], src, payload)
		if err != nil {
			continue
		}
		assoc.touch()
		_, _ = udpConn.WriteToUDPAddrPort(pkt, clientAddr)
		if cap(pkt) <= socks5UDPRecvBufMaxKeepCap {
			respBuf = pkt
		} else {
			respBuf = nil
		}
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
	if len(pkt) < 4 || pkt[0] != 0x00 || pkt[1] != 0x00 || pkt[2] != 0x00 {
		// RSV must be 0x0000 and fragmentation (FRAG != 0) is not supported.
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	t, consumed, err := decodeTargetAddr(pkt[3:])
	if err != nil {
		return TargetAddr{}, nil, ErrInvalidUDPFrame
	}
	return t, pkt[3+consumed:], nil
}

// appendSOCKS5UDPResponse appends an RFC 1928 §7 UDP response packet
// ([RSV 0x0000][FRAG 0x00][ATYP][ADDR][PORT][PAYLOAD]) directly onto dst.
func appendSOCKS5UDPResponse(dst []byte, src TargetAddr, payload []byte) ([]byte, error) {
	dst = append(dst, 0x00, 0x00, 0x00)
	var err error
	dst, err = appendTargetAddr(dst, src)
	if err != nil {
		return nil, err
	}
	dst = append(dst, payload...)
	return dst, nil
}

// encodeSOCKS5UDPResponse encodes an RFC 1928 §7 UDP response packet:
// [RSV 0x0000][FRAG 0x00][ATYP][ADDR][PORT][PAYLOAD].
func encodeSOCKS5UDPResponse(src TargetAddr, payload []byte) ([]byte, error) {
	addrLen := targetAddrEncodedLen(src)
	if addrLen == 0 {
		return nil, ErrUnsupported
	}
	switch src.ATYP {
	case AtypIPv4:
		if !src.IP.IsValid() || !src.IP.Is4() {
			return nil, ErrInvalidUDPFrame
		}
	case AtypIPv6:
		if !src.IP.IsValid() || !src.IP.Is6() {
			return nil, ErrInvalidUDPFrame
		}
	case AtypDomain:
		if len(src.Domain) == 0 || len(src.Domain) > maxDomainLen {
			return nil, fmt.Errorf("exit: invalid domain length %d", len(src.Domain))
		}
	}
	out := make([]byte, 0, 3+addrLen+len(payload))
	return appendSOCKS5UDPResponse(out, src, payload)
}

func isAllowedSOCKS5Domain(trimmed string) bool {
	if trimmed == "" || hasTunnSuffix(trimmed) {
		return false
	}
	lower := strings.TrimSuffix(strings.ToLower(trimmed), ".")
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
		return false
	}
	unbracketed := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	if ip, err := netip.ParseAddr(unbracketed); err == nil {
		return IsAllowedExitIP(ip)
	}
	return true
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
		return isAllowedSOCKS5Domain(strings.TrimSpace(t.Domain))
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
	var arr [socks5MaxIPHeaderLen]byte
	buf := append(arr[:0], socks5Ver, rep, 0x00)
	buf, err := appendTargetAddr(buf, targetAddrFromAddrPort(ap))
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}
