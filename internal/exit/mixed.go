package exit

import (
	"bufio"
	"context"
	"encoding/binary"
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
	"tunn.sh/internal/proxyutil"
)

const (
	// DefaultMixedPort is the default loopback port for the local Mixed exit proxy.
	DefaultMixedPort = 22880

	// DefaultMixedAddr is the default loopback listen address for the Mixed proxy.
	DefaultMixedAddr = "127.0.0.1:22880"

	// maxDirectUDPResolves bounds concurrent asynchronous DNS lookups for
	// direct-routed SOCKS5 UDP domain targets.
	maxDirectUDPResolves = 32

	// defaultDirectDialTimeout bounds a direct TCP dial when DirectDial is nil.
	defaultDirectDialTimeout = 15 * time.Second

	// DefaultListenerProbeTimeout bounds the loopback self-dial liveness probe
	// performed by MixedServer.CheckAndEnsureListener when probeTimeout <= 0.
	DefaultListenerProbeTimeout = 200 * time.Millisecond

	mixedProbeMagic byte = 0x00
	mixedProbeLen        = 9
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

// ErrMixedServerClosed is returned by Listen, Serve, or Reset after Close.
var ErrMixedServerClosed = errors.New("exit: mixed server closed")

// DialTunnFunc is an optional callback for dialing <node>.tunn:<port> targets
// directly to a room node without importing internal/webproxy or exitdial.
// When nil, *.tunn targets are rejected with ErrTunnNotRouted.
type DialTunnFunc func(ctx context.Context, node string, port uint16) (net.Conn, error)

// MixedConfig configures a loopback-only MixedServer (HTTP/1.1 + SOCKS5 TCP +
// optional SOCKS5 UDP ASSOCIATE).
type MixedConfig struct {
	// Addr is the loopback listen address. Defaults to DefaultMixedAddr
	// ("127.0.0.1:22880"). Non-loopback addresses are rejected before binding.
	Addr string
	// Client supplies outbound exit streams. Required unless DirectWhenNoExit
	// is true.
	Client *Client
	// DirectWhenNoExit, when true, routes exit-eligible targets via DirectDial
	// whenever Client is nil, no exit node is currently selected, or DialTCP
	// returns ErrNoExitNode. When false (default), public targets fail closed
	// with ErrNoExitNode if no exit node is selected.
	DirectWhenNoExit bool
	// DisableUDP disables binding a loopback UDP socket and rejects SOCKS5
	// UDP ASSOCIATE with CommandNotSupported (0x07).
	DisableUDP bool
	// AcceptAnyAuth, when true, lets SOCKS5 clients that only offer method
	// 0x02 (username/password) connect with any credentials in addition to
	// method 0x00 (no auth).
	AcceptAnyAuth bool
	// DialTunn optionally routes *.tunn:<port> TCP targets (SOCKS5 CONNECT,
	// HTTP CONNECT, plain HTTP, and WebSocket upgrades). When nil, *.tunn
	// targets are rejected with ErrTunnNotRouted.
	DialTunn DialTunnFunc
	// ShouldRewriteTunn optionally reports whether plain HTTP traffic (direct
	// plain HTTP, WebSocket upgrade, or HTTP/1.1 inside SOCKS5/HTTP CONNECT) to
	// a *.tunn:<port> target should have its Host/Origin/Referer/Location
	// headers rewritten to localhost:<port>. Non-HTTP tunnelled traffic (e.g.
	// TLS) is spliced untouched.
	ShouldRewriteTunn func(host string, port uint16) bool
	// OnTunnHTTPResponse is optionally invoked after reading a plain-HTTP
	// *.tunn response with its canonical origin ("<node>.tunn:<port>") and HTTP
	// status code.
	OnTunnHTTPResponse func(origin string, status int)
	// OnTunnHostRejected is optionally invoked when a top-level browser
	// document GET to a plain-HTTP *.tunn target receives a dev-server
	// Host-header rejection while ShouldRewriteTunn is false. Returning a
	// non-empty URL attaches a delayed Refresh header redirecting the browser
	// to that URL.
	OnTunnHostRejected func(httprewrite.HostRejection) string
	// FormatTunnHTTPError optionally formats a plain-HTTP *.tunn dial/upstream
	// error into a custom HTTP response (status code, Content-Type, body).
	FormatTunnHTTPError func(node string, port uint16, err error) (status int, contentType string, body string)
	// DirectDial optionally overrides local direct TCP dialing used for
	// connections routed direct (local/private/LAN targets, DirectHosts,
	// bypass IPs, the active exit node's own public IP, and non-.tunn targets
	// when DirectWhenNoExit is true).
	// Defaults to (&net.Dialer{Timeout: 15s}).DialContext.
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
	// LogPrefix prefixes diagnostic lines written to Log (default "tunn.sh: mixed").
	LogPrefix string
}

// MixedServer is a loopback-only unified local proxy accepting HTTP/1.1
// (CONNECT, plain HTTP keep-alive, WebSocket upgrades), SOCKS5 TCP (no-auth or
// AcceptAnyAuth RFC 1929 framing, socks5h domain semantics), and optional
// SOCKS5 UDP ASSOCIATE on a single loopback host:port.
type MixedServer struct {
	cfg            MixedConfig
	addr           string
	logMu          sync.Mutex
	logw           io.Writer
	logPrefix      string
	router         *exitroute.Router
	transport      *http.Transport
	udpIdleTimeout time.Duration

	bypassIPs           *proxyutil.BypassIPSet
	seedDone            <-chan struct{}
	directUDPResolveSem chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	resetMu sync.Mutex

	mu           sync.Mutex
	ln           net.Listener
	lnGen        uint64
	lnExited     bool
	probeSeq     uint64
	probePending bool
	probeToken   [mixedProbeLen]byte
	probeAck     chan struct{}
	udpConn      *net.UDPConn
	udpStarted   bool
	closed       bool
	conns        map[net.Conn]struct{}
	tunnTunnels  map[*tunnTunnelEntry]struct{}
	wg           sync.WaitGroup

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
	if cfg.Client == nil && !cfg.DirectWhenNoExit {
		return nil, errors.New("exit: MixedConfig.Client is required")
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	logPrefix := strings.TrimSpace(cfg.LogPrefix)
	if logPrefix == "" {
		logPrefix = "tunn.sh: mixed"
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
		logPrefix:           logPrefix,
		router:              router,
		udpIdleTimeout:      udpIdle,
		bypassIPs:           proxyutil.NewBypassIPSet(cfg.ResolveDirect),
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
			if h := proxyutil.NormalizeDirectHost(raw); h != "" {
				norm = append(norm, h)
			}
		}
		router.SetDirectHosts(norm)
		s.seedDone = s.bypassIPs.SeedHosts(ctx, cfg.DirectHosts)
	}
	s.transport = &http.Transport{
		DialContext:        s.dialHTTPUpstream,
		DisableKeepAlives:  true,
		DisableCompression: true,
		Proxy:              nil,
	}
	return s, nil
}

// SetExitRoute updates the exit routing policy used when an exit node is
// active (e.g. "", "all", "bypass:86", "only:86"). It returns the canonical
// policy string ("" for ModeAll).
func (s *MixedServer) SetExitRoute(raw string) (string, error) {
	p, err := exitroute.ParsePolicy(raw)
	if err != nil {
		return "", err
	}
	if s.router != nil {
		s.router.SetPolicy(p)
	}
	return p.String(), nil
}

// ExitRoute returns the canonical exit routing policy string ("" for ModeAll).
func (s *MixedServer) ExitRoute() string {
	if s.router == nil {
		return ""
	}
	return s.router.Policy().String()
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

// Listen binds the loopback TCP listener (and matching UDP relay socket on the
// same host:port unless DisableUDP is set) without starting the accept loops.
func (s *MixedServer) Listen() (net.Listener, error) {
	if _, err := validateLoopbackAddr(s.addr); err != nil {
		return nil, err
	}
	var (
		ln      net.Listener
		udpConn *net.UDPConn
		err     error
	)
	if s.cfg.DisableUDP {
		ln, err = net.Listen("tcp", s.addr)
	} else {
		ln, udpConn, err = listenLoopbackTCPAndUDP(s.addr)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if udpConn != nil {
			_ = udpConn.Close()
		}
		_ = ln.Close()
		return nil, ErrMixedServerClosed
	}
	s.ln = ln
	s.lnExited = false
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

// Serve accepts connections on ln until Close is called or Reset replaces ln.
// Rejects non-loopback listeners before accepting.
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
		return ErrMixedServerClosed
	}
	if s.lnGen > 0 {
		// Reset() already took over listener lifecycle before Serve(ln)
		// started; exit cleanly without clobbering the rebound listener.
		s.mu.Unlock()
		return nil
	}
	s.ln = ln
	s.lnExited = false
	gen := s.lnGen
	var (
		udpConn  *net.UDPConn
		startUDP bool
	)
	if !s.cfg.DisableUDP {
		udpConn = s.udpConn
		if udpConn == nil {
			pc, err := net.ListenPacket("udp", ln.Addr().String())
			if err != nil {
				s.mu.Unlock()
				return err
			}
			udpConn = pc.(*net.UDPConn)
			s.udpConn = udpConn
		}
		startUDP = !s.udpStarted
		if startUDP {
			s.udpStarted = true
			s.wg.Add(1)
		}
	}
	s.mu.Unlock()

	if startUDP && udpConn != nil {
		go func(uc *net.UDPConn) {
			defer s.wg.Done()
			s.udpReadLoop(uc)
		}(udpConn)
	}

	return s.acceptLoop(ln, gen)
}

func (s *MixedServer) acceptLoop(ln net.Listener, gen uint64) error {
	defer func() {
		s.mu.Lock()
		if s.ln == ln && s.lnGen == gen {
			s.lnExited = true
		}
		s.mu.Unlock()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			replaced := s.ln != ln || s.lnGen != gen
			s.mu.Unlock()
			if closed || replaced {
				return nil
			}
			return err
		}
		if !s.trackConn(conn) {
			_ = conn.Close()
			return nil
		}
		go func(c net.Conn) {
			var probeAck chan struct{}
			defer func() {
				s.untrackConn(c)
				_ = c.Close()
				s.wg.Done()
				if probeAck != nil {
					close(probeAck)
				}
			}()
			probeAck = s.handleConn(c)
		}(conn)
	}
}

