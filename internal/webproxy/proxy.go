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
	"time"
)

// DefaultPort is the loopback port the proxy listens on by default.
const DefaultPort = 22879

// defaultRelay is the ssh relay host the node name is resolved against.
const defaultRelay = "tunn.sh"

// tunnSuffix marks a host that names a room node.
const tunnSuffix = ".tunn"

// Config configures a Server.
type Config struct {
	// Addr is the loopback listen address. Default "127.0.0.1:22879"; it must
	// be a loopback host.
	Addr string
	// Relay is the ssh relay host that owns the room. Default "tunn.sh".
	Relay string
	// SSH is the ssh command prefix (the first element is the binary). Default
	// $TUNN_SSH, or ["ssh"].
	SSH []string
	// IdleTimeout is how long a node's idle `ssh -N -D` child is kept before it
	// is reaped. Default 15 minutes.
	IdleTimeout time.Duration
	// Log receives diagnostic lines; nil discards them.
	Log io.Writer

	// spawn overrides the backend spawner; tests set it to run without ssh.
	spawn spawnFunc
}

// Server is a running loopback proxy.
type Server struct {
	cfg  Config
	ln   net.Listener
	srv  *http.Server
	pool *pool
	addr string
	logw io.Writer

	closeOnce sync.Once
	closeErr  error
}

// Start binds the loopback listener and serves the proxy until Close.
func Start(cfg Config) (*Server, error) {
	if cfg.Addr == "" {
		cfg.Addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(DefaultPort))
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("webproxy: invalid Addr %q: %w", cfg.Addr, err)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("webproxy: Addr %q must be loopback", cfg.Addr)
	}
	if cfg.Relay == "" {
		cfg.Relay = defaultRelay
	}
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

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("webproxy: listen on %s: %w", cfg.Addr, err)
	}

	s := &Server{
		cfg:  cfg,
		ln:   ln,
		addr: ln.Addr().String(),
		logw: logw,
	}
	spawn := cfg.spawn
	if spawn == nil {
		spawn = s.spawnSSH
	}
	s.pool = newPool(cfg.IdleTimeout, spawn, s.logf)
	s.srv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(logw, "", 0),
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("webproxy: serve: %v", err)
		}
	}()
	return s, nil
}

// Addr returns the address the proxy is listening on.
func (s *Server) Addr() string { return s.addr }

// PACURL returns the URL of the proxy's PAC file.
func (s *Server) PACURL() string { return "http://" + s.addr + "/proxy.pac" }

// Close stops the HTTP listener and terminates every pooled ssh child.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.srv.Close()
		s.pool.close()
	})
	return s.closeErr
}

// ServeHTTP dispatches CONNECT, PAC, and proxied HTTP requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}
	if r.URL.Host == "" && r.URL.Path == "/proxy.pac" {
		s.handlePAC(w, r)
		return
	}
	s.handleHTTP(w, r)
}

// handlePAC serves the autoconfig script for direct (non-proxy) requests.
func (s *Server) handlePAC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// String matching only: never dnsResolve(), which would force a DNS lookup
	// for every URL the browser opens.
	body := "function FindProxyForURL(url, host) {\n" +
		"  if (shExpMatch(host, \"*.tunn\")) {\n" +
		"    return \"PROXY " + s.addr + "\";\n" +
		"  }\n" +
		"  return \"DIRECT\";\n" +
		"}\n"
	w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
}

