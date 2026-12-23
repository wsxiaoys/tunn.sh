package tun

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

const (
	fakeIPTTL        = 5
	realIPCacheTTL   = 10 * time.Minute
	realIPCacheLimit = 4096
	dnsUpstreamWait  = 5 * time.Second
	dnsTCPIdleWait   = 10 * time.Second
	dnsMaxUDPSize    = 4096
)

type fakeIPEntry struct {
	domain string
	ip     netip.Addr
}

// fakeIPPool is a thread-safe fixed-capacity LRU allocator for synthetic IPv4
// addresses inside a configured CIDR prefix.
type fakeIPPool struct {
	mu        sync.Mutex
	prefix    netip.Prefix
	dnsAddr   netip.Addr
	localAddr netip.Addr
	networkU  uint32
	bcastU    uint32
	nextU     uint32
	exhausted bool
	capacity  int

	lru      *list.List
	byDomain map[string]*list.Element
	byIP     map[netip.Addr]*list.Element
}

func newFakeIPPool(prefix netip.Prefix, dnsAddr, localAddr netip.Addr, capacity int) (*fakeIPPool, error) {
	prefix = prefix.Masked()
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return nil, errors.New("tun: FakeIPPrefix must be a valid IPv4 prefix")
	}
	if prefix.Bits() >= 31 {
		return nil, errors.New("tun: FakeIPPrefix is too small")
	}
	if capacity <= 0 {
		capacity = DefaultFakeIPPoolSize
	}

	netBytes := prefix.Addr().As4()
	netU := binary.BigEndian.Uint32(netBytes[:])
	hostBits := uint32(32 - prefix.Bits())
	bcastU := netU | ((uint32(1) << hostBits) - 1)

	dnsAddr = dnsAddr.Unmap()
	localAddr = localAddr.Unmap()

	usable := bcastU - netU - 1
	isReservedHost := func(a netip.Addr) bool {
		if !a.IsValid() || !a.Is4() || !prefix.Contains(a) {
			return false
		}
		b := a.As4()
		u := binary.BigEndian.Uint32(b[:])
		return u > netU && u < bcastU
	}
	if isReservedHost(dnsAddr) {
		usable--
	}
	if localAddr != dnsAddr && isReservedHost(localAddr) {
		usable--
	}
	if usable == 0 {
		return nil, errors.New("tun: FakeIPPrefix is too small")
	}

	return &fakeIPPool{
		prefix:    prefix,
		dnsAddr:   dnsAddr,
		localAddr: localAddr,
		networkU:  netU,
		bcastU:    bcastU,
		nextU:     netU + 1,
		capacity:  capacity,
		lru:       list.New(),
		byDomain:  make(map[string]*list.Element),
		byIP:      make(map[netip.Addr]*list.Element),
	}, nil
}

func normalizeDomain(d string) string {
	d = strings.TrimSpace(d)
	d = strings.TrimRight(d, ".")
	return strings.ToLower(d)
}

func u32ToAddr4(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}

// Contains reports whether ip falls within the pool's Fake-IP prefix (excluding
// the virtual DNS and local TUN interface addresses).
func (p *fakeIPPool) Contains(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && ip != p.dnsAddr && ip != p.localAddr && p.prefix.Contains(ip)
}

// Allocate returns the Fake-IP for domain, reusing an existing mapping or
// allocating/evicting in LRU order.
func (p *fakeIPPool) Allocate(domain string) (netip.Addr, bool) {
	dom := normalizeDomain(domain)
	if dom == "" {
		return netip.Addr{}, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if elem, ok := p.byDomain[dom]; ok {
		p.lru.MoveToFront(elem)
		return elem.Value.(*fakeIPEntry).ip, true
	}

	var ip netip.Addr
	if len(p.byIP) < p.capacity && !p.exhausted {
		if cand, ok := p.allocFreshLocked(); ok {
			ip = cand
		}
	}

	if !ip.IsValid() {
		tail := p.lru.Back()
		if tail == nil {
			return netip.Addr{}, false
		}
		old := tail.Value.(*fakeIPEntry)
		delete(p.byDomain, old.domain)
		delete(p.byIP, old.ip)
		p.lru.Remove(tail)
		ip = old.ip
	}

	ent := &fakeIPEntry{domain: dom, ip: ip}
	elem := p.lru.PushFront(ent)
	p.byDomain[dom] = elem
	p.byIP[ip] = elem
	return ip, true
}

func (p *fakeIPPool) allocFreshLocked() (netip.Addr, bool) {
	for p.nextU < p.bcastU {
		cand := u32ToAddr4(p.nextU)
		p.nextU++
		if cand == p.dnsAddr || cand == p.localAddr {
			continue
		}
		if _, used := p.byIP[cand]; used {
			continue
		}
		return cand, true
	}
	p.exhausted = true
	return netip.Addr{}, false
}

// LookupIP reverse-maps a Fake-IP back to its domain name.
func (p *fakeIPPool) LookupIP(ip netip.Addr) (string, bool) {
	ip = ip.Unmap()
	p.mu.Lock()
	defer p.mu.Unlock()

	elem, ok := p.byIP[ip]
	if !ok {
		return "", false
	}
	p.lru.MoveToFront(elem)
	return elem.Value.(*fakeIPEntry).domain, true
}

type realIPEntry struct {
	ip        netip.Addr
	domain    string
	expiresAt time.Time
}

// realIPCache caches real IP -> domain mappings learned from ActionDirect DNS
// responses so subsequent TCP/UDP connections retain domain routing context.
type realIPCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	capacity int
	lru      *list.List
	byIP     map[netip.Addr]*list.Element
}

