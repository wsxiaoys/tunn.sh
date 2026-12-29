package tun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/httprewrite"
)

// Stats holds a point-in-time snapshot of Engine counters.
type Stats struct {
	ActiveTCP   int64
	TotalTCP    uint64
	ActiveUDP   int64
	TotalUDP    uint64
	DNSQueries  uint64
	FakeIPAlloc uint64
	RxBytes     uint64
	TxBytes     uint64
}

// Engine runs the pure-Go L3/L4 TUN dataplane bridging a wireguard-go
// tun.Device to gVisor's netstack, built-in Fake-IP DNS, and tunn.sh's
// exitroute/exit/node/direct dialers.
type Engine struct {
	cfg     Config
	router  *exitroute.Router
	fakeIPs *fakeIPPool
	realIPs *realIPCache
	dns     *dnsHandler

	bypassMu  sync.RWMutex
	bypassIPs map[netip.Addr]struct{}

	rewriteMu    sync.Mutex
	rewriteHosts map[string]struct{}
	nodeConns    map[*trackedNodeConn]struct{}

	linkEP         *tunLinkEndpoint
	stack          *stack.Stack
	tcpSem         chan struct{}
	udpSem         chan struct{}
	dnsSem         chan struct{}
	localDNSSem    chan struct{}
	dnsTCPSem      chan struct{}
	tcpCopyBufPool sync.Pool

	udpMu             sync.Mutex
	directUDPSessions map[directUDPKey]*directUDPSession
	exitUDPSessions   map[exitUDPKey]*exitUDPSession

	logMu             sync.Mutex
	lastTCPLimitLogNS atomic.Int64
	lastUDPLimitLogNS atomic.Int64

	ctx     context.Context
	cancel  context.CancelFunc
	closeMu sync.RWMutex
	closed  bool
	wg      sync.WaitGroup

	activeTCP  atomic.Int64
	totalTCP   atomic.Uint64
	activeUDP  atomic.Int64
	totalUDP   atomic.Uint64
	dnsQueries atomic.Uint64
	fakeAllocs atomic.Uint64
	rxBytes    atomic.Uint64
	txBytes    atomic.Uint64

	// Optional package-internal direct-dial hooks for unit tests.
	dialDirectTCPFn   func(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error)
	listenDirectUDPFn func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error)

	closeOnce sync.Once
}

type trackedNodeConn struct {
	origin   string
	client   io.Closer
	upstream io.Closer
}

// Start creates and starts a TUN Engine using cfg.Device (or opening cfg.FD).
// On failure, a caller-provided cfg.Device is left open; a device opened from
// cfg.FD is closed before returning. Once Start succeeds, Engine.Close closes
// the underlying device.
func Start(cfg Config) (*Engine, error) {
	cfg.applyDefaults()

	ownsDev := cfg.Device == nil
	dev := cfg.Device
	if dev == nil {
		if cfg.FD <= 0 {
			return nil, errors.New("tun: either Config.Device or Config.FD > 0 is required")
		}
		var err error
		dev, err = OpenTUNFromFD(cfg.FD, cfg.MTU)
		if err != nil {
			return nil, err
		}
	}

	fakeIPs, err := newFakeIPPool(cfg.FakeIPPrefix, cfg.DNSAddr, cfg.LocalAddr, cfg.FakeIPPoolSize)
	if err != nil {
		if ownsDev {
			_ = dev.Close()
		}
		return nil, err
	}
	realIPs := newRealIPCache(realIPCacheLimit, realIPCacheTTL)

	ctx, cancel := context.WithCancel(context.Background())
	copyBufSize := cfg.TCPCopyBufferSize
	e := &Engine{
		cfg:          cfg,
		router:       cfg.Router,
		fakeIPs:      fakeIPs,
		realIPs:      realIPs,
		bypassIPs:    make(map[netip.Addr]struct{}),
		rewriteHosts: make(map[string]struct{}),
		nodeConns:    make(map[*trackedNodeConn]struct{}),
		tcpSem:       make(chan struct{}, cfg.MaxInFlightTCP),
		udpSem:       make(chan struct{}, cfg.MaxInFlightUDP),
		dnsSem:       make(chan struct{}, defaultMaxInFlightDNS),
		localDNSSem:  make(chan struct{}, defaultMaxInFlightLocalDNS),
		dnsTCPSem:    make(chan struct{}, defaultMaxInFlightDNSTCP),
		tcpCopyBufPool: sync.Pool{
			New: func() any {
				b := make([]byte, copyBufSize)
				return &b
			},
		},
		directUDPSessions: make(map[directUDPKey]*directUDPSession),
		exitUDPSessions:   make(map[exitUDPKey]*exitUDPSession),
		ctx:               ctx,
		cancel:            cancel,
	}
	e.dns = &dnsHandler{
		router:          e.router,
		fakeIPs:         fakeIPs,
		realIPs:         realIPs,
		upstreamDNS:     cfg.UpstreamDNS,
		upstreamDNSList: append([]string(nil), cfg.UpstreamDNSServers...),
		dnsAddr:         cfg.DNSAddr,
		localAddr:       cfg.LocalAddr,
		upstreamSem:     e.dnsSem,
		protectFD:       cfg.ProtectFD,
		exitActive:      e.exitActive,
		queries:         &e.dnsQueries,
		fakeAllocs:      &e.fakeAllocs,
		logf:            e.logf,
	}

	linkEP := newTUNLinkEndpoint(dev, cfg.MTU, &e.rxBytes, &e.txBytes)
	s, err := e.buildStack(linkEP)
	if err != nil {
		e.logf("start failed: %v", err)
		cancel()
		linkEP.closeEndpoint(ownsDev)
		if ownsDev || !linkEP.isStarted() {
			linkEP.Wait()
		}
		return nil, err
	}
	e.linkEP = linkEP
	e.stack = s
	e.seedDirectHosts(cfg.DirectHosts)
	e.logf("started mtu=%d local=%s dns=%s fakeip=%s max_tcp=%d max_udp=%d", cfg.MTU, cfg.LocalAddr, cfg.DNSAddr, cfg.FakeIPPrefix, cfg.MaxInFlightTCP, cfg.MaxInFlightUDP)
	return e, nil
}