// resetFallbackAddrs returns the ordered ephemeral loopback fallback addresses
// for MixedServer.Reset when prevAddr cannot be reused. IPv6 loopback listeners
// try "[::1]:0" first before falling back to "127.0.0.1:0" (e.g. if IPv6 became
// unavailable).
func resetFallbackAddrs(prevAddr string) []string {
	if host, _, err := net.SplitHostPort(prevAddr); err == nil {
		if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() && !ip.Is4In6() && ip.IsLoopback() {
			return []string{"[::1]:0", "127.0.0.1:0"}
		}
	}
	return []string{"127.0.0.1:0"}
}

// CheckAndEnsureListener verifies that the loopback TCP listener is still
// alive and accepting connections via a bounded loopback self-dial probe
// (defaulting to DefaultListenerProbeTimeout when probeTimeout <= 0).
//
// If the listener is healthy, idle direct upstream HTTP connections are closed
// while keeping the listener and all active loopback connections intact, and
// (addr, false, nil) is returned. If the listener was closed, reclaimed by the
// OS, or failed the probe, it falls back to Reset() and returns
// (newAddr, true, nil). Returns ErrMixedServerClosed if the server is closed.
func (s *MixedServer) CheckAndEnsureListener(probeTimeout time.Duration) (string, bool, error) {
	if probeTimeout <= 0 {
		probeTimeout = DefaultListenerProbeTimeout
	}
	s.resetMu.Lock()
	defer s.resetMu.Unlock()

	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return "", false, ErrMixedServerClosed
	}
	ln := s.ln
	udpMissing := !s.cfg.DisableUDP && s.udpConn == nil
	if ln == nil || s.lnExited || udpMissing {
		s.mu.Unlock()
		newAddr, err := s.resetLocked()
		return newAddr, err == nil, err
	}
	prevAddr := ln.Addr().String()
	s.probeSeq++
	var tok [mixedProbeLen]byte
	tok[0] = mixedProbeMagic
	binary.BigEndian.PutUint64(tok[1:], s.probeSeq)
	ackCh := make(chan struct{})
	s.probePending = true
	s.probeToken = tok
	s.probeAck = ackCh
	s.mu.Unlock()

	alive := s.probeListenerAddr(prevAddr, tok, ackCh, probeTimeout)

	s.mu.Lock()
	if s.probeAck == ackCh {
		s.probeAck = nil
		s.probePending = false
	}
	closed := s.closed || s.ctx.Err() != nil
	s.mu.Unlock()

	if closed {
		return "", false, ErrMixedServerClosed
	}
	if alive {
		s.transport.CloseIdleConnections()
		return prevAddr, false, nil
	}
	newAddr, err := s.resetLocked()
	return newAddr, err == nil, err
}

