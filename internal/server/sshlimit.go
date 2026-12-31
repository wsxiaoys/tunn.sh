package server

import (
	"container/list"
	"net"
	"net/netip"
	"sync"
	"time"

	proxyproto "github.com/pires/go-proxyproto"
	"golang.org/x/time/rate"

	"tunn.sh/internal/metrics"
)

const (
	// defaultSSHHandshakeTimeout bounds the SSH transport handshake (banner,
	// key exchange, and authentication) on both :22 TCP and :443 WebSocket
	// connections so slow or stalled clients cannot pin goroutines indefinitely.
	defaultSSHHandshakeTimeout = 15 * time.Second

	// Pre-handshake TCP connection limits for the SSH front door.
	defaultSSHMaxConns       = 1024
	defaultSSHMaxUnauthConns = 256
	defaultSSHMaxConnsPerIP  = 32
	defaultSSHRatePerIP      = rate.Limit(4) // 4 new connections/sec per IP bucket
	defaultSSHBurstPerIP     = 8
	defaultSSHMaxIPs         = 16384

	// defaultProxyHeaderTimeout bounds reading the HAProxy PROXY header when
	// Config.SSHProxyProtocol is enabled.
	defaultProxyHeaderTimeout = 5 * time.Second

	// In-memory rate limits for creating new rooms from unknown public keys
	// in shell().
	defaultRoomCreateRatePerIP   = rate.Limit(5.0 / 3600.0) // 5/hour (1 every 12m)
	defaultRoomCreateBurstPerIP  = 5
	defaultRoomCreateRateGlobal  = rate.Limit(30.0 / 60.0) // 30/minute (1 every 2s)
	defaultRoomCreateBurstGlobal = 30
	defaultRoomCreateMaxIPs      = 16384

	// In-memory rate limits for OIDC enrollment attempts in cmdOIDC().
	defaultOIDCRatePerIP   = rate.Limit(20.0 / 60.0) // 20/minute per IP bucket
	defaultOIDCBurstPerIP  = 20
	defaultOIDCRateGlobal  = rate.Limit(120.0 / 60.0) // 120/minute per edge
	defaultOIDCBurstGlobal = 120
	defaultOIDCMaxIPs      = 16384
)

// ipBucket converts a net.Addr into a rate-limiting prefix:
//   - IPv4 (including IPv4-mapped IPv6) -> /32
//   - IPv6 -> /64
//
// It returns (prefix, isLoopback, ok). Nil or unparseable addresses return
// ok=false without panicking.
func ipBucket(addr net.Addr) (netip.Prefix, bool, bool) {
	if addr == nil {
		return netip.Prefix{}, false, false
	}
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.TCPAddr:
		if a == nil {
			return netip.Prefix{}, false, false
		}
		var ok bool
		ip, ok = netip.AddrFromSlice(a.IP)
		if !ok {
			return netip.Prefix{}, false, false
		}
	case *net.UDPAddr:
		if a == nil {
			return netip.Prefix{}, false, false
		}
		var ok bool
		ip, ok = netip.AddrFromSlice(a.IP)
		if !ok {
			return netip.Prefix{}, false, false
		}
	default:
		s := addr.String()
		if ap, err := netip.ParseAddrPort(s); err == nil {
			ip = ap.Addr()
		} else if host, _, err := net.SplitHostPort(s); err == nil {
			ip, err = netip.ParseAddr(host)
			if err != nil {
				return netip.Prefix{}, false, false
			}
		} else {
			ip, err = netip.ParseAddr(s)
			if err != nil {
				return netip.Prefix{}, false, false
			}
		}
	}

	ip = ip.WithZone("").Unmap()
	if !ip.IsValid() {
		return netip.Prefix{}, false, false
	}
	if ip.Is4() {
		return netip.PrefixFrom(ip, 32), ip.IsLoopback(), true
	}
	return netip.PrefixFrom(ip, 64).Masked(), ip.IsLoopback(), true
}

// ── SSH connection limiter ─────────────────────────────────────────────────

type sshConnLimitConfig struct {
	maxConns       int
	maxUnauthConns int
	maxConnsPerIP  int
	ratePerIP      rate.Limit
	burstPerIP     int
	maxEntries     int
	exemptLoopback bool
	now            func() time.Time
}