const limitLogInterval = time.Second

func (e *Engine) logf(format string, args ...any) {
	if e == nil || e.cfg.Log == nil || e.cfg.Log == io.Discard {
		return
	}
	e.logMu.Lock()
	_, _ = fmt.Fprintf(e.cfg.Log, "tun: "+format+"\n", args...)
	e.logMu.Unlock()
}

func (e *Engine) logfRateLimited(lastNS *atomic.Int64, interval time.Duration, format string, args ...any) {
	if e == nil || e.cfg.Log == nil || e.cfg.Log == io.Discard {
		return
	}
	now := time.Now().UnixNano()
	prev := lastNS.Load()
	if prev != 0 && now-prev < int64(interval) {
		return
	}
	if !lastNS.CompareAndSwap(prev, now) {
		return
	}
	e.logf(format, args...)
}

// exitActive reports whether an exit node is currently configured and selected.
// When false, ActionExit traffic is downgraded to ActionDirect across DNS, TCP,
// and UDP so traffic flows directly instead of failing or allocating Fake-IPs.
func (e *Engine) exitActive() bool {
	if e == nil || e.cfg.Exit == nil {
		return false
	}
	if sel, ok := e.cfg.Exit.(interface{ SelectedNode() exit.ExitNode }); ok {
		return sel.SelectedNode().Name != ""
	}
	return true
}

// isBypassIP reports whether dstIP must always be routed ActionDirect without
// consulting region tables (e.g. pre-seeded relay/STUN IPs or the active exit
// node's own remote IP to prevent routing loops).
func (e *Engine) isBypassIP(dstIP netip.Addr) bool {
	if !dstIP.IsValid() {
		return false
	}
	ip := dstIP.Unmap()
	if e.cfg.Exit != nil {
		if rp, ok := e.cfg.Exit.(interface{ RemoteIP() netip.Addr }); ok {
			if rip := rp.RemoteIP(); rip.IsValid() && rip.Unmap() == ip {
				return true
			}
		}
	}
	e.bypassMu.RLock()
	_, ok := e.bypassIPs[ip]
	e.bypassMu.RUnlock()
	return ok
}

func (e *Engine) addBypassIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	u := ip.Unmap()
	e.bypassMu.Lock()
	e.bypassIPs[u] = struct{}{}
	e.bypassMu.Unlock()
}

// AddBypassIP adds ip to the engine's always-direct bypass set so traffic to
// tunnel endpoints (central relay, external peer relays, exit candidates)
// leaves the physical interface directly instead of entering the exit tunnel.
func (e *Engine) AddBypassIP(ip netip.Addr) {
	if e == nil {
		return
	}
	e.addBypassIP(ip)
}

