package tun

import (
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/x/netiface"
)

const (
	udpReadBufSize          = 64 << 10
	udpOutboundPoolBufSize  = 2048
	udpSessionSendQueueSize = 128
	udpSessionMaxMapEntries = 256
	defaultMaxInFlightDNS   = 64
	udpMaxPayloadSize       = 65535 - header.UDPMinimumSize
	stunUDPPort             = 3478
)

func setBoundedMap[K comparable, V any](m map[K]V, k K, v V, maxEntries int) {
	if _, exists := m[k]; !exists && len(m) >= maxEntries {
		for oldK := range m {
			delete(m, oldK)
			break
		}
	}
	m[k] = v
}

var udpCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, udpReadBufSize)
		return &b
	},
}

var udpOutboundPayloadPool = sync.Pool{
	New: func() any {
		b := make([]byte, udpOutboundPoolBufSize)
		return &b
	},
}

type directUDPKey struct {
	srcIP   netip.Addr
	srcPort uint16
	isV6    bool
}

type exitUDPKey struct {
	srcIP   netip.Addr
	srcPort uint16
}

type udpOutboundPkt struct {
	dstIP    netip.Addr
	dstPort  uint16
	target   string
	isFakeIP bool
	payload  []byte
	poolBuf  *[]byte
}

func (p *udpOutboundPkt) release() {
	if p.poolBuf != nil && cap(*p.poolBuf) == udpOutboundPoolBufSize {
		udpOutboundPayloadPool.Put(p.poolBuf)
	}
	p.poolBuf = nil
	p.payload = nil
}

func drainUDPSendCh(ch chan udpOutboundPkt) {
	for {
		select {
		case pkt := <-ch:
			pkt.release()
		default:
			return
		}
	}
}

func copyPacketData(pkt *stack.PacketBuffer, dst []byte) int {
	n := len(dst)
	if n == 0 {
		return 0
	}
	vl, skip := pkt.AsViewList()
	if v := vl.Front(); v != nil && v.Next() == nil {
		if pulled, ok := pkt.Data().PullUp(n); ok {
			return copy(dst, pulled[:n])
		}
	}
	skip += pkt.Size() - pkt.Data().Size()
	off := 0
	rem := n
	for v := vl.Front(); v != nil && rem > 0; v = v.Next() {
		s := v.AsSlice()
		if skip >= len(s) {
			skip -= len(s)
			continue
		}
		if skip > 0 {
			s = s[skip:]
			skip = 0
		}
		if len(s) > rem {
			s = s[:rem]
		}
		off += copy(dst[off:], s)
		rem -= len(s)
	}
	return off
}

type udpSession interface {
	comparable
	sendChan() chan udpOutboundPkt
	touch()
	removeOncePtr() *sync.Once
}

type directUDPSession struct {
	key        directUDPKey
	ctx        context.Context
	cancel     context.CancelFunc
	sendCh     chan udpOutboundPkt
	lastActive atomic.Int64
	removeOnce sync.Once

	fakeMu       sync.Mutex
	fakeToReal   map[netip.Addr]netip.Addr
	realToClient map[netip.AddrPort]netip.Addr
}

func (s *directUDPSession) touch()                        { s.lastActive.Store(time.Now().UnixNano()) }
func (s *directUDPSession) sendChan() chan udpOutboundPkt { return s.sendCh }
func (s *directUDPSession) removeOncePtr() *sync.Once     { return &s.removeOnce }

type exitUDPSession struct {
	key        exitUDPKey
	sendCh     chan udpOutboundPkt
	lastActive atomic.Int64
	removeOnce sync.Once

	fakeMu            sync.Mutex
	domainToFake      map[string]netip.Addr
	fakeToDomain      map[netip.Addr]string
	pendingFakeByPort map[uint16][]netip.Addr
	fakeBound         map[netip.AddrPort]struct{}
	realSent          map[netip.AddrPort]struct{}
	realToFake        map[netip.AddrPort]netip.Addr
}

func (s *exitUDPSession) touch()                        { s.lastActive.Store(time.Now().UnixNano()) }
func (s *exitUDPSession) sendChan() chan udpOutboundPkt { return s.sendCh }
func (s *exitUDPSession) removeOncePtr() *sync.Once     { return &s.removeOnce }

