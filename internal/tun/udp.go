package tun

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

const (
	udpDNSIdleTimeout = 5 * time.Second
	udpReadBufSize    = 64 << 10
	stunUDPPort       = 3478
)

var udpCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, udpReadBufSize)
		return &b
	},
}

func (e *Engine) handleUDP(r *udp.ForwarderRequest) bool {
	if e.ctx.Err() != nil {
		return false
	}

	id := r.ID()
	dstIP := id.Local.Addr().Unmap()
	dstPort := id.Local.Port()
	if !dstIP.IsValid() || dstPort == 0 {
		return false
	}

	// Intercept UDP/53 targeting the virtual DNS IP directly (exempt from udpSem).
	if dstIP == e.cfg.DNSAddr && dstPort == 53 {
		var wq waiter.Queue
		ep, err := r.CreateEndpoint(&wq)
		if err != nil {
			return false
		}
		clientConn := gonet.NewUDPConn(&wq, ep)
		if !e.tryAddWorker() {
			_ = clientConn.Close()
			return true
		}
		go func() {
			defer e.wg.Done()
			e.serveUDPDNS(clientConn)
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
	if !isSTUN {
		switch action {
		case exitroute.ActionExit:
			if e.cfg.Exit == nil {
				return false
			}
		default: // ActionDirect
			// Never send directly to an unroutable Fake-IP (e.g. stale Fake-IP
			// after a live SetRoutePolicy switch); drop cleanly so client re-resolves.
			if e.fakeIPs.Contains(dstIP) {
				return false
			}
		}
	}

	select {
	case e.udpSem <- struct{}{}:
	default:
		e.logfRateLimited(&e.lastUDPLimitLogNS, limitLogInterval, "udp session limit (%d) reached; dropping %s:%d", e.cfg.MaxInFlightUDP, dstIP, dstPort)
		return false
	}

	if !e.tryAddWorker() {
		<-e.udpSem
		return false
	}

	var wq waiter.Queue
	ep, err := r.CreateEndpoint(&wq)
	if err != nil {
		<-e.udpSem
		e.wg.Done()
		return false
	}
	clientConn := gonet.NewUDPConn(&wq, ep)

	go func() {
		defer e.wg.Done()
		defer func() { <-e.udpSem }()
		if isSTUN {
			e.serveUDPDirectTarget(clientConn, dstIP, target, dstPort)
			return
		}
		if action == exitroute.ActionExit {
			e.serveUDPExit(clientConn, target, dstPort)
			return
		}
		e.serveUDPDirect(clientConn, dstIP, dstPort)
	}()
	return true
}

func (e *Engine) serveUDPDNS(clientConn *gonet.UDPConn) {
	defer clientConn.Close()
	stopClose := context.AfterFunc(e.ctx, func() { _ = clientConn.Close() })
	defer stopClose()

	buf := make([]byte, dnsMaxUDPSize)
	for {
		_ = clientConn.SetReadDeadline(time.Now().Add(udpDNSIdleTimeout))
		n, err := clientConn.Read(buf)
		if err != nil {
			return
		}
		resp, err := e.dns.HandleQuery(e.ctx, buf[:n], false)
		if err != nil || len(resp) == 0 {
			continue
		}
		_ = clientConn.SetWriteDeadline(time.Now().Add(udpDNSIdleTimeout))
		if _, err := clientConn.Write(resp); err != nil {
			return
		}
	}
}

func (e *Engine) serveUDPExit(clientConn *gonet.UDPConn, targetHost string, dstPort uint16) {
	defer clientConn.Close()

	targetAddr, err := exit.TargetAddrFromHostPort(targetHost, dstPort)
	if err != nil {
		e.logf("udp exit invalid target %s:%d: %v", targetHost, dstPort, err)
		return
	}

	sessCtx, sessCancel := context.WithCancel(e.ctx)
	defer sessCancel()

	udpSess, err := e.cfg.Exit.OpenUDP(sessCtx)
	if err != nil {
		if e.ctx.Err() == nil {
			e.logf("udp exit open %s:%d failed: %v", targetHost, dstPort, err)
		}
		return
	}
	defer udpSess.Close()

	e.activeUDP.Add(1)
	e.totalUDP.Add(1)
	defer e.activeUDP.Add(-1)

	stopClose := context.AfterFunc(sessCtx, func() {
		_ = clientConn.Close()
		_ = udpSess.Close()
	})
	defer stopClose()

	idleTimeout := e.cfg.UDPIdleTimeout
	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> Exit
	go func() {
		defer wg.Done()
		defer sessCancel()
		bp := udpCopyBufPool.Get().(*[]byte)
		defer udpCopyBufPool.Put(bp)
		buf := *bp
		for {
			_ = clientConn.SetReadDeadline(time.Now().Add(idleTimeout))
			n, err := clientConn.Read(buf)
			if err != nil {
				return
			}
			if err := udpSess.SendTarget(targetAddr, buf[:n]); err != nil {
				return
			}
		}
	}()

	// Exit -> Client
	go func() {
		defer wg.Done()
		defer sessCancel()
		for {
			rctx, rcancel := context.WithTimeout(sessCtx, idleTimeout)
			_, payload, err := udpSess.Receive(rctx)
			rcancel()
			if err != nil {
				return
			}
			_ = clientConn.SetWriteDeadline(time.Now().Add(idleTimeout))
			if _, err := clientConn.Write(payload); err != nil {
				return
			}
		}
	}()

	wg.Wait()
}

func (e *Engine) serveUDPDirectTarget(clientConn *gonet.UDPConn, dstIP netip.Addr, target string, dstPort uint16) {
	resolvedIP := dstIP
	if e.fakeIPs.Contains(dstIP) {
		ip, err := e.resolveDirectIP(e.ctx, target)
		if err != nil || !ip.IsValid() {
			_ = clientConn.Close()
			return
		}
		resolvedIP = ip
	}
	e.serveUDPDirect(clientConn, resolvedIP, dstPort)
}

func (e *Engine) serveUDPDirect(clientConn *gonet.UDPConn, dstIP netip.Addr, dstPort uint16) {
	defer clientConn.Close()

	network := "udp4"
	if dstIP.Is6() {
		network = "udp6"
	}

	sessCtx, sessCancel := context.WithCancel(e.ctx)
	defer sessCancel()

	pc, err := listenDirectUDP(sessCtx, network, e.cfg.ProtectFD)
	if err != nil {
		if e.ctx.Err() == nil {
			e.logf("udp direct listen %s:%d failed: %v", dstIP, dstPort, err)
		}
		return
	}
	defer pc.Close()

	e.activeUDP.Add(1)
	e.totalUDP.Add(1)
	defer e.activeUDP.Add(-1)

	stopClose := context.AfterFunc(sessCtx, func() {
		_ = clientConn.Close()
		_ = pc.Close()
	})
	defer stopClose()

	dstUDP := net.UDPAddrFromAddrPort(netip.AddrPortFrom(dstIP, dstPort))
	idleTimeout := e.cfg.UDPIdleTimeout

	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> Direct
	go func() {
		defer wg.Done()
		defer sessCancel()
		bp := udpCopyBufPool.Get().(*[]byte)
		defer udpCopyBufPool.Put(bp)
		buf := *bp
		for {
			_ = clientConn.SetReadDeadline(time.Now().Add(idleTimeout))
			n, err := clientConn.Read(buf)
			if err != nil {
				return
			}
			_ = pc.SetWriteDeadline(time.Now().Add(idleTimeout))
			if _, err := pc.WriteTo(buf[:n], dstUDP); err != nil {
				// Oversized UDP datagrams (e.g. QUIC DPLPMTUD probes exceeding
				// physical WAN MTU when local utun MTU is 4064) trigger
				// EMSGSIZE; drop the probe without tearing down the session.
				if errors.Is(err, syscall.EMSGSIZE) {
					continue
				}
				return
			}
		}
	}()

	// Direct -> Client
	go func() {
		defer wg.Done()
		defer sessCancel()
		bp := udpCopyBufPool.Get().(*[]byte)
		defer udpCopyBufPool.Put(bp)
		buf := *bp
		for {
			_ = pc.SetReadDeadline(time.Now().Add(idleTimeout))
			n, _, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_ = clientConn.SetWriteDeadline(time.Now().Add(idleTimeout))
			if _, err := clientConn.Write(buf[:n]); err != nil {
				return
			}
		}
	}()

	wg.Wait()
}
