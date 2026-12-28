// Package edgehttp is tunn.sh: the HTTP surface of the tunn.sh edge
// server. It serves the SSH-over-:443 fallback, GET /healthz, the apex landing
// page for tunn.sh, and the pairing WebSocket (/v1/pair): an app signs in with
// its Ed25519 or ECDSA P-256 key and pairs through a link; room state is read
// over `info`.
//
// There are no cookies; the Origin header is checked against an allowlist.
package edgehttp

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/relayproto"
	"tunn.sh/internal/store"
	"tunn.sh/web/site"
)

// Config configures the relay.
type Config struct {
	Mesh    *mesh.Mesh
	Pair    *pair.Registry
	Origins []string // allowed page origins, e.g. "https://tunn.sh"; "*" allows any (dev only)
	Jump    string   // `ssh -J` host sent in the pairing welcome
	// EdgeRegion is this edge's region (--edge-region); set as the
	// proto.RegionHeader on GET /healthz so a client can tell which edge
	// anycast landed it on ("" = no header).
	EdgeRegion string
	// IPHeader names a header holding the client IP set by a trusted proxy
	// (e.g. "X-Real-IP"); empty uses the TCP peer address.
	IPHeader string
	// HandleSSH handles an authenticated root WebSocket upgrade (M-ssh-443)
	// directly in-process with the wrapped WebSocket net.Conn; nil disables
	// the :443 SSH path.
	HandleSSH func(net.Conn)
	// Installer, when non-nil, serves the public HTTPS device install scripts
	// (/install.sh, /install.ps1) and client binary downloads (/dl/{os}/{arch}).
	Installer Installer
	// ExposeDomain is the dedicated public domain for ssh -R web expose
	// (e.g. "expose.example.com"). Empty disables expose HTTP dispatch.
	ExposeDomain string
	// Expose is the active expose route registry (nil disables expose lookup).
	Expose *expose.Registry
	// Peers dials peer edges over interedge for cross-edge expose forwarding.
	Peers   *interedge.Pool
	Metrics *metrics.Metrics
	Log     *slog.Logger
}

// Server is the relay's HTTP handler.
type Server struct {
	cfg     Config
	limiter *limiter
}

// New returns the relay.
func New(cfg Config) *Server {
	cfg.ExposeDomain = normalizeExposeDomain(cfg.ExposeDomain)
	return &Server{cfg: cfg, limiter: newLimiter(10, time.Minute)}
}

func (s *Server) log() *slog.Logger {
	if s.cfg.Log != nil {
		return s.cfg.Log
	}
	return slog.Default()
}

// Handler serves /healthz, /generate_204, the WebSocket endpoints and the root page.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if s.cfg.EdgeRegion != "" {
			w.Header().Set(proto.RegionHeader, s.cfg.EdgeRegion)
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /generate_204", func(w http.ResponseWriter, r *http.Request) {
		if ch := r.Header.Get(proto.PortalChallengeHeader); ch != "" {
			w.Header().Set(proto.PortalResponseHeader, ch)
		}
		if s.cfg.EdgeRegion != "" {
			w.Header().Set(proto.RegionHeader, s.cfg.EdgeRegion)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+relayproto.PathPair, s.pair)
	mux.HandleFunc("GET /{$}", s.root)
	if s.cfg.Installer != nil {
		mux.HandleFunc("GET /install.sh", s.serveInstallSH)
		mux.HandleFunc("GET /install.ps1", s.serveInstallPS1)
		mux.HandleFunc("GET /dl/{os}/{arch}", s.serveDownload)
	}
	if s.cfg.ExposeDomain == "" {
		return mux
	}
	suffix := "." + s.cfg.ExposeDomain
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := requestHost(r)
		if host == s.cfg.ExposeDomain {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(host, suffix) {
			label := strings.TrimSuffix(host, suffix)
			if label == "" || strings.Contains(label, ".") {
				http.NotFound(w, r)
				return
			}
			s.serveExpose(w, r, label)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// root serves the console root. An authenticated WebSocket upgrade is spliced
// to the room's SSH service (M-ssh-443); anything else is an ordinary GET /
// — the landing page (or the relay's pointer) with 200, never an upgrade.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if s.cfg.HandleSSH != nil && isWebSocketUpgrade(r) {
		if _, ok := s.verifyUpgradeAuth(r); ok {
			s.serveSSH(w, r)
			return
		}
		s.cfg.Metrics.IncSSHConnRejected("auth_failed")
	}
	if requestHost(r) == siteHost {
		serveSite(w)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("tunn.sh relay — open https://tunn.sh\n"))
}

