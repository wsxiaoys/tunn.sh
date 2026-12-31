// Package webproxy provides desktop `tunn web` infrastructure: an in-process
// exitdial.NodePool-backed *.tunn node dialer, PAC script generator/endpoint,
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
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/knownhosts"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proxyutil"
)

// DefaultPort is the loopback port the device panel / PAC endpoint listens on by default.
const DefaultPort = 22879

// PACPath is the origin-form path the handler serves the PAC file on.
const PACPath = "/proxy.pac"

// DefaultIdleTimeout is how long an idle pooled node SSH client is kept before
// being reaped when Config.IdleTimeout is unset.
const DefaultIdleTimeout = 15 * time.Minute

// DefaultKeepaliveInterval is how often SSH keepalive probes are sent on pooled
// node clients when Config.KeepaliveInterval is unset.
const DefaultKeepaliveInterval = 30 * time.Second

// subscribeNetmon returns the process-wide shared netmon change stream: the
// webproxy handler shares one poll loop with every other consumer in the
// process. Replaced in tests with a controllable change stream.
var subscribeNetmon = netmon.Subscribe

// Config configures a Handler.
type Config struct {
	// Addr is the loopback listen address. Default "127.0.0.1:22879"; it must
	// be a loopback host.
	Addr string
	// PACProxyAddr is the loopback proxy address advertised in /proxy.pac
	// (e.g. "127.0.0.1:22880"). When empty, /proxy.pac defaults to Addr.
	PACProxyAddr string
	// Dialer establishes in-process SSH connections to room nodes. When nil,
	// DialNode fails cleanly with a dial error.
	Dialer exitdial.NodeDialer
	// DialTimeout bounds a single node dial and SSH channel open. Default
	// exitdial.DefaultNodeDialTimeout (15s).
	DialTimeout time.Duration
	// DialChannel optionally overrides opening a direct-tcpip channel on a
	// pooled SSH client. Exposed for testing.
	DialChannel func(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error)
	// IdleTimeout is how long a node's idle pooled SSH client is kept before it
	// is reaped. Default DefaultIdleTimeout (15 minutes).
	IdleTimeout time.Duration
	// KeepaliveInterval is how often SSH keepalive probes are sent on pooled
	// node clients. Default DefaultKeepaliveInterval (30 seconds); negative
	// disables keepalive probes.
	KeepaliveInterval time.Duration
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
}

type unconfiguredDialer struct{}

func (unconfiguredDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("webproxy: node dialer not configured")
}

// Handler owns the desktop in-process node-dialer pool, serves /proxy.pac
// (falling back to next for all other requests), tracks Host-header rewrite
// rules and recent *.tunn origins, and formats dial errors into HTML 502 pages.
type Handler struct {
	cfg       Config
	pool      *exitdial.NodePool
	addr      string
	logMu     sync.Mutex
	logw      io.Writer
	next      http.Handler
	stop      chan struct{}
	watchStop func()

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
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	keepalive := cfg.KeepaliveInterval
	if keepalive == 0 {
		keepalive = DefaultKeepaliveInterval
	} else if keepalive < 0 {
		keepalive = 0
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	dialer := cfg.Dialer
	if dialer == nil {
		dialer = unconfiguredDialer{}
	}

	h := &Handler{
		cfg:          cfg,
		addr:         addr,
		logw:         logw,
		next:         next,
		stop:         make(chan struct{}),
		rewriteRules: prefs.NormalizeRewrite(cfg.RewriteRules),
		pacProxyAddr: strings.TrimSpace(cfg.PACProxyAddr),
	}

	var dialTimeoutFn func() time.Duration
	if cfg.DialTimeout > 0 {
		d := cfg.DialTimeout
		dialTimeoutFn = func() time.Duration { return d }
	}
	h.pool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:            dialer,
		DialTimeout:       dialTimeoutFn,
		DialChannel:       cfg.DialChannel,
		AllowDynamicNodes: true,
		IdleTimeout:       cfg.IdleTimeout,
		KeepaliveInterval: keepalive,
		Logf:              h.logf,
	})
	h.startNetWatch()
	return h, nil
}