type sshIPEntry struct {
	prefix  netip.Prefix
	active  int
	limiter *rate.Limiter
}

type sshConnLimiter struct {
	mu             sync.Mutex
	maxConns       int
	maxUnauthConns int
	maxConnsPerIP  int
	ratePerIP      rate.Limit
	burstPerIP     int
	maxEntries     int
	exemptLoopback bool
	now            func() time.Time

	active       int
	unauthActive int
	entries      map[netip.Prefix]*list.Element
	lru          *list.List // front = most recently used, back = least recently used
}

func newSSHConnLimiter(cfg sshConnLimitConfig) *sshConnLimiter {
	if cfg.maxConns <= 0 {
		cfg.maxConns = defaultSSHMaxConns
	}
	if cfg.maxUnauthConns <= 0 {
		cfg.maxUnauthConns = defaultSSHMaxUnauthConns
	}
	if cfg.maxConnsPerIP <= 0 {
		cfg.maxConnsPerIP = defaultSSHMaxConnsPerIP
	}
	if cfg.ratePerIP <= 0 {
		cfg.ratePerIP = defaultSSHRatePerIP
	}
	if cfg.burstPerIP <= 0 {
		cfg.burstPerIP = defaultSSHBurstPerIP
	}
	if cfg.maxEntries <= 0 {
		cfg.maxEntries = defaultSSHMaxIPs
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &sshConnLimiter{
		maxConns:       cfg.maxConns,
		maxUnauthConns: cfg.maxUnauthConns,
		maxConnsPerIP:  cfg.maxConnsPerIP,
		ratePerIP:      cfg.ratePerIP,
		burstPerIP:     cfg.burstPerIP,
		maxEntries:     cfg.maxEntries,
		exemptLoopback: cfg.exemptLoopback,
		now:            cfg.now,
		entries:        make(map[netip.Prefix]*list.Element),
		lru:            list.New(),
	}
}

func defaultSSHConnLimiter() *sshConnLimiter {
	return newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       defaultSSHMaxConns,
		maxUnauthConns: defaultSSHMaxUnauthConns,
		maxConnsPerIP:  defaultSSHMaxConnsPerIP,
		ratePerIP:      defaultSSHRatePerIP,
		burstPerIP:     defaultSSHBurstPerIP,
		maxEntries:     defaultSSHMaxIPs,
		exemptLoopback: true,
	})
}

func (l *sshConnLimiter) admitUnauth() bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unauthActive >= l.maxUnauthConns {
		return false
	}
	l.unauthActive++
	return true
}

func (l *sshConnLimiter) releaseUnauth() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unauthActive > 0 {
		l.unauthActive--
	}
}

func (l *sshConnLimiter) unauthCount() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unauthActive
}

func (l *sshConnLimiter) admitGlobal() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= l.maxConns {
		return false
	}
	l.active++
	return true
}

