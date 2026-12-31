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
	"tunn.sh/internal/naming"
)

const (
	fakeIPTTL                  = 5
	realIPCacheTTL             = 10 * time.Minute
	realIPCacheLimit           = 4096
	dnsUpstreamWait            = 5 * time.Second
	dnsUpstreamCooldownTTL     = 30 * time.Second
	dnsUDPHedgeInterval        = 500 * time.Millisecond
	dnsUDPHedgeMaxWait         = 1000 * time.Millisecond
	dnsUDPMaxAttempts          = 4
	dnsTCPIdleWait             = 10 * time.Second
	dnsMaxUDPSize              = 4096
	defaultMaxInFlightDNSTCP   = 256
	defaultMaxInFlightLocalDNS = 256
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

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

func normalizeDNSName(n dnsmessage.Name) string {
	s := n.Data[:n.Length]
	for len(s) > 0 && isASCIIWhitespace(s[0]) {
		s = s[1:]
	}
	for len(s) > 0 && isASCIIWhitespace(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	for len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	if len(s) == 0 {
		return ""
	}
	var buf [255]byte
	for i, b := range s {
		if b >= 0x80 {
			return normalizeDomain(string(n.Data[:n.Length]))
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		buf[i] = b
	}
	return string(buf[:len(s)])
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

type parsedDNSQuery struct {
	hdr   dnsmessage.Header
	q     dnsmessage.Question
	qname string
}

type dnsHandler struct {
	router              *exitroute.Router
	fakeIPs             *fakeIPPool
	realIPs             *realIPCache
	upstreamMu          sync.RWMutex
	upstreamDNS         string
	upstreamDNSList     []string
	upstreamEpoch       uint64
	deprioritized       map[string]time.Time
	dnsAddr             netip.Addr
	localAddr           netip.Addr
	upstreamSem         chan struct{}
	protectFD           func(int) error
	exitActive          func() bool
	queries             *atomic.Uint64
	fakeAllocs          *atomic.Uint64
	logf                func(string, ...any)
	udpHedgeInterval    time.Duration
	upstreamCooldownTTL time.Duration
	nowFn               func() time.Time
	listenDirectUDPFn   func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error)
	dialDirectTCPFn     func(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error)
}

func (h *dnsHandler) log(format string, args ...any) {
	if h != nil && h.logf != nil {
		h.logf(format, args...)
	}
}

// handleLocal parses raw and immediately serves in-memory Fake-IP (ActionExit
// / ActionNode) or malformed queries without acquiring upstreamSem. When the
// query requires upstream forwarding (ActionDirect), handled is false and
// direct contains the parsed question metadata.
func (h *dnsHandler) handleLocal(raw []byte) (resp []byte, direct *parsedDNSQuery, handled bool, err error) {
	if h.queries != nil {
		h.queries.Add(1)
	}
	var p dnsmessage.Parser
	hdr, err := p.Start(raw)
	if err != nil {
		return nil, nil, true, err
	}
	if hdr.Response {
		return nil, nil, true, nil
	}
	q, err := p.Question()
	if err != nil {
		resp, berr := buildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, dnsmessage.RCodeFormatError)
		return resp, nil, true, berr
	}

	qname := normalizeDNSName(q.Name)
	action := h.router.Match(qname)
	if action == exitroute.ActionExit && h.exitActive != nil && !h.exitActive() {
		action = exitroute.ActionDirect
	}

	switch action {
	case exitroute.ActionNode:
		if _, ok := naming.ParseTunnHost(qname); !ok {
			resp, berr := buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeNameError)
			return resp, nil, true, berr
		}
		fallthrough
	case exitroute.ActionExit:
		if q.Type == dnsmessage.TypeA && q.Class == dnsmessage.ClassINET {
			ip, ok := h.fakeIPs.Allocate(qname)
			if !ok {
				h.log("dns fake-ip allocation failed for %s", qname)
				resp, berr := buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeServerFailure)
				return resp, nil, true, berr
			}
			if h.fakeAllocs != nil {
				h.fakeAllocs.Add(1)
			}
			resp, berr := buildAResponse(hdr, q, ip.As4(), fakeIPTTL)
			return resp, nil, true, berr
		}
		// For AAAA and other RR types, return NOERROR empty answer so
		// dual-stack clients cleanly use the IPv4 Fake-IP without stalling.
		resp, berr := buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeSuccess)
		return resp, nil, true, berr

	default: // ActionDirect
		return nil, &parsedDNSQuery{hdr: hdr, q: q, qname: qname}, false, nil
	}
}

