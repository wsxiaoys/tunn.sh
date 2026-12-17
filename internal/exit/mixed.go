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

// SOCKS5 wire constants (RFC 1928).
const (
	socks5Ver = 0x05

	socks5MethodNoAuth = 0x00
	socks5MethodNone   = 0xff

	socks5CmdConnect      = 0x01
	socks5CmdUDPAssociate = 0x03

	socks5RepSuccess              = 0x00
	socks5RepGeneralFailure       = 0x01
	socks5RepConnectionNotAllowed = 0x02
	socks5RepCommandNotSupported  = 0x07
	socks5RepAddrNotSupported     = 0x08
)

func (s *MixedServer) handleSOCKS5(conn net.Conn, br *bufio.Reader) {
	// 1. Method negotiation: [VER][NMETHODS][METHODS...]
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	if hdr[0] != socks5Ver {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	noAuthOffered := false
	for _, m := range methods {
		if m == socks5MethodNoAuth {
			noAuthOffered = true
			break
		}
	}
	if !noAuthOffered {
		_, _ = conn.Write([]byte{socks5Ver, socks5MethodNone})
		return
	}
	if _, err := conn.Write([]byte{socks5Ver, socks5MethodNoAuth}); err != nil {
		return
	}

	// 2. Request: [VER][CMD][RSV][ATYP][DST.ADDR][DST.PORT]
	var req [4]byte
	if _, err := io.ReadFull(br, req[:]); err != nil {
		return
	}
	if req[0] != socks5Ver {
		return
	}
	cmd := req[1]
	atyp := req[3]

	var host string
	switch atyp {
	case AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(br, raw[:]); err != nil {
			return
		}
		host = netip.AddrFrom4(raw).String()
	case AtypDomain:
		var lb [1]byte
		if _, err := io.ReadFull(br, lb[:]); err != nil {
			return
		}
		if lb[0] == 0 {
			writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
			return
		}
		dom := make([]byte, lb[0])
		if _, err := io.ReadFull(br, dom); err != nil {
			return
		}
		host = string(dom)
	case AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(br, raw[:]); err != nil {
			return
		}
		host = netip.AddrFrom16(raw).String()
	default:
		writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
		return
	}

	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(pb[:])

	_ = conn.SetReadDeadline(time.Time{})

	switch cmd {
	case socks5CmdConnect:
		if port == 0 {
			writeSOCKS5Reply(conn, socks5RepGeneralFailure)
			return
		}
		dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
		upstream, err := s.dialTarget(dialCtx, host, port)
		cancel()
		if err != nil {
			writeSOCKS5Reply(conn, socks5ReplyForErr(err))
			return
		}
		defer upstream.Close()

		if err := writeSOCKS5Reply(conn, socks5RepSuccess); err != nil {
			return
		}
		spliceConns(&bufferedConn{Conn: conn, br: br}, upstream)

	case socks5CmdUDPAssociate:
		s.handleSOCKS5UDPAssociate(conn, br, atyp, host, port)
		return

	default:
		writeSOCKS5Reply(conn, socks5RepCommandNotSupported)
		return
	}
}

func socks5ReplyForErr(err error) byte {
	switch {
	case errors.Is(err, ErrTunnNotRouted), errors.Is(err, ErrAddrNotAllowed):
		return socks5RepConnectionNotAllowed
	default:
		return socks5RepGeneralFailure
	}
}

func writeSOCKS5Reply(w io.Writer, rep byte) error {
	_, err := w.Write([]byte{socks5Ver, rep, 0x00, AtypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

func (s *MixedServer) handleHTTP(conn net.Conn, br *bufio.Reader) {
	bw := bufio.NewWriter(conn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method == http.MethodConnect {
			s.handleHTTPConnect(conn, br, bw, req)
			return
		}
		keepAlive := s.handleHTTPForward(conn, br, bw, req)
		if keepAlive {
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				_ = req.Body.Close()
				return
			}
		}
		_ = req.Body.Close()
		if !keepAlive {
			return
		}
	}
}

func (s *MixedServer) handleHTTPConnect(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, req *http.Request) {
	defer req.Body.Close()

	target := req.URL.Host
	if target == "" {
		target = req.Host
	}
	host, port, err := splitHostPortDefault(target, 443)
	if err != nil {
		writeHTTPError(bw, http.StatusBadRequest, "invalid CONNECT target", true)
		return
	}

	dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
	upstream, err := s.dialTarget(dialCtx, host, port)
	cancel()
	if err != nil {
		writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		return
	}
	defer upstream.Close()

	if _, err := bw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}
	spliceConns(&bufferedConn{Conn: conn, br: br}, upstream)
}

func (s *MixedServer) handleHTTPForward(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, req *http.Request) (keepAlive bool) {
	target := req.URL.Host
	if target == "" {
		target = req.Host
	}
	defaultPort := uint16(80)
	if strings.EqualFold(req.URL.Scheme, "https") {
		defaultPort = 443
	}
	host, port, err := splitHostPortDefault(target, defaultPort)
	if err != nil {
		writeHTTPError(bw, http.StatusBadRequest, "invalid proxy request target", true)
		return false
	}

	reqKeepAlive := !req.Close && (req.ProtoAtLeast(1, 1) || strings.EqualFold(req.Header.Get("Connection"), "keep-alive"))

	if _, isTunn := parseTunnHost(host); isTunn {
		if s.cfg.TunnHTTPHandler != nil {
			tunnReq := req.WithContext(s.ctx)
			if tunnReq.Body != nil && tunnReq.Body != http.NoBody {
				tunnReq.Body = io.NopCloser(tunnReq.Body)
			}
			if tunnReq.URL.Host == "" {
				tunnReq.URL.Host = target
			}
			rw := &mixedHTTPResponseWriter{
				conn:      conn,
				br:        br,
				bw:        bw,
				header:    make(http.Header),
				closeConn: !reqKeepAlive,
				isHead:    req.Method == http.MethodHead,
				isHTTP10:  !req.ProtoAtLeast(1, 1),
			}
			s.cfg.TunnHTTPHandler.ServeHTTP(rw, tunnReq)
			if rw.hijacked {
				return false
			}
			rw.finish()
			return !rw.closeConn && rw.writeErr == nil
		}
		if s.cfg.DialTunn == nil {
			writeHTTPError(bw, http.StatusBadGateway, ErrTunnNotRouted.Error(), true)
			return false
		}
	}

	outReq := req.Clone(s.ctx)
	outReq.RequestURI = ""
	if outReq.Body != nil && outReq.Body != http.NoBody {
		outReq.Body = io.NopCloser(outReq.Body)
	}
	if outReq.URL.Scheme == "" {
		outReq.URL.Scheme = "http"
	}
	if outReq.Host == "" {
		outReq.Host = target
	}
	outReq.URL.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
	stripHopByHopHeaders(outReq.Header)

	resp, err := s.transport.RoundTrip(outReq)
	if err != nil {
		writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		return false
	}
	defer resp.Body.Close()

	stripHopByHopHeaders(resp.Header)

	canKeepAlive := reqKeepAlive && (resp.ContentLength >= 0 || len(resp.TransferEncoding) > 0)
	resp.Close = !canKeepAlive

	if err := resp.Write(bw); err != nil {
		return false
	}
	if err := bw.Flush(); err != nil {
		return false
	}
	return canKeepAlive
}

// mixedHTTPResponseWriter adapts a raw MixedServer HTTP connection for an
// http.Handler (specifically TunnHTTPHandler), supporting HTTP/1.1 framing
// (Content-Length or chunked), http.Flusher, and http.Hijacker for WebSocket
// upgrades.
type mixedHTTPResponseWriter struct {
	conn          net.Conn
	br            *bufio.Reader
	bw            *bufio.Writer
	header        http.Header
	status        int
	wroteHeader   bool
	hijacked      bool
	closeConn     bool
	isHead        bool
	isHTTP10      bool
	noBody        bool
	hasCL         bool
	contentLength int64
	written       int64
	chunked       bool
	writeErr      error
}

func (w *mixedHTTPResponseWriter) Header() http.Header {
	return w.header
}

func (w *mixedHTTPResponseWriter) WriteHeader(code int) {
	if w.hijacked || w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code

	w.noBody = w.isHead || code == http.StatusNoContent || code == http.StatusNotModified || (code >= 100 && code < 200)
	if rawCL := strings.TrimSpace(w.header.Get("Content-Length")); rawCL != "" {
		if cl, err := strconv.ParseInt(rawCL, 10, 64); err == nil && cl >= 0 {
			w.hasCL = true
			w.contentLength = cl
		}
	}
	if !w.noBody && !w.hasCL {
		if w.isHTTP10 {
			w.closeConn = true
		} else {
			w.chunked = true
		}
	}

	statusText := http.StatusText(code)
	if statusText == "" {
		statusText = "status code " + strconv.Itoa(code)
	}
	if _, err := fmt.Fprintf(w.bw, "HTTP/1.1 %d %s\r\n", code, statusText); err != nil {
		w.writeErr = err
		return
	}
	exclude := map[string]bool{
		"Connection":        true,
		"Transfer-Encoding": true,
	}
	if err := w.header.WriteSubset(w.bw, exclude); err != nil {
		w.writeErr = err
		return
	}
	if w.chunked {
		if _, err := w.bw.WriteString("Transfer-Encoding: chunked\r\n"); err != nil {
			w.writeErr = err
			return
		}
	}
	if w.closeConn {
		if _, err := w.bw.WriteString("Connection: close\r\n"); err != nil {
			w.writeErr = err
			return
		}
	} else {
		if _, err := w.bw.WriteString("Connection: keep-alive\r\n"); err != nil {
			w.writeErr = err
			return
		}
	}
	if _, err := w.bw.WriteString("\r\n"); err != nil {
		w.writeErr = err
	}
}

func (w *mixedHTTPResponseWriter) Write(p []byte) (int, error) {
	if w.hijacked {
		return 0, http.ErrHijacked
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.chunked {
		if _, err := fmt.Fprintf(w.bw, "%x\r\n", len(p)); err != nil {
			w.writeErr = err
			return 0, err
		}
		n, err := w.bw.Write(p)
		w.written += int64(n)
		if err != nil {
			w.writeErr = err
			return n, err
		}
		if _, err := w.bw.WriteString("\r\n"); err != nil {
			w.writeErr = err
			return n, err
		}
		return n, nil
	}
	n, err := w.bw.Write(p)
	w.written += int64(n)
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

func (w *mixedHTTPResponseWriter) Flush() {
	if w.hijacked {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.writeErr == nil {
		if err := w.bw.Flush(); err != nil {
			w.writeErr = err
		}
	}
}

func (w *mixedHTTPResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.hijacked {
		return nil, nil, http.ErrHijacked
	}
	if w.wroteHeader {
		return nil, nil, errors.New("exit: cannot hijack after writing response header")
	}
	w.hijacked = true
	return w.conn, bufio.NewReadWriter(w.br, w.bw), nil
}

func (w *mixedHTTPResponseWriter) finish() {
	if w.hijacked {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.noBody && w.hasCL && w.written != w.contentLength {
		w.closeConn = true
	}
	if w.chunked && w.writeErr == nil {
		if _, err := w.bw.WriteString("0\r\n\r\n"); err != nil {
			w.writeErr = err
		}
	}
	if w.writeErr == nil {
		if err := w.bw.Flush(); err != nil {
			w.writeErr = err
		}
	}
}

func splitHostPortDefault(hostport string, defaultPort uint16) (string, uint16, error) {
	hp := strings.TrimSpace(hostport)
	if hp == "" {
		return "", 0, errors.New("empty host")
	}
	host, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		// No port supplied; strip brackets for bare IPv6 literals.
		if strings.HasPrefix(hp, "[") && strings.HasSuffix(hp, "]") {
			hp = hp[1 : len(hp)-1]
		}
		if hp == "" || strings.ContainsAny(hp, " \t\r\n") {
			return "", 0, fmt.Errorf("invalid host %q", hostport)
		}
		return hp, defaultPort, nil
	}
	if host == "" {
		return "", 0, fmt.Errorf("empty host in %q", hostport)
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || p == 0 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, uint16(p), nil
}

func writeHTTPError(bw *bufio.Writer, status int, msg string, closeConn bool) {
	body := msg + "\n"
	connHdr := "keep-alive"
	if closeConn {
		connHdr = "close"
	}
	_, _ = fmt.Fprintf(bw,
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: %s\r\n\r\n%s",
		status, http.StatusText(status), len(body), connHdr, body,
	)
	_ = bw.Flush()
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailers",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if f := strings.TrimSpace(field); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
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