func (l *sshConnLimiter) admitIP(addr net.Addr) (*sshIPEntry, bool) {
	prefix, isLoopback, valid := ipBucket(addr)
	if !valid || (l.exemptLoopback && isLoopback) {
		return nil, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.admitIPLocked(prefix)
}

func (l *sshConnLimiter) admitAll(addr net.Addr) (*sshIPEntry, bool) {
	prefix, isLoopback, valid := ipBucket(addr)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= l.maxConns {
		return nil, false
	}
	if !valid || (l.exemptLoopback && isLoopback) {
		l.active++
		return nil, true
	}
	ent, ok := l.admitIPLocked(prefix)
	if !ok {
		return nil, false
	}
	l.active++
	return ent, true
}

func (l *sshConnLimiter) admitIPLocked(prefix netip.Prefix) (*sshIPEntry, bool) {
	now := l.now()
	if elem, exists := l.entries[prefix]; exists {
		ent := elem.Value.(*sshIPEntry)
		l.lru.MoveToFront(elem)
		if ent.active >= l.maxConnsPerIP {
			return nil, false
		}
		if !ent.limiter.AllowN(now, 1) {
			return nil, false
		}
		ent.active++
		return ent, true
	}

	lim := rate.NewLimiter(l.ratePerIP, l.burstPerIP)
	if !lim.AllowN(now, 1) {
		return nil, false
	}

	if len(l.entries) >= l.maxEntries {
		evicted := false
		for e := l.lru.Back(); e != nil; e = e.Prev() {
			cand := e.Value.(*sshIPEntry)
			if cand.active == 0 {
				l.lru.Remove(e)
				delete(l.entries, cand.prefix)
				evicted = true
				break
			}
		}
		if !evicted {
			// All tracked entries currently have active connections (only
			// possible when maxEntries <= maxConns, e.g. in a small-cap test).
			// Admit without inserting so the table stays bounded and release
			// cannot underflow.
			return nil, true
		}
	}

	ent := &sshIPEntry{
		prefix:  prefix,
		active:  1,
		limiter: lim,
	}
	l.entries[prefix] = l.lru.PushFront(ent)
	return ent, true
}

func (l *sshConnLimiter) release(ent *sshIPEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active > 0 {
		l.active--
	}
	if ent != nil && ent.active > 0 {
		ent.active--
	}
}

func (l *sshConnLimiter) releaseIPOnly(ent *sshIPEntry) {
	if ent == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ent.active > 0 {
		ent.active--
	}
}

// trackedConn holds a global (and optional per-IP) concurrency slot in
// sshConnLimiter and releases it exactly once on Close.
type trackedConn struct {
	net.Conn
	limiter     *sshConnLimiter
	metrics     *metrics.Metrics
	activeLabel string // defaults to "tcp22" when empty

	mu         sync.Mutex
	entry      *sshIPEntry
	deferredIP bool
	closed     bool
	closeOnce  sync.Once
}

func (c *trackedConn) needsDeferredIP() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deferredIP && !c.closed
}

func (c *trackedConn) admitDeferredIP(remoteAddr net.Addr) bool {
	c.mu.Lock()
	if c.closed || !c.deferredIP {
		ok := !c.closed
		c.mu.Unlock()
		return ok
	}
	c.deferredIP = false
	c.mu.Unlock()

	ent, ok := c.limiter.admitIP(remoteAddr)
	if !ok {
		return false
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.limiter.releaseIPOnly(ent)
		return false
	}
	c.entry = ent
	c.mu.Unlock()
	return true
}

func (c *trackedConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		ent := c.entry
		c.entry = nil
		c.mu.Unlock()
		c.limiter.release(ent)
		label := c.activeLabel
		if label == "" {
			label = "tcp22"
		}
		c.metrics.DecSSHConnsActive(label)
		err = c.Conn.Close()
	})
	return err
}

// sshLimitListener enforces global and (when not deferred to PROXY header
// parsing) per-IP connection limits inside Accept().
type sshLimitListener struct {
	net.Listener
	limiter    *sshConnLimiter
	metrics    *metrics.Metrics
	deferredIP bool
}

func (l *sshLimitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.deferredIP {
			if !l.limiter.admitGlobal() {
				l.metrics.IncSSHConnRejected("sshlimit")
				_ = conn.Close()
				continue
			}
			l.metrics.IncSSHConnsActive("tcp22")
			return &trackedConn{
				Conn:       conn,
				limiter:    l.limiter,
				metrics:    l.metrics,
				deferredIP: true,
			}, nil
		}
		ent, ok := l.limiter.admitAll(conn.RemoteAddr())
		if !ok {
			l.metrics.IncSSHConnRejected("sshlimit")
			_ = conn.Close()
			continue
		}
		l.metrics.IncSSHConnsActive("tcp22")
		return &trackedConn{
			Conn:    conn,
			limiter: l.limiter,
			metrics: l.metrics,
			entry:   ent,
		}, nil
	}
}

func unwrapTrackedConn(conn net.Conn) *trackedConn {
	if tc, ok := conn.(*trackedConn); ok {
		return tc
	}
	if ppc, ok := conn.(*proxyproto.Conn); ok {
		if tc, ok := ppc.Raw().(*trackedConn); ok {
			return tc
		}
	}
	return nil
}

// ── CreateRoom rate limiter ────────────────────────────────────────────────

