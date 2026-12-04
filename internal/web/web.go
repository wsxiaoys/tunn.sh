// Package web is the relay's HTTP handler: it serves the SSH-over-:443
// WebSocket fallback (authenticated root upgrades spliced to the local SSH
// service), GET /healthz (with the edge's region header), and the static apex
// landing page for tunn.sh.
//
// This package must not import a Noise implementation (deps_test.go).
package web

import (
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/web/site"
)

// Config configures the relay HTTP server.
type Config struct {
	Mesh *mesh.Mesh
	// EdgeRegion is this edge's region (--edge-region); set as the
	// proto.RegionHeader on GET /healthz so a client can tell which edge
	// anycast landed it on ("" = no header).
	EdgeRegion string
	// SSHAddr is the local SSH service an authenticated root upgrade dials
	// (M-ssh-443), e.g. "127.0.0.1:2222"; empty disables the :443 SSH path.
	SSHAddr string
	Log     *log.Logger
}

// Server is the relay's HTTP handler.
type Server struct {
	cfg Config
}

// New returns the relay HTTP server.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = log.Default()
	}
	return &Server{cfg: cfg}
}

// Handler serves /healthz and the root handler (SSH-over-:443 upgrades and the
// apex landing page).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if s.cfg.EdgeRegion != "" {
			w.Header().Set(proto.RegionHeader, s.cfg.EdgeRegion)
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /{$}", s.root)
	return mux
}

// root serves the console root. An authenticated WebSocket upgrade is spliced
// to the room's SSH service (M-ssh-443); anything else is an ordinary GET /
// — the landing page (or the relay's plain-text response) with 200, never an
// upgrade.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SSHAddr != "" && isWebSocketUpgrade(r) && s.verifyUpgradeAuth(r) {
		s.serveSSH(w, r)
		return
	}
	if requestHost(r) == siteHost {
		serveSite(w)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("relay.tunn.sh — open https://tunn.sh\n"))
}

// siteHost is the apex: its root is the landing page.
const siteHost = "tunn.sh"

// siteCSP allows the page's one inline stylesheet and nothing else: no
// scripts, images, fonts or connections.
const siteCSP = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// requestHost is the request's hostname, lowercased, without port or
// trailing dot.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func serveSite(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", siteCSP)
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(site.HTML)
}

// ── SSH on :443 (M-ssh-443) ─────────────────────────────────────────────────

// sshAuthHeader carries the upgrade credential:
// <base64 ssh pubkey>.<unix timestamp>.<base64 signature>.
const sshAuthHeader = "X-Tunn-Auth"

// sshAuthWindow is how many seconds the request timestamp may be from now.
const sshAuthWindow = 30

// sshAuthMessage is the string the caller signs: a fixed domain line, then the
// request line (method, path, host) and the timestamp. Host is the literal
// Host header value (it may include a port).
func sshAuthMessage(r *http.Request, ts string) string {
	return "tunn.sh-ssh-443\n" + r.Method + "\n" + r.URL.Path + "\n" + r.Host + "\n" + ts
}

// upgradeToken is the root upgrade's credential: the X-Tunn-Auth header, or
// the first Sec-WebSocket-Protocol token.
func upgradeToken(r *http.Request) string {
	if tok := r.Header.Get(sshAuthHeader); tok != "" {
		return tok
	}
	if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
		return strings.TrimSpace(strings.Split(p, ",")[0])
	}
	return ""
}

// verifyUpgradeAuth checks the signed upgrade header: a fresh signature by a
// key the relay already knows for a room and that is not a paired app. It runs
// before websocket.Accept(), so an unauthenticated request never starts SSH.
func (s *Server) verifyUpgradeAuth(r *http.Request) bool {
	pubB64, rest, ok := strings.Cut(upgradeToken(r), ".")
	if !ok {
		return false
	}
	ts, sigB64, ok := strings.Cut(rest, ".")
	if !ok {
		return false
	}
	pubBlob, err := base64.RawURLEncoding.DecodeString(pubB64)
	if err != nil {
		return false
	}
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	sigBlob, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	if d := time.Now().Unix() - secs; d < -sshAuthWindow || d > sshAuthWindow {
		return false
	}
	pub, err := gossh.ParsePublicKey(pubBlob)
	if err != nil {
		return false
	}
	sig := &gossh.Signature{Format: pub.Type(), Blob: sigBlob}
	if err := pub.Verify([]byte(sshAuthMessage(r, ts)), sig); err != nil {
		return false
	}
	_, mem, ok, err := s.cfg.Mesh.Store.Lookup(store.KeyString(pub))
	return err == nil && ok && mem.Kind != store.KindApp
}

// isWebSocketUpgrade reports whether r is the HTTP/1.1 WebSocket upgrade that
// websocket.Accept expects.
func isWebSocketUpgrade(r *http.Request) bool {
	return r.ProtoAtLeast(1, 1) &&
		headerHasToken(r.Header, "Connection", "upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

// headerHasToken reports whether a comma-separated value of h[name] is token
// (RFC 9110, case-insensitive).
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), token) {
				return true
			}
		}
	}
	return false
}

// serveSSH accepts the authenticated upgrade and splices it to the local SSH
// service: the WebSocket carries the SSH connection, and closing either side
// closes the other.
func (s *Server) serveSSH(w http.ResponseWriter, r *http.Request) {
	// No Origin check: the caller authenticated with the signed credential
	// checked above.
	opts := &websocket.AcceptOptions{InsecureSkipVerify: true}
	if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
		opts.Subprotocols = []string{strings.TrimSpace(strings.Split(p, ",")[0])}
	}
	c, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	back, err := net.Dial("tcp", s.cfg.SSHAddr)
	if err != nil {
		s.cfg.Log.Printf("web: ssh-443: dial %s: %v", s.cfg.SSHAddr, err)
		_ = c.Close(websocket.StatusInternalError, "ssh service unavailable")
		return
	}
	defer back.Close()
	nc := websocket.NetConn(r.Context(), c, websocket.MessageBinary)
	var once sync.Once
	shut := func() { once.Do(func() { _ = back.Close(); _ = nc.Close() }) }
	go func() { _, _ = io.Copy(back, nc); shut() }()
	_, _ = io.Copy(nc, back)
	shut()
}