func (h *Handler) startNetWatch() {
	changes, unsub := subscribeNetmon(context.Background())
	h.watchStop = unsub
	go func() {
		for {
			select {
			case <-h.stop:
				return
			case _, ok := <-changes:
				if !ok {
					return
				}
				h.pool.FlushIdle()
			}
		}
	}()
}

// ActiveConns reports the number of active forwarded *.tunn connections.
func (h *Handler) ActiveConns() int {
	if h == nil || h.pool == nil {
		return 0
	}
	return h.pool.ActiveConns()
}

// SetPACProxyAddr sets the loopback proxy address advertised by /proxy.pac
// (e.g. "127.0.0.1:22880"). Safe to call concurrently with PAC requests.
func (h *Handler) SetPACProxyAddr(proxyAddr string) {
	h.pacMu.Lock()
	h.pacProxyAddr = strings.TrimSpace(proxyAddr)
	h.pacMu.Unlock()
}

// DialNode dials a room node's loopback port through the handler's in-process
// SSH node pool, allowing the unified Mixed proxy (:22880) to route *.tunn
// traffic without importing internal/webproxy into internal/exit.
func (h *Handler) DialNode(ctx context.Context, node string, port int) (net.Conn, error) {
	node = strings.ToLower(strings.TrimSpace(node))
	if !naming.ValidName(node) {
		return nil, fmt.Errorf("webproxy: invalid node name %q", node)
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("webproxy: invalid port %d", port)
	}
	return h.pool.DialNode(ctx, node, strconv.Itoa(port))
}

// Close closes every pooled node SSH client and stops background watchers. It
// owns no listener.
func (h *Handler) Close() error {
	h.closeOnce.Do(func() {
		close(h.stop)
		if h.watchStop != nil {
			h.watchStop()
		}
		h.pool.Close()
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
	if !proxyutil.IsLoopbackHost(host) {
		return "", fmt.Errorf("webproxy: Addr %q must be loopback", addr)
	}
	return addr, nil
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
	detail string
}

// classifyFailure maps a structured node-dial or channel-open error to an
// actionable 502 page without string matching.
func classifyFailure(node string, port int, err error) failure {
	f := failure{kind: failOther, node: node, port: port}
	if err == nil {
		return f
	}
	f.detail = err.Error()

	var (
		keyErr *xknownhosts.KeyError
		revErr *xknownhosts.RevokedError
	)
	if errors.Is(err, knownhosts.ErrHostKeyMismatch) ||
		errors.Is(err, knownhosts.ErrHostKeyUnknown) ||
		errors.As(err, &keyErr) ||
		errors.As(err, &revErr) {
		f.kind = failHostKey
		return f
	}

	var ne *exitdial.NodeError
	if errors.As(err, &ne) {
		if ne.Kind == exitdial.NodeErrChannel {
			var openErr *ssh.OpenChannelError
			if errors.As(err, &openErr) {
				f.kind = failRefused
				return f
			}
			f.kind = failOffline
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
	if strings.TrimSpace(f.detail) != "" {
		b.WriteString("<details><summary>details</summary><pre>" +
			html.EscapeString(strings.TrimSpace(f.detail)) + "</pre></details>\n")
	}
	b.WriteString("</main>\n</body>\n</html>\n")
	return b.String()
}

// logf writes a timestamped diagnostic line.
func (h *Handler) logf(format string, args ...any) {
	if h.logw == nil || h.logw == io.Discard {
		return
	}
	h.logMu.Lock()
	defer h.logMu.Unlock()
	fmt.Fprintf(h.logw, time.Now().Format("2006-01-02T15:04:05Z07:00")+" "+format+"\n", args...)
}
