// Package webproxy implements `tunn web`: a loopback HTTP/CONNECT/PAC proxy
// that routes a desktop browser's http(s)://<node>.tunn:<port> traffic to a
// room node without a TUN device or root.
//
// Every node is backed by one pooled system `ssh -N -D 127.0.0.1:<port>` child,
// which inherits ~/.ssh/config, IdentityAgent, known_hosts and any
// `ProxyCommand tunn dial` from the user's environment. The proxy dials the
// node's loopback target through that child's SOCKS5 listener, so there is no
// per-request fork, no root, and no browser SOCKS5 auth dialog.
package webproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

// DefaultPort is the loopback port the proxy listens on by default.
const DefaultPort = 22879

// PACPath is the origin-form path the handler serves the PAC file on.
const PACPath = "/proxy.pac"

// hijackHalfCloseGrace bounds how long a hijacked browser connection may stay
// open after the node backend has closed, so a dead backend cannot pin a pooled
// backend slot.
const hijackHalfCloseGrace = 5 * time.Second

// Config configures a Handler or Server.
type Config struct {
	// Addr is the loopback listen address. Default "127.0.0.1:22879"; it must
	// be a loopback host.
	Addr string
	// PACProxyAddr is the loopback proxy address advertised in /proxy.pac
	// (e.g. "127.0.0.1:22880"). When empty, /proxy.pac defaults to Addr.
	PACProxyAddr string
	// BypassHosts is an optional list of hostnames (e.g. the relay host) that
	// /proxy.pac always routes DIRECT when Exit PAC mode is active.
	BypassHosts []string
	// SSH is the ssh command prefix (the first element is the binary). Default
	// $TUNN_SSH, or ["ssh"].
	SSH []string
	// IdleTimeout is how long a node's idle `ssh -N -D` child is kept before it
	// is reaped. Default 15 minutes.
	IdleTimeout time.Duration
	// Log receives diagnostic lines; nil discards them.
	Log io.Writer
	// RewriteRules sets initial Host-header rewrite rules ("*" or canonical
	// <node>.tunn:<port> -> bool). May be updated at runtime via SetRewriteRules.
	RewriteRules map[string]bool
	// OnHostRejected is an optional hook invoked when a top-level browser
	// document GET receives a dev-server Host-header rejection while rewrite is
	// off with no explicit per-origin rule. Returning a non-empty URL attaches
	// a delayed Refresh header redirecting the browser to that URL.
	OnHostRejected func(HostRejection) string

	// spawn overrides the backend spawner; tests set it to run without ssh.
	spawn spawnFunc
}

// Handler is a mountable *.tunn HTTP/CONNECT/PAC proxy handler that owns no
// listener. It can be mounted on a caller-owned http.Server alongside a
// fallback handler (next) and toggled on or off at runtime.
type Handler struct {
	cfg     Config
	pool    *pool
	addr    string
	logw    io.Writer
	next    http.Handler
	enabled atomic.Bool

	rewriteMu    sync.RWMutex
	rewriteRules map[string]bool

	pacMu          sync.RWMutex
	pacProxyAddr   string
	pacExitActive  bool
	pacBypassHosts []string

	recentMu sync.Mutex
	recent   []RecentOrigin

	closeOnce sync.Once
}

// NewHandler builds the *.tunn proxy handler. next receives every request that
// is not the PAC file and not a proxy request (absolute-URI http:// or
// CONNECT). A nil next falls back to the proxy's HTTP path, matching Start's
// historical behaviour.
func NewHandler(cfg Config, next http.Handler) (*Handler, error) {
	addr, err := normalizeAddr(cfg.Addr)
	if err != nil {
		return nil, err
	}
	cfg.Addr = addr
	if len(cfg.SSH) == 0 {
		if env := strings.Fields(os.Getenv("TUNN_SSH")); len(env) > 0 {
			cfg.SSH = env
		} else {
			cfg.SSH = []string{"ssh"}
		}
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Minute
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}

	h := &Handler{
		cfg:            cfg,
		addr:           addr,
		logw:           logw,
		next:           next,
		rewriteRules:   normalizeRewriteRules(cfg.RewriteRules),
		pacProxyAddr:   strings.TrimSpace(cfg.PACProxyAddr),
		pacBypassHosts: normalizeBypassHosts(cfg.BypassHosts),
	}
	h.enabled.Store(true)
	spawn := cfg.spawn
	if spawn == nil {
		spawn = h.spawnSSH
	}
	h.pool = newPool(cfg.IdleTimeout, spawn, h.logf)
	return h, nil
}