// siteHost is the apex: its root is the landing page, every other
// host's root is the relay's pointer to the app.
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

func (s *Server) originAllowed(o string) bool {
	return o != "" && (slices.Contains(s.cfg.Origins, o) || slices.Contains(s.cfg.Origins, "*"))
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.IPHeader != "" {
		if ip := strings.TrimSpace(r.Header.Get(s.cfg.IPHeader)); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// accept upgrades after checking Origin (no cookies here, but a page on
// another site must not drive a device's relay socket either).
func (s *Server) accept(w http.ResponseWriter, r *http.Request) (*websocket.Conn, string, bool) {
	origin := r.Header.Get("Origin")
	if !s.originAllowed(origin) {
		s.cfg.Metrics.IncPairAttempt("origin_denied")
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, "", false
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // origin checked above
	if err != nil {
		s.cfg.Metrics.IncPairAttempt("error")
		return nil, "", false
	}
	c.SetReadLimit(64 << 10)
	return c, origin, true
}

// fail sends a final error message and closes the socket.
func fail(ctx context.Context, c *websocket.Conn, code string, err error) {
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = wsjson.Write(wctx, c, relayproto.Msg{Type: relayproto.TypeError, Code: code, Error: err.Error()})
	_ = c.Close(websocket.StatusPolicyViolation, code)
}

// errSignIn carries the code to send to the device.
type errSignIn struct {
	code string
	err  error
}

func (e *errSignIn) Error() string { return e.err.Error() }
func (e *errSignIn) Unwrap() error { return e.err }

// signIn runs the challenge: the device signs
// SignInMessage(nonce, origin, host) with its key. With a pairing token, an
// unknown key waits for the room's approval in the TUI; the socket then reads
// nothing more, and the returned ctx ends when the device goes away.
func (s *Server) signIn(ctx context.Context, c *websocket.Conn, r *http.Request, origin string) (context.Context, store.LookupResult, error) {
	res, err := s.signIn1(&ctx, c, r, origin)
	return ctx, res, err
}

func (s *Server) signIn1(pctx *context.Context, c *websocket.Conn, r *http.Request, origin string) (store.LookupResult, error) {
	ctx := *pctx
	nonce := make([]byte, relayproto.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return store.LookupResult{}, err
	}
	if err := wsjson.Write(ctx, c, relayproto.Msg{Type: relayproto.TypeChallenge, Nonce: nonce}); err != nil {
		return store.LookupResult{}, err
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var hello relayproto.Msg
	if err := wsjson.Read(hctx, c, &hello); err != nil {
		return store.LookupResult{}, err
	}
	// Nothing more is read on the pairing socket: keep reading in the
	// background for pings and the close (pairing may wait minutes).
	ctx = c.CloseRead(ctx)
	*pctx = ctx
	denied := func(msg string) error { return &errSignIn{relayproto.CodeDenied, errors.New(msg)} }
	if hello.Type != relayproto.TypeHello {
		return store.LookupResult{}, &errSignIn{relayproto.CodeBad, errors.New("expected hello")}
	}
	key, pub, err := parseDeviceKey(hello.Key)
	if err != nil {
		return store.LookupResult{}, denied(err.Error())
	}
	if !verifyDeviceSignature(pub, relayproto.SignInMessage(nonce, origin, r.Host), hello.Sig) {
		return store.LookupResult{}, denied("bad sign-in signature")
	}

	res, ok, err := s.cfg.Mesh.Store.Lookup(key)
	if err != nil {
		return store.LookupResult{}, s.unavailable(err)
	}
	if ok {
		if !res.IsDevice() {
			return store.LookupResult{}, denied("this key is not a device in this room")
		}
		return res, nil
	}
	if hello.Token == "" {
		return store.LookupResult{}, denied("this app is not paired with a room; open a pairing link from the TUI")
	}

	// Pairing: wait for the TUI.
	fp := fingerprint(key)
	claim := pair.Claim{Kind: pair.KindDevice, Key: key, Fingerprint: fp, Label: cleanLabel(hello.Label)}
	roomID, _, err := s.cfg.Pair.Claim(ctx, hello.Token, claim, func(string) {
		_ = wsjson.Write(ctx, c, relayproto.Msg{Type: relayproto.TypePending, Fingerprint: fp})
	})
	if err != nil {
		return store.LookupResult{}, &errSignIn{relayproto.CodePairing, err}
	}
	res, ok, err = s.cfg.Mesh.Store.Lookup(key)
	if err != nil {
		return store.LookupResult{}, s.unavailable(err)
	}
	if !ok || res.Room.ID != roomID || !res.IsDevice() {
		return store.LookupResult{}, &errSignIn{relayproto.CodePairing, errors.New("pairing failed")}
	}
	s.log().Info("web app paired", "room", res.Room.ID, "app", res.Name(), "fp", fp)
	return res, nil
}

// parseDeviceKey accepts an ssh-ed25519 or ecdsa-sha2-nistp256 authorized key.
func parseDeviceKey(line string) (string, gossh.PublicKey, error) {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return "", nil, errors.New("bad device key")
	}
	cpk, ok := pk.(gossh.CryptoPublicKey)
	if !ok {
		return "", nil, errors.New("device keys must be ssh-ed25519 or ecdsa-sha2-nistp256")
	}
	switch pk.Type() {
	case gossh.KeyAlgoED25519:
		pub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return "", nil, errors.New("bad device key")
		}
	case gossh.KeyAlgoECDSA256:
		pub, ok := cpk.CryptoPublicKey().(*ecdsa.PublicKey)
		if !ok || pub == nil || pub.Curve != elliptic.P256() {
			return "", nil, errors.New("device keys must be ssh-ed25519 or ecdsa-sha2-nistp256")
		}
		if _, err := pub.ECDH(); err != nil {
			return "", nil, errors.New("bad device key")
		}
	default:
		return "", nil, errors.New("device keys must be ssh-ed25519 or ecdsa-sha2-nistp256")
	}
	return store.KeyString(pk), pk, nil
}

// verifyDeviceSignature verifies a /v1/pair sign-in signature for pub. It
// accepts both the primary ssh.Signature.Blob wire format (raw 64-byte Ed25519
// or RFC 5656 mpint r||s for ECDSA P-256) and a full SSH wire-encoded
// ssh.Signature whose Format matches pub.Type().
func verifyDeviceSignature(pub gossh.PublicKey, msg, sig []byte) bool {
	if pub == nil || len(sig) == 0 {
		return false
	}
	if err := pub.Verify(msg, &gossh.Signature{Format: pub.Type(), Blob: sig}); err == nil {
		return true
	}
	var wireSig gossh.Signature
	if err := gossh.Unmarshal(sig, &wireSig); err == nil && wireSig.Format == pub.Type() {
		if err := pub.Verify(msg, &wireSig); err == nil {
			return true
		}
	}
	return false
}

func fingerprint(key string) string {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return ""
	}
	return gossh.FingerprintSHA256(pk)
}

// cleanLabel keeps a short, printable device label.
func cleanLabel(s string) string {
	s = naming.NormalizeName(s)
	if s == "" {
		return "device"
	}
	return s
}

// unavailable logs a store read failure and is the sign-in error the
// device is told: retryable, and no answer about its key.
func (s *Server) unavailable(err error) error {
	s.log().Warn("web store unavailable", "err", err)
	return &errSignIn{relayproto.CodeUnavailable, store.ErrUnavailable}
}

func signInFailure(ctx context.Context, c *websocket.Conn, err error) {
	var e *errSignIn
	if errors.As(err, &e) {
		fail(ctx, c, e.code, e.err)
		return
	}
	_ = c.Close(websocket.StatusPolicyViolation, "sign-in failed")
}

// ── pairing socket ──────────────────────────────────────────────────────────

func pairErrorResult(err error) string {
	switch {
	case errors.Is(err, pair.ErrInvalid):
		return "invalid"
	case errors.Is(err, pair.ErrDenied):
		return "denied"
	case errors.Is(err, pair.ErrCanceled), errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, store.ErrKeyTaken):
		return "key_taken"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	}
	var e *errSignIn
	if errors.As(err, &e) {
		switch e.code {
		case relayproto.CodeDenied:
			return "denied"
		case relayproto.CodeUnavailable:
			return "unavailable"
		case relayproto.CodeBad:
			return "invalid"
		}
	}
	return "error"
}

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow(s.clientIP(r)) {
		s.cfg.Metrics.IncPairAttempt("rate_limited")
		http.Error(w, "too many pairing attempts; try again in a minute", http.StatusTooManyRequests)
		return
	}
	c, origin, ok := s.accept(w, r)
	if !ok {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()

	ctx, res, err := s.signIn(ctx, c, r, origin)
	if err != nil {
		s.cfg.Metrics.IncPairAttempt(pairErrorResult(err))
		signInFailure(ctx, c, err)
		return
	}
	if err := wsjson.Write(ctx, c, relayproto.Msg{
		Type: relayproto.TypeWelcome,
		Room: res.Room.ID,
		Name: res.Name(),
		Jump: s.cfg.Jump,
	}); err != nil {
		s.cfg.Metrics.IncPairAttempt("error")
		return
	}
	s.cfg.Metrics.IncPairAttempt("ok")
	// Complete the close handshake so the client sees a clean 1000, not an
	// abnormal 1006 when the deferred CloseNow drops the TCP connection.
	_ = c.Close(websocket.StatusNormalClosure, "")
}