func (s *exitUDPSession) recordOutbound(pkt udpOutboundPkt) {
	s.fakeMu.Lock()
	defer s.fakeMu.Unlock()

	if pkt.isFakeIP {
		dom := normalizeDomain(pkt.target)
		setBoundedMap(s.domainToFake, dom, pkt.dstIP, udpSessionMaxMapEntries)
		if s.fakeToDomain == nil {
			s.fakeToDomain = make(map[netip.Addr]string)
		}
		setBoundedMap(s.fakeToDomain, pkt.dstIP, dom, udpSessionMaxMapEntries)
		fakeAP := netip.AddrPortFrom(pkt.dstIP, pkt.dstPort)
		if _, bound := s.fakeBound[fakeAP]; !bound {
			q := s.pendingFakeByPort[pkt.dstPort]
			alreadyPending := false
			for _, ip := range q {
				if ip == pkt.dstIP {
					alreadyPending = true
					break
				}
			}
			if !alreadyPending {
				if len(q) == 0 && len(s.pendingFakeByPort) >= udpSessionMaxMapEntries {
					for oldPort := range s.pendingFakeByPort {
						delete(s.pendingFakeByPort, oldPort)
						break
					}
				}
				if len(q) >= udpSessionMaxMapEntries {
					q = q[1:]
				}
				s.pendingFakeByPort[pkt.dstPort] = append(q, pkt.dstIP)
			}
		}
		return
	}

	ap := netip.AddrPortFrom(pkt.dstIP, pkt.dstPort)
	if oldFake, ok := s.realToFake[ap]; ok {
		delete(s.realToFake, ap)
		delete(s.fakeBound, netip.AddrPortFrom(oldFake, ap.Port()))
	}
	setBoundedMap(s.realSent, ap, struct{}{}, udpSessionMaxMapEntries)
}

func (s *exitUDPSession) removePendingFakeLocked(port uint16, fakeIP netip.Addr) {
	q := s.pendingFakeByPort[port]
	for i, ip := range q {
		if ip == fakeIP {
			q = append(q[:i], q[i+1:]...)
			if len(q) == 0 {
				delete(s.pendingFakeByPort, port)
			} else {
				s.pendingFakeByPort[port] = q
			}
			return
		}
	}
}

func (s *exitUDPSession) resolveReplySource(srcTarget exit.TargetAddr) (netip.Addr, uint16, bool) {
	return s.resolveReplySourceWithLookup(srcTarget, nil)
}

