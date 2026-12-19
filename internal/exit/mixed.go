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

	"tunn.sh/internal/naming"
)

const (
	// DefaultMixedPort is the default loopback port for the local Mixed exit proxy.
	DefaultMixedPort = 22880

	// DefaultMixedAddr is the default loopback listen address for the Mixed proxy.
	DefaultMixedAddr = "127.0.0.1:22880"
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
	// DirectDial optionally overrides local direct TCP dialing used when
	// bypassing the exit tunnel for connections targeting the active exit
	// node's own public IP (preventing hairpinning on NAT/EIP cloud VMs).
	// Defaults to (&net.Dialer{}).DialContext.
	DirectDial func(ctx context.Context, network, addr string) (net.Conn, error)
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
	transport      *http.Transport
	udpIdleTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	ln         net.Listener
	udpConn    *net.UDPConn
	udpStarted bool
	closed     bool
	conns      map[net.Conn]struct{}
	wg         sync.WaitGroup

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
	s := &MixedServer{
		cfg:            cfg,
		addr:           addr,
		logw:           logw,
		udpIdleTimeout: udpIdle,
		ctx:            ctx,
		cancel:         cancel,
		conns:          make(map[net.Conn]struct{}),
		udpAssocs:      make(map[*socks5UDPAssoc]struct{}),
		udpByClient:    make(map[netip.AddrPort]*socks5UDPAssoc),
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

// parseTunnHost reports whether host is a valid single-label <node>.tunn
// domain (case-insensitive, matching webproxy.tunnNode) and returns the node name.
func parseTunnHost(host string) (string, bool) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !strings.HasSuffix(h, naming.TargetSuffix) {
		return "", false
	}
	node := strings.TrimSuffix(h, naming.TargetSuffix)
	if !naming.ValidName(node) {
		return "", false
	}
	return node, true
}

// hasTunnSuffix reports whether host ends with the .tunn suffix (any label
// depth, case-insensitive). Used to reject *.tunn targets on UDP ASSOCIATE.
func hasTunnSuffix(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return len(h) > len(naming.TargetSuffix) && strings.HasSuffix(h, naming.TargetSuffix)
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
	if h == "localhost" || strings.EqualFold(h, boundHost) {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func (s *MixedServer) directDial(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.cfg.DirectDial != nil {
		return s.cfg.DirectDial(ctx, network, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// exitSelfIPBypass reports whether host is a public IP literal matching the
// active exit node's own remote IP. Bypassing such connections locally avoids
// hairpinning through the exit node (which fails on NAT/EIP cloud VMs) while
// preserving socks5h zero-DNS-leak semantics (domain names are never resolved
// locally) and never bypassing private/loopback IPs.
func (s *MixedServer) exitSelfIPBypass(host string) (netip.Addr, bool) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	ip, err := netip.ParseAddr(h)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, false
	}
	ip = ip.Unmap()
	if !IsAllowedExitIP(ip) {
		return netip.Addr{}, false
	}
	exitIP := s.cfg.Client.RemoteIP()
	if !exitIP.IsValid() || exitIP.Zone() != "" {
		return netip.Addr{}, false
	}
	if ip != exitIP.Unmap() {
		return netip.Addr{}, false
	}
	return ip, true
}

func (s *MixedServer) dialTarget(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if node, ok := parseTunnHost(host); ok {
		if s.cfg.DialTunn == nil {
			return nil, ErrTunnNotRouted
		}
		return s.cfg.DialTunn(ctx, node, port)
	}
	if s.isSelfTarget(host, port) {
		return nil, ErrAddrNotAllowed
	}
	if ip, ok := s.exitSelfIPBypass(host); ok {
		return s.directDial(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))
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

func spliceConns(client, upstream net.Conn) {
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