func newRealIPCache(capacity int, ttl time.Duration) *realIPCache {
	if capacity <= 0 {
		capacity = realIPCacheLimit
	}
	if ttl <= 0 {
		ttl = realIPCacheTTL
	}
	return &realIPCache{
		ttl:      ttl,
		capacity: capacity,
		lru:      list.New(),
		byIP:     make(map[netip.Addr]*list.Element),
	}
}

func (c *realIPCache) Put(ip netip.Addr, domain string) {
	ip = ip.Unmap()
	dom := normalizeDomain(domain)
	if !ip.IsValid() || dom == "" {
		return
	}
	exp := time.Now().Add(c.ttl)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.byIP[ip]; ok {
		ent := elem.Value.(*realIPEntry)
		ent.domain = dom
		ent.expiresAt = exp
		c.lru.MoveToFront(elem)
		return
	}
	if len(c.byIP) >= c.capacity {
		if tail := c.lru.Back(); tail != nil {
			old := tail.Value.(*realIPEntry)
			delete(c.byIP, old.ip)
			c.lru.Remove(tail)
		}
	}
	ent := &realIPEntry{ip: ip, domain: dom, expiresAt: exp}
	c.byIP[ip] = c.lru.PushFront(ent)
}

func (c *realIPCache) Lookup(ip netip.Addr) (string, bool) {
	ip = ip.Unmap()
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.byIP[ip]
	if !ok {
		return "", false
	}
	ent := elem.Value.(*realIPEntry)
	if time.Now().After(ent.expiresAt) {
		delete(c.byIP, ip)
		c.lru.Remove(elem)
		return "", false
	}
	c.lru.MoveToFront(elem)
	return ent.domain, true
}

type dnsHandler struct {
	router      *exitroute.Router
	fakeIPs     *fakeIPPool
	realIPs     *realIPCache
	upstreamDNS string
	protectFD   func(int) error
	exitActive  func() bool
	queries     *atomic.Uint64
	fakeAllocs  *atomic.Uint64
	logf        func(string, ...any)
}

func (h *dnsHandler) log(format string, args ...any) {
	if h != nil && h.logf != nil {
		h.logf(format, args...)
	}
}

func (h *dnsHandler) HandleQuery(ctx context.Context, raw []byte, overTCP bool) ([]byte, error) {
	if h.queries != nil {
		h.queries.Add(1)
	}
	var p dnsmessage.Parser
	hdr, err := p.Start(raw)
	if err != nil {
		return nil, err
	}
	q, err := p.Question()
	if err != nil {
		return buildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, dnsmessage.RCodeFormatError)
	}

	qname := normalizeDomain(q.Name.String())
	action := h.router.Match(qname)
	if action == exitroute.ActionExit && h.exitActive != nil && !h.exitActive() {
		action = exitroute.ActionDirect
	}

	switch action {
	case exitroute.ActionExit, exitroute.ActionNode:
		if q.Type == dnsmessage.TypeA && q.Class == dnsmessage.ClassINET {
			ip, ok := h.fakeIPs.Allocate(qname)
			if !ok {
				h.log("dns fake-ip allocation failed for %s", qname)
				return buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeServerFailure)
			}
			if h.fakeAllocs != nil {
				h.fakeAllocs.Add(1)
			}
			return buildAResponse(hdr, q, ip.As4(), fakeIPTTL)
		}
		// For AAAA and other RR types, return NOERROR empty answer so
		// dual-stack clients cleanly use the IPv4 Fake-IP without stalling.
		return buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeSuccess)

	default: // ActionDirect
		resp, err := h.forwardUpstream(ctx, raw, overTCP)
		if err != nil {
			if ctx.Err() == nil {
				h.log("dns upstream %s query %s failed: %v", h.effectiveUpstreamDNS(), qname, err)
			}
			return buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeServerFailure)
		}
		h.recordDirectAnswers(qname, resp)
		return resp, nil
	}
}

