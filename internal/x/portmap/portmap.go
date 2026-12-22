// Package portmap implements automatic UDP port mapping against a local NAT
// gateway using PCP (RFC 6887), NAT-PMP (RFC 6886), and UPnP IGD (v1/v2),
// using only the Go standard library and internal/x/netiface.
package portmap

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"tunn.sh/internal/x/netiface"
)

const (
	// ProtocolPCP, ProtocolNATPMP, and ProtocolUPnP identify the active
	// port-mapping protocol in Mapping.Protocol.
	ProtocolPCP    = "pcp"
	ProtocolNATPMP = "nat-pmp"
	ProtocolUPnP   = "upnp"

	defaultLifetime     = 20 * time.Minute
	defaultProbeTimeout = 3 * time.Second
	defaultMinRenew     = 1 * time.Minute
	defaultMaxRenew     = 30 * time.Minute
	defaultRetryDelay   = 15 * time.Minute
	defaultDeleteBudget = 500 * time.Millisecond

	pcpNATPMPPort = 5351
	ssdpPort      = 1900
)

// Mapping describes an active external UDP port mapping on the local gateway.
type Mapping struct {
	External netip.AddrPort // globally routable IPv4 external address and port
	Internal uint16         // local UDP port
	Lifetime time.Duration  // granted mapping lifetime
	Protocol string         // "pcp", "nat-pmp", or "upnp"
}

// Valid reports whether m holds a usable external endpoint.
func (m Mapping) Valid() bool {
	return m.External.IsValid() && m.External.Port() != 0 && isPublicIPv4(m.External.Addr())
}

// Config configures a portmap Client.
type Config struct {
	// Port is the local UDP port to map (1-65535).
	Port uint16

	// OnChange is invoked whenever the active mapping appears, changes its
	// external endpoint, or is cleared (zero Mapping).
	OnChange func(Mapping)

	// Log receives optional diagnostic messages. Nil discards.
	Log io.Writer

	// Lifetime is the requested lease duration. Zero defaults to 20 minutes.
	Lifetime time.Duration

	// ProbeTimeout bounds one full gateway discovery + protocol probe attempt.
	// Zero defaults to 3 seconds.
	ProbeTimeout time.Duration

	// LookupGateway optionally overrides default-route gateway and local IPv4
	// discovery (used by tests). Nil uses netiface.LookupDefaultRoute.
	LookupGateway func() (gateway, localIP netip.Addr, ok bool)

	// GatewayPort optionally overrides the UDP port used for PCP and NAT-PMP
	// requests (default 5351). Zero uses 5351. Intended for tests with a mock
	// gateway.
	GatewayPort uint16

	// Unexported test seams for deterministic unit tests without touching real
	// LAN routers or privileged ports.
	pcpAddr       netip.AddrPort // overrides gateway:5351 for PCP/NAT-PMP
	ssdpAddr      netip.AddrPort // overrides 239.255.255.250:1900 for UPnP SSDP
	httpClient    *http.Client   // overrides default UPnP HTTP client
	minRenew      time.Duration  // overrides defaultMinRenew (1m)
	maxRenew      time.Duration  // overrides defaultMaxRenew (30m)
	retryDelay    time.Duration  // overrides defaultRetryDelay (15m)
	deleteTimeout time.Duration  // overrides defaultDeleteBudget (500ms)
}

// Client manages the lifecycle of a single UDP port mapping against the local
// IPv4 default gateway, automatically renewing before expiry and reacting to
// network changes.
type Client struct {
	cfg Config

	mu      sync.Mutex
	current Mapping
	gateway netip.Addr
	localIP netip.Addr
	proto   string
	nonce   [12]byte
	upnpSvc upnpServiceEndpoint

	startOnce sync.Once
	closeOnce sync.Once
	cancelMu  sync.Mutex
	closed    bool
	cancel    context.CancelFunc
	done      chan struct{}

	httpClient    *http.Client
	httpTransport *http.Transport

	refreshCh chan struct{}
	netCh     chan struct{}
}