func (s *exitUDPSession) resolveReplySourceWithLookup(srcTarget exit.TargetAddr, lookupFakeDomain func(netip.Addr) (string, bool)) (netip.Addr, uint16, bool) {
	s.fakeMu.Lock()
	defer s.fakeMu.Unlock()

	if srcTarget.ATYP == exit.AtypDomain {
		if fakeIP, ok := s.domainToFake[normalizeDomain(srcTarget.Domain)]; ok {
			s.removePendingFakeLocked(srcTarget.Port, fakeIP)
			setBoundedMap(s.fakeBound, netip.AddrPortFrom(fakeIP, srcTarget.Port), struct{}{}, udpSessionMaxMapEntries)
			return fakeIP, srcTarget.Port, true
		}
		if q := s.pendingFakeByPort[srcTarget.Port]; len(q) > 0 {
			fakeIP := q[0]
			s.removePendingFakeLocked(srcTarget.Port, fakeIP)
			setBoundedMap(s.fakeBound, netip.AddrPortFrom(fakeIP, srcTarget.Port), struct{}{}, udpSessionMaxMapEntries)
			return fakeIP, srcTarget.Port, true
		}
		return netip.Addr{}, 0, false
	}

	if !srcTarget.IP.IsValid() {
		return netip.Addr{}, 0, false
	}
	ip := srcTarget.IP.Unmap()
	ap := netip.AddrPortFrom(ip, srcTarget.Port)

	if fakeIP, ok := s.realToFake[ap]; ok {
		stale := false
		if lookupFakeDomain != nil {
			if origDom, hasOrig := s.fakeToDomain[fakeIP]; hasOrig {
				curDom, present := lookupFakeDomain(fakeIP)
				if !present || curDom != origDom {
					stale = true
				}
			}
		}
		if !stale {
			return fakeIP, srcTarget.Port, true
		}
		delete(s.realToFake, ap)
		delete(s.fakeBound, netip.AddrPortFrom(fakeIP, srcTarget.Port))
	}
	if _, wasReal := s.realSent[ap]; wasReal {
		return ip, srcTarget.Port, true
	}
	if q := s.pendingFakeByPort[srcTarget.Port]; len(q) > 0 {
		for i, fakeIP := range q {
			if fakeIP.Is4() == s.key.srcIP.Is4() {
				q = append(q[:i], q[i+1:]...)
				if len(q) == 0 {
					delete(s.pendingFakeByPort, srcTarget.Port)
				} else {
					s.pendingFakeByPort[srcTarget.Port] = q
				}
				if _, exists := s.realToFake[ap]; !exists && len(s.realToFake) >= udpSessionMaxMapEntries {
					for oldAP, oldFake := range s.realToFake {
						delete(s.realToFake, oldAP)
						delete(s.fakeBound, netip.AddrPortFrom(oldFake, oldAP.Port()))
						break
					}
				}
				s.realToFake[ap] = fakeIP
				setBoundedMap(s.fakeBound, netip.AddrPortFrom(fakeIP, srcTarget.Port), struct{}{}, udpSessionMaxMapEntries)
				return fakeIP, srcTarget.Port, true
			}
		}
	}
	return ip, srcTarget.Port, true
}

