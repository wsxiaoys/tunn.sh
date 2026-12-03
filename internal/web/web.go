// Package web is relay.tunn.sh: the browser side of the tunn.sh
// server. Paired browsers ("devices") sign in with their own Ed25519 key on
// every WebSocket, get the room's state live, and open web terminals whose
// Noise ciphertext is relayed to nodes unread.
//
// The app (app.tunn.sh) is not served here; only the static landing
// page for the apex, tunn.sh. There are no cookies; the Origin
// header is checked against an allowlist.
//
// This package must not import a Noise implementation: the relay can't
// decrypt terminals even by mistake (deps_test.go).
package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/webproto"
	"tunn.sh/web/site"
)

// Config configures the relay.
type Config struct {
	Mesh    *mesh.Mesh
	Pair    *pair.Registry
	Origins []string // allowed page origins, e.g. "https://app.tunn.sh"; "*" allows any (dev only)
	Jump    string   // `ssh -J` host shown in the room view
	// EdgeRegion is this edge's region (--edge-region); set as the
	// webproto.RegionHeader on GET /healthz so a client can tell which edge
	// anycast landed it on ("" = no header).
	EdgeRegion string
	// IPHeader names a header holding the client IP set by a trusted proxy
	// (e.g. "X-Real-IP"); empty uses the TCP peer address.
	IPHeader string
	// SSHAddr is the local SSH service an authenticated root upgrade dials
	// (M-ssh-443), e.g. "127.0.0.1:2222"; empty disables the :443 SSH path.
	SSHAddr string
	Log     *log.Logger
}

// Server is the relay's HTTP handler.
type Server struct {
	cfg     Config
	limiter *limiter
}

// New returns the relay.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = log.Default()
	}
	return &Server{cfg: cfg, limiter: newLimiter(10, time.Minute)}
}

// Handler serves /healthz, the WebSocket endpoints and the root page.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if s.cfg.EdgeRegion != "" {
			w.Header().Set(webproto.RegionHeader, s.cfg.EdgeRegion)
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET "+webproto.PathControl, s.control)
	mux.HandleFunc("GET "+webproto.PathStream, s.stream)
	mux.HandleFunc("GET /{$}", s.root)
	return mux
}

// root serves the console root. An authenticated WebSocket upgrade is spliced
// to the room's SSH service (M-ssh-443); anything else is an ordinary GET /
// — the landing page (or the relay's pointer) with 200, never an upgrade.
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
	_, _ = w.Write([]byte("relay.tunn.sh — open https://app.tunn.sh\n"))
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
// another site must not drive a browser's relay sockets either).
func (s *Server) accept(w http.ResponseWriter, r *http.Request) (*websocket.Conn, string, bool) {
	origin := r.Header.Get("Origin")
	if !s.originAllowed(origin) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, "", false
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // origin checked above
	if err != nil {
		return nil, "", false
	}
	c.SetReadLimit(64 << 10)
	return c, origin, true
}

// fail sends a final error message and closes the socket.
func fail(ctx context.Context, c *websocket.Conn, code string, err error) {
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = wsjson.Write(wctx, c, webproto.Msg{Type: webproto.TypeError, Code: code, Error: err.Error()})
	_ = c.Close(websocket.StatusPolicyViolation, code)
}

// errSignIn carries the code to send to the browser.
type errSignIn struct {
	code string
	err  error
}

func (e *errSignIn) Error() string { return e.err.Error() }

// signIn runs the challenge: the browser signs
// SignInMessage(nonce, origin) with its device key. With a pairing token and
// pairing (the control socket), an unknown key waits for the room's
// approval in the TUI; the socket then reads nothing more, and the returned
// ctx ends when the browser goes away.
func (s *Server) signIn(ctx context.Context, c *websocket.Conn, r *http.Request, origin string, pairing bool) (context.Context, store.Room, store.Member, error) {
	room, mem, err := s.signIn1(&ctx, c, r, origin, pairing)
	return ctx, room, mem, err
}