func (s *MixedServer) probeListenerAddr(addr string, tok [mixedProbeLen]byte, ackCh <-chan struct{}, timeout time.Duration) bool {
	probeCtx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(probeCtx, "tcp", addr)
	if err != nil {
		return false
	}
	defer conn.Close()

	if dl, ok := probeCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write(tok[:]); err != nil {
		return false
	}
	select {
	case <-ackCh:
		return true
	case <-probeCtx.Done():
		return false
	}
}

// Reset drops every active loopback connection and UDP association, closes the
// old listener, and re-binds on the previous loopback address (falling back to
// [::1]:0 for IPv6 loopback listeners, or 127.0.0.1:0 if the old port cannot
// be reused). A mobile app calls Reset on foreground resume after the OS
// reclaims listening sockets. Returns ErrMixedServerClosed if the server is
// already closed.
func (s *MixedServer) Reset() (string, error) {
	s.resetMu.Lock()
	defer s.resetMu.Unlock()
	return s.resetLocked()
}

func (s *MixedServer) resetLocked() (string, error) {
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return "", ErrMixedServerClosed
	}
	s.lnGen++
	gen := s.lnGen
	oldLn := s.ln
	oldUDP := s.udpConn
	prevAddr := s.addr
	if oldLn != nil {
		prevAddr = oldLn.Addr().String()
	}
	s.ln = nil
	s.udpConn = nil
	s.udpStarted = false
	active := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		active = append(active, c)
	}
	s.mu.Unlock()

	s.closeAllUDPAssocs()
	for _, c := range active {
		_ = c.Close()
	}
	s.transport.CloseIdleConnections()

	if oldLn != nil {
		_ = oldLn.Close()
	}
	if oldUDP != nil {
		_ = oldUDP.Close()
	}

	bind := func(addr string) (net.Listener, *net.UDPConn, error) {
		if s.cfg.DisableUDP {
			ln, err := net.Listen("tcp", addr)
			return ln, nil, err
		}
		return listenLoopbackTCPAndUDP(addr)
	}

	newLn, newUDP, err := bind(prevAddr)
	if err != nil {
		for _, fallback := range resetFallbackAddrs(prevAddr) {
			newLn, newUDP, err = bind(fallback)
			if err == nil {
				break
			}
		}
		if err != nil {
			return "", err
		}
	}

	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		if newUDP != nil {
			_ = newUDP.Close()
		}
		_ = newLn.Close()
		return "", ErrMixedServerClosed
	}
	s.ln = newLn
	s.lnExited = false
	s.udpConn = newUDP
	s.addr = newLn.Addr().String()
	s.wg.Add(1)
	if newUDP != nil {
		s.udpStarted = true
		s.wg.Add(1)
	}
	s.mu.Unlock()

	if newUDP != nil {
		go func(uc *net.UDPConn) {
			defer s.wg.Done()
			s.udpReadLoop(uc)
		}(newUDP)
	}
	go func(ln net.Listener, gen uint64) {
		defer s.wg.Done()
		_ = s.acceptLoop(ln, gen)
	}(newLn, gen)

	return newLn.Addr().String(), nil
}