// handleUDPPacket intercepts all UDP packets arriving from the TUN device at
// the gVisor transport layer, implementing per-source-endpoint Cone NAT for
// both direct and exit traffic. It runs synchronously on tunLinkEndpoint.readLoop
// and must never block on network I/O or DNS resolution.
func (e *Engine) handleUDPPacket(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
	if e.ctx.Err() != nil {
		return false
	}

	srcIP := id.Remote.Addr().Unmap()
	srcPort := id.Remote.Port()
	dstIP := id.Local.Addr().Unmap()
	dstPort := id.Local.Port()
	if !srcIP.IsValid() || srcPort == 0 || !dstIP.IsValid() || dstPort == 0 || srcIP.Is4() != dstIP.Is4() {
		return false
	}

	hdr := header.UDP(pkt.TransportHeader().Slice())
	if len(hdr) < header.UDPMinimumSize {
		return true
	}
	dataSize := pkt.Data().Size()
	if dataSize < 0 || dataSize > udpMaxPayloadSize {
		return true
	}
	var netSrc, netDst netip.Addr
	switch pkt.NetworkProtocolNumber {
	case header.IPv4ProtocolNumber:
		ip4 := header.IPv4(pkt.NetworkHeader().Slice())
		netSrc = ip4.SourceAddress()
		netDst = ip4.DestinationAddress()
	case header.IPv6ProtocolNumber:
		ip6 := header.IPv6(pkt.NetworkHeader().Slice())
		netSrc = ip6.SourceAddress()
		netDst = ip6.DestinationAddress()
	default:
		return true
	}
	lengthValid, csumValid := header.UDPValid(
		hdr,
		func() uint16 { return pkt.Data().Checksum() },
		uint16(dataSize),
		pkt.NetworkProtocolNumber,
		netSrc,
		netDst,
		pkt.RXChecksumValidated,
	)
	if !lengthValid || !csumValid {
		return true
	}
	payloadLen := int(hdr.Length()) - header.UDPMinimumSize
	if payloadLen < 0 || payloadLen > dataSize {
		return true
	}

	// Intercept UDP/53 targeting the virtual DNS IP directly (exempt from udpSem
	// and NAT session tables). Instant in-memory Fake-IP (ActionExit/ActionNode)
	// responses never consume upstream dnsSem slots so stalled ActionDirect
	// upstreams cannot starve local DNS.
	if dstIP == e.cfg.DNSAddr && dstPort == 53 {
		var dnsPayload []byte
		if payloadLen > 0 {
			if pulled, ok := pkt.Data().PullUp(payloadLen); ok {
				dnsPayload = pulled[:payloadLen]
			} else {
				raw := pkt.Data().AsRange().ToSlice()
				if len(raw) < payloadLen {
					return true
				}
				dnsPayload = raw[:payloadLen]
			}
		}
		resp, direct, handled, err := e.dns.handleLocal(dnsPayload)
		if handled {
			if err != nil || len(resp) == 0 {
				return true
			}
			select {
			case e.localDNSSem <- struct{}{}:
			default:
				return true
			}
			if !e.tryAddWorker() {
				<-e.localDNSSem
				return true
			}
			go func() {
				defer e.wg.Done()
				defer func() { <-e.localDNSSem }()
				_ = e.writeUDPReply(e.cfg.DNSAddr, 53, srcIP, srcPort, resp)
			}()
			return true
		}
		select {
		case e.dnsSem <- struct{}{}:
		default:
			return true
		}
		if !e.tryAddWorker() {
			<-e.dnsSem
			return true
		}
		rawCopy := append([]byte(nil), dnsPayload...)
		go func() {
			defer e.wg.Done()
			defer func() { <-e.dnsSem }()
			resp, err := e.dns.handleDirect(e.ctx, direct, rawCopy, false)
			if err != nil || len(resp) == 0 {
				return
			}
			_ = e.writeUDPReply(e.cfg.DNSAddr, 53, srcIP, srcPort, resp)
		}()
		return true
	}

	target, ok := e.resolveTarget(dstIP)
	if !ok {
		return false
	}

	action := exitroute.ActionDirect
	if !e.isBypassIP(dstIP) {
		action = e.router.Match(target)
	}

	// Room nodes (<node>.tunn) are TCP-only; drop UDP cleanly before STUN
	// handling so *.tunn names never leak to public DNS.
	if action == exitroute.ActionNode {
		return false
	}

	// Always send STUN probes (UDP/3478) directly over the physical interface
	// so NAT detection and P2P hole-punching measure the device's real WAN
	// mapping rather than the exit node's IP — even when the target hostname
	// (e.g. tunn.sh) routes TCP/HTTPS through the exit node via a Fake-IP.
	isSTUN := dstPort == stunUDPPort
	isFakeIP := e.fakeIPs.Contains(dstIP)
	useExit := !isSTUN && action == exitroute.ActionExit && e.exitActive()
	if !useExit && !isSTUN && isFakeIP {
		// Never send directly to an unroutable Fake-IP (e.g. stale Fake-IP
		// after a live SetRoutePolicy switch or exit node deselection); drop
		// cleanly so client re-resolves.
		return false
	}

	var payload []byte
	var poolBuf *[]byte
	if payloadLen > 0 {
		if payloadLen <= udpOutboundPoolBufSize {
			bp := udpOutboundPayloadPool.Get().(*[]byte)
			payload = (*bp)[:payloadLen]
			poolBuf = bp
		} else {
			payload = make([]byte, payloadLen)
		}
		if copyPacketData(pkt, payload) < payloadLen {
			if poolBuf != nil {
				udpOutboundPayloadPool.Put(poolBuf)
			}
			return true
		}
	}

	outPkt := udpOutboundPkt{
		dstIP:    dstIP,
		dstPort:  dstPort,
		target:   target,
		isFakeIP: isFakeIP,
		payload:  payload,
		poolBuf:  poolBuf,
	}

	if useExit {
		return e.dispatchUDPExit(srcIP, srcPort, outPkt)
	}

	return e.dispatchUDPDirect(srcIP, srcPort, outPkt)
}