func (h *dnsHandler) handleDirect(ctx context.Context, parsed *parsedDNSQuery, raw []byte, overTCP bool) ([]byte, error) {
	resp, err := h.forwardUpstream(ctx, raw, overTCP)
	if err != nil {
		if ctx.Err() == nil {
			h.log("dns upstream %s query %s failed: %v", strings.Join(h.effectiveUpstreamDNSServers(), ","), parsed.qname, err)
		}
		return buildEmptyDNSResponse(parsed.hdr, parsed.q, true, dnsmessage.RCodeServerFailure)
	}
	h.recordDirectAnswers(parsed.qname, resp)
	return resp, nil
}

func (h *dnsHandler) HandleQuery(ctx context.Context, raw []byte, overTCP bool) ([]byte, error) {
	resp, direct, handled, err := h.handleLocal(raw)
	if handled {
		return resp, err
	}
	if h.upstreamSem != nil {
		select {
		case h.upstreamSem <- struct{}{}:
			defer func() { <-h.upstreamSem }()
		default:
			return buildEmptyDNSResponse(direct.hdr, direct.q, true, dnsmessage.RCodeServerFailure)
		}
	}
	return h.handleDirect(ctx, direct, raw, overTCP)
}

func (h *dnsHandler) forwardUpstream(ctx context.Context, raw []byte, overTCP bool) ([]byte, error) {
	qctx, cancel := context.WithTimeout(ctx, dnsUpstreamWait)
	defer cancel()

	if overTCP {
		return h.forwardUpstreamTCP(qctx, raw)
	}
	return h.forwardUpstreamUDP(qctx, raw)
}

var (
	defaultUpstreamDNSList = []string{
		DefaultUpstreamDNS,
		DefaultUpstreamDNSV6,
		"8.8.8.8:53",
		"[2001:4860:4860::8888]:53",
	}
	defaultCNUpstreamDNSList = []string{
		DefaultCNUpstreamDNS,
		DefaultCNUpstreamDNSV6,
		"119.29.29.29:53",
		"[2402:4e00::]:53",
	}
)

// regionLocalDNSList maps split-routing region codes to dual-stack local public
// DNS servers so bypassed (ActionDirect) traffic for that region resolves
// against local GeoDNS/CDN POPs over both IPv4 and IPv6.
var regionLocalDNSList = map[uint16][]string{
	86: defaultCNUpstreamDNSList,
}

func (h *dnsHandler) policyDefaultUpstreamDNSServers() []string {
	if h != nil && h.router != nil {
		p := h.router.Policy()
		if p.Mode == exitroute.ModeBypass {
			if localDNS, ok := regionLocalDNSList[p.Code]; ok && len(localDNS) > 0 {
				return localDNS
			}
		}
	}
	return defaultUpstreamDNSList
}

func (h *dnsHandler) isLoopUpstreamIP(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	if !ip.IsValid() || ip.IsUnspecified() {
		return true
	}
	if h != nil {
		if h.dnsAddr.IsValid() && ip == h.dnsAddr.Unmap() {
			return true
		}
		if h.localAddr.IsValid() && ip == h.localAddr.Unmap() {
			return true
		}
	}
	return false
}

func (h *dnsHandler) normalizeUpstreamEntry(raw string) (string, bool) {
	entry := strings.TrimSpace(raw)
	if entry == "" {
		return "", false
	}
	if ip, err := netip.ParseAddr(entry); err == nil {
		ip = ip.Unmap()
		if h.isLoopUpstreamIP(ip) {
			return "", false
		}
		return net.JoinHostPort(ip.String(), "53"), true
	}
	if len(entry) >= 2 && entry[0] == '[' && entry[len(entry)-1] == ']' {
		if ip, err := netip.ParseAddr(entry[1 : len(entry)-1]); err == nil {
			ip = ip.Unmap()
			if h.isLoopUpstreamIP(ip) {
				return "", false
			}
			return net.JoinHostPort(ip.String(), "53"), true
		}
	}
	if host, port, err := net.SplitHostPort(entry); err == nil {
		if strings.TrimSpace(host) == "" {
			return "", false
		}
		if port == "" {
			port = "53"
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			ip = ip.Unmap()
			if h.isLoopUpstreamIP(ip) {
				return "", false
			}
			return net.JoinHostPort(ip.String(), port), true
		}
		return net.JoinHostPort(host, port), true
	}
	return entry, true
}