// New constructs a Client. Call Start to begin background probing and renewal,
// and Close to stop the loop and send a best-effort mapping deletion.
func New(cfg Config) *Client {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Lifetime <= 0 {
		cfg.Lifetime = defaultLifetime
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultProbeTimeout
	}
	if cfg.minRenew <= 0 {
		cfg.minRenew = defaultMinRenew
	}
	if cfg.maxRenew <= 0 {
		cfg.maxRenew = defaultMaxRenew
	}
	if cfg.retryDelay <= 0 {
		cfg.retryDelay = defaultRetryDelay
	}
	if cfg.deleteTimeout <= 0 {
		cfg.deleteTimeout = defaultDeleteBudget
	}
	c := &Client{
		cfg:       cfg,
		refreshCh: make(chan struct{}, 1),
		netCh:     make(chan struct{}, 1),
	}
	if cfg.httpClient != nil {
		c.httpClient = cfg.httpClient
	} else {
		c.httpTransport = &http.Transport{
			Proxy: nil, // LAN UPnP must never route through HTTP_PROXY
		}
		c.httpClient = &http.Client{
			Transport: c.httpTransport,
			// Refuse all redirects so a malicious router cannot redirect a
			// validated LAN URL to an arbitrary host.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("portmap: upnp redirects disabled")
			},
		}
	}
	c.resetNonceLocked()
	return c
}

// Start begins asynchronous port-mapping discovery and renewal. It returns
// immediately and is safe to call at most once (subsequent calls or calls
// after Close are no-ops).
func (c *Client) Start(ctx context.Context) {
	if c == nil || c.cfg.Port == 0 {
		return
	}
	c.startOnce.Do(func() {
		c.cancelMu.Lock()
		if c.closed {
			c.cancelMu.Unlock()
			return
		}
		lctx, cancel := context.WithCancel(ctx)
		c.cancel = cancel
		c.done = make(chan struct{})
		c.cancelMu.Unlock()
		go c.loop(lctx)
	})
}

// Refresh requests an immediate asynchronous renewal or re-probe.
func (c *Client) Refresh() {
	if c == nil {
		return
	}
	select {
	case c.refreshCh <- struct{}{}:
	default:
	}
}

// NetworkChanged drops any stale mapping immediately and triggers an
// asynchronous re-probe against the new default gateway.
func (c *Client) NetworkChanged() {
	if c == nil {
		return
	}
	c.clearMapping(true)
	select {
	case c.netCh <- struct{}{}:
	default:
	}
}

// Mapping returns the currently active mapping, if any.
func (c *Client) Mapping() (Mapping, bool) {
	if c == nil {
		return Mapping{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current.Valid() {
		return Mapping{}, false
	}
	return c.current, true
}

// Close stops the background loop, sends a best-effort mapping delete to the
// gateway with a short timeout, and waits for the loop goroutine to exit.
// Idempotent and nil-safe.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.cancelMu.Lock()
		c.closed = true
		cancel := c.cancel
		done := c.done
		c.cancelMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		if c.httpTransport != nil {
			c.httpTransport.CloseIdleConnections()
		}
	})
	return nil
}

func (c *Client) loop(ctx context.Context) {
	defer func() {
		c.bestEffortDelete()
		c.clearMapping(false)
		close(c.done)
	}()

	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.netCh:
			c.resetGatewayState()
			delay := c.probeOnce(ctx)
			resetTimer(timer, delay)
		case <-c.refreshCh:
			delay := c.probeOnce(ctx)
			resetTimer(timer, delay)
		case <-timer.C:
			delay := c.probeOnce(ctx)
			resetTimer(timer, delay)
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (c *Client) resetNonceLocked() {
	_, _ = rand.Read(c.nonce[:])
}

func (c *Client) resetGatewayState() {
	c.mu.Lock()
	c.gateway = netip.Addr{}
	c.localIP = netip.Addr{}
	c.proto = ""
	c.upnpSvc = upnpServiceEndpoint{}
	c.resetNonceLocked()
	c.mu.Unlock()
}

func (c *Client) clearMapping(notify bool) {
	c.mu.Lock()
	had := c.current.Valid()
	c.current = Mapping{}
	c.mu.Unlock()
	if notify && had && c.cfg.OnChange != nil {
		c.cfg.OnChange(Mapping{})
	}
}

func (c *Client) setMapping(m Mapping, gw, localIP netip.Addr, svc upnpServiceEndpoint) {
	c.mu.Lock()
	prev := c.current
	c.current = m
	c.gateway = gw
	c.localIP = localIP
	c.proto = m.Protocol
	c.upnpSvc = svc
	c.mu.Unlock()

	if prev.External != m.External && c.cfg.OnChange != nil {
		c.cfg.OnChange(m)
	}
}

// probeOnce discovers the gateway and acquires or renews the mapping,
// returning the delay until the next renewal or retry.
func (c *Client) probeOnce(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return c.cfg.retryDelay
	}
	gw, localIP, ok := c.lookupGateway()
	if !ok {
		c.clearMapping(true)
		return c.cfg.retryDelay
	}

	c.mu.Lock()
	if c.gateway != gw || c.localIP != localIP {
		c.gateway = gw
		c.localIP = localIP
		c.proto = ""
		c.upnpSvc = upnpServiceEndpoint{}
		c.resetNonceLocked()
	}
	cachedProto := c.proto
	cachedSvc := c.upnpSvc
	nonce := c.nonce
	prevExt := c.current.External
	c.mu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, c.cfg.ProbeTimeout)
	defer cancel()

	// Fast-path renewal on the previously working protocol.
	if cachedProto != "" {
		if m, svc, err := c.tryProtocol(pctx, cachedProto, gw, localIP, nonce, prevExt, cachedSvc); err == nil && m.Valid() {
			if ctx.Err() != nil {
				return c.cfg.retryDelay
			}
			c.setMapping(m, gw, localIP, svc)
			return c.renewDelay(m.Lifetime)
		}
		if ctx.Err() != nil {
			return c.cfg.retryDelay
		}
		// Renewal failed: clear cached protocol and fall through to full probe.
		c.mu.Lock()
		c.proto = ""
		c.upnpSvc = upnpServiceEndpoint{}
		c.mu.Unlock()
	}

	m, svc, err := c.probeAll(pctx, gw, localIP, nonce, prevExt)
	if ctx.Err() != nil {
		return c.cfg.retryDelay
	}
	if err != nil || !m.Valid() {
		c.clearMapping(true)
		return c.cfg.retryDelay
	}
	c.setMapping(m, gw, localIP, svc)
	return c.renewDelay(m.Lifetime)
}