func (s *Server) signIn1(pctx *context.Context, c *websocket.Conn, r *http.Request, origin string, allowPair bool) (store.Room, store.Member, error) {
	ctx := *pctx
	nonce := make([]byte, webproto.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return store.Room{}, store.Member{}, err
	}
	if err := wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeChallenge, Nonce: nonce}); err != nil {
		return store.Room{}, store.Member{}, err
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var hello webproto.Msg
	if err := wsjson.Read(hctx, c, &hello); err != nil {
		return store.Room{}, store.Member{}, err
	}
	if allowPair {
		// Nothing more is read on the control socket: keep reading in the
		// background for pings and the close (pairing may wait minutes).
		ctx = c.CloseRead(ctx)
		*pctx = ctx
	}
	denied := func(msg string) error { return &errSignIn{webproto.CodeDenied, errors.New(msg)} }
	if hello.Type != webproto.TypeHello {
		return store.Room{}, store.Member{}, &errSignIn{webproto.CodeBad, errors.New("expected hello")}
	}
	key, pub, err := parseDeviceKey(hello.Key)
	if err != nil {
		return store.Room{}, store.Member{}, denied(err.Error())
	}
	if !ed25519.Verify(pub, webproto.SignInMessage(nonce, origin, r.Host), hello.Sig) {
		return store.Room{}, store.Member{}, denied("bad sign-in signature")
	}

	room, mem, ok, err := s.cfg.Mesh.Store.Lookup(key)
	if err != nil {
		return store.Room{}, store.Member{}, s.unavailable(err)
	}
	if ok {
		if mem.Kind != store.KindApp {
			return store.Room{}, store.Member{}, denied("this key is not an app in this room")
		}
		return room, mem, nil
	}
	if hello.Token == "" || !allowPair {
		return store.Room{}, store.Member{}, denied("this app is not paired with a room; open a pairing link from the TUI")
	}

	// Pairing: wait for the TUI.
	if !s.limiter.allow(s.clientIP(r)) {
		return store.Room{}, store.Member{}, &errSignIn{webproto.CodeLimited, errors.New("too many pairing attempts; try again in a minute")}
	}
	fp := fingerprint(key)
	claim := pair.Claim{Kind: pair.KindDevice, Key: key, Fingerprint: fp, Label: cleanLabel(hello.Label)}
	roomID, _, err := s.cfg.Pair.Claim(ctx, hello.Token, claim, func(string) {
		_ = wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypePending, Fingerprint: fp})
	})
	if err != nil {
		return store.Room{}, store.Member{}, &errSignIn{webproto.CodePairing, err}
	}
	room, mem, ok, err = s.cfg.Mesh.Store.Lookup(key)
	if err != nil {
		return store.Room{}, store.Member{}, s.unavailable(err)
	}
	if !ok || room.ID != roomID || mem.Kind != store.KindApp {
		return store.Room{}, store.Member{}, &errSignIn{webproto.CodePairing, errors.New("pairing failed")}
	}
	s.cfg.Log.Printf("web: room %s paired app %s (%s)", room.ID, mem.Name, fp)
	return room, mem, nil
}

// parseDeviceKey accepts an ssh-ed25519 authorized key.
func parseDeviceKey(line string) (string, ed25519.PublicKey, error) {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return "", nil, errors.New("bad device key")
	}
	cpk, ok := pk.(gossh.CryptoPublicKey)
	if !ok {
		return "", nil, errors.New("device keys must be ssh-ed25519")
	}
	pub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return "", nil, errors.New("device keys must be ssh-ed25519")
	}
	return store.KeyString(pk), pub, nil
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
	s = store.NormalizeName(s)
	if s == "" {
		return "browser"
	}
	return s
}

// unavailable logs a store read failure and is the sign-in error the
// browser is told: retryable, and no answer about its key.
func (s *Server) unavailable(err error) error {
	s.cfg.Log.Printf("web: %v", err)
	return &errSignIn{webproto.CodeUnavailable, store.ErrUnavailable}
}

func signInFailure(ctx context.Context, c *websocket.Conn, err error) {
	var e *errSignIn
	if errors.As(err, &e) {
		fail(ctx, c, e.code, e.err)
		return
	}
	_ = c.Close(websocket.StatusPolicyViolation, "sign-in failed")
}

// ── control socket: room state ──────────────────────────────────────────────