func (h *dnsHandler) now() time.Time {
	if h != nil && h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *dnsHandler) cooldownTTL() time.Duration {
	if h != nil && h.upstreamCooldownTTL > 0 {
		return h.upstreamCooldownTTL
	}
	return dnsUpstreamCooldownTTL
}

func (h *dnsHandler) SetUpstreamDNS(raw string) {
	if h == nil {
		return
	}
	h.upstreamMu.Lock()
	h.upstreamDNS = strings.TrimSpace(raw)
	h.upstreamDNSList = nil
	h.upstreamEpoch++
	clear(h.deprioritized)
	h.upstreamMu.Unlock()
}

func (h *dnsHandler) ResetUpstreamHealth() {
	if h == nil {
		return
	}
	h.upstreamMu.Lock()
	h.upstreamEpoch++
	clear(h.deprioritized)
	h.upstreamMu.Unlock()
}

func (h *dnsHandler) recordUpstreamOutcome(epoch uint64, winner string, failed []string) {
	if h == nil {
		return
	}
	now := h.now()
	if len(failed) == 0 {
		h.upstreamMu.RLock()
		stale := h.upstreamEpoch != epoch
		_, wasDep := h.deprioritized[winner]
		h.upstreamMu.RUnlock()
		if stale || !wasDep {
			return
		}
		h.upstreamMu.Lock()
		if h.upstreamEpoch == epoch {
			delete(h.deprioritized, winner)
		}
		h.upstreamMu.Unlock()
		return
	}
	exp := now.Add(h.cooldownTTL())
	h.upstreamMu.Lock()
	if h.upstreamEpoch == epoch {
		if h.deprioritized == nil {
			h.deprioritized = make(map[string]time.Time, len(failed))
		}
		for srv, prevExp := range h.deprioritized {
			if !now.Before(prevExp) {
				delete(h.deprioritized, srv)
			}
		}
		delete(h.deprioritized, winner)
		for _, srv := range failed {
			if srv != "" && srv != winner {
				h.deprioritized[srv] = exp
			}
		}
	}
	h.upstreamMu.Unlock()
}

func (h *dnsHandler) effectiveUpstreamDNSServers() []string {
	servers, _ := h.effectiveUpstreamDNSServersWithEpoch()
	return servers
}

func (h *dnsHandler) effectiveUpstreamDNSServersWithEpoch() ([]string, uint64) {
	var (
		rawEntries  []string
		epoch       uint64
		depSnapshot map[string]struct{}
	)
	if h != nil {
		now := h.now()
		h.upstreamMu.RLock()
		epoch = h.upstreamEpoch
		if h.upstreamDNS != "" {
			rawEntries = append(rawEntries, strings.Split(h.upstreamDNS, ",")...)
		}
		rawEntries = append(rawEntries, h.upstreamDNSList...)
		for srv, exp := range h.deprioritized {
			if now.Before(exp) {
				if depSnapshot == nil {
					depSnapshot = make(map[string]struct{}, len(h.deprioritized))
				}
				depSnapshot[srv] = struct{}{}
			}
		}
		h.upstreamMu.RUnlock()
	}

	appendDefaults := false
	out := make([]string, 0, len(rawEntries)+4)
	seen := make(map[string]struct{}, len(rawEntries)+4)
	addServer := func(addr string) {
		if _, dup := seen[addr]; dup {
			return
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}

	for _, raw := range rawEntries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(trimmed, "default") {
			appendDefaults = true
			continue
		}
		if norm, ok := h.normalizeUpstreamEntry(trimmed); ok {
			addServer(norm)
		}
	}

	if len(out) == 0 || appendDefaults {
		for _, def := range h.policyDefaultUpstreamDNSServers() {
			if norm, ok := h.normalizeUpstreamEntry(def); ok {
				addServer(norm)
			}
		}
	}

	if len(depSnapshot) > 0 && len(out) > 1 {
		healthy := make([]string, 0, len(out))
		demoted := make([]string, 0, len(depSnapshot))
		for _, srv := range out {
			if _, isDep := depSnapshot[srv]; isDep {
				demoted = append(demoted, srv)
			} else {
				healthy = append(healthy, srv)
			}
		}
		out = append(healthy, demoted...)
	}
	return out, epoch
}