// SetEnabled enables or disables *.tunn forwarding at runtime. Disabling
// stops new forwarding immediately and evicts idle pooled backends; PACPath
// and next keep being served.
func (h *Handler) SetEnabled(enabled bool) {
	h.enabled.Store(enabled)
	if !enabled {
		h.pool.flushIdleBackends()
	}
}

// Enabled reports whether *.tunn forwarding is currently enabled.
func (h *Handler) Enabled() bool { return h.enabled.Load() }

// SetPACProxyAddr sets the loopback proxy address advertised by /proxy.pac
// (e.g. "127.0.0.1:22880"). Safe to call concurrently with PAC requests.
func (h *Handler) SetPACProxyAddr(proxyAddr string) {
	h.pacMu.Lock()
	h.pacProxyAddr = strings.TrimSpace(proxyAddr)
	h.pacMu.Unlock()
}

// SetExitPACActive toggles whether /proxy.pac routes public hosts (in addition
// to *.tunn) through the unified proxy address. Safe to call concurrently with
// PAC requests.
func (h *Handler) SetExitPACActive(active bool) {
	h.pacMu.Lock()
	h.pacExitActive = active
	h.pacMu.Unlock()
}

// ExitPACActive reports whether /proxy.pac currently includes public-host exit
// routing rules.
func (h *Handler) ExitPACActive() bool {
	h.pacMu.RLock()
	active := h.pacExitActive
	h.pacMu.RUnlock()
	return active
}

// DialNode dials a room node's loopback port through the handler's pooled SSH
// backends. It operates independently of h.Enabled() and bypasses the HTTP
// proxy surface, allowing the unified Mixed proxy (:22880) to route *.tunn
// traffic without importing internal/webproxy into internal/exit.
func (h *Handler) DialNode(ctx context.Context, node string, port int) (net.Conn, error) {
	node = strings.ToLower(strings.TrimSpace(node))
	if !naming.ValidName(node) {
		return nil, fmt.Errorf("webproxy: invalid node name %q", node)
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("webproxy: invalid port %d", port)
	}
	return h.pool.dial(ctx, node, port)
}

// Close terminates every pooled ssh child. It owns no listener.
func (h *Handler) Close() error {
	h.closeOnce.Do(func() {
		h.pool.close()
	})
	return nil
}

// Server is a running loopback proxy.
type Server struct {
	ln      net.Listener
	srv     *http.Server
	handler *Handler
	addr    string

	closeOnce sync.Once
	closeErr  error
}

// Start binds the loopback listener and serves the proxy until Close.
func Start(cfg Config) (*Server, error) {
	addr, err := normalizeAddr(cfg.Addr)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("webproxy: listen on %s: %w", addr, err)
	}

	cfg.Addr = ln.Addr().String()
	h, err := NewHandler(cfg, nil)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	s := &Server{
		ln:      ln,
		handler: h,
		addr:    cfg.Addr,
	}
	s.srv = &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(h.logw, "", 0),
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.logf("webproxy: serve: %v", err)
		}
	}()
	return s, nil
}

func normalizeAddr(addr string) (string, error) {
	if addr == "" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(DefaultPort))
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("webproxy: invalid Addr %q: %w", addr, err)
	}
	if !isLoopbackHost(host) {
		return "", fmt.Errorf("webproxy: Addr %q must be loopback", addr)
	}
	return addr, nil
}

// Addr returns the address the proxy is listening on.
func (s *Server) Addr() string { return s.addr }

// PACURL returns the URL of the proxy's PAC file.
func (s *Server) PACURL() string { return "http://" + s.addr + PACPath }

// Close stops the HTTP listener and terminates every pooled ssh child.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.srv.Close()
		_ = s.handler.Close()
	})
	return s.closeErr
}