func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	c, origin, ok := s.accept(w, r)
	if !ok {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()

	ctx, room, mem, err := s.signIn(ctx, c, r, origin, true)
	if err != nil {
		signInFailure(ctx, c, err)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	detach := s.cfg.Mesh.AttachDevice(mem.Key, cancel)
	defer detach()

	if err := wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeWelcome, Room: room.ID, Name: mem.Name}); err != nil {
		return
	}
	var last []byte
	for {
		changed := s.cfg.Mesh.Watch()
		room, cur, ok, err := s.cfg.Mesh.Store.Lookup(mem.Key)
		if err != nil {
			// An outage is not a removal: close without claiming one.
			s.cfg.Log.Printf("web: %v", err)
			fail(context.Background(), c, webproto.CodeUnavailable, store.ErrUnavailable)
			return
		}
		if !ok || cur.Kind != store.KindApp {
			fail(context.Background(), c, webproto.CodeRevoked, errors.New("this browser was removed from the room"))
			return
		}
		snap := RoomView(room, cur, s.cfg.Mesh.Online(room.ID), s.cfg.Jump)
		snap.Gen = 0
		b, _ := jsonMarshal(snap)
		if string(b) != string(last) {
			last = b
			snap.Gen = s.cfg.Mesh.Generation()
			if err := wsjson.Write(ctx, c, snap); err != nil {
				return
			}
		}
		select {
		case <-changed:
			// Coalesce bursts (a node connecting bumps several times).
			select {
			case <-time.After(50 * time.Millisecond):
			case <-ctx.Done():
				return
			}
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), context.Canceled) {
				if _, _, still, err := s.cfg.Mesh.Store.Lookup(mem.Key); err == nil && !still {
					fail(context.Background(), c, webproto.CodeRevoked, errors.New("this browser was removed from the room"))
				}
			}
			return
		case <-time.After(30 * time.Second):
			if err := c.Ping(ctx); err != nil {
				return
			}
		}
	}
}

// RoomView is the room snapshot a member sees: the nodes it can
// reach, filtered like `info`, metadata only.
func RoomView(room store.Room, me store.Member, online []mesh.NodeInfo, jump string) webproto.Msg {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	msg := webproto.Msg{Type: webproto.TypeRoom, Room: room.ID, Me: &webproto.Me{Name: me.Name}, Jump: jump,
		Nodes: []webproto.Node{}}
	for _, m := range mesh.Reachable(room, me) {
		n := webproto.Node{Name: m.Name}
		if info, ok := on[m.Key]; ok {
			n.Online = true
			n.Platform, n.Shell, n.HostKey = info.Platform, info.Shell, info.HostKey
			n.Streams = append([]string(nil), info.Kinds...)
			n.Uploads = info.Uploads
		}
		msg.Nodes = append(msg.Nodes, n)
	}
	return msg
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

// verifyUpgradeAuth checks the signed upgrade header: a fresh signature by a
// key the relay already knows for a room and that is not a paired app. It runs
// before websocket.Accept(), so an unauthenticated request never starts SSH.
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

// ── stream socket: one web terminal ─────────────────────────────────────────

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	c, origin, ok := s.accept(w, r)
	if !ok {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()

	_, _, mem, err := s.signIn(ctx, c, r, origin, false)
	if err != nil {
		signInFailure(ctx, c, err)
		return
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	var open webproto.Msg
	err = wsjson.Read(octx, c, &open)
	cancel()
	if err != nil || open.Type != webproto.TypeOpen {
		fail(ctx, c, webproto.CodeBad, errors.New("expected open"))
		return
	}
	// The browser names a node; the relay resolves it through the canonical
	// short target, the same string `ssh tunn.sh+<name>` uses (M8).
	target, err := s.cfg.Mesh.Resolve(mem.Key, mesh.ShortPrefix+open.Node)
	outdated := errors.New(open.Node + " runs an older tunn client without web terminals; reconnect it with `connect | sh`")
	switch {
	case errors.Is(err, mesh.ErrOffline):
		fail(ctx, c, webproto.CodeOffline, err)
		return
	case errors.Is(err, store.ErrUnavailable):
		fail(ctx, c, webproto.CodeUnavailable, err)
		return
	case err != nil:
		fail(ctx, c, webproto.CodeDenied, err)
		return
	case !target.Serves(proto.StreamWeb):
		fail(ctx, c, webproto.CodeOutdated, outdated)
		return
	}
	// Open and confirm the node stream before ready: a
	// node held by another edge is reached through the splice, and its
	// failures map to the same codes.
	stream, err := s.cfg.Mesh.Open(target, proto.StreamWeb)
	switch {
	case errors.Is(err, mesh.ErrOffline):
		fail(ctx, c, webproto.CodeOffline, err)
		return
	case errors.Is(err, mesh.ErrUnsupported):
		fail(ctx, c, webproto.CodeOutdated, outdated)
		return
	case errors.Is(err, store.ErrUnavailable):
		fail(ctx, c, webproto.CodeUnavailable, err)
		return
	case err != nil:
		fail(ctx, c, webproto.CodeDenied, err)
		return
	}
	if err := wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeReady, Node: open.Node}); err != nil {
		stream.Close()
		return
	}
	c.SetReadLimit(webproto.MaxNoiseMsg + 2)

	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	nc := websocket.NetConn(ctx, c, websocket.MessageBinary)
	var once sync.Once
	kill := func() { once.Do(func() { _ = c.CloseNow() }) }
	detach := s.cfg.Mesh.AttachDevice(mem.Key, kill)
	defer detach()
	stream.Relay(nc, nil)
}