func (h *dnsHandler) forwardUpstream(ctx context.Context, raw []byte, overTCP bool) ([]byte, error) {
	qctx, cancel := context.WithTimeout(ctx, dnsUpstreamWait)
	defer cancel()

	if overTCP {
		return h.forwardUpstreamTCP(qctx, raw)
	}
	return h.forwardUpstreamUDP(qctx, raw)
}

// regionLocalDNS maps split-routing region codes to a local public DNS server
// so bypassed (ActionDirect) traffic for that region resolves against local
// GeoDNS/CDN POPs instead of an overseas default resolver.
var regionLocalDNS = map[uint16]string{
	86: DefaultCNUpstreamDNS,
}

func (h *dnsHandler) effectiveUpstreamDNS() string {
	if h.upstreamDNS != "" {
		return h.upstreamDNS
	}
	if h.router != nil {
		p := h.router.Policy()
		if p.Mode == exitroute.ModeBypass {
			if localDNS, ok := regionLocalDNS[p.Code]; ok && localDNS != "" {
				return localDNS
			}
		}
	}
	return DefaultUpstreamDNS
}

func (h *dnsHandler) forwardUpstreamUDP(ctx context.Context, raw []byte) ([]byte, error) {
	ua, err := net.ResolveUDPAddr("udp", h.effectiveUpstreamDNS())
	if err != nil {
		return nil, err
	}
	network := "udp"
	if ua.IP != nil {
		if ua.IP.To4() != nil {
			network = "udp4"
		} else {
			network = "udp6"
		}
	}
	pc, err := listenDirectUDP(ctx, network, h.protectFD)
	if err != nil {
		return nil, err
	}
	defer pc.Close()

	stopClose := context.AfterFunc(ctx, func() { _ = pc.Close() })
	defer stopClose()

	if dl, ok := ctx.Deadline(); ok {
		_ = pc.SetDeadline(dl)
	}
	if _, err := pc.WriteTo(raw, ua); err != nil {
		return nil, err
	}
	buf := make([]byte, dnsMaxUDPSize)
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func (h *dnsHandler) forwardUpstreamTCP(ctx context.Context, raw []byte) ([]byte, error) {
	conn, err := dialDirectTCP(ctx, h.effectiveUpstreamDNS(), h.protectFD)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := writeDNSMessageTCP(conn, raw); err != nil {
		return nil, err
	}
	return readDNSMessageTCP(conn)
}

func (h *dnsHandler) recordDirectAnswers(qname string, resp []byte) {
	if h.realIPs == nil || qname == "" {
		return
	}
	var p dnsmessage.Parser
	if _, err := p.Start(resp); err != nil {
		return
	}
	if err := p.SkipAllQuestions(); err != nil {
		return
	}
	putIfAllowed := func(ip netip.Addr) {
		if !exit.IsAllowedExitIP(ip) {
			return
		}
		if h.fakeIPs != nil && h.fakeIPs.Contains(ip) {
			return
		}
		h.realIPs.Put(ip, qname)
	}
	for {
		ah, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return
		}
		if err != nil {
			return
		}
		switch ah.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return
			}
			putIfAllowed(netip.AddrFrom4(r.A))
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return
			}
			putIfAllowed(netip.AddrFrom16(r.AAAA))
		default:
			if err := p.SkipAnswer(); err != nil {
				return
			}
		}
	}
}

func (h *dnsHandler) HandleTCPConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(dnsTCPIdleWait))
		req, err := readDNSMessageTCP(conn)
		if err != nil {
			return
		}
		resp, err := h.HandleQuery(ctx, req, true)
		if err != nil || len(resp) == 0 {
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(dnsUpstreamWait))
		if err := writeDNSMessageTCP(conn, resp); err != nil {
			return
		}
	}
}

func readDNSMessageTCP(r io.Reader) ([]byte, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(lenBuf[:]))
	if n == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

func writeDNSMessageTCP(w io.Writer, msg []byte) error {
	if len(msg) > 65535 {
		return errors.New("tun: DNS TCP message too large")
	}
	buf := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(buf[:2], uint16(len(msg)))
	copy(buf[2:], msg)
	_, err := w.Write(buf)
	return err
}

func buildAResponse(reqHdr dnsmessage.Header, q dnsmessage.Question, ip [4]byte, ttl uint32) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              dnsmessage.RCodeSuccess,
	})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	if err := b.AResource(dnsmessage.ResourceHeader{
		Name:  q.Name,
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
		TTL:   ttl,
	}, dnsmessage.AResource{A: ip}); err != nil {
		return nil, err
	}
	return b.Finish()
}

func buildEmptyDNSResponse(reqHdr dnsmessage.Header, q dnsmessage.Question, hasQuestion bool, rcode dnsmessage.RCode) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	b.EnableCompression()
	if hasQuestion {
		if err := b.StartQuestions(); err != nil {
			return nil, err
		}
		if err := b.Question(q); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}
