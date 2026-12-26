package exit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

const (
	// DefaultMixedPort is the default loopback port for the local Mixed exit proxy.
	DefaultMixedPort = 22880

	// DefaultMixedAddr is the default loopback listen address for the Mixed proxy.
	DefaultMixedAddr = "127.0.0.1:22880"

	// maxDirectUDPResolves bounds concurrent asynchronous DNS lookups for
	// direct-routed SOCKS5 UDP domain targets.
	maxDirectUDPResolves = 32
)

// SOCKS5ProxyURL returns the socks5h:// proxy URL for addr (defaulting to DefaultMixedAddr).
func SOCKS5ProxyURL(addr string) string {
	if strings.TrimSpace(addr) == "" {
		addr = DefaultMixedAddr
	}
	return "socks5h://" + addr
}

// HTTPProxyURL returns the http:// proxy URL for addr (defaulting to DefaultMixedAddr).
func HTTPProxyURL(addr string) string {
	if strings.TrimSpace(addr) == "" {
		addr = DefaultMixedAddr
	}
	return "http://" + addr
}

// ErrTunnNotRouted is returned when a *.tunn target is requested on a Mixed
// proxy that has no DialTunn callback wired.
var ErrTunnNotRouted = errors.New("exit: *.tunn target is not routed on this proxy")

// DialTunnFunc is an optional callback (wired in card 4) for dialing
// <node>.tunn:<port> targets directly to a room node without importing
// internal/webproxy. When nil, *.tunn targets are rejected with ErrTunnNotRouted.
type DialTunnFunc func(ctx context.Context, node string, port uint16) (net.Conn, error)

// MixedConfig configures a loopback-only MixedServer (HTTP/1.1 + SOCKS5 TCP).
type MixedConfig struct {
	// Addr is the loopback listen address. Defaults to DefaultMixedAddr
	// ("127.0.0.1:22880"). Non-loopback addresses are rejected before binding.
	Addr string
	// Client supplies outbound exit streams. Required.
	Client *Client
	// DialTunn optionally routes *.tunn:<port> TCP targets (SOCKS5 + HTTP CONNECT,
	// and plain HTTP when TunnHTTPHandler is nil).
	// When nil, *.tunn targets are rejected with ErrTunnNotRouted.
	DialTunn DialTunnFunc
	// TunnHTTPHandler optionally handles plain HTTP and WebSocket Upgrade
	// requests targeting *.tunn:<port>. When non-nil, MixedServer dispatches
	// *.tunn non-CONNECT HTTP requests to it (supporting http.Hijacker for
	// upgrades) so Host-header rewriting and rejection prompts are preserved.
	TunnHTTPHandler http.Handler
	// ShouldRewriteTunn optionally reports whether plain HTTP traffic tunnelled
	// over SOCKS5 CONNECT or HTTP CONNECT to a *.tunn:<port> target should have
	// its Host/Origin/Referer/Location headers rewritten to localhost:<port>
	// via httprewrite.SpliceOrRewriteHTTP. Non-HTTP traffic (e.g. TLS) is still
	// spliced untouched.
	ShouldRewriteTunn func(host string, port uint16) bool
	// DirectDial optionally overrides local direct TCP dialing used for
	// connections routed direct (local/private/LAN targets, DirectHosts,
	// bypass IPs, and the active exit node's own public IP).
	// Defaults to (&net.Dialer{}).DialContext.
	DirectDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// DirectHosts optionally specifies hostnames or literal IPs (e.g. STUN
	// hosts) that always route direct without entering the exit tunnel.
	// Hostnames are also asynchronously resolved into the bypass IP set.
	DirectHosts []string
	// ResolveDirect optionally overrides DNS resolution used for seeding
	// DirectHosts and resolving direct SOCKS5 UDP domain targets.
	// Defaults to net.DefaultResolver.LookupNetIP(ctx, "ip", host).
	ResolveDirect func(ctx context.Context, host string) ([]netip.Addr, error)
	// ListenDirectUDP optionally overrides opening a direct local UDP socket
	// for direct-routed SOCKS5 UDP ASSOCIATE traffic.
	// Defaults to net.ListenPacket("udp", "").
	ListenDirectUDP func() (net.PacketConn, error)
	// UDPIdleTimeout bounds how long an idle SOCKS5 UDP ASSOCIATE session is
	// kept before being reclaimed. Defaults to DefaultUDPIdleTimeout (60s).
	UDPIdleTimeout time.Duration
	// Log receives optional diagnostic output; nil discards it.
	Log io.Writer
}