// Close closes the listener, cancels active connections, and waits for handler
// goroutines to exit. Safe to call multiple times.
func (s *MixedServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.wg.Wait()
		if s.seedDone != nil {
			<-s.seedDone
		}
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
	if s.seedDone != nil {
		<-s.seedDone
	}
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

func (s *MixedServer) logf(format string, args ...any) {
	if s.logw == nil || s.logw == io.Discard {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = fmt.Fprintf(s.logw, s.logPrefix+": "+format+"\n", args...)
}

func (s *MixedServer) handleConn(conn net.Conn) chan struct{} {
	br := bufio.NewReaderSize(conn, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(mixedHandshakeTimeout))
	first, err := br.Peek(1)
	if err != nil {
		s.logf("peek from %s: %v", conn.RemoteAddr(), err)
		return nil
	}
	if first[0] == mixedProbeMagic {
		if ack, matched := s.matchProbe(conn, br); matched {
			return ack
		}
	}
	if first[0] == 0x05 {
		s.handleSOCKS5(conn, br)
		return nil
	}
	if first[0] >= 'A' && first[0] <= 'Z' {
		_ = conn.SetReadDeadline(time.Time{})
		s.handleHTTP(conn, br)
		return nil
	}
	s.logf("handshake from %s: not SOCKS5 (version 0x%02x)", conn.RemoteAddr(), first[0])
	return nil
}

func (s *MixedServer) matchProbe(conn net.Conn, br *bufio.Reader) (chan struct{}, bool) {
	s.mu.Lock()
	pending := s.probePending
	want := s.probeToken
	s.mu.Unlock()
	if !pending {
		return nil, false
	}
	_ = conn.SetReadDeadline(time.Now().Add(DefaultListenerProbeTimeout))
	var got [mixedProbeLen]byte
	if _, err := io.ReadFull(br, got[:]); err != nil {
		return nil, false
	}
	if got != want {
		return nil, false
	}
	s.mu.Lock()
	var ack chan struct{}
	if s.probePending && s.probeToken == got {
		ack = s.probeAck
		s.probeAck = nil
		s.probePending = false
	}
	s.mu.Unlock()
	return ack, true
}

// hasTunnSuffix reports whether host ends with the .tunn suffix (including bare
// ".tunn" and any label depth, case-insensitive). Used to enforce the local
// *.tunn boundary on TCP, HTTP, and UDP ASSOCIATE so malformed or multi-label
// *.tunn hosts never leak to the exit node or direct dialer.
func hasTunnSuffix(host string) bool {
	h := strings.ToLower(host)
	for {
		prev := h
		h = strings.TrimSpace(h)
		h = strings.TrimRight(h, ".")
		if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
			h = h[1 : len(h)-1]
		}
		if h == prev {
			break
		}
	}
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
	return proxyutil.IsSelfTargetAddr(host, strconv.Itoa(int(port)), ln.Addr().String())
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

// AddBypassIP adds ip to the server's always-direct bypass set so traffic to
// tunnel endpoints (external AMP/peer relays, exit candidates) routes direct
// instead of entering the exit tunnel.
func (s *MixedServer) AddBypassIP(ip netip.Addr) {
	if s == nil || s.bypassIPs == nil {
		return
	}
	s.bypassIPs.AddIP(ip)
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
	return s.bypassIPs != nil && s.bypassIPs.Contains(u)
}

// ShouldRouteDirect reports whether host bypasses the exit tunnel.
func (s *MixedServer) ShouldRouteDirect(host string) bool {
	h := proxyutil.NormalizeHost(host)
	if ip, ok := proxyutil.ParseAddrFast(h); ok && ip.Zone() == "" {
		if s.IsBypassIP(ip) {
			return true
		}
	} else if s.bypassIPs != nil && s.bypassIPs.ContainsHost(h) {
		return true
	}
	return s.router.Match(h) == exitroute.ActionDirect
}

func (s *MixedServer) shouldRewriteTunn(origHost string, port uint16) bool {
	return s.cfg.ShouldRewriteTunn != nil && s.cfg.ShouldRewriteTunn(origHost, port)
}

func (s *MixedServer) directDial(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.cfg.DirectDial != nil {
		return s.cfg.DirectDial(ctx, network, addr)
	}
	d := net.Dialer{Timeout: defaultDirectDialTimeout}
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
	if s.ShouldRouteDirect(host) {
		c, err := s.directDial(ctx, "tcp", net.JoinHostPort(stripBrackets(host), strconv.Itoa(int(port))))
		if err != nil {
			return nil, &SOCKS5ReplyError{Code: SOCKS5RepConnectionRefused, Err: err}
		}
		return c, nil
	}
	if s.cfg.DirectWhenNoExit {
		if s.cfg.Client == nil || s.cfg.Client.SelectedNode().Name == "" {
			c, err := s.directDial(ctx, "tcp", net.JoinHostPort(stripBrackets(host), strconv.Itoa(int(port))))
			if err != nil {
				return nil, &SOCKS5ReplyError{Code: SOCKS5RepConnectionRefused, Err: err}
			}
			return c, nil
		}
		c, err := s.cfg.Client.DialTCP(ctx, host, port)
		if err == nil {
			return c, nil
		}
		if errors.Is(err, ErrNoExitNode) {
			dc, derr := s.directDial(ctx, "tcp", net.JoinHostPort(stripBrackets(host), strconv.Itoa(int(port))))
			if derr != nil {
				return nil, &SOCKS5ReplyError{Code: SOCKS5RepConnectionRefused, Err: derr}
			}
			return dc, nil
		}
		return nil, &SOCKS5ReplyError{Code: SOCKS5RepHostUnreachable, Err: fmt.Errorf("exit dial %s:%d: %w", host, port, err)}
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

const mixedHalfCloseGrace = 5 * time.Second

type tunnTunnelEntry struct {
	host    string
	port    uint16
	rewrite bool
	client  net.Conn
	remote  net.Conn
}

// RefreshTunnRewrite closes any active *.tunn SOCKS5/CONNECT/Upgrade tunnels
// whose Host-rewrite state changed under ShouldRewriteTunn so pooled keep-alive
// connections pick up the new policy immediately.
func (s *MixedServer) RefreshTunnRewrite() {
	if s == nil {
		return
	}
	var toClose []net.Conn
	s.mu.Lock()
	for entry := range s.tunnTunnels {
		want := s.shouldRewriteTunn(entry.host, entry.port)
		if want != entry.rewrite {
			toClose = append(toClose, entry.client, entry.remote)
		}
	}
	s.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (s *MixedServer) registerTunnTunnel(origHost string, port uint16, client, remote net.Conn) (entry *tunnTunnelEntry, rewrite bool, stale bool) {
	rewrite = s.shouldRewriteTunn(origHost, port)
	entry = &tunnTunnelEntry{
		host:    origHost,
		port:    port,
		rewrite: rewrite,
		client:  client,
		remote:  remote,
	}
	s.mu.Lock()
	s.tunnTunnels[entry] = struct{}{}
	s.mu.Unlock()
	if s.shouldRewriteTunn(origHost, port) != rewrite {
		s.unregisterTunnTunnel(entry)
		return nil, rewrite, true
	}
	return entry, rewrite, false
}

func (s *MixedServer) unregisterTunnTunnel(entry *tunnTunnelEntry) {
	if entry == nil {
		return
	}
	s.mu.Lock()
	delete(s.tunnTunnels, entry)
	s.mu.Unlock()
}

func (s *MixedServer) spliceTunnel(conn net.Conn, br *bufio.Reader, upstream net.Conn, host string, port uint16) {
	stop := context.AfterFunc(s.ctx, func() {
		_ = conn.Close()
		_ = upstream.Close()
	})
	defer stop()

	if hasTunnSuffix(host) {
		if node, ok := naming.ParseTunnHost(host); ok {
			origHost := node + naming.TargetSuffix
			entry, rewrite, stale := s.registerTunnTunnel(origHost, port, conn, upstream)
			if stale {
				return
			}
			defer s.unregisterTunnTunnel(entry)
			if rewrite {
				httprewrite.SpliceOrRewriteHTTPWithIdle(conn, br, upstream, origHost, strconv.Itoa(int(port)), mixedHalfCloseGrace)
				return
			}
		}
	}
	httprewrite.Splice(&httprewrite.BufConn{Conn: conn, R: br}, nil, upstream, mixedHalfCloseGrace)
}