// ── SSH on :443 (M-ssh-443) ─────────────────────────────────────────────────

// sshAuthHeader carries the upgrade credential:
// <base64 ssh pubkey>.<unix timestamp>.<base64 signature>.
const sshAuthHeader = "X-Tunn-Auth"

// sshAuthWindow is how many seconds the request timestamp may be from now.
const sshAuthWindow = 30

// sshWSReadLimit bounds the maximum WebSocket message size accepted on the
// :443 SSH tunnel. coder/websocket defaults to 32 KiB, which causes single
// writes larger than 32 KiB (e.g. bulk SSH channel writes) to fail with 1009
// StatusMessageTooBig.
const sshWSReadLimit = 1 << 20 // 1 MiB

// sshAuthMessage is the string the caller signs: a fixed domain line, then the
// request line (method, path, host) and the timestamp. Host is the literal
// Host header value (it may include a port).
func sshAuthMessage(r *http.Request, ts string) string {
	return "tunn.sh-ssh-443\n" + r.Method + "\n" + r.URL.Path + "\n" + r.Host + "\n" + ts
}

// upgradeToken is the root upgrade's credential: the X-Tunn-Auth header, or —
// since a browser cannot set arbitrary headers on a WebSocket, only offer
// subprotocols — the first Sec-WebSocket-Protocol token.
func upgradeToken(r *http.Request) string {
	if tok := r.Header.Get(sshAuthHeader); tok != "" {
		return tok
	}
	if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
		return strings.TrimSpace(strings.Split(p, ",")[0])
	}
	return ""
}