// ServeHTTP dispatches CONNECT, PAC, and proxied HTTP requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// ServeHTTP dispatches CONNECT and absolute-URI requests to the proxy path,
// origin-form PACPath to the PAC file, and everything else to next (or the
// proxy's HTTP path when next is nil).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		h.handleConnect(w, r)
		return
	}
	if r.URL.IsAbs() || r.URL.Host != "" {
		h.handleHTTP(w, r)
		return
	}
	if r.URL.Path == PACPath {
		h.handlePAC(w, r)
		return
	}
	if h.next != nil {
		h.next.ServeHTTP(w, r)
		return
	}
	h.handleHTTP(w, r)
}

// handlePAC serves the autoconfig script for direct (non-proxy) requests.
func (h *Handler) handlePAC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Hostname and literal-IP matching only: never isInNet() or dnsResolve().
	h.pacMu.RLock()
	proxyAddr := h.pacProxyAddr
	exitActive := h.pacExitActive
	bypassHosts := append([]string(nil), h.pacBypassHosts...)
	h.pacMu.RUnlock()
	if proxyAddr == "" {
		proxyAddr = h.addr
	}
	body := BuildPAC(PACConfig{
		ProxyAddr:   proxyAddr,
		ExitActive:  exitActive,
		BypassHosts: bypassHosts,
	})
	w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
}

// handleHTTP forwards a plain HTTP or WebSocket request to the target node.
func (h *Handler) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		h.writeForbidden(w)
		return
	}
	t, ok := parseTarget(requestHost(r), 80)
	if !ok {
		h.writeForbidden(w)
		return
	}
	if httprewrite.IsUpgrade(r.Header) {
		h.handleUpgrade(w, r, t)
		return
	}

	conn, err := h.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		h.writeBadGateway(w, r, t, err)
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(r.Context(), func() { _ = conn.Close() })
	defer stop()

	origHost := t.node + naming.TargetSuffix
	portStr := strconv.Itoa(t.port)
	originKey := origHost + ":" + portStr
	rewrite, explicit := h.shouldRewrite(origHost, t.port)

	outreq := r.Clone(r.Context())
	outreq.RequestURI = ""
	outreq.URL.Scheme = "http"
	outreq.URL.Host = net.JoinHostPort("127.0.0.1", portStr)
	outreq.Header = r.Header.Clone()
	stripHopByHop(outreq.Header)
	if rewrite {
		httprewrite.RewriteRequestHeaders(outreq, origHost, portStr)
	}

	if err := outreq.Write(conn); err != nil {
		h.writeBadGateway(w, r, t, &DialError{Node: t.node, Err: err})
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), outreq)
	if err != nil {
		h.writeBadGateway(w, r, t, &DialError{Node: t.node, Err: err})
		return
	}
	defer resp.Body.Close()

	h.recordRecentOrigin(originKey, resp.StatusCode)

	if rewrite {
		httprewrite.RewriteResponseHeaders(resp, origHost, portStr)
	}
	stripHopByHop(resp.Header)
	copyHeader(w.Header(), resp.Header)
	if rewrite {
		w.Header().Set("X-Tunn-Rewrite-Host", httprewrite.LocalhostHeader(portStr))
	}

	var body io.Reader = resp.Body
	if !rewrite && !explicit && h.cfg.OnHostRejected != nil &&
		isTopLevelDocNav(r) && isSniffableRejectionResponse(resp) {
		sniffed, _ := io.ReadAll(io.LimitReader(resp.Body, hostRejectionSniffLimit))
		body = io.MultiReader(bytes.NewReader(sniffed), resp.Body)
		if matchesHostRejectionBody(sniffed) {
			origURL := "http://" + httprewrite.OrigHostHeader(origHost, portStr) + r.URL.RequestURI()
			if promptURL := h.cfg.OnHostRejected(HostRejection{
				Origin:  originKey,
				URL:     origURL,
				Status:  resp.StatusCode,
				Snippet: extractRejectionSnippet(sniffed),
			}); promptURL != "" {
				w.Header().Set("Refresh", "3; url="+promptURL)
				w.Header().Set("Cache-Control", "no-store")
			}
		}
	}

	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, body)
}