type roomCreateLimitConfig struct {
	ratePerIP   rate.Limit
	burstPerIP  int
	rateGlobal  rate.Limit
	burstGlobal int
	maxEntries  int
	now         func() time.Time
}

type roomCreateIPEntry struct {
	prefix  netip.Prefix
	limiter *rate.Limiter
}

type roomCreateLimiter struct {
	mu         sync.Mutex
	ratePerIP  rate.Limit
	burstPerIP int
	global     *rate.Limiter
	maxEntries int
	now        func() time.Time

	entries map[netip.Prefix]*list.Element
	lru     *list.List // front = most recently used, back = least recently used
}

func newRoomCreateLimiter(cfg roomCreateLimitConfig) *roomCreateLimiter {
	if cfg.ratePerIP <= 0 {
		cfg.ratePerIP = defaultRoomCreateRatePerIP
	}
	if cfg.burstPerIP <= 0 {
		cfg.burstPerIP = defaultRoomCreateBurstPerIP
	}
	if cfg.rateGlobal <= 0 {
		cfg.rateGlobal = defaultRoomCreateRateGlobal
	}
	if cfg.burstGlobal <= 0 {
		cfg.burstGlobal = defaultRoomCreateBurstGlobal
	}
	if cfg.maxEntries <= 0 {
		cfg.maxEntries = defaultRoomCreateMaxIPs
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &roomCreateLimiter{
		ratePerIP:  cfg.ratePerIP,
		burstPerIP: cfg.burstPerIP,
		global:     rate.NewLimiter(cfg.rateGlobal, cfg.burstGlobal),
		maxEntries: cfg.maxEntries,
		now:        cfg.now,
		entries:    make(map[netip.Prefix]*list.Element),
		lru:        list.New(),
	}
}

func defaultRoomCreateLimiter() *roomCreateLimiter {
	return newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(12 * time.Minute),
		burstPerIP:  defaultRoomCreateBurstPerIP,
		rateGlobal:  rate.Every(2 * time.Second),
		burstGlobal: defaultRoomCreateBurstGlobal,
		maxEntries:  defaultRoomCreateMaxIPs,
	})
}

func defaultOIDCLimiter() *roomCreateLimiter {
	return newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   defaultOIDCRatePerIP,
		burstPerIP:  defaultOIDCBurstPerIP,
		rateGlobal:  defaultOIDCRateGlobal,
		burstGlobal: defaultOIDCBurstGlobal,
		maxEntries:  defaultOIDCMaxIPs,
	})
}

// allow atomically checks both the per-edge global limiter and the per-IP
// bucket limiter. If either would delay, both reservations are cancelled so a
// rejected request never burns tokens from the other bucket.
func (l *roomCreateLimiter) allow(addr net.Addr) (bool, string) {
	prefix, _, valid := ipBucket(addr)

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	gRes := l.global.ReserveN(now, 1)
	if !gRes.OK() || gRes.DelayFrom(now) > 0 {
		gRes.CancelAt(now)
		return false, "global"
	}
	if !valid {
		return true, ""
	}

	if elem, exists := l.entries[prefix]; exists {
		ent := elem.Value.(*roomCreateIPEntry)
		l.lru.MoveToFront(elem)
		ipRes := ent.limiter.ReserveN(now, 1)
		if !ipRes.OK() || ipRes.DelayFrom(now) > 0 {
			ipRes.CancelAt(now)
			gRes.CancelAt(now)
			return false, "ip"
		}
		return true, ""
	}

	lim := rate.NewLimiter(l.ratePerIP, l.burstPerIP)
	ipRes := lim.ReserveN(now, 1)
	if !ipRes.OK() || ipRes.DelayFrom(now) > 0 {
		ipRes.CancelAt(now)
		gRes.CancelAt(now)
		return false, "ip"
	}

	if len(l.entries) >= l.maxEntries {
		if back := l.lru.Back(); back != nil {
			evicted := back.Value.(*roomCreateIPEntry)
			l.lru.Remove(back)
			delete(l.entries, evicted.prefix)
		}
	}
	ent := &roomCreateIPEntry{
		prefix:  prefix,
		limiter: lim,
	}
	l.entries[prefix] = l.lru.PushFront(ent)
	return true, ""
}