func (h *dnsHandler) effectiveUpstreamDNS() string {
	servers := h.effectiveUpstreamDNSServers()
	if len(servers) == 0 {
		return DefaultUpstreamDNS
	}
	return servers[0]
}

func (h *dnsHandler) exchangeUpstreamUDP(ctx context.Context, server string, raw []byte) ([]byte, error) {
	ua, err := net.ResolveUDPAddr("udp", server)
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
	listenFn := h.listenDirectUDPFn
	if listenFn == nil {
		listenFn = listenDirectUDP
	}
	pc, err := listenFn(ctx, network, h.protectFD)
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
	for {
		n, raddr, err := pc.ReadFrom(buf)
		if err != nil {
			return nil, err
		}
		if !udpAddrMatches(raddr, ua) {
			continue
		}
		if !isMatchingDNSResponse(buf[:n], raw) {
			continue
		}
		resp := make([]byte, n)
		copy(resp, buf[:n])
		return resp, nil
	}
}

func udpAddrMatches(got net.Addr, want *net.UDPAddr) bool {
	if got == nil || want == nil {
		return false
	}
	wantAP := want.AddrPort()
	if !wantAP.IsValid() {
		return false
	}
	var gotAP netip.AddrPort
	if ga, ok := got.(*net.UDPAddr); ok {
		gotAP = ga.AddrPort()
	} else if parsed, err := netip.ParseAddrPort(got.String()); err == nil {
		gotAP = parsed
	} else {
		return false
	}
	return gotAP.IsValid() && gotAP.Addr().Unmap() == wantAP.Addr().Unmap() && gotAP.Port() == wantAP.Port()
}

func isMatchingDNSResponse(resp, query []byte) bool {
	if len(resp) < 12 {
		return false
	}
	// Require QR=1 (response bit set) so reflected queries are ignored.
	if (resp[2] & 0x80) == 0 {
		return false
	}
	if len(query) >= 2 && (resp[0] != query[0] || resp[1] != query[1]) {
		return false
	}
	return true
}

func isFailoverDNSRCode(resp []byte) bool {
	if len(resp) < 12 {
		return false
	}
	rcode := dnsmessage.RCode(resp[3] & 0x0f)
	return rcode == dnsmessage.RCodeServerFailure || rcode == dnsmessage.RCodeRefused
}

func tcpAttemptContext(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if remaining <= 1 {
		return ctx, func() {}
	}
	rem := dnsUpstreamWait
	if dl, ok := ctx.Deadline(); ok {
		rem = time.Until(dl)
		if rem <= 0 {
			return ctx, func() {}
		}
	}
	budget := rem / time.Duration(remaining)
	if budget < 200*time.Millisecond && rem > 200*time.Millisecond {
		budget = 200 * time.Millisecond
	}
	return context.WithTimeout(ctx, budget)
}