// handleHTTP forwards a plain HTTP or WebSocket request to the target node.
func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	t, ok := parseTarget(requestHost(r), 80)
	if !ok {
		s.writeForbidden(w)
		return
	}
	if isUpgrade(r) {
		s.handleUpgrade(w, r, t)
		return
	}

	conn, err := s.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		s.writeBadGateway(w, r, t, err)
		return
	}
	defer conn.Close()

	outreq := r.Clone(r.Context())
	outreq.RequestURI = ""
	outreq.URL.Scheme = "http"
	outreq.URL.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(t.port))
	outreq.Header = r.Header.Clone()
	stripHopByHop(outreq.Header)

	if err := outreq.Write(conn); err != nil {
		s.writeBadGateway(w, r, t, &DialError{Node: t.node, Err: err})
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), outreq)
	if err != nil {
		s.writeBadGateway(w, r, t, &DialError{Node: t.node, Err: err})
		return
	}
	defer resp.Body.Close()

	stripHopByHop(resp.Header)
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// handleUpgrade tunnels a WebSocket / upgrade request bidirectionally so the
// 101 handshake and the framed stream pass through untouched.
func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request, t target) {
	conn, err := s.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		s.writeBadGateway(w, r, t, err)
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
		s.logf("webproxy: hijack: %v", err)
		return
	}
	defer client.Close()

	if err := writeUpgradeRequest(conn, r); err != nil {
		s.logf("webproxy: write upgrade request: %v", err)
		return
	}
	pipe(client, brw, conn)
}

// handleConnect tunnels an HTTPS/WSS CONNECT request. No first-byte TLS
// sniffing: the tunnel is opaque.
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	t, ok := parseTarget(requestHost(r), 443)
	if !ok {
		s.writeForbidden(w)
		return
	}
	conn, err := s.pool.dial(r.Context(), t.node, t.port)
	if err != nil {
		s.writeBadGateway(w, r, t, err)
		return
	}
	defer conn.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "webproxy: hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, _, err := hj.Hijack()
	if err != nil {
		s.logf("webproxy: hijack: %v", err)
		return
	}
	defer client.Close()

	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	pipe(client, nil, conn)
}

// pipe copies bytes in both directions until either side closes.
func pipe(client net.Conn, brw *bufio.ReadWriter, backend net.Conn) {
	var from io.Reader = client
	if brw != nil {
		from = brw
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(backend, from)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, backend)
		done <- struct{}{}
	}()
	<-done
	_ = backend.SetDeadline(time.Now())
	_ = client.SetDeadline(time.Now())
	<-done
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
	name, ok := tunnNode(normalizeHost(host))
	if !ok {
		return target{}, false
	}
	return target{node: name, port: port}, true
}

// normalizeHost lowercases the host and trims a trailing root dot, matching
// internal/socks.
func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimRight(host, "."))
}

// tunnNode reports whether host addresses a room node and returns its name.
// Only the one-label "<node>.tunn" form routes: a bare ".tunn" and a
// multi-label "a.b.tunn" are not a node. This mirrors internal/socks.
func tunnNode(host string) (string, bool) {
	if !strings.HasSuffix(host, tunnSuffix) {
		return "", false
	}
	name := strings.TrimSuffix(host, tunnSuffix)
	if name == "" || strings.Contains(name, ".") {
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

// writeForbidden rejects a non-node target.
func (s *Server) writeForbidden(w http.ResponseWriter) {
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

func isUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" && headerHasToken(r.Header, "Connection", "upgrade")
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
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
func (s *Server) writeBadGateway(w http.ResponseWriter, r *http.Request, t target, err error) {
	f := classifyFailure(t, err)
	s.logf("webproxy: %s %s -> 502: %v", r.Method, requestHost(r), err)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, badGatewayPage(s.cfg.Relay, f))
}

// badGatewayPage renders a self-contained, readable diagnostic page whose hint
// depends on the classified failure.
func badGatewayPage(relay string, f failure) string {
	node := html.EscapeString(f.node)
	relayNode := html.EscapeString(relay) + "+" + node
	var title, hint string
	switch f.kind {
	case failHostKey:
		title = "Host key verification failed"
		hint = "tunn could not verify the node's host key. Run <code>ssh " + relayNode +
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
func (s *Server) logf(format string, args ...any) {
	if s.logw == nil {
		return
	}
	fmt.Fprintf(s.logw, time.Now().Format("2006-01-02T15:04:05Z07:00")+" "+format+"\n", args...)
}
