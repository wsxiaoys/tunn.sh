// Package webproxy provides desktop `tunn web` infrastructure: a pooled system
// `ssh -N -D 127.0.0.1:<port>` node dialer, PAC script generator/endpoint,
// Host-header rewrite policy store, and 502 diagnostic formatter.
//
// Actual HTTP/CONNECT/SOCKS5 proxy framing and *.tunn request forwarding live
// in exit.MixedServer (internal/exit), which calls Handler.DialNode,
// Handler.ShouldRewriteHost, Handler.RecordRecentOrigin,
// Handler.HandleHostRejection, and Handler.FormatDialError.
package webproxy

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/naming"
)

// DefaultPort is the loopback port the device panel / PAC endpoint listens on by default.
const DefaultPort = 22879

// PACPath is the origin-form path the handler serves the PAC file on.
const PACPath = "/proxy.pac"

// Config configures a Handler.
type Config struct {
	// Addr is the loopback listen address. Default "127.0.0.1:22879"; it must
	// be a loopback host.
	Addr string
	// PACProxyAddr is the loopback proxy address advertised in /proxy.pac
	// (e.g. "127.0.0.1:22880"). When empty, /proxy.pac defaults to Addr.
	PACProxyAddr string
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

// Handler owns the desktop `ssh -N -D` node-dialer pool, serves /proxy.pac
// (falling back to next for all other requests), tracks Host-header rewrite
// rules and recent *.tunn origins, and formats dial errors into HTML 502 pages.
type Handler struct {
	cfg     Config
	pool    *pool
	addr    string
	logw    io.Writer
	next    http.Handler
	enabled atomic.Bool

	rewriteMu    sync.RWMutex
	rewriteRules map[string]bool

	pacMu        sync.RWMutex
	pacProxyAddr string

	recentMu sync.Mutex
	recent   []RecentOrigin

	closeOnce sync.Once
}

// NewHandler builds a Handler. next receives every request that is not PACPath.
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
		cfg:          cfg,
		addr:         addr,
		logw:         logw,
		next:         next,
		rewriteRules: normalizeRewriteRules(cfg.RewriteRules),
		pacProxyAddr: strings.TrimSpace(cfg.PACProxyAddr),
	}
	h.enabled.Store(true)
	spawn := cfg.spawn
	if spawn == nil {
		spawn = h.spawnSSH
	}
	h.pool = newPool(cfg.IdleTimeout, spawn, h.logf)
	return h, nil
}

// SetEnabled enables or disables *.tunn forwarding state at runtime. Disabling
// evicts idle pooled backends immediately; PACPath and next keep being served.
func (h *Handler) SetEnabled(enabled bool) {
	h.enabled.Store(enabled)
	if !enabled {
		h.pool.flushIdleBackends()
	}
}

// Enabled reports whether *.tunn forwarding is currently enabled.
func (h *Handler) Enabled() bool { return h.enabled.Load() }

// ActiveConns reports the number of active forwarded *.tunn connections.
func (h *Handler) ActiveConns() int {
	if h == nil || h.pool == nil {
		return 0
	}
	return h.pool.activeConns()
}

// SetPACProxyAddr sets the loopback proxy address advertised by /proxy.pac
// (e.g. "127.0.0.1:22880"). Safe to call concurrently with PAC requests.
func (h *Handler) SetPACProxyAddr(proxyAddr string) {
	h.pacMu.Lock()
	h.pacProxyAddr = strings.TrimSpace(proxyAddr)
	h.pacMu.Unlock()
}

// DialNode dials a room node's loopback port through the handler's pooled SSH
// backends. It operates independently of h.Enabled(), allowing the unified
// Mixed proxy (:22880) to route *.tunn traffic without importing
// internal/webproxy into internal/exit.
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

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ServeHTTP serves origin-form PACPath requests and delegates everything else
// to next (or returns 404 when next is nil).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect && !r.URL.IsAbs() && r.URL.Host == "" && r.URL.Path == PACPath {
		h.handlePAC(w, r)
		return
	}
	if h.next != nil {
		h.next.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// handlePAC serves the autoconfig script for direct (non-proxy) requests.
func (h *Handler) handlePAC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Hostname matching only: never isInNet() or dnsResolve().
	h.pacMu.RLock()
	proxyAddr := h.pacProxyAddr
	h.pacMu.RUnlock()
	if proxyAddr == "" {
		proxyAddr = h.addr
	}
	body := BuildPAC(PACConfig{ProxyAddr: proxyAddr})
	w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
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
// OpenSSH `ssh` subprocess indicates a host key verification failure.
func isSSHHostKeyFailure(stderr string) bool {
	return strings.Contains(stderr, "Host key verification failed")
}

// classifyFailure maps a dial error to an actionable 502 page.
func classifyFailure(node string, port int, err error) failure {
	f := failure{kind: failOther, node: node, port: port}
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

// FormatDialError classifies a *.tunn dial/upstream error into an actionable
// HTML 502 response for exit.MixedConfig.FormatTunnHTTPError.
func (h *Handler) FormatDialError(node string, port int, err error) (status int, contentType string, body string) {
	if _, ok := err.(*DialError); !ok {
		var de *DialError
		if !errors.As(err, &de) {
			err = &DialError{Node: node, Err: err}
		}
	}
	f := classifyFailure(node, port, err)
	h.logf("webproxy: %s%s:%d -> 502: %v", node, naming.TargetSuffix, port, err)
	return http.StatusBadGateway, "text/html; charset=utf-8", badGatewayPage(f)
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
		hint = "tunn could not verify the node's host key. If the node was recreated or its host key changed, inspect with <code>ssh " + targetHost +
			"</code> or clear the old pin with <code>ssh-keygen -f ~/.local/share/tunn.sh/known_hosts -R " + targetHost +
			"</code>, then retry."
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