func dispatchUDPSession[K comparable, S udpSession](e *Engine, sessions map[K]S, key K, pkt udpOutboundPkt, newSess func(K) S, run func(*Engine, S)) bool {
	e.udpMu.Lock()
	if sess, ok := sessions[key]; ok {
		dropped := false
		select {
		case sess.sendChan() <- pkt:
			sess.touch()
		default:
			dropped = true
		}
		e.udpMu.Unlock()
		if dropped {
			pkt.release()
		}
		return true
	}

	select {
	case e.udpSem <- struct{}{}:
	default:
		e.udpMu.Unlock()
		pkt.release()
		e.logfRateLimited(&e.lastUDPLimitLogNS, limitLogInterval, "udp session limit (%d) reached; dropping %s:%d", e.cfg.MaxInFlightUDP, pkt.dstIP, pkt.dstPort)
		// Return true to consume/drop the packet silently so gVisor does not
		// synthesize an ICMP port-unreachable (which surfaces as ECONNREFUSED on
		// the client's connected UDP endpoint).
		return true
	}

	if !e.tryAddWorker() {
		<-e.udpSem
		e.udpMu.Unlock()
		pkt.release()
		return false
	}

	sess := newSess(key)
	sess.touch()
	sess.sendChan() <- pkt
	sessions[key] = sess
	e.udpMu.Unlock()

	go func() {
		defer e.wg.Done()
		run(e, sess)
	}()
	return true
}

func removeUDPSession[K comparable, S udpSession](e *Engine, sessions map[K]S, key K, sess S) {
	sess.removeOncePtr().Do(func() {
		e.udpMu.Lock()
		if sessions[key] == sess {
			delete(sessions, key)
		}
		e.udpMu.Unlock()
	})
}

func (e *Engine) runUDPSessionIO(sessCtx context.Context, sessCancel context.CancelFunc, sendCh <-chan udpOutboundPkt, lastActive *atomic.Int64, onCancel func(), sendFn func(udpOutboundPkt) bool, recvLoop func()) {
	e.activeUDP.Add(1)
	defer e.activeUDP.Add(-1)
	e.totalUDP.Add(1)

	stopCancel := context.AfterFunc(sessCtx, onCancel)
	defer stopCancel()

	idleTimeout := e.cfg.UDPIdleTimeout
	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> Remote
	go func() {
		defer wg.Done()
		defer sessCancel()
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()

		for {
			select {
			case <-sessCtx.Done():
				return
			case <-timer.C:
				elapsed := time.Since(time.Unix(0, lastActive.Load()))
				if elapsed >= idleTimeout {
					return
				}
				timer.Reset(idleTimeout - elapsed)
			case pkt := <-sendCh:
				ok := sendFn(pkt)
				pkt.release()
				if !ok {
					return
				}
			}
		}
	}()

	// Remote -> Client
	go func() {
		defer wg.Done()
		defer sessCancel()
		recvLoop()
	}()

	wg.Wait()
}

func (e *Engine) newDirectUDPSession(key directUDPKey) *directUDPSession {
	sessCtx, sessCancel := context.WithCancel(e.ctx)
	return &directUDPSession{
		key:          key,
		ctx:          sessCtx,
		cancel:       sessCancel,
		sendCh:       make(chan udpOutboundPkt, udpSessionSendQueueSize),
		fakeToReal:   make(map[netip.Addr]netip.Addr),
		realToClient: make(map[netip.AddrPort]netip.Addr),
	}
}

func (e *Engine) dispatchUDPDirect(srcIP netip.Addr, srcPort uint16, pkt udpOutboundPkt) bool {
	key := directUDPKey{srcIP: srcIP, srcPort: srcPort, isV6: pkt.dstIP.Is6()}
	return dispatchUDPSession(e, e.directUDPSessions, key, pkt, e.newDirectUDPSession, (*Engine).runDirectUDPSession)
}

// ResetDirectUDP closes all active direct UDP cone sessions so subsequent
// datagrams immediately bind fresh sockets on the current physical interface.
// It also clears any upstream DNS deprioritization cooldown state.
func (e *Engine) ResetDirectUDP() {
	if e == nil {
		return
	}
	if e.dns != nil {
		e.dns.ResetUpstreamHealth()
	}
	e.udpMu.Lock()
	if len(e.directUDPSessions) == 0 {
		e.udpMu.Unlock()
		return
	}
	stale := make([]*directUDPSession, 0, len(e.directUDPSessions))
	for k, sess := range e.directUDPSessions {
		stale = append(stale, sess)
		delete(e.directUDPSessions, k)
	}
	e.udpMu.Unlock()

	for _, sess := range stale {
		sess.cancel()
	}
}