// MixedServer is a loopback-only unified local proxy accepting HTTP/1.1
// (CONNECT + plain HTTP keep-alive), SOCKS5 TCP (no-auth, socks5h domain
// semantics), and SOCKS5 UDP ASSOCIATE on a single loopback host:port.
type MixedServer struct {
	cfg            MixedConfig
	addr           string
	logw           io.Writer
	router         *exitroute.Router
	transport      *http.Transport
	udpIdleTimeout time.Duration

	bypassMu            sync.RWMutex
	bypassIPs           map[netip.Addr]struct{}
	directUDPResolveSem chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	ln          net.Listener
	udpConn     *net.UDPConn
	udpStarted  bool
	closed      bool
	conns       map[net.Conn]struct{}
	tunnTunnels map[*tunnTunnelEntry]struct{}
	wg          sync.WaitGroup

	udpMu       sync.Mutex
	udpAssocs   map[*socks5UDPAssoc]struct{}
	udpByClient map[netip.AddrPort]*socks5UDPAssoc
	udpUnbound  []*socks5UDPAssoc
}

// NewMixedServer validates cfg (enforcing loopback-only bind) and returns a
// ready-to-listen MixedServer.
func NewMixedServer(cfg MixedConfig) (*MixedServer, error) {
	addr, err := validateLoopbackAddr(cfg.Addr)
	if err != nil {
		return nil, err
	}
	if cfg.Client == nil {
		return nil, errors.New("exit: MixedConfig.Client is required")
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	udpIdle := cfg.UDPIdleTimeout
	if udpIdle <= 0 {
		udpIdle = DefaultUDPIdleTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	s := &MixedServer{
		cfg:                 cfg,
		addr:                addr,
		logw:                logw,
		router:              router,
		udpIdleTimeout:      udpIdle,
		bypassIPs:           make(map[netip.Addr]struct{}),
		directUDPResolveSem: make(chan struct{}, maxDirectUDPResolves),
		ctx:                 ctx,
		cancel:              cancel,
		conns:               make(map[net.Conn]struct{}),
		tunnTunnels:         make(map[*tunnTunnelEntry]struct{}),
		udpAssocs:           make(map[*socks5UDPAssoc]struct{}),
		udpByClient:         make(map[netip.AddrPort]*socks5UDPAssoc),
	}
	if len(cfg.DirectHosts) > 0 {
		norm := make([]string, 0, len(cfg.DirectHosts))
		for _, raw := range cfg.DirectHosts {
			if h := normalizeDirectHost(raw); h != "" {
				norm = append(norm, h)
			}
		}
		router.SetDirectHosts(norm)
		s.seedDirectHosts(norm)
	}
	s.transport = &http.Transport{
		DialContext:        s.dialHTTPUpstream,
		DisableKeepAlives:  true,
		DisableCompression: true,
		Proxy:              nil,
	}
	return s, nil
}

// validateLoopbackAddr enforces that addr (defaulting to DefaultMixedAddr)
// targets a loopback host (127.0.0.0/8, ::1, or "localhost").
func validateLoopbackAddr(raw string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		addr = DefaultMixedAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("exit: invalid mixed proxy listen address %q: %w", addr, err)
	}
	if port == "" {
		return "", fmt.Errorf("exit: mixed proxy listen address %q missing port", addr)
	}
	if host == "" {
		return "", fmt.Errorf("exit: mixed proxy must bind to loopback, refusing %q", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return addr, nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || !ip.IsLoopback() {
		return "", fmt.Errorf("exit: mixed proxy must bind to loopback, refusing %q", addr)
	}
	return addr, nil
}

// Listen binds the loopback TCP listener and matching UDP relay socket on the
// same host:port without starting the accept loops.
func (s *MixedServer) Listen() (net.Listener, error) {
	if _, err := validateLoopbackAddr(s.addr); err != nil {
		return nil, err
	}
	ln, udpConn, err := listenLoopbackTCPAndUDP(s.addr)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = udpConn.Close()
		_ = ln.Close()
		return nil, errors.New("exit: mixed server closed")
	}
	s.ln = ln
	s.udpConn = udpConn
	s.mu.Unlock()
	return ln, nil
}

// UDPAddr returns the active UDP relay socket's address, or nil if not bound.
func (s *MixedServer) UDPAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.udpConn == nil {
		return nil
	}
	return s.udpConn.LocalAddr()
}

// Addr returns the active listener's address, or nil if not listening yet.
func (s *MixedServer) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

// ListenAndServe binds the configured loopback address and serves until Close.
func (s *MixedServer) ListenAndServe() error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve accepts connections on ln until Close is called. Rejects non-loopback
// listeners before accepting.
func (s *MixedServer) Serve(ln net.Listener) error {
	if ln == nil {
		return errors.New("exit: nil listener")
	}
	if _, err := validateLoopbackAddr(ln.Addr().String()); err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("exit: mixed server closed")
	}
	s.ln = ln
	udpConn := s.udpConn
	if udpConn == nil {
		pc, err := net.ListenPacket("udp", ln.Addr().String())
		if err != nil {
			s.mu.Unlock()
			return err
		}
		udpConn = pc.(*net.UDPConn)
		s.udpConn = udpConn
	}
	startUDP := !s.udpStarted
	if startUDP {
		s.udpStarted = true
		s.wg.Add(1)
	}
	s.mu.Unlock()

	if startUDP {
		go func() {
			defer s.wg.Done()
			s.udpReadLoop(udpConn)
		}()
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		if !s.trackConn(conn) {
			_ = conn.Close()
			return nil
		}
		go func(c net.Conn) {
			defer s.wg.Done()
			defer s.untrackConn(c)
			defer c.Close()
			s.handleConn(c)
		}(conn)
	}
}