func (h *dnsHandler) forwardUpstreamUDP(ctx context.Context, raw []byte) ([]byte, error) {
	servers, epoch := h.effectiveUpstreamDNSServersWithEpoch()
	if len(servers) == 0 {
		return nil, errors.New("tun: no upstream DNS servers configured")
	}
	hedgeInterval := h.udpHedgeInterval
	if hedgeInterval <= 0 {
		hedgeInterval = dnsUDPHedgeInterval
	}

	maxAttempts := len(servers)
	if maxAttempts < dnsUDPMaxAttempts {
		maxAttempts = dnsUDPMaxAttempts
	}
	if len(servers) == 1 && maxAttempts > 3 {
		maxAttempts = 3
	}
	if maxAttempts > 6 {
		maxAttempts = 6
	}

	qctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	type udpAttemptResult struct {
		serverIdx int
		resp      []byte
		err       error
		elapsed   time.Duration
	}
	resCh := make(chan udpAttemptResult, maxAttempts)
	syncFailed := make([]bool, len(servers))
	failed := make([]bool, len(servers))

	launchServer := func(serverIdx int) {
		srv := servers[serverIdx]
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			resp, err := h.exchangeUpstreamUDP(qctx, srv, raw)
			resCh <- udpAttemptResult{
				serverIdx: serverIdx,
				resp:      resp,
				err:       err,
				elapsed:   time.Since(start),
			}
		}()
	}

	nextRetryCursor := 0
	pickRetryServer := func() int {
		for i := 0; i < len(servers); i++ {
			idx := (nextRetryCursor + i) % len(servers)
			if !syncFailed[idx] {
				nextRetryCursor = (idx + 1) % len(servers)
				return idx
			}
		}
		return -1
	}

	launched := 0
	inFlight := 0
	var (
		lastErr      error
		fallbackResp []byte
	)

	launchServer(0)
	launched = 1
	inFlight = 1

	nextHedgeDelay := hedgeInterval
	hedgeTimer := time.NewTimer(nextHedgeDelay)
	defer hedgeTimer.Stop()
	hedgeCh := hedgeTimer.C

	resetHedge := func(d time.Duration) {
		if !hedgeTimer.Stop() {
			select {
			case <-hedgeTimer.C:
			default:
			}
		}
		hedgeTimer.Reset(d)
		hedgeCh = hedgeTimer.C
	}

	syncFailThreshold := hedgeInterval / 4
	if syncFailThreshold <= 0 {
		syncFailThreshold = 10 * time.Millisecond
	}

	for inFlight > 0 {
		select {
		case <-ctx.Done():
			if fallbackResp != nil {
				return fallbackResp, nil
			}
			return nil, ctx.Err()
		case res := <-resCh:
			inFlight--
			if res.err == nil {
				if !isFailoverDNSRCode(res.resp) {
					var demote []string
					for i := 0; i < len(servers); i++ {
						if i == res.serverIdx {
							continue
						}
						if failed[i] || i < res.serverIdx {
							demote = append(demote, servers[i])
						}
					}
					h.recordUpstreamOutcome(epoch, servers[res.serverIdx], demote)
					return res.resp, nil
				}
				if fallbackResp == nil {
					fallbackResp = res.resp
				}
				failed[res.serverIdx] = true
				syncFailed[res.serverIdx] = true
			} else {
				lastErr = res.err
				failed[res.serverIdx] = true
				if res.elapsed < syncFailThreshold {
					syncFailed[res.serverIdx] = true
				}
			}
			// Advance immediately to the next untried distinct server on
			// synchronous failure or SERVFAIL/REFUSED failover.
			if inFlight == 0 && launched < len(servers) {
				launchServer(launched)
				launched++
				inFlight++
				nextHedgeDelay = hedgeInterval
				resetHedge(nextHedgeDelay)
			}
		case <-hedgeCh:
			if launched < len(servers) {
				launchServer(launched)
				launched++
				inFlight++
			} else if launched < maxAttempts {
				if retryIdx := pickRetryServer(); retryIdx >= 0 {
					launchServer(retryIdx)
					launched++
					inFlight++
				} else {
					hedgeCh = nil
					continue
				}
			} else {
				hedgeCh = nil
				continue
			}
			if launched < maxAttempts {
				nextHedgeDelay += hedgeInterval / 2
				if nextHedgeDelay > dnsUDPHedgeMaxWait {
					nextHedgeDelay = dnsUDPHedgeMaxWait
				}
				hedgeTimer.Reset(nextHedgeDelay)
			} else {
				hedgeCh = nil
			}
		}
	}
	if fallbackResp != nil {
		return fallbackResp, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("tun: upstream DNS query failed")
}

func (h *dnsHandler) forwardUpstreamTCP(ctx context.Context, raw []byte) ([]byte, error) {
	servers, epoch := h.effectiveUpstreamDNSServersWithEpoch()
	if len(servers) == 0 {
		return nil, errors.New("tun: no upstream DNS servers configured")
	}
	dialFn := h.dialDirectTCPFn
	if dialFn == nil {
		dialFn = func(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error) {
			return dialDirectTCPRaw(ctx, "tcp", addr, protectFD)
		}
	}
	var (
		lastErr      error
		fallbackResp []byte
	)
	for i, srv := range servers {
		if ctx.Err() != nil {
			if fallbackResp != nil {
				return fallbackResp, nil
			}
			return nil, ctx.Err()
		}
		attemptCtx, attemptCancel := tcpAttemptContext(ctx, len(servers)-i)
		conn, err := dialFn(attemptCtx, srv, h.protectFD)
		if err != nil {
			attemptCancel()
			lastErr = err
			continue
		}
		resp, err := exchangeDNSConnTCP(attemptCtx, conn, raw)
		_ = conn.Close()
		attemptCancel()
		if err != nil {
			lastErr = err
			continue
		}
		if isFailoverDNSRCode(resp) {
			if fallbackResp == nil {
				fallbackResp = resp
			}
			continue
		}
		h.recordUpstreamOutcome(epoch, srv, servers[:i])
		return resp, nil
	}
	if fallbackResp != nil {
		return fallbackResp, nil
	}
	return nil, lastErr
}