func (e *Engine) runDirectUDPSession(sess *directUDPSession) {
	defer func() {
		sess.cancel()
		removeUDPSession(e, e.directUDPSessions, sess.key, sess)
		drainUDPSendCh(sess.sendCh)
		<-e.udpSem
	}()

	if sess.ctx.Err() != nil {
		return
	}

	network := "udp4"
	sockIsV6 := sess.key.isV6
	var nat64Pfx netiface.NAT64Prefix
	if sess.key.isV6 {
		network = "udp6"
	} else if pfx, ok := netiface.NAT64(sess.ctx); ok {
		network = "udp6"
		sockIsV6 = true
		nat64Pfx = pfx
	}

	listenFn := e.listenDirectUDPFn
	if listenFn == nil {
		listenFn = e.cfg.DirectUDPListener
	}
	if listenFn == nil {
		listenFn = listenDirectUDP
	}
	pc, err := listenFn(sess.ctx, network, e.cfg.ProtectFD)
	if err != nil {
		if sess.ctx.Err() == nil && e.ctx.Err() == nil {
			e.logf("udp direct listen %s:%d failed: %v", sess.key.srcIP, sess.key.srcPort, err)
		}
		return
	}
	defer pc.Close()

	if sess.ctx.Err() != nil {
		return
	}

	e.runUDPSessionIO(sess.ctx, sess.cancel, sess.sendCh, &sess.lastActive, func() {
		removeUDPSession(e, e.directUDPSessions, sess.key, sess)
		_ = pc.Close()
	}, func(pkt udpOutboundPkt) bool {
		return e.sendDirectUDPPacket(sess.ctx, sess, pc, sockIsV6, nat64Pfx, pkt)
	}, func() {
		bp := udpCopyBufPool.Get().(*[]byte)
		defer udpCopyBufPool.Put(bp)
		buf := *bp
		for {
			n, raddr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			sess.touch()
			udpAddr, ok := raddr.(*net.UDPAddr)
			if !ok {
				continue
			}
			ap := udpAddr.AddrPort()
			replyIP := ap.Addr().Unmap()
			replyPort := ap.Port()
			if !replyIP.IsValid() || replyPort == 0 {
				continue
			}

			sess.fakeMu.Lock()
			clientIP, mapped := sess.realToClient[netip.AddrPortFrom(replyIP, replyPort)]
			sess.fakeMu.Unlock()
			if mapped {
				replyIP = clientIP
			} else if !sess.key.isV6 && nat64Pfx.IsValid() && replyIP.Is6() {
				if v4, ok := nat64Pfx.ExtractIPv4(replyIP); ok && netiface.IsPublic(v4) {
					replyIP = v4
				}
			}

			if replyIP.Is6() != sess.key.isV6 {
				continue
			}

			_ = e.writeUDPReply(replyIP, replyPort, sess.key.srcIP, sess.key.srcPort, buf[:n])
		}
	})
}

