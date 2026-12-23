package tun

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

const tcpUpstreamDialTimeout = 15 * time.Second

func (e *Engine) resolveTarget(dstIP netip.Addr) (target string, ok bool) {
	if e.fakeIPs.Contains(dstIP) {
		dom, found := e.fakeIPs.LookupIP(dstIP)
		if !found {
			return "", false
		}
		return dom, true
	}
	if exit.IsAllowedExitIP(dstIP) {
		if dom, found := e.realIPs.Lookup(dstIP); found {
			return dom, true
		}
	}
	return dstIP.String(), true
}

func extractNodeName(host string) string {
	h := normalizeDomain(host)
	if strings.HasSuffix(h, naming.TargetSuffix) {
		return strings.TrimSuffix(h, naming.TargetSuffix)
	}
	return h
}

func (e *Engine) handleTCP(r *tcp.ForwarderRequest) {
	if e.ctx.Err() != nil {
		r.Complete(true)
		return
	}

	id := r.ID()
	dstIP := id.Local.Addr().Unmap()
	dstPort := id.Local.Port()
	if !dstIP.IsValid() || dstPort == 0 {
		r.Complete(true)
		return
	}

	// Intercept TCP/53 targeting the virtual DNS IP directly.
	if dstIP == e.cfg.DNSAddr && dstPort == 53 {
		select {
		case e.dnsSem <- struct{}{}:
		default:
			r.Complete(true)
			return
		}
		if !e.tryAddWorker() {
			<-e.dnsSem
			r.Complete(true)
			return
		}
		var wq waiter.Queue
		ep, err := r.CreateEndpoint(&wq)
		if err != nil {
			<-e.dnsSem
			e.wg.Done()
			r.Complete(true)
			return
		}
		r.Complete(false)
		clientConn := gonet.NewTCPConn(&wq, ep)
		go func() {
			defer func() {
				<-e.dnsSem
				e.wg.Done()
			}()
			e.dns.HandleTCPConn(e.ctx, clientConn)
		}()
		return
	}

	select {
	case e.tcpSem <- struct{}{}:
	default:
		e.logfRateLimited(&e.lastTCPLimitLogNS, limitLogInterval, "tcp session limit (%d) reached; rejecting %s:%d", e.cfg.MaxInFlightTCP, dstIP, dstPort)
		r.Complete(true)
		return
	}

	if !e.tryAddWorker() {
		<-e.tcpSem
		r.Complete(true)
		return
	}
	go func() {
		defer e.wg.Done()
		defer func() { <-e.tcpSem }()
		e.serveTCP(r, dstIP, dstPort)
	}()
}

func (e *Engine) serveTCP(r *tcp.ForwarderRequest, dstIP netip.Addr, dstPort uint16) {
	target, ok := e.resolveTarget(dstIP)
	if !ok {
		r.Complete(true)
		return
	}

	action := exitroute.ActionDirect
	if !e.isBypassIP(dstIP) {
		action = e.router.Match(target)
	}
	if action == exitroute.ActionExit && !e.exitActive() {
		action = exitroute.ActionDirect
	}
	dialCtx, dialCancel := context.WithTimeout(e.ctx, tcpUpstreamDialTimeout)
	defer dialCancel()

	var (
		upstream net.Conn
		err      error
	)
	switch action {
	case exitroute.ActionExit:
		if e.cfg.Exit == nil {
			r.Complete(true)
			return
		}
		upstream, err = e.cfg.Exit.DialTCP(dialCtx, target, dstPort)
		if errors.Is(err, exit.ErrNoExitNode) {
			// Exit node was cleared between exitActive() and DialTCP().
			if e.fakeIPs.Contains(dstIP) {
				// Never dial an unroutable Fake-IP directly; fast-RST so
				// the client re-resolves.
				r.Complete(true)
				return
			}
			action = exitroute.ActionDirect
			addr := net.JoinHostPort(dstIP.String(), strconv.Itoa(int(dstPort)))
			dialFn := e.dialDirectTCPFn
			if dialFn == nil {
				dialFn = dialDirectTCP
			}
			upstream, err = dialFn(dialCtx, addr, e.cfg.ProtectFD)
		}
	case exitroute.ActionNode:
		if e.cfg.DialNode == nil {
			r.Complete(true)
			return
		}
		node := extractNodeName(target)
		if node == "" {
			r.Complete(true)
			return
		}
		upstream, err = e.cfg.DialNode(dialCtx, node, dstPort)
	default: // ActionDirect
		// Never dial an unroutable Fake-IP directly (e.g. stale Fake-IP after
		// a live SetRoutePolicy switch or exit node deselection); reject with
		// RST so the client re-resolves.
		if e.fakeIPs.Contains(dstIP) {
			r.Complete(true)
			return
		}
		addr := net.JoinHostPort(dstIP.String(), strconv.Itoa(int(dstPort)))
		dialFn := e.dialDirectTCPFn
		if dialFn == nil {
			dialFn = dialDirectTCP
		}
		upstream, err = dialFn(dialCtx, addr, e.cfg.ProtectFD)
	}
	if err != nil {
		if e.ctx.Err() == nil {
			e.logf("tcp dial %s:%d (%s) failed: %v", target, dstPort, action, err)
		}
		r.Complete(true)
		return
	}

	if e.ctx.Err() != nil {
		_ = upstream.Close()
		r.Complete(true)
		return
	}

	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		_ = upstream.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)

	clientConn := gonet.NewTCPConn(&wq, ep)

	e.activeTCP.Add(1)
	e.totalTCP.Add(1)
	defer e.activeTCP.Add(-1)

	stopClose := context.AfterFunc(e.ctx, func() {
		_ = clientConn.Close()
		_ = upstream.Close()
	})
	defer stopClose()

	defer clientConn.Close()
	defer upstream.Close()

	if action == exitroute.ActionNode {
		portStr := strconv.Itoa(int(dstPort))
		rewrite, unregister := e.registerNodeConnOrigin(target, portStr, clientConn, upstream)
		defer unregister()
		if rewrite {
			httprewrite.SpliceOrRewriteHTTP(clientConn, nil, upstream, httprewrite.NormalizeHost(target), portStr)
			return
		}
	}

	e.spliceTCP(clientConn, upstream)
}

func closeWrite(c net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}

func (e *Engine) spliceTCP(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		bp := e.tcpCopyBufPool.Get().(*[]byte)
		_, _ = io.CopyBuffer(b, a, *bp)
		e.tcpCopyBufPool.Put(bp)
		closeWrite(b)
	}()
	go func() {
		defer wg.Done()
		bp := e.tcpCopyBufPool.Get().(*[]byte)
		_, _ = io.CopyBuffer(a, b, *bp)
		e.tcpCopyBufPool.Put(bp)
		closeWrite(a)
	}()
	wg.Wait()
}