func exchangeDNSConnTCP(ctx context.Context, conn net.Conn, raw []byte) ([]byte, error) {
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := writeDNSMessageTCP(conn, raw); err != nil {
		return nil, err
	}
	resp, err := readDNSMessageTCP(conn)
	if err != nil {
		return nil, err
	}
	if !isMatchingDNSResponse(resp, raw) {
		return nil, errors.New("tun: invalid upstream TCP DNS response")
	}
	return resp, nil
}

// directDNSUDPConn adapts dnsHandler.forwardUpstreamUDP to net.Conn +
// net.PacketConn so net.Resolver (PreferGo: true) runs dnsPacketRoundTrip with
// the engine's full dual-stack upstream list and bounded UDP retry/hedging.
type directDNSUDPConn struct {
	ctx      context.Context
	dns      *dnsHandler
	mu       sync.Mutex
	deadline time.Time
	resp     []byte
	readDone bool
	cancel   context.CancelFunc
	closed   bool
}

var (
	_ net.Conn       = (*directDNSUDPConn)(nil)
	_ net.PacketConn = (*directDNSUDPConn)(nil)
)

func newDirectDNSUDPConn(ctx context.Context, dns *dnsHandler) *directDNSUDPConn {
	if ctx == nil {
		ctx = context.Background()
	}
	return &directDNSUDPConn{ctx: ctx, dns: dns}
}

func (c *directDNSUDPConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	dl := c.deadline
	baseCtx := c.ctx
	var reqCtx context.Context
	var cancel context.CancelFunc
	if !dl.IsZero() {
		reqCtx, cancel = context.WithDeadline(baseCtx, dl)
	} else {
		reqCtx, cancel = context.WithTimeout(baseCtx, dnsUpstreamWait)
	}
	c.cancel = cancel
	c.mu.Unlock()

	defer func() {
		cancel()
		c.mu.Lock()
		c.cancel = nil
		c.mu.Unlock()
	}()

	resp, err := c.dns.forwardUpstreamUDP(reqCtx, p)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	c.resp = resp
	c.readDone = false
	c.mu.Unlock()
	return len(p), nil
}

func (c *directDNSUDPConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.readDone || len(c.resp) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.resp)
	c.readDone = true
	return n, nil
}

func (c *directDNSUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.Read(p)
	return n, c.RemoteAddr(), err
}

func (c *directDNSUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return c.Write(p)
}

func (c *directDNSUDPConn) Close() error {
	c.mu.Lock()
	c.closed = true
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (c *directDNSUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
}
func (c *directDNSUDPConn) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53}
}

func (c *directDNSUDPConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *directDNSUDPConn) SetReadDeadline(t time.Time) error  { return c.SetDeadline(t) }
func (c *directDNSUDPConn) SetWriteDeadline(t time.Time) error { return c.SetDeadline(t) }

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
	// Exact wire capacity: 12B header + question name (<= Length+1) + 4B QTYPE/QCLASS + 16B compressed A RR.
	buf := make([]byte, 0, 12+int(q.Name.Length)+1+4+16)
	b := dnsmessage.NewBuilder(buf, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              dnsmessage.RCodeSuccess,
	})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	buf, err := b.Finish()
	if err != nil {
		return nil, err
	}
	// Set ANCOUNT = 1 and append the A answer RR matching dnsmessage.Builder + EnableCompression().
	buf[6], buf[7] = 0, 1
	if q.Name.Length == 1 && q.Name.Data[0] == '.' {
		buf = append(buf, 0x00)
	} else {
		buf = append(buf, 0xc0, 0x0c)
	}
	buf = append(buf,
		0x00, 0x01, // TypeA
		0x00, 0x01, // ClassINET
		byte(ttl>>24), byte(ttl>>16), byte(ttl>>8), byte(ttl),
		0x00, 0x04, // RDLEN
		ip[0], ip[1], ip[2], ip[3],
	)
	return buf, nil
}

func buildEmptyDNSResponse(reqHdr dnsmessage.Header, q dnsmessage.Question, hasQuestion bool, rcode dnsmessage.RCode) ([]byte, error) {
	capNeed := 12
	if hasQuestion {
		capNeed += int(q.Name.Length) + 1 + 4
	}
	buf := make([]byte, 0, capNeed)
	b := dnsmessage.NewBuilder(buf, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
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