// handleUpgrade tunnels a WebSocket / upgrade request bidirectionally so the
// 101 handshake and the framed stream pass through untouched.
func (h *Handler) handleUpgrade(w http.ResponseWriter, r *http.Request, t target) {
	conn, err := h.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		h.writeBadGateway(w, r, t, err)
		return
	}
	defer conn.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "webproxy: hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		h.logf("webproxy: hijack: %v", err)
		return
	}
	defer client.Close()

	outreq := r
	origHost := t.node + naming.TargetSuffix
	if rewrite, _ := h.shouldRewrite(origHost, t.port); rewrite {
		cp := r.Clone(r.Context())
		cp.Host = hostHeader(r)
		cp.Header = r.Header.Clone()
		httprewrite.RewriteRequestHeaders(cp, origHost, strconv.Itoa(t.port))
		outreq = cp
	}

	if err := writeUpgradeRequest(conn, outreq); err != nil {
		h.logf("webproxy: write upgrade request: %v", err)
		return
	}
	var clientReader io.Reader
	if brw != nil {
		clientReader = brw
	}
	httprewrite.Splice(client, clientReader, conn, hijackHalfCloseGrace)
}

// handleConnect tunnels an HTTPS/WSS CONNECT request. No first-byte TLS
// sniffing: the tunnel is opaque.
func (h *Handler) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		h.writeForbidden(w)
		return
	}
	t, ok := parseTarget(requestHost(r), 443)
	if !ok {
		h.writeForbidden(w)
		return
	}
	conn, err := h.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		h.writeBadGateway(w, r, t, err)
		return
	}
	defer conn.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "webproxy: hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		h.logf("webproxy: hijack: %v", err)
		return
	}
	defer client.Close()

	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	var clientReader io.Reader
	if brw != nil {
		clientReader = brw
	}
	httprewrite.Splice(client, clientReader, conn, hijackHalfCloseGrace)
}