func (e *Engine) sendDirectUDPPacket(sessCtx context.Context, sess *directUDPSession, pc net.PacketConn, sockIsV6 bool, nat64Pfx netiface.NAT64Prefix, pkt udpOutboundPkt) bool {
	sess.touch()
	wireIP := pkt.dstIP
	if pkt.isFakeIP {
		sess.fakeMu.Lock()
		resolved, cached := sess.fakeToReal[pkt.dstIP]
		sess.fakeMu.Unlock()
		if !cached {
			ip, err := e.resolveDirectIP(sessCtx, pkt.target)
			if err != nil || !ip.IsValid() {
				return true
			}
			resolved = ip.Unmap()
			if sockIsV6 && resolved.Is4() && netiface.IsPublic(resolved) && nat64Pfx.IsValid() {
				if v6, ok := nat64Pfx.Synthesize(resolved); ok {
					resolved = v6
				}
			}
			if resolved.Is6() != sockIsV6 {
				return true
			}
			sess.fakeMu.Lock()
			setBoundedMap(sess.fakeToReal, pkt.dstIP, resolved, udpSessionMaxMapEntries)
			setBoundedMap(sess.realToClient, netip.AddrPortFrom(resolved, pkt.dstPort), pkt.dstIP, udpSessionMaxMapEntries)
			sess.fakeMu.Unlock()
		} else {
			if resolved.Is6() != sockIsV6 {
				return true
			}
			sess.fakeMu.Lock()
			setBoundedMap(sess.realToClient, netip.AddrPortFrom(resolved, pkt.dstPort), pkt.dstIP, udpSessionMaxMapEntries)
			sess.fakeMu.Unlock()
		}
		wireIP = resolved
	} else {
		if sockIsV6 && wireIP.Is4() && netiface.IsPublic(wireIP) && nat64Pfx.IsValid() {
			if v6, ok := nat64Pfx.Synthesize(wireIP); ok {
				wireIP = v6
			}
		}
		if wireIP.Is6() != sockIsV6 {
			return true
		}
		// Non-Fake-IP NAT64 replies are reverse-mapped statelessly via
		// nat64Pfx.ExtractIPv4 on receive, so never insert them into
		// realToClient (which is bounded at 256 entries for Fake-IP
		// mappings). Still clear any stale Fake-IP collision for this
		// wire endpoint.
		sess.fakeMu.Lock()
		delete(sess.realToClient, netip.AddrPortFrom(wireIP, pkt.dstPort))
		sess.fakeMu.Unlock()
	}

	dstUDP := net.UDPAddrFromAddrPort(netip.AddrPortFrom(wireIP, pkt.dstPort))
	_ = pc.SetWriteDeadline(time.Now().Add(e.cfg.UDPIdleTimeout))
	if _, err := pc.WriteTo(pkt.payload, dstUDP); err != nil {
		// Oversized UDP datagrams (e.g. QUIC DPLPMTUD probes exceeding
		// physical WAN MTU when local utun MTU is 4064) trigger
		// EMSGSIZE; drop the probe without tearing down the session.
		if errors.Is(err, syscall.EMSGSIZE) {
			return true
		}
		return false
	}
	return true
}

func newExitUDPSession(key exitUDPKey) *exitUDPSession {
	return &exitUDPSession{
		key:               key,
		sendCh:            make(chan udpOutboundPkt, udpSessionSendQueueSize),
		domainToFake:      make(map[string]netip.Addr),
		fakeToDomain:      make(map[netip.Addr]string),
		pendingFakeByPort: make(map[uint16][]netip.Addr),
		fakeBound:         make(map[netip.AddrPort]struct{}),
		realSent:          make(map[netip.AddrPort]struct{}),
		realToFake:        make(map[netip.AddrPort]netip.Addr),
	}
}

func (e *Engine) dispatchUDPExit(srcIP netip.Addr, srcPort uint16, pkt udpOutboundPkt) bool {
	key := exitUDPKey{srcIP: srcIP, srcPort: srcPort}
	return dispatchUDPSession(e, e.exitUDPSessions, key, pkt, newExitUDPSession, (*Engine).runExitUDPSession)
}

func (e *Engine) runExitUDPSession(sess *exitUDPSession) {
	semReleased := false
	defer func() {
		removeUDPSession(e, e.exitUDPSessions, sess.key, sess)
		drainUDPSendCh(sess.sendCh)
		if !semReleased {
			<-e.udpSem
		}
	}()

	sessCtx, sessCancel := context.WithCancel(e.ctx)
	defer sessCancel()

	udpSess, err := e.cfg.Exit.OpenUDP(sessCtx)
	if err != nil {
		if errors.Is(err, exit.ErrNoExitNode) {
			// Exit node was cleared between exitActive() and OpenUDP().
			// Remove the exit session and release the semaphore slot before
			// re-dispatching any queued real-IP datagrams directly.
			removeUDPSession(e, e.exitUDPSessions, sess.key, sess)
			semReleased = true
			<-e.udpSem
			for {
				select {
				case pkt := <-sess.sendCh:
					if !pkt.isFakeIP {
						e.dispatchUDPDirect(sess.key.srcIP, sess.key.srcPort, pkt)
					} else {
						pkt.release()
					}
				default:
					return
				}
			}
		}
		if e.ctx.Err() == nil {
			e.logf("udp exit open %s:%d failed: %v", sess.key.srcIP, sess.key.srcPort, err)
		}
		return
	}
	defer udpSess.Close()

	e.runUDPSessionIO(sessCtx, sessCancel, sess.sendCh, &sess.lastActive, func() {
		removeUDPSession(e, e.exitUDPSessions, sess.key, sess)
		_ = udpSess.Close()
	}, func(pkt udpOutboundPkt) bool {
		return e.sendExitUDPPacket(sess, udpSess, pkt)
	}, func() {
		for {
			srcTarget, payload, err := udpSess.Receive(sessCtx)
			if err != nil {
				return
			}
			sess.touch()
			replyIP, replyPort, ok := sess.resolveReplySourceWithLookup(srcTarget, e.dns.fakeIPs.LookupIP)
			if !ok {
				continue
			}
			_ = e.writeUDPReply(replyIP, replyPort, sess.key.srcIP, sess.key.srcPort, payload)
		}
	})
}