func (c *Client) tryProtocol(ctx context.Context, proto string, gw, localIP netip.Addr, nonce [12]byte, prevExt netip.AddrPort, svc upnpServiceEndpoint) (Mapping, upnpServiceEndpoint, error) {
	switch proto {
	case ProtocolPCP:
		m, err := c.mapPCP(ctx, gw, localIP, nonce, prevExt)
		return m, upnpServiceEndpoint{}, err
	case ProtocolNATPMP:
		m, err := c.mapNATPMP(ctx, gw, prevExt)
		return m, upnpServiceEndpoint{}, err
	case ProtocolUPnP:
		if svc.controlURL != "" && svc.serviceType != "" {
			m, err := c.mapUPnPService(ctx, gw, localIP, svc)
			return m, svc, err
		}
		return c.mapUPnP(ctx, gw, localIP)
	default:
		return Mapping{}, upnpServiceEndpoint{}, errors.New("unknown protocol")
	}
}

func (c *Client) probeAll(ctx context.Context, gw, localIP netip.Addr, nonce [12]byte, prevExt netip.AddrPort) (Mapping, upnpServiceEndpoint, error) {
	// 1. PCP (RFC 6887) on gateway:5351.
	pcpBudget := min(700*time.Millisecond, remainingBudget(ctx, 700*time.Millisecond))
	pcpCtx, pcpCancel := context.WithTimeout(ctx, pcpBudget)
	m, err := c.mapPCP(pcpCtx, gw, localIP, nonce, prevExt)
	pcpCancel()
	if err == nil && m.Valid() {
		return m, upnpServiceEndpoint{}, nil
	}
	if ctx.Err() != nil {
		return Mapping{}, upnpServiceEndpoint{}, ctx.Err()
	}

	// 2. NAT-PMP (RFC 6886) on gateway:5351.
	// If PCP got an explicit version mismatch (the standard NAT-PMP reply to a
	// PCP v2 request), give NAT-PMP a full short budget; if PCP timed out with
	// no reply on port 5351 at all, probe NAT-PMP briefly before trying UPnP.
	natpmpBudget := 300 * time.Millisecond
	if errors.Is(err, errPCPVersionMismatch) {
		natpmpBudget = 700 * time.Millisecond
	}
	natpmpCtx, natpmpCancel := context.WithTimeout(ctx, min(natpmpBudget, remainingBudget(ctx, natpmpBudget)))
	m, err = c.mapNATPMP(natpmpCtx, gw, prevExt)
	natpmpCancel()
	if err == nil && m.Valid() {
		return m, upnpServiceEndpoint{}, nil
	}
	if ctx.Err() != nil {
		return Mapping{}, upnpServiceEndpoint{}, ctx.Err()
	}

	// 3. UPnP IGD (v1/v2) via SSDP + SOAP with the remaining probe budget.
	return c.mapUPnP(ctx, gw, localIP)
}