// upgradeAuthAllowed reports whether a resolved room key is permitted to
// upgrade on :443. Any key belonging to a room (device, node, or both) is
// allowed.
func upgradeAuthAllowed(res store.LookupResult) bool {
	return res.IsDevice() || res.IsNode()
}

// verifyUpgradeAuth checks the signed upgrade header: a fresh signature by a
// key the relay already knows for a room. It runs before websocket.Accept(),
// so an unauthenticated request never starts SSH.
func (s *Server) verifyUpgradeAuth(r *http.Request) (store.LookupResult, bool) {
	pubB64, rest, ok := strings.Cut(upgradeToken(r), ".")
	if !ok {
		return store.LookupResult{}, false
	}
	ts, sigB64, ok := strings.Cut(rest, ".")
	if !ok {
		return store.LookupResult{}, false
	}
	pubBlob, err := base64.RawURLEncoding.DecodeString(pubB64)
	if err != nil {
		return store.LookupResult{}, false
	}
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return store.LookupResult{}, false
	}
	sigWire, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return store.LookupResult{}, false
	}
	if d := time.Now().Unix() - secs; d < -sshAuthWindow || d > sshAuthWindow {
		return store.LookupResult{}, false
	}
	pub, err := gossh.ParsePublicKey(pubBlob)
	if err != nil {
		return store.LookupResult{}, false
	}
	var sig gossh.Signature
	if err := gossh.Unmarshal(sigWire, &sig); err != nil {
		return store.LookupResult{}, false
	}
	if err := pub.Verify([]byte(sshAuthMessage(r, ts)), &sig); err != nil {
		return store.LookupResult{}, false
	}
	res, ok, err := s.cfg.Mesh.Store.Lookup(store.KeyString(pub))
	if err != nil || !ok || !upgradeAuthAllowed(res) {
		return store.LookupResult{}, false
	}
	return res, true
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