// writeUpgradeRequest writes the request in origin-form, preserving the
// Connection/Upgrade hop-by-hop headers the handshake needs.
func writeUpgradeRequest(w io.Writer, r *http.Request) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\n", r.Method, r.URL.RequestURI())
	fmt.Fprintf(&b, "Host: %s\r\n", hostHeader(r))
	for k, vs := range r.Header {
		if isHopByHop(k) && !strings.EqualFold(k, "Connection") && !strings.EqualFold(k, "Upgrade") {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("\r\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// target is a validated proxy destination.
type target struct {
	node string
	port int
}

// parseTarget normalizes hostport and accepts only a single-label <node>.tunn.
// defPort is used when the request omits a port.
func parseTarget(hostport string, defPort int) (target, bool) {
	host := hostport
	port := defPort
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = h
		if p != "" {
			n, perr := strconv.Atoi(p)
			if perr != nil || n < 1 || n > 65535 {
				return target{}, false
			}
			port = n
		}
	}
	name, ok := tunnNode(httprewrite.NormalizeHost(host))
	if !ok {
		return target{}, false
	}
	return target{node: name, port: port}, true
}

// tunnNode reports whether host addresses a room node and returns its name.
// Only a valid single-label "<node>.tunn" form routes: bare ".tunn",
// multi-label "a.b.tunn", and invalid labels (leading "-", "@", "+", etc.)
// are rejected. This mirrors internal/socks and mesh.ParseTarget.
func tunnNode(host string) (string, bool) {
	if !strings.HasSuffix(host, naming.TargetSuffix) {
		return "", false
	}
	name := strings.TrimSuffix(host, naming.TargetSuffix)
	if !naming.ValidName(name) {
		return "", false
	}
	return name, true
}

func requestHost(r *http.Request) string {
	if r.URL.Host != "" {
		return r.URL.Host
	}
	return r.Host
}

func hostHeader(r *http.Request) string {
	if r.Host != "" {
		return r.Host
	}
	return r.URL.Host
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// writeForbidden rejects a non-node target or a request while forwarding is disabled.
func (h *Handler) writeForbidden(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, "webproxy: only http(s)://<node>.tunn targets are proxied\n")
}

// --- hop-by-hop headers -----------------------------------------------------

func isHopByHop(key string) bool {
	switch textproto.CanonicalMIMEHeaderKey(key) {
	case "Connection", "Proxy-Connection", "Keep-Alive",
		"Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

// stripHopByHop removes hop-by-hop headers, plus any header named by
// Connection, per RFC 7230 §6.1.
func stripHopByHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = textproto.TrimString(name); name != "" {
				h.Del(name)
			}
		}
	}
	for k := range h {
		if isHopByHop(k) {
			h.Del(k)
		}
	}
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// --- 502 diagnostics --------------------------------------------------------

type failureKind int

const (
	failOther failureKind = iota
	failHostKey
	failOffline
	failRefused
)

type failure struct {
	kind   failureKind
	node   string
	port   int
	stderr string
}

// isSSHHostKeyFailure reports whether stderr captured from the external
// OpenSSH `ssh` subprocess indicates a host key verification failure. OpenSSH
// exits with status 255 for all connection and auth errors and exposes no
// structured error code, so matching its canonical diagnostic text is the only
// way to distinguish a host key failure from an offline node.
func isSSHHostKeyFailure(stderr string) bool {
	return strings.Contains(stderr, "Host key verification failed")
}

// classifyFailure maps a dial error to an actionable 502 page.
func classifyFailure(t target, err error) failure {
	f := failure{kind: failOther, node: t.node, port: t.port}
	var de *DialError
	if !errors.As(err, &de) {
		return f
	}
	f.stderr = de.Stderr
	if isSSHHostKeyFailure(de.Stderr) {
		f.kind = failHostKey
		return f
	}
	var re *ReplyError
	if errors.As(err, &re) {
		if re.Rep == socks5RepConnRefused {
			f.kind = failRefused
			return f
		}
		f.kind = failOffline
		return f
	}
	f.kind = failOffline
	return f
}

// writeBadGateway renders the HTML 502 diagnostics page.
func (h *Handler) writeBadGateway(w http.ResponseWriter, r *http.Request, t target, err error) {
	f := classifyFailure(t, err)
	h.logf("webproxy: %s %s -> 502: %v", r.Method, requestHost(r), err)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, badGatewayPage(f))
}

// badGatewayPage renders a self-contained, readable diagnostic page whose hint
// depends on the classified failure.
func badGatewayPage(f failure) string {
	node := html.EscapeString(f.node)
	targetHost := node + naming.TargetSuffix
	var title, hint string
	switch f.kind {
	case failHostKey:
		title = "Host key verification failed"
		hint = "tunn could not verify the node's host key. Run <code>ssh " + targetHost +
			"</code> in a terminal once to trust the node's host key, then retry."
	case failOffline:
		title = "Node unreachable"
		hint = "The node <code>" + node + "</code> appears offline or unreachable. " +
			"Check that it is online (<code>tunn status</code>), then retry."
	case failRefused:
		title = "Port not listening"
		hint = "Nothing is listening on <code>" + node + "</code> loopback port <code>" +
			strconv.Itoa(f.port) + "</code>. Start the server on the node and retry."
	default:
		title = "Bad gateway"
		hint = "The proxy could not reach the node backing <code>" + node + "</code>."
	}
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString("<title>502 Bad Gateway · tunn</title>\n")
	b.WriteString("<style>\n")
	b.WriteString("body{font:15px/1.6 system-ui,-apple-system,sans-serif;margin:0;display:flex;")
	b.WriteString("align-items:center;justify-content:center;min-height:100vh;background:#161616;color:#e4e4e4}\n")
	b.WriteString("main{max-width:40rem;padding:2rem}\n")
	b.WriteString("h1{font-size:1.4rem;margin:0 0 .75rem}\n")
	b.WriteString("code{background:#2a2a2a;padding:.1rem .35rem;border-radius:4px;font-size:.9em}\n")
	b.WriteString(".tag{color:#8a8a8a;font-size:.85rem;margin-bottom:1.5rem}\n")
	b.WriteString("</style>\n</head>\n<body>\n<main>\n")
	b.WriteString("<div class=\"tag\">tunn web · 502 Bad Gateway</div>\n")
	b.WriteString("<h1>" + html.EscapeString(title) + "</h1>\n")
	b.WriteString("<p>" + hint + "</p>\n")
	if strings.TrimSpace(f.stderr) != "" {
		b.WriteString("<details><summary>ssh output</summary><pre>" +
			html.EscapeString(strings.TrimSpace(f.stderr)) + "</pre></details>\n")
	}
	b.WriteString("</main>\n</body>\n</html>\n")
	return b.String()
}

// logf writes a timestamped diagnostic line.
func (h *Handler) logf(format string, args ...any) {
	if h.logw == nil {
		return
	}
	fmt.Fprintf(h.logw, time.Now().Format("2006-01-02T15:04:05Z07:00")+" "+format+"\n", args...)
}