// IsBypassIP reports whether dstIP is currently in the engine's always-direct
// bypass set (either via DirectHosts, AddBypassIP, or the active exit's
// RemoteIP).
func (e *Engine) IsBypassIP(dstIP netip.Addr) bool {
	if e == nil {
		return false
	}
	return e.isBypassIP(dstIP)
}

// DirectResolver returns a *net.Resolver that queries the engine's effective
// upstream DNS directly over the protected physical interface (bypassing the
// TUN stack and Fake-IP pool). Callers inside a VPN extension (such as
// tunDialer) use this so relay/STUN dials never resolve to Fake-IPs.
func (e *Engine) DirectResolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if strings.HasPrefix(network, "tcp") {
				servers := e.dns.effectiveUpstreamDNSServers()
				dialFn := e.dns.dialDirectTCPFn
				if dialFn == nil {
					dialFn = dialDirectTCP
				}
				var lastErr error
				for i, addr := range servers {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					attemptCtx, attemptCancel := tcpAttemptContext(ctx, len(servers)-i)
					c, err := dialFn(attemptCtx, addr, e.cfg.ProtectFD)
					attemptCancel()
					if err == nil {
						return c, nil
					}
					lastErr = err
				}
				if lastErr == nil {
					lastErr = errors.New("tun: no upstream DNS servers configured")
				}
				return nil, lastErr
			}
			return newDirectDNSUDPConn(ctx, e.dns), nil
		},
	}
}

// ResolveDirectIP resolves host directly over the protected physical interface
// (bypassing the TUN stack and Fake-IP pool) and returns the first IPv4 (or
// IPv6 fallback) address.
func (e *Engine) ResolveDirectIP(ctx context.Context, host string) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap(), nil
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := e.DirectResolver().LookupNetIP(rctx, "ip", host)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range addrs {
		u := a.Unmap()
		if u.Is4() {
			return u, nil
		}
	}
	if len(addrs) > 0 {
		return addrs[0].Unmap(), nil
	}
	return netip.Addr{}, errors.New("tun: no direct IP resolved")
}

func (e *Engine) resolveDirectIP(ctx context.Context, host string) (netip.Addr, error) {
	return e.ResolveDirectIP(ctx, host)
}

// RefreshDirectHosts re-resolves Config.DirectHosts over the protected
// physical interface and updates bypassIPs. Call after binding or switching
// the physical interface (e.g. Darwin IP_BOUND_IF on initial start or roam).
func (e *Engine) RefreshDirectHosts() {
	if e == nil || len(e.cfg.DirectHosts) == 0 {
		return
	}
	e.seedDirectHosts(e.cfg.DirectHosts)
}

func (e *Engine) seedDirectHosts(hosts []string) {
	if len(hosts) == 0 {
		return
	}
	var toResolve []string
	seen := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		h := strings.TrimSpace(raw)
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = hostOnly
		}
		if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
			h = h[1 : len(h)-1]
		}
		h = strings.ToLower(strings.TrimRight(h, "."))
		if h == "" {
			continue
		}
		if ip, err := netip.ParseAddr(h); err == nil {
			e.addBypassIP(ip)
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		toResolve = append(toResolve, h)
	}
	if len(toResolve) == 0 || !e.tryAddWorker() {
		return
	}
	go func() {
		defer e.wg.Done()
		resolver := e.DirectResolver()
		for _, host := range toResolve {
			if e.ctx.Err() != nil {
				return
			}
			rctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
			addrs, err := resolver.LookupNetIP(rctx, "ip", host)
			cancel()
			if err != nil {
				continue
			}
			for _, ip := range addrs {
				e.addBypassIP(ip)
			}
		}
	}()
}

// SetRoutePolicy atomically updates the routing policy without restarting Engine.
func (e *Engine) SetRoutePolicy(p exitroute.Policy) {
	if e == nil || e.router == nil {
		return
	}
	e.router.SetPolicy(p)
}