func (c *Client) bestEffortDelete() {
	c.mu.Lock()
	cur := c.current
	gw := c.gateway
	localIP := c.localIP
	nonce := c.nonce
	svc := c.upnpSvc
	c.mu.Unlock()

	if !cur.Valid() || !gw.IsValid() {
		return
	}
	dctx, cancel := context.WithTimeout(context.Background(), c.cfg.deleteTimeout)
	defer cancel()

	switch cur.Protocol {
	case ProtocolPCP:
		_ = c.deletePCP(dctx, gw, localIP, nonce)
	case ProtocolNATPMP:
		_ = c.deleteNATPMP(dctx, gw)
	case ProtocolUPnP:
		if svc.controlURL != "" && svc.serviceType != "" {
			_ = c.deleteUPnP(dctx, gw, svc, cur.External.Port())
		}
	}
}

func (c *Client) renewDelay(lifetime time.Duration) time.Duration {
	if lifetime <= 0 {
		lifetime = c.cfg.Lifetime
	}
	d := lifetime / 2
	if d < c.cfg.minRenew {
		d = c.cfg.minRenew
	}
	if d > c.cfg.maxRenew {
		d = c.cfg.maxRenew
	}
	return d
}

func (c *Client) lookupGateway() (netip.Addr, netip.Addr, bool) {
	if c.cfg.LookupGateway != nil {
		gw, local, ok := c.cfg.LookupGateway()
		if !ok {
			return netip.Addr{}, netip.Addr{}, false
		}
		gw = gw.Unmap()
		local = local.Unmap()
		if !gw.IsValid() || !gw.Is4() || !local.IsValid() || !local.Is4() || local.IsUnspecified() {
			return netip.Addr{}, netip.Addr{}, false
		}
		return gw, local, true
	}
	return defaultLookupGateway()
}

func (c *Client) pcpTarget(gw netip.Addr) netip.AddrPort {
	if c.cfg.pcpAddr.IsValid() {
		return c.cfg.pcpAddr
	}
	port := c.cfg.GatewayPort
	if port == 0 {
		port = pcpNATPMPPort
	}
	return netip.AddrPortFrom(gw, port)
}

func (c *Client) ssdpTarget() (netip.AddrPort, bool) {
	if c.cfg.ssdpAddr.IsValid() {
		return c.cfg.ssdpAddr, true
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{239, 255, 255, 250}), ssdpPort), false
}

// defaultLookupGateway discovers the IPv4 default gateway via
// netiface.LookupDefaultRoute and resolves the corresponding local IPv4
// address via a UDP route lookup (no packets sent) with fallback to the
// default interface's address list.
func defaultLookupGateway() (gateway, localIP netip.Addr, ok bool) {
	r := netiface.LookupDefaultRoute()
	gw := r.Gateway4.Unmap()
	if !gw.IsValid() || !gw.Is4() || gw.IsUnspecified() {
		return netip.Addr{}, netip.Addr{}, false
	}
	if local, found := udpRouteLocalIPv4(gw); found {
		return gw, local, true
	}
	if r.Iface4 != "" {
		for _, a := range netiface.List() {
			ip := a.IP.Unmap()
			if a.Iface == r.Iface4 && ip.Is4() && !ip.IsUnspecified() {
				return gw, ip, true
			}
		}
	}
	return netip.Addr{}, netip.Addr{}, false
}

func udpRouteLocalIPv4(dst netip.Addr) (netip.Addr, bool) {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: dst.AsSlice(), Port: pcpNATPMPPort})
	if err != nil {
		return netip.Addr{}, false
	}
	defer conn.Close()
	ua, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	ip := ua.AddrPort().Addr().Unmap()
	if !ip.IsValid() || !ip.Is4() || ip.IsUnspecified() {
		return netip.Addr{}, false
	}
	return ip, true
}

// isPublicIPv4 reports whether ip is a globally routable unicast IPv4 address
// (rejecting private RFC 1918, CGNAT 100.64.0.0/10, loopback, link-local,
// unspecified, multicast, and reserved/special-purpose IPv4 ranges).
func isPublicIPv4(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	return ip.Is4() && netiface.IsAllowedExitIP(ip)
}

func remainingBudget(ctx context.Context, fallback time.Duration) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 {
			return d
		}
		return time.Millisecond
	}
	return fallback
}