func (e *Engine) sendExitUDPPacket(sess *exitUDPSession, udpSess exit.ExitUDPSession, pkt udpOutboundPkt) bool {
	sess.touch()
	targetAddr, err := exit.TargetAddrFromHostPort(pkt.target, pkt.dstPort)
	if err != nil {
		e.logf("udp exit invalid target %s:%d: %v", pkt.target, pkt.dstPort, err)
		return true
	}
	sess.recordOutbound(pkt)

	if err := udpSess.SendTarget(targetAddr, pkt.payload); err != nil {
		// Drop oversized UDP datagrams (e.g. QUIC DPLPMTUD probes
		// exceeding the exit path's fragmented datagram cap) without
		// tearing down the exit UDP NAT session, matching
		// runDirectUDPSession's EMSGSIZE handling.
		if errors.Is(err, exit.ErrDatagramTooLarge) {
			return true
		}
		return false
	}
	return true
}

// writeUDPReply injects a raw IPv4 or IPv6 UDP datagram back toward the client
// over the TUN interface with an arbitrary spoofed source IP:port.
func (e *Engine) writeUDPReply(srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16, payload []byte) error {
	if e.ctx.Err() != nil {
		return e.ctx.Err()
	}
	srcIP = srcIP.Unmap()
	dstIP = dstIP.Unmap()
	if !srcIP.IsValid() || !dstIP.IsValid() || srcIP.Is4() != dstIP.Is4() {
		return errors.New("tun: invalid or mismatched UDP reply addresses")
	}
	if len(payload) > udpMaxPayloadSize {
		return errors.New("tun: UDP reply payload too large")
	}

	netProto := header.IPv4ProtocolNumber
	if dstIP.Is6() {
		netProto = header.IPv6ProtocolNumber
	}

	r, terr := e.stack.FindRoute(defaultNICID, srcIP, dstIP, netProto, false)
	if terr != nil {
		return errors.New(terr.String())
	}
	defer r.Release()

	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		ReserveHeaderBytes: header.UDPMinimumSize + int(r.MaxHeaderLength()),
		Payload:            buffer.MakeWithData(payload),
	})
	defer pkt.DecRef()

	udpHdr := header.UDP(pkt.TransportHeader().Push(header.UDPMinimumSize))
	pkt.TransportProtocolNumber = udp.ProtocolNumber

	length := uint16(pkt.Size())
	udpHdr.Encode(&header.UDPFields{
		SrcPort: srcPort,
		DstPort: dstPort,
		Length:  length,
	})

	if r.RequiresTXTransportChecksum() {
		xsum := udpHdr.CalculateChecksum(checksum.Combine(
			header.PseudoHeaderChecksum(udp.ProtocolNumber, r.LocalAddress(), r.RemoteAddress(), length),
			pkt.Data().Checksum(),
		))
		if xsum != math.MaxUint16 {
			xsum = ^xsum
		}
		udpHdr.SetChecksum(xsum)
	}

	if terr := r.WritePacket(stack.NetworkHeaderParams{
		Protocol: udp.ProtocolNumber,
		TTL:      r.DefaultTTL(),
		TOS:      0,
	}, pkt); terr != nil {
		return errors.New(terr.String())
	}
	return nil
}