// SetRewriteHosts atomically replaces the set of <node>.tunn:<port> origins
// whose HTTP Host/Origin/Referer/Location headers are rewritten to localhost.
// Invalid or empty entries are ignored. Active ActionNode TCP connections for
// any origin whose rewrite state changed are closed immediately so pooled
// HTTP/1.1 keep-alive sockets re-dial under the new mode.
func (e *Engine) SetRewriteHosts(origins []string) {
	if e == nil {
		return
	}
	next := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		if key := httprewrite.NormalizeOrigin(raw); key != "" {
			next[key] = struct{}{}
		}
	}
	var toClose []io.Closer
	e.rewriteMu.Lock()
	prev := e.rewriteHosts
	e.rewriteHosts = next
	for tc := range e.nodeConns {
		if tc.origin == "" {
			continue
		}
		_, was := prev[tc.origin]
		_, now := next[tc.origin]
		if was != now {
			if tc.client != nil {
				toClose = append(toClose, tc.client)
			}
			if tc.upstream != nil {
				toClose = append(toClose, tc.upstream)
			}
		}
	}
	e.rewriteMu.Unlock()
	for _, cl := range toClose {
		_ = cl.Close()
	}
}

// registerNodeConnOrigin atomically records an active ActionNode TCP
// connection's canonical .tunn origin and closers and returns whether HTTP
// Host-header rewriting is currently enabled for that origin, plus an
// unregister callback to defer when the connection finishes. Doing both under
// rewriteMu prevents a concurrent SetRewriteHosts from toggling the origin
// without evicting the connection.
func (e *Engine) registerNodeConnOrigin(host, port string, client, upstream io.Closer) (rewrite bool, unregister func()) {
	key := httprewrite.NormalizeOrigin(net.JoinHostPort(httprewrite.NormalizeHost(host), port))
	if key == "" {
		return false, func() {}
	}
	tc := &trackedNodeConn{
		origin:   key,
		client:   client,
		upstream: upstream,
	}
	e.rewriteMu.Lock()
	e.nodeConns[tc] = struct{}{}
	_, rewrite = e.rewriteHosts[key]
	e.rewriteMu.Unlock()
	return rewrite, func() {
		e.rewriteMu.Lock()
		delete(e.nodeConns, tc)
		e.rewriteMu.Unlock()
	}
}

// Policy returns the engine's current routing policy.
func (e *Engine) Policy() exitroute.Policy {
	if e == nil || e.router == nil {
		return exitroute.Policy{Mode: exitroute.ModeAll}
	}
	return e.router.Policy()
}

// Stats returns a snapshot of the engine's live counters.
func (e *Engine) Stats() Stats {
	if e == nil {
		return Stats{}
	}
	return Stats{
		ActiveTCP:   e.activeTCP.Load(),
		TotalTCP:    e.totalTCP.Load(),
		ActiveUDP:   e.activeUDP.Load(),
		TotalUDP:    e.totalUDP.Load(),
		DNSQueries:  e.dnsQueries.Load(),
		FakeIPAlloc: e.fakeAllocs.Load(),
		RxBytes:     e.rxBytes.Load(),
		TxBytes:     e.txBytes.Load(),
	}
}

func (e *Engine) tryAddWorker() bool {
	e.closeMu.RLock()
	defer e.closeMu.RUnlock()
	if e.closed {
		return false
	}
	e.wg.Add(1)
	return true
}

// Close tears down the gVisor stack, TUN device, and all active TCP/UDP/DNS
// handlers cleanly. Safe to call multiple times.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.closeMu.Lock()
		e.closed = true
		e.closeMu.Unlock()

		e.cancel()
		if e.linkEP != nil {
			e.linkEP.Close()
		}
		if e.stack != nil {
			e.stack.Close()
		}

		// A serveTCP goroutine that finished dialing just before e.cancel()
		// may register a handshake endpoint in CreateEndpoint after
		// stack.Close() snapshots RegisteredEndpoints. Run the entire wait
		// chain in a goroutine and periodically abort any late-registered
		// endpoints during stack.Wait/linkEP.Wait/wg.Wait until teardown exits.
		teardownDone := make(chan struct{})
		go func() {
			if e.stack != nil {
				e.stack.Wait()
			}
			if e.linkEP != nil {
				e.linkEP.Wait()
			}
			e.wg.Wait()
			close(teardownDone)
		}()

		if e.stack == nil {
			<-teardownDone
		} else {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
		waitLoop:
			for {
				select {
				case <-teardownDone:
					break waitLoop
				case <-ticker.C:
					for _, ep := range e.stack.RegisteredEndpoints() {
						ep.Abort()
					}
				}
			}
		}
		e.logf("stopped")
	})
	return nil
}