// remoteAddrConn wraps a net.Conn to report the real client address (from
// Config.IPHeader or r.RemoteAddr) rather than the WebSocket adapter's
// synthetic RemoteAddr.
type remoteAddrConn struct {
	net.Conn
	remoteAddr net.Addr
}

func (c *remoteAddrConn) RemoteAddr() net.Addr { return c.remoteAddr }

// sshRemoteAddr resolves the real client address for an authenticated :443 SSH
// upgrade: Config.IPHeader when configured and valid, else r.RemoteAddr, else
// fallback.
func (s *Server) sshRemoteAddr(r *http.Request, fallback net.Addr) net.Addr {
	if s.cfg.IPHeader != "" {
		if raw := strings.TrimSpace(r.Header.Get(s.cfg.IPHeader)); raw != "" {
			if ip, err := netip.ParseAddr(raw); err == nil {
				return &net.TCPAddr{IP: ip.Unmap().AsSlice()}
			}
			if h, _, err := net.SplitHostPort(raw); err == nil {
				if ip, err := netip.ParseAddr(h); err == nil {
					return &net.TCPAddr{IP: ip.Unmap().AsSlice()}
				}
			}
		}
	}
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return net.TCPAddrFromAddrPort(netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()))
	}
	if ip, err := netip.ParseAddr(r.RemoteAddr); err == nil {
		return &net.TCPAddr{IP: ip.Unmap().AsSlice()}
	}
	return fallback
}

// serveSSH accepts the authenticated upgrade and hands the wrapped WebSocket
// connection directly to Config.HandleSSH.
func (s *Server) serveSSH(w http.ResponseWriter, r *http.Request) {
	// No Origin check: the caller authenticated with the signed credential
	// checked above.
	opts := &websocket.AcceptOptions{InsecureSkipVerify: true}
	// A browser fails the connection when it offered a subprotocol and the
	// server selects none, so echo the credential we accepted.
	if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
		opts.Subprotocols = []string{strings.TrimSpace(strings.Split(p, ",")[0])}
	}
	c, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(sshWSReadLimit)
	nc := websocket.NetConn(r.Context(), c, websocket.MessageBinary)
	s.cfg.HandleSSH(&remoteAddrConn{
		Conn:       nc,
		remoteAddr: s.sshRemoteAddr(r, nc.RemoteAddr()),
	})
}