// Close closes the listener, cancels active connections, and waits for handler
// goroutines to exit. Safe to call multiple times.
func (s *MixedServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.wg.Wait()
		return nil
	}
	s.closed = true
	ln := s.ln
	udpConn := s.udpConn
	active := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		active = append(active, c)
	}
	s.mu.Unlock()

	s.cancel()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	if udpConn != nil {
		_ = udpConn.Close()
	}
	s.closeAllUDPAssocs()
	for _, c := range active {
		_ = c.Close()
	}
	s.transport.CloseIdleConnections()
	s.wg.Wait()
	return err
}

func (s *MixedServer) tryAddWG() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Add(1)
	return true
}

// ActiveConns reports the number of live TCP connections and SOCKS5 UDP
// associations currently being proxied through this MixedServer.
func (s *MixedServer) ActiveConns() int {
	s.mu.Lock()
	n := len(s.conns)
	s.mu.Unlock()
	s.udpMu.Lock()
	n += len(s.udpAssocs)
	s.udpMu.Unlock()
	return n
}

func (s *MixedServer) trackConn(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	return true
}

func (s *MixedServer) untrackConn(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

const mixedHandshakeTimeout = 30 * time.Second

func (s *MixedServer) handleConn(conn net.Conn) {
	br := bufio.NewReaderSize(conn, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(mixedHandshakeTimeout))
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	if first[0] == 0x05 {
		s.handleSOCKS5(conn, br)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	s.handleHTTP(conn, br)
}

// hasTunnSuffix reports whether host ends with the .tunn suffix (including bare
// ".tunn" and any label depth, case-insensitive). Used to enforce the local
// *.tunn boundary on TCP, HTTP, and UDP ASSOCIATE so malformed or multi-label
// *.tunn hosts never leak to the exit node or direct dialer.
func hasTunnSuffix(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return strings.HasSuffix(h, naming.TargetSuffix)
}

// isSelfTarget reports whether host:port targets this MixedServer's own bound
// loopback port, preventing local proxy-to-self connection loops.
func (s *MixedServer) isSelfTarget(host string, port uint16) bool {
	if port == 0 {
		return false
	}
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		return false
	}
	boundHost, boundPortStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return false
	}
	boundPort, err := strconv.ParseUint(boundPortStr, 10, 16)
	if err != nil || uint16(boundPort) != port {
		return false
	}
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.EqualFold(h, boundHost) {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func normalizeDirectHost(raw string) string {
	h := strings.TrimSpace(raw)
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	h = stripBrackets(h)
	return strings.ToLower(strings.TrimRight(h, "."))
}

func stripBrackets(host string) string {
	h := strings.TrimSpace(host)
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		return h[1 : len(h)-1]
	}
	return h
}

func (s *MixedServer) resolveDirect(ctx context.Context, host string) ([]netip.Addr, error) {
	if s.cfg.ResolveDirect != nil {
		return s.cfg.ResolveDirect(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func (s *MixedServer) seedDirectHosts(hosts []string) {
	if len(hosts) == 0 {
		return
	}
	var toResolve []string
	seen := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		h := normalizeDirectHost(raw)
		if h == "" {
			continue
		}
		if ip, err := netip.ParseAddr(h); err == nil {
			if ip.Zone() == "" {
				s.AddBypassIP(ip)
			}
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		toResolve = append(toResolve, h)
	}
	if len(toResolve) == 0 || !s.tryAddWG() {
		return
	}
	go func() {
		defer s.wg.Done()
		for _, host := range toResolve {
			if s.ctx.Err() != nil {
				return
			}
			rctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
			addrs, err := s.resolveDirect(rctx, host)
			cancel()
			if err != nil {
				continue
			}
			for _, ip := range addrs {
				s.AddBypassIP(ip)
			}
		}
	}()
}

// AddBypassIP adds ip to the server's always-direct bypass set so traffic to
// tunnel endpoints (external AMP/peer relays, exit candidates) routes direct
// instead of entering the exit tunnel.
func (s *MixedServer) AddBypassIP(ip netip.Addr) {
	if s == nil || !ip.IsValid() || ip.Zone() != "" {
		return
	}
	u := ip.Unmap()
	s.bypassMu.Lock()
	s.bypassIPs[u] = struct{}{}
	s.bypassMu.Unlock()
}

// IsBypassIP reports whether ip is currently in the server's always-direct
// bypass set (either via DirectHosts, AddBypassIP, or the active exit's
// RemoteIP).
func (s *MixedServer) IsBypassIP(ip netip.Addr) bool {
	if s == nil || !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	u := ip.Unmap()
	if s.cfg.Client != nil {
		if rip := s.cfg.Client.RemoteIP(); rip.IsValid() && rip.Zone() == "" && rip.Unmap() == u {
			return true
		}
	}
	s.bypassMu.RLock()
	_, ok := s.bypassIPs[u]
	s.bypassMu.RUnlock()
	return ok
}

func (s *MixedServer) shouldRouteDirect(host string) bool {
	h := strings.TrimRight(stripBrackets(host), ".")
	if ip, err := netip.ParseAddr(h); err == nil && ip.Zone() == "" {
		if s.IsBypassIP(ip) {
			return true
		}
	}
	return s.router.Match(h) == exitroute.ActionDirect
}

func (s *MixedServer) directDial(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.cfg.DirectDial != nil {
		return s.cfg.DirectDial(ctx, network, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func (s *MixedServer) dialTarget(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if hasTunnSuffix(host) {
		node, ok := naming.ParseTunnHost(host)
		if !ok {
			return nil, fmt.Errorf("%w: invalid .tunn host %q", ErrAddrNotAllowed, host)
		}
		if s.cfg.DialTunn == nil {
			return nil, ErrTunnNotRouted
		}
		return s.cfg.DialTunn(ctx, node, port)
	}
	if s.isSelfTarget(host, port) {
		return nil, ErrAddrNotAllowed
	}
	if s.shouldRouteDirect(host) {
		return s.directDial(ctx, "tcp", net.JoinHostPort(stripBrackets(host), strconv.Itoa(int(port))))
	}
	return s.cfg.Client.DialTCP(ctx, host, port)
}

func (s *MixedServer) dialHTTPUpstream(ctx context.Context, _, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || p == 0 {
		return nil, fmt.Errorf("exit: invalid port %q", portStr)
	}
	return s.dialTarget(ctx, host, uint16(p))
}

type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return nil
}

func closeWrite(c net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}

const mixedHalfCloseGrace = 5 * time.Second

type tunnTunnelEntry struct {
	host    string
	port    uint16
	rewrite bool
	client  net.Conn
	remote  net.Conn
}

// RefreshTunnRewrite closes any active *.tunn SOCKS5/CONNECT tunnels whose
// Host-rewrite state changed under ShouldRewriteTunn so pooled keep-alive
// connections pick up the new policy immediately.
func (s *MixedServer) RefreshTunnRewrite() {
	if s == nil {
		return
	}
	var toClose []net.Conn
	s.mu.Lock()
	for entry := range s.tunnTunnels {
		want := s.cfg.ShouldRewriteTunn != nil && s.cfg.ShouldRewriteTunn(entry.host, entry.port)
		if want != entry.rewrite {
			toClose = append(toClose, entry.client, entry.remote)
		}
	}
	s.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (s *MixedServer) spliceTunnel(conn net.Conn, br *bufio.Reader, upstream net.Conn, host string, port uint16) {
	if hasTunnSuffix(host) {
		if node, ok := naming.ParseTunnHost(host); ok {
			origHost := node + naming.TargetSuffix
			rewrite := s.cfg.ShouldRewriteTunn != nil && s.cfg.ShouldRewriteTunn(origHost, port)
			entry := &tunnTunnelEntry{
				host:    origHost,
				port:    port,
				rewrite: rewrite,
				client:  conn,
				remote:  upstream,
			}
			s.mu.Lock()
			s.tunnTunnels[entry] = struct{}{}
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				delete(s.tunnTunnels, entry)
				s.mu.Unlock()
			}()
			if rewrite {
				stop := context.AfterFunc(s.ctx, func() {
					_ = conn.Close()
					_ = upstream.Close()
				})
				defer stop()
				httprewrite.SpliceOrRewriteHTTPWithIdle(conn, br, upstream, origHost, strconv.Itoa(int(port)), mixedHalfCloseGrace)
				return
			}
		}
	}
	spliceConns(s.ctx, &bufferedConn{Conn: conn, br: br}, upstream)
}

func spliceConns(ctx context.Context, client, upstream net.Conn) {
	if ctx != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = client.Close()
			_ = upstream.Close()
		})
		defer stop()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, client)
		closeWrite(upstream)
	}()
	_, _ = io.Copy(client, upstream)
	closeWrite(client)
	_ = client.SetReadDeadline(time.Now().Add(mixedHalfCloseGrace))
	<-done
}
