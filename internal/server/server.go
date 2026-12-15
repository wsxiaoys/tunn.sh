// Package server is the tunn.sh SSH service: the Wish room TUI, the
// `connect` / `info` / `download` commands, the node subsystem, and the
// `ssh -J` (direct-tcpip) blind relay. It also builds the tunn.sh HTTP
// server (internal/edgehttp) sharing the same mesh.
//
// Paired app keys (KindApp) are access-only: they may use the client surface
// of this SSH front door — `info`, `resolve`, `punch`, `relay`, `signal`,
// `diag`, `push` and `ssh -J` (direct-tcpip) — but not the room TUI or the
// node and onboarding commands (connect, download, install, skill, sync).
// Only ssh device keys (KindSSH) may open the room TUI and administer a room.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	wishtea "charm.land/wish/v2/bubbletea"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
	"tunn.sh/internal/stun"
	"tunn.sh/internal/tui"
)

// Config configures the server.
type Config struct {
	Addr            string // listen address
	HostKeyPath     string // generated on first run if absent
	HostKeyPEM      []byte // inline private key; alternative to HostKeyPath
	RoomsDir        string // room-<id>.json files ("" = in memory)
	RedisURL        string // keep rooms in this Redis instead; alternative to RoomsDir
	ClientPath      string // single `tunn` client binary (server OS/arch)
	ClientsDir      string // directory of tunn-<os>-<arch> binaries or SHA256SUMS (overrides ClientPath)
	DownloadBaseURL string // external HTTPS base URL for client binary downloads ("" = local files or default in SHA256SUMS-only mode)
	Public          string // how clients reach us: "tunn.sh" or "host:port"
	EdgeAddr        string // inter-edge HOST:PORT, bound and advertised verbatim, or "auto" ("" = none); needs RedisURL
	EdgeRegion      string // this edge's region, shown on the nodes it holds ("" = none); used with RedisURL only
	NodeRate        int    // bytes per second per node across its relayed data streams, both directions together (0 = no limit)
	NodeBurst       int    // bytes a node moves before NodeRate applies (0 = mesh.DefaultNodeBurst); no flag

	WebAddr          string   // tunn.sh HTTP listen address ("" = off)
	WebOrigins       []string // allowed page origins (default: AppURL's origin)
	AppURL           string   // the page, e.g. "https://tunn.sh" (pairing links)
	RelayURL         string   // how the page reaches the relay, e.g. "wss://tunn.sh"
	WebIPHeader      string   // client IP header from a trusted proxy, e.g. "X-Real-IP"
	SSHProxyProtocol bool     // honour PROXY protocol on the SSH listener; off = raw socket peer

	// STUNAddr is the UDP address of the optional STUN server for the direct
	// (rung 2) path: a node learns the server-reflexive mapping of its
	// peer-to-peer socket by Binding here, and a caller uses the same server to
	// detect a symmetric NAT. "" disables it. On a platform whose anycast
	// ingress preserves the client source IP and port, bind that address so
	// the mapping survives.
	STUNAddr string
	// AppUpstream, when non-empty, is the HTTP(S) origin that serves /app,
	// /app/*, and the Universal Links / App Links /.well-known files on
	// tunn.sh via edgehttp's reverse proxy ("" = off).
	AppUpstream string
	// MetricsAddr is the listen address for the dedicated Prometheus /metrics
	// HTTP server ("" = off). Never mounted on WebAddr.
	MetricsAddr string
}

// The hosted page and relay. A pairing link names the relay only when it
// differs from DefaultRelayURL (the page's default).
const (
	DefaultAppURL          = "https://tunn.sh"
	DefaultRelayURL        = "wss://tunn.sh"
	DefaultDownloadBaseURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod"
)

// Server bundles the SSH server with its shared state.
type Server struct {
	SSH      *ssh.Server
	Web      *http.Server // tunn.sh; nil when Config.WebAddr is ""
	Metrics  *http.Server // Prometheus /metrics; nil when Config.MetricsAddr is ""
	Mesh     *mesh.Mesh
	LivePush *push.LiveCoordinator
	Pair     *pair.Registry
	// InterEdge listens on Config.EdgeAddr and serves splices to the nodes
	// this edge holds; Peers dials the other edges for splices to theirs
	// Both nil without an inter-edge address.
	InterEdge       *interedge.Listener
	Peers           *interedge.Pool
	EdgeAddr        string // the inter-edge address peers see: Config.EdgeAddr, or what "auto" resolved to ("" = none)
	Live            string // where the store, mesh and pairing live: "local" or "redis (edge <id>[, region <r>])"
	Public          Public
	AppURL          string
	DownloadBaseURL string // effective HTTPS base URL for client binary downloads ("" = local files)

	// StunAddr is the bound STUN UDP address ("" = off). It is the real bound
	// address, so a wildcard or an ingress-preserving address resolves to what
	// the socket actually listens on.
	StunAddr string

	relayURL string

	stunPC    net.PacketConn
	stunStop  context.CancelFunc
	meshStop  func()
	sweepStop func()
	stopOnce  sync.Once

	clients           *clientSet
	callers           *callerSessions // the live ssh -J sessions this edge granted
	tea               ssh.Handler
	proxyProtocol     bool
	sshLimiter        *sshConnLimiter
	roomCreateLimiter *roomCreateLimiter
	metrics           *metrics.Metrics
}

// live is where a server keeps its rooms and its live mesh: the mesh (on
// the room store, with its node directory and event bus) and the pairing
// links.
type live struct {
	mesh      *mesh.Mesh
	pair      *pair.Registry
	interEdge *interedge.Listener // nil without Config.EdgeAddr
	peers     *interedge.Pool     // nil without Config.EdgeAddr
	edgeAddr  string              // Config.EdgeAddr, resolved
	desc      string              // the choice, for the startup log
	stopMesh  func()              // cancels Redis mesh loops and closes the Redis client; nil for local
}

func (lv *live) close() {
	if lv.interEdge != nil {
		_ = lv.interEdge.Close()
	}
	if lv.peers != nil {
		lv.peers.Close()
	}
	if lv.stopMesh != nil {
		lv.stopMesh()
	}
}

// openLive picks the store, mesh and pairing together by the one switch,
// RedisURL: all on the Redis at RedisURL, sharing one client,
// or all local (rooms on RoomsDir). So a partial config cannot arise; an
// unreachable Redis fails here.
//
// With RedisURL, EdgeAddr also starts the inter-edge listener and the peer
// pool; "auto" resolves to this host's own address
// first. EdgeAddr without RedisURL is refused, "auto" included:
// with no shared directory there is no peer, so the address could only
// fail silently.
func openLive(cfg Config, m *metrics.Metrics) (live, error) {
	switch {
	case cfg.RedisURL != "" && cfg.RoomsDir != "":
		return live{}, errors.New("config: RoomsDir and RedisURL are both set; use one")
	case cfg.RedisURL == "" && cfg.EdgeAddr != "":
		return live{}, errors.New("config: --edge-addr is set but the store is local (no TUNN_REDIS_URL): with no shared directory there is no peer edge; unset it or set TUNN_REDIS_URL")
	case cfg.RedisURL != "":
		edgeAddr, err := interedge.ResolveAddr(cfg.EdgeAddr, net.InterfaceAddrs)
		if err != nil {
			return live{}, fmt.Errorf("config: --edge-addr: %w", err)
		}
		if edgeAddr != "" {
			if err := interedge.CheckAddr(edgeAddr); err != nil {
				return live{}, fmt.Errorf("config: --edge-addr: %w", err)
			}
		}
		c, err := store.ConnectRedis(cfg.RedisURL)
		if err != nil {
			return live{}, err
		}
		if m != nil {
			c.AddHook(m.RedisHook())
		}
		// One edge id for the store's room.changed events, the mesh and the
		// inter-edge hello, so the mesh ignores exactly its own edge's
		// messages.
		edgeID := edgeIdentity()
		lv := live{edgeAddr: edgeAddr}
		st := store.NewCache(store.NewRedis(c, edgeID))
		// The mesh's lease refresh, event subscription and peer pool live as
		// long as the process. The lease advertises edgeAddr verbatim.
		ctx, stop := context.WithCancel(context.Background())
		lv.mesh = mesh.NewRedis(ctx, st, c, edgeID, edgeAddr, cfg.EdgeRegion)
		if edgeAddr != "" {
			// Every stream another edge opens here is a splice to a node
			// this edge holds.
			lv.interEdge, err = interedge.Listen(edgeAddr, edgeID, lv.mesh.ServeSplice)
			lv.peers = lv.mesh.Peers()
		}
		if err != nil {
			stop()
			_ = c.Close()
			return live{}, fmt.Errorf("inter-edge: %w", err)
		}
		var stopOnce sync.Once
		lv.stopMesh = func() {
			stopOnce.Do(func() {
				stop()
				_ = c.Close()
			})
		}
		// A claimer waits on the mesh's change feed: an approval adds a
		// member, a room.changed from whichever edge approved.
		lv.pair = pair.NewRedis(c, lv.mesh.Watch)
		lv.desc = "redis (edge " + edgeID + ")"
		if cfg.EdgeRegion != "" {
			lv.desc = "redis (edge " + edgeID + ", region " + cfg.EdgeRegion + ")"
		}
		return lv, nil
	default:
		st, err := store.Open(cfg.RoomsDir)
		if err != nil {
			return live{}, err
		}
		return live{mesh: mesh.New(st), pair: pair.New(), desc: "local"}, nil
	}
}

// edgeIdentity names this edge in tunn:edge:<id>. The id is the hostname
// plus a random suffix: unique per process even when two edges share a
// host, and it need not survive a restart, as an edge's leases are
// ephemeral. Its inter-edge address is not derived from the hostname; it is
// Config.EdgeAddr.
func edgeIdentity() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "edge"
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return host + "-" + hex.EncodeToString(b)
}

// validateDownloadBaseURL validates cfg.DownloadBaseURL when non-empty and
// returns it with any trailing slash removed.
func validateDownloadBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return "", fmt.Errorf("bad download base URL %q", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("bad download base URL %q", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// New builds a tunn.sh server. Call SSH.ListenAndServe or SSH.Serve.
func New(cfg Config) (*Server, error) {
	var m *metrics.Metrics
	if cfg.MetricsAddr != "" {
		m = metrics.New(cfg.EdgeRegion)
	}
	lv, err := openLive(cfg, m)
	if err != nil {
		return nil, err
	}
	var s *Server
	ok := false
	defer func() {
		if !ok {
			if s != nil {
				_ = s.Close()
			} else {
				lv.close()
			}
		}
	}()
	clients, err := loadClientSet(cfg.ClientPath, cfg.ClientsDir)
	if err != nil {
		return nil, err
	}
	dlBaseURL, err := validateDownloadBaseURL(cfg.DownloadBaseURL)
	if err != nil {
		return nil, err
	}
	if dlBaseURL == "" && !clients.empty() && !clients.hasLocalFiles() {
		dlBaseURL = DefaultDownloadBaseURL
	}
	if cfg.AppURL == "" {
		cfg.AppURL = DefaultAppURL
	}
	cfg.AppURL = strings.TrimRight(cfg.AppURL, "/")
	s = &Server{
		Mesh:              lv.mesh,
		Pair:              lv.pair,
		InterEdge:         lv.interEdge,
		Peers:             lv.peers,
		EdgeAddr:          lv.edgeAddr,
		Live:              lv.desc,
		Public:            ParsePublic(cfg.Public),
		AppURL:            cfg.AppURL,
		DownloadBaseURL:   dlBaseURL,
		relayURL:          cfg.RelayURL,
		meshStop:          lv.stopMesh,
		clients:           clients,
		callers:           newCallerSessions(lv.mesh.Store),
		proxyProtocol:     cfg.SSHProxyProtocol,
		sshLimiter:        defaultSSHConnLimiter(),
		roomCreateLimiter: defaultRoomCreateLimiter(),
		metrics:           m,
	}
	s.Mesh.Metrics = m
	if m != nil {
		m.RegisterGauges(
			func() float64 { return float64(s.Mesh.HeldNodes()) },
			func() float64 { return float64(s.callers.Count()) },
		)
		metricsMux := http.NewServeMux()
		metricsMux.Handle("GET /metrics", m.Handler())
		s.Metrics = &http.Server{
			Addr:              cfg.MetricsAddr,
			Handler:           metricsMux,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
	}
	s.Mesh.OnRoomChanged(s.callers.recheck)
	s.sweepStop = s.callers.sweep(callerSweepInterval)
	// A node is told which client build the server serves for its platform;
	// the node replaces itself when that differs from the running binary.
	s.Mesh.NodeRate, s.Mesh.NodeBurst = cfg.NodeRate, cfg.NodeBurst
	if s.Mesh.NodeBurst == 0 {
		s.Mesh.NodeBurst = mesh.DefaultNodeBurst
	}
	s.Mesh.ClientSum = func(platform string) (string, bool) {
		c, ok := clients.get(platform)
		if !ok {
			return "", false
		}
		sum := c.sum()
		return sum, sum != ""
	}
	s.Mesh.ClientDownloadURL = func(platform string) string {
		if s.DownloadBaseURL == "" {
			return ""
		}
		c, ok := clients.get(platform)
		if !ok || c.filename == "" {
			return ""
		}
		return s.DownloadBaseURL + "/" + c.filename
	}
	pushProv, err := push.NewFromEnv()
	if err != nil {
		return nil, fmt.Errorf("push: %w", err)
	}
	if pushProv == nil {
		slog.Info("push disabled", "reason", "APNs/FCM env not configured")
	} else {
		if r, ok := pushProv.(*push.Router); ok {
			slog.Info("push enabled", "platforms", strings.Join(r.Platforms(), ","))
		}
		reg, _ := s.Mesh.Store.(store.PushRegistry)
		var onPush func(platform, kind, result string)
		if m != nil {
			onPush = m.IncPush
		}
		sender := push.NewSender(pushProv, reg, push.SenderOptions{OnEvent: onPush})
		s.Mesh.Push = sender
		s.LivePush = push.NewLiveCoordinator(s.Mesh.Store, sender, s.Mesh.RoomAgentCounts, push.LiveOptions{})
		if s.LivePush != nil {
			s.Mesh.SetLiveObserver(s.LivePush)
		}
	}
	s.tea = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
		res, _, _ := s.Mesh.Store.Lookup(sessionKey(sess)) // shell() read it just now
		m := tui.New(s.Mesh, res.Room.ID, res.Name(), s.Public.SSH())
		m = m.WithPairing(s.Pair, s.PairLink) // invites and pairing share the registry
		m = m.WithBrowser(s.Web != nil)       // browser pairing needs the relay
		// Bubble Tea's default SIGINT/SIGTERM handlers would trap the
		// *server's* signals while anyone is connected.
		return m, []tea.ProgramOption{tea.WithoutSignalHandler()}
	})(func(ssh.Session) {})

	opts := []ssh.Option{
		wish.WithAddress(cfg.Addr),
		wish.WithVersion("tunn.sh"),
		// Any key may authenticate: unknown keys get a fresh room on
		// `ssh tunn.sh`; every action below checks the key's access.
		// Keep this callback side-effect-free: it also runs on unauthenticated
		// publickey query probes (isQuery). Presence is attached in
		// VerifiedPublicKeyCallback below after signature verification.
		wish.WithPublicKeyAuth(func(ssh.Context, ssh.PublicKey) bool {
			return true
		}),
		wish.WithMiddleware(func(ssh.Handler) ssh.Handler { return s.handleSession }),
		wish.WithSubsystem(proto.Subsystem, s.handleNode),
	}
	// One host key source: an inline key lets instances boot with the same
	// identity and no file on disk. Two sources are ambiguous, not a
	// precedence rule.
	switch {
	case len(cfg.HostKeyPEM) > 0 && cfg.HostKeyPath != "":
		return nil, errors.New("config: HostKeyPath and HostKeyPEM are both set; use one")
	case len(cfg.HostKeyPEM) > 0:
		opts = append(opts, wish.WithHostKeyPEM(cfg.HostKeyPEM))
	case cfg.HostKeyPath != "":
		opts = append(opts, wish.WithHostKeyPath(cfg.HostKeyPath))
	}
	if cfg.SSHProxyProtocol {
		// Allow both PROXY-prefixed connections (from a trusted proxy) and plain
		// headerless connections (e.g. direct dials or health checks): when a
		// header is present its source IP/port become sess.RemoteAddr(); when
		// absent the raw socket peer is kept rather than failing with
		// ErrNoProxyProtocol.
		proxyproto.DefaultPolicy = proxyproto.USE
		opts = append(opts, ssh.EnableProxyProtocol())
	}
	srv, err := wish.NewServer(opts...)
	if err != nil {
		return nil, fmt.Errorf("build ssh server: %w", err)
	}
	// Presence for the TUI's devices tab: attach only after the client proves
	// possession of a known room member's key (VerifiedPublicKeyCallback), not
	// during PublicKeyCallback which also runs on unauthenticated key-query
	// probes. The connection's context is canceled when it closes, covering TUI
	// sessions, `ssh -J` forwards and one-shot commands alike.
	srv.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		return &gossh.ServerConfig{
			AuthLogCallback: func(_ gossh.ConnMetadata, method string, err error) {
				if err != nil && method != "none" {
					s.metrics.IncSSHConnRejected("auth_failed")
				}
			},
			VerifiedPublicKeyCallback: func(_ gossh.ConnMetadata, pk gossh.PublicKey, perms *gossh.Permissions, _ string) (*gossh.Permissions, error) {
				if pk != nil {
					key := store.KeyString(pk)
					if _, ok, err := s.Mesh.Store.Lookup(key); err == nil && ok {
						detach := s.Mesh.AttachSSH(key)
						go func() { <-ctx.Done(); detach() }()
					}
				}
				return perms, nil
			},
		}
	}
	// Only sessions (TUI, commands, node subsystem) and ProxyJump forwards.
	srv.ChannelHandlers = map[string]ssh.ChannelHandler{
		"session":      ssh.DefaultSessionHandler,
		"direct-tcpip": s.handleDirectTCPIP,
	}
	srv.LocalPortForwardingCallback = nil
	srv.ReversePortForwardingCallback = nil
	srv.HandshakeTimeout = defaultSSHHandshakeTimeout
	srv.ConnCallback = s.sshConnCallback
	srv.ConnectionFailedCallback = func(_ net.Conn, err error) {
		if s.metrics == nil || err == nil {
			return
		}
		if isProxyProtoError(err) {
			s.metrics.IncSSHConnRejected("proxy_header")
			return
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			s.metrics.IncSSHConnRejected("handshake_timeout")
			return
		}
		if strings.Contains(err.Error(), "signature did not verify") {
			s.metrics.IncSSHConnRejected("auth_failed")
		}
	}
	s.SSH = srv
	if cfg.WebAddr != "" {
		origins := cfg.WebOrigins
		if len(origins) == 0 {
			u, err := url.Parse(cfg.AppURL)
			if err != nil || u.Scheme == "" || u.Host == "" {
				return nil, fmt.Errorf("bad app URL %q", cfg.AppURL)
			}
			origins = []string{u.Scheme + "://" + u.Host}
		}
		var appUpstream *url.URL
		if cfg.AppUpstream != "" {
			u, err := url.Parse(cfg.AppUpstream)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
				return nil, fmt.Errorf("bad app upstream %q", cfg.AppUpstream)
			}
			appUpstream = u
		}
		rel := edgehttp.New(edgehttp.Config{Mesh: s.Mesh, Pair: s.Pair, Origins: origins,
			Jump: s.Public.Jump(), IPHeader: cfg.WebIPHeader, EdgeRegion: cfg.EdgeRegion,
			HandleSSH: s.HandleConn, AppUpstream: appUpstream, Metrics: m,
			Installer: httpInstaller{pub: s.Public, clients: s.clients, dlBaseURL: s.DownloadBaseURL}})
		s.Web = &http.Server{
			Addr:              cfg.WebAddr,
			Handler:           rel.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
	}
	// The optional STUN server for the direct (rung 2) path. It binds here, at
	// startup, so a bad address (a taken port, a bad --stun-addr) fails the
	// process rather than a node discovering it later; it serves for the
	// process's life and Drain closes it like the other listeners.
	if cfg.STUNAddr != "" {
		pc, err := net.ListenPacket("udp", cfg.STUNAddr)
		if err != nil {
			return nil, fmt.Errorf("stun: %w", err)
		}
		ctx, stop := context.WithCancel(context.Background())
		s.stunPC, s.stunStop, s.StunAddr = pc, stop, pc.LocalAddr().String()
		var onSTUN func(string)
		if m != nil {
			onSTUN = m.IncSTUNPacket
		}
		go func() {
			if err := stun.ServeWithObserver(ctx, pc, onSTUN); err != nil {
				slog.Error("stun serve failed", "addr", s.StunAddr, "err", err)
			}
		}()
	}
	ok = true
	return s, nil
}

// WrapSSHListener wraps a raw TCP listener with the SSH pre-handshake
// concurrency and rate limiter. When Config.SSHProxyProtocol is enabled, it
// enforces the global connection cap inside Accept() and wraps the listener in
// a PROXY protocol listener so per-IP limits run in ConnCallback on the real
// client IP before the SSH handshake.
func (s *Server) WrapSSHListener(ln net.Listener) net.Listener {
	if s.proxyProtocol {
		limitLn := &sshLimitListener{
			Listener:   ln,
			limiter:    s.sshLimiter,
			metrics:    s.metrics,
			deferredIP: true,
		}
		return &proxyproto.Listener{
			Listener:          limitLn,
			ReadHeaderTimeout: defaultProxyHeaderTimeout,
			Policy: func(net.Addr) (proxyproto.Policy, error) {
				return proxyproto.USE, nil
			},
		}
	}
	return &sshLimitListener{
		Listener: ln,
		limiter:  s.sshLimiter,
		metrics:  s.metrics,
	}
}

// ListenAndServeSSH listens on Config.Addr and serves SSH through
// WrapSSHListener.
func (s *Server) ListenAndServeSSH() error {
	addr := s.SSH.Addr
	if addr == "" {
		addr = ":22"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.SSH.Serve(s.WrapSSHListener(ln))
}

func (s *Server) sshConnCallback(_ ssh.Context, conn net.Conn) net.Conn {
	tc := unwrapTrackedConn(conn)
	if tc == nil || !tc.needsDeferredIP() {
		return conn
	}
	if !tc.admitDeferredIP(conn.RemoteAddr()) {
		s.metrics.IncSSHConnRejected("sshlimit")
		return nil
	}
	return conn
}

// HandleConn serves an SSH connection directly (e.g. from edgehttp's :443
// WebSocket upgrade) without an intermediate loopback TCP socket.
func (s *Server) HandleConn(conn net.Conn) {
	s.metrics.IncSSHConnsActive("ws443")
	defer s.metrics.DecSSHConnsActive("ws443")
	s.SSH.HandleConn(conn)
}

func sessionKey(sess ssh.Session) string {
	if pk := sess.PublicKey(); pk != nil {
		return store.KeyString(pk)
	}
	return ""
}

func contextKey(ctx ssh.Context) string {
	if pk, ok := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok && pk != nil {
		return store.KeyString(pk)
	}
	return ""
}

// ── sessions ───────────────────────────────────────────────────────────────

// PairLink is the pairing URL for secret: the page's /app with the secret
// (and a non-default relay) in the #fragment, so neither reaches a server log.
func (s *Server) PairLink(secret string) string {
	frag := url.Values{"t": {secret}}
	if s.relayURL != "" && s.relayURL != DefaultRelayURL {
		frag.Set("relay", s.relayURL)
	}
	return s.AppURL + "/app#" + frag.Encode()
}

// refusedAtDoor refuses any session at the SSH front door while the rooms
// cannot be read (an outage is no answer about the key, so it is not told it
// has no room). Otherwise it returns the key's membership, ok=false for a key
// in no room.
func (s *Server) refusedAtDoor(sess ssh.Session) (res store.LookupResult, ok, refused bool) {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		slog.Warn("ssh door lookup failed", "fp", fingerprint(sess.PublicKey()), "err", err)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		_ = sess.Exit(1)
		return store.LookupResult{}, false, true
	}
	return res, ok, false
}

// appCommands are the commands a paired app (the pairing link's client) may
// run: the client discovery, dial, and push registration surface, plus help.
// A paired app is access-only: it cannot open the room TUI or administer the
// room, and the node and onboarding commands (connect, download, install,
// skill, sync) are refused. `ssh -J` to a node is handleDirectTCPIP's. An ssh
// device (a key added from the TUI, kind "ssh") is not limited here: it is the
// room owner's key, manages the room, and may also be a node.
var appCommands = map[string]bool{
	"info": true, "resolve": true, "punch": true, "relay": true, "signal": true, "diag": true, "push": true,
	"help": true, "--help": true, "-h": true,
}

// refusedApp refuses a paired app's session that is not one of appCommands
// (including empty args, i.e. opening the room TUI), with exit code 1.
func refusedApp(sess ssh.Session, res store.LookupResult, args []string) bool {
	if len(args) > 0 && appCommands[args[0]] {
		return false
	}
	nl := "\n"
	if _, _, isPty := sess.Pty(); isPty {
		nl = "\r\n"
	}
	if len(args) == 0 {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s) and is access-only; it cannot open the room TUI or administer the room (use an ssh device key instead)%s", res.Name(), nl)
	} else {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s); it may not run %q (an app is access-only: it may run info, resolve, punch, relay, signal, diag, push, and ssh -J to a node)%s", res.Name(), args[0], nl)
	}
	_ = sess.Exit(1)
	return true
}

func (s *Server) handleSession(sess ssh.Session) {
	res, ok, refused := s.refusedAtDoor(sess)
	if refused {
		return
	}
	args := sess.Command()
	if ok && res.IsApp() && refusedApp(sess, res, args) {
		return
	}
	if len(args) == 0 {
		s.shell(sess)
		return
	}
	var code int
	switch args[0] {
	case "connect":
		code = s.cmdConnect(sess)
	case "info":
		code = s.cmdInfo(sess, args[1:])
	case "download":
		code = s.cmdDownload(sess, args[1:])
	case "install":
		code = s.cmdInstall(sess, args[1:])
	case "skill":
		code = s.cmdSkill(sess, args[1:])
	case "sync":
		code = s.cmdSync(sess, args[1:])
	case "resolve":
		code = s.cmdResolve(sess, args[1:])
	case "punch":
		code = s.cmdPunch(sess, args[1:])
	case "relay":
		code = s.cmdRelay(sess, args[1:])
	case "signal":
		code = s.cmdSignal(sess)
	case "diag":
		code = s.cmdDiag(sess, args[1:])
	case "push":
		code = s.cmdPush(sess, args[1:])
	case "help", "--help", "-h":
		s.writeHelp(sess)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown command %q\n\n", args[0])
		s.writeHelp(sess.Stderr())
		code = 2
	}
	_ = sess.Exit(code)
}

// shell opens the room TUI, creating a room for a new key.
func (s *Server) shell(sess ssh.Session) {
	key := sessionKey(sess)
	_, _, isPty := sess.Pty()
	res, ok, err := s.Mesh.Store.Lookup(key)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", store.ErrUnavailable)
		_ = sess.Exit(1)
		return
	}
	if !ok {
		if !isPty {
			s.writeHelp(sess)
			_ = sess.Exit(0)
			return
		}
		if allowed, scope := s.roomCreateLimiter.allow(sess.RemoteAddr()); !allowed {
			s.metrics.IncRoomCreate("rate_limited_" + scope)
			slog.Warn("room creation rate limited", "scope", scope, "ip", clientIP(sess.RemoteAddr()), "fp", fingerprint(sess.PublicKey()))
			fmt.Fprintf(sess.Stderr(), "tunn.sh: too many rooms created recently; please try again later\r\n")
			_ = sess.Exit(1)
			return
		}
		room, err := s.Mesh.Store.CreateRoom(key)
		if err != nil {
			s.metrics.IncRoomCreate("error")
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", err)
			_ = sess.Exit(1)
			return
		}
		s.metrics.IncRoomCreate("ok")
		detach := s.Mesh.AttachSSH(key)
		defer detach()
		slog.Info("room created", "room", room.ID, "fp", fingerprint(sess.PublicKey()))
		d := room.Devices[0]
		res = store.LookupResult{Room: room, Device: &d}
	}
	if !res.IsDevice() || res.Device.Kind != store.KindSSH {
		nl := "\n"
		if isPty {
			nl = "\r\n"
		}
		if res.IsApp() {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s) and is access-only; it cannot open the room TUI or administer the room (use an ssh device key instead)%s",
				res.Name(), nl)
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only a device key manages the room. Try: %s connect | sh  or  %s info%s",
				res.Name(), s.Public.SSH(), s.Public.SSH(), nl)
		}
		_ = sess.Exit(1)
		return
	}
	if !isPty {
		s.writeHelp(sess)
		_ = sess.Exit(0)
		return
	}
	s.tea(sess)
}

func (s *Server) writeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "tunn.sh — end-to-end encrypted SSH to your machines, wherever they are.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, l := range [][2]string{
		{c, "the room TUI (creates a room for a new key)"},
		{c + " connect [--foreground] [--shell '<cmd>'] | sh", "connect this machine as its authorized node"},
		{c + " connect --code <code> | sh", "join with an invite code minted in the TUI ([1] nodes → i)"},
		{c + " install [--ps1] | sh", "install tunn, ssh config, and agent skill on this machine (--ps1 for PowerShell)"},
		{c + " skill [--ps1] | sh", "install the agent skill for coding agents (once; --ps1 for PowerShell)"},
		{c + " info [--json]", "the nodes you can reach: OS and commands to use"},
		{c + " push register --platform <ios|android> --env <prod|sandbox> --token <token>", "register an app's push token"},
		{c + " push live --enabled <true|false> [flags]", "configure opt-in live status summaries"},
		{c + " push unregister", "remove an app's push token"},
		{"ssh <name>.tunn", "login shell on a node (or its --shell command) (E2EE)"},
		{"ssh <name>.tunn '<cmd>'", "run a command; scp/sftp/rsync work too"},
		{"ssh -N -L <port>:127.0.0.1:<port> <name>.tunn", "forward a node's loopback port to your machine"},
	} {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "The <name>.tunn target needs the ssh config block once: install it with")
	fmt.Fprintln(w, "`"+c+" install | sh` (`connect` installs it on a node). Coding agents read")
	fmt.Fprintln(w, "the room's agent skill, included in `install` and `connect` (or standalone")
	fmt.Fprintln(w, "with `"+c+" skill | sh`).")
	fmt.Fprintln(w, "An agent reaches the room as the key of the machine it runs on, so its reach")
	fmt.Fprintln(w, "is that member's access; enrol a node with a node-only key to bound it.")
}

// connectOpts are the flags of `ssh tunn.sh connect …`.
type connectOpts struct {
	foreground bool
	shell      string
	code       string // invite code; server-only, never forwarded to the node
}

// parseConnectArgs parses `connect …` from the raw SSH exec string. ssh
// joins the caller's argv with spaces, so `connect --shell 'herdr --session
// default'` arrives as `connect --shell herdr --session default`: --shell
// therefore takes every word up to the next connect flag, as the raw text
// the caller typed (so `$VAR` and quotes keep their meaning on the node). A
// single word is unquoted, so a remotely quoted `"'a b'"` also works.
func parseConnectArgs(raw string) (connectOpts, error) {
	var o connectOpts
	words, err := splitWordSpans(raw)
	if err != nil {
		return o, err
	}
	if len(words) == 0 || words[0].s != "connect" {
		return o, errors.New("bad command")
	}
	isFlag := func(w string) bool {
		switch w {
		case "--foreground", "-foreground", "--shell", "-shell", "--code", "-code":
			return true
		}
		return strings.HasPrefix(w, "--shell=") || strings.HasPrefix(w, "-shell=") ||
			strings.HasPrefix(w, "--code=") || strings.HasPrefix(w, "-code=")
	}
	for i := 1; i < len(words); i++ {
		w := words[i].s
		switch {
		case w == "--foreground" || w == "-foreground":
			o.foreground = true
		case strings.HasPrefix(w, "--shell=") || strings.HasPrefix(w, "-shell="):
			_, o.shell, _ = strings.Cut(w, "=")
		case w == "--shell" || w == "-shell":
			j := i + 1
			for j < len(words) && !isFlag(words[j].s) {
				j++
			}
			switch n := j - (i + 1); {
			case n == 0:
				return o, errors.New("--shell needs a command")
			case n == 1:
				o.shell = words[i+1].s
			default:
				o.shell = raw[words[i+1].start:words[j-1].end]
			}
			i = j - 1
		case strings.HasPrefix(w, "--code=") || strings.HasPrefix(w, "-code="):
			_, o.code, _ = strings.Cut(w, "=")
		case w == "--code" || w == "-code":
			if i+1 >= len(words) {
				return o, errors.New("--code needs an invite code")
			}
			o.code = words[i+1].s
			i++
		default:
			return o, fmt.Errorf("unknown connect flag %s", w)
		}
	}
	o.shell = strings.TrimSpace(o.shell)
	// --shell takes every word up to the next connect flag, so a value that
	// still looks like one means the command was left out (the deleted
	// foreground flag is no longer a boundary, so `--shell <it>` lands here).
	if strings.HasPrefix(o.shell, "-") {
		return o, errors.New("--shell needs a command")
	}
	if strings.ContainsAny(o.shell, "\x00\n\r") {
		return o, errors.New("--shell must be a single line")
	}
	o.code = pair.NormalizeCode(o.code)
	return o, nil
}

func (s *Server) cmdConnect(sess ssh.Session) int {
	opts, err := parseConnectArgs(sess.RawCommand())
	if err != nil {
		fmt.Fprintf(sess, "echo %s >&2; exit 2\n", shq("tunn.sh: "+err.Error()))
		return 2
	}
	key := sessionKey(sess)
	res, ok, err := s.Mesh.Store.Lookup(key)
	switch {
	case err != nil:
		fmt.Fprintf(sess, "echo %s >&2; exit 1\n", shq("tunn.sh: "+store.ErrUnavailable.Error()))
		return 1
	case ok && res.IsNode() && opts.code == "":
		// Already a node: a retried connect prints the bootstrapper.
		fmt.Fprint(sess, bootstrapScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case ok && res.IsNode() && opts.code != "":
		// Already a node in a room: refuse --code without calling cmdInvite
		// so the invite code is not claimed or burned.
		fmt.Fprint(sess, alreadyNodeScript(s.Public, res.Room.ID, res.Name()))
		return 0
	case ok && res.IsDevice() && res.Device.Kind == store.KindSSH && opts.code == "":
		// An ssh device is the room owner's key: it already manages the room
		// and reaches every node, so it may enroll as a node without an
		// invite. Only an unknown key needs a code. (A paired app never
		// reaches here: refusedApp refuses `connect` at the door.)
		if _, err := s.Mesh.Enroll(res.Room.ID, key); err != nil {
			fmt.Fprintf(sess, "echo %s >&2; exit 1\n", shq("tunn.sh: "+err.Error()))
			return 1
		}
		fmt.Fprint(sess, bootstrapScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case opts.code != "":
		// A code may be redeemed by an unknown key, or by a key already in
		// the room as a device (this grants it node access too). Enroll
		// decides.
		return s.cmdInvite(sess, key, opts)
	}
	// An unknown key without a code: the plain denial. (A paired app is
	// refused earlier by refusedApp, and an ssh device without a code is
	// enrolled above.)
	fmt.Fprint(sess, deniedScript(s.Public, key))
	return 0
}

// cmdInvite waits for the TUI to approve an invite code, then prints the
// bootstrapper. The approving dialog enrolls the key (Mesh.Enroll), exactly
// as the pairing dialog adds a device; here we only confirm it happened. The
// wait is tied to the SSH session, so hanging up cancels the join.
func (s *Server) cmdInvite(sess ssh.Session, key string, opts connectOpts) int {
	claim := pair.Claim{Kind: pair.KindNode, Key: key, Fingerprint: fingerprint(sess.PublicKey())}
	_, _, err := s.Pair.Claim(sess.Context(), opts.code, claim, nil)
	if err == nil {
		if res, ok, lerr := s.Mesh.Store.Lookup(key); lerr != nil {
			err = store.ErrUnavailable
		} else if !ok || !res.IsNode() {
			err = errors.New("the invite did not authorize this key as a node")
		}
	}
	if err != nil {
		s.metrics.IncPairAttempt(inviteErrorResult(err))
		roomID := s.inviteRoomID(err, key)
		fmt.Fprint(sess, inviteErrorScript(s.Public, inviteReason(err, roomID)))
		return 0
	}
	s.metrics.IncPairAttempt("ok")
	fmt.Fprint(sess, bootstrapScript(s.Public, s.clients, s.DownloadBaseURL, opts))
	return 0
}

func inviteErrorResult(err error) string {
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
	default:
		return "error"
	}
}

// inviteRoomID returns the room the key already belongs to, for the
// taken-key invite error, or "" when it is unknown. Only meaningful when
// the claim failed with store.ErrKeyTaken.
func (s *Server) inviteRoomID(err error, key string) string {
	if !errors.Is(err, store.ErrKeyTaken) {
		return ""
	}
	res, ok, lerr := s.Mesh.Store.Lookup(key)
	if lerr != nil || !ok {
		return ""
	}
	return res.Room.ID
}

// inviteReason turns a claim error into the line an invite-error script
// prints.
func inviteReason(err error, roomID string) string {
	switch {
	case errors.Is(err, pair.ErrInvalid):
		return "this invite code is invalid, expired or already used"
	case errors.Is(err, pair.ErrDenied):
		return "the invite was denied"
	case errors.Is(err, pair.ErrCanceled):
		return "the invite dialog was closed"
	case errors.Is(err, store.ErrKeyTaken):
		if roomID != "" {
			return "this machine's key already belongs to room " + roomID + "; close that room in its TUI (x) to release the key"
		}
		return "this machine's key already belongs to another room"
	case errors.Is(err, context.Canceled):
		return "the connection ended before the invite was decided"
	}
	return err.Error()
}

func (s *Server) cmdDownload(sess ssh.Session, args []string) int {
	if _, ok, err := s.Mesh.Store.Lookup(sessionKey(sess)); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	} else if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied")
		return 1
	}
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: download <os>/<arch>")
		return 2
	}
	c, ok := s.clients.get(args[0])
	if !ok {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s (available: %s)\n", args[0], s.clients.list())
		return 1
	}
	if s.DownloadBaseURL != "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: binary downloads are served over HTTPS at %s/%s; re-run the installer to upgrade\n", s.DownloadBaseURL, c.filename)
		return 1
	}
	if c.path == "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
	}
	f, err := os.Open(c.path)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
	}
	defer f.Close()
	if _, err := io.Copy(sess, f); err != nil {
		return 1
	}
	return 0
}

// handleNode serves the outbound tunnel of a node.
func (s *Server) handleNode(sess ssh.Session) {
	if _, _, refused := s.refusedAtDoor(sess); refused {
		return
	}
	key := sessionKey(sess)
	fp := fingerprint(sess.PublicKey())
	slog.Info("node tunnel up", "fp", fp)
	err := s.Mesh.Serve(sess, key, clientIP(sess.RemoteAddr()))
	if err != nil {
		slog.Warn("node tunnel error", "fp", fp, "err", err)
	}
	slog.Info("node tunnel down", "fp", fp)
}

// ── ProxyJump (direct-tcpip) ───────────────────────────────────────────────

type forwardData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (s *Server) handleDirectTCPIP(_ *ssh.Server, _ *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
	var d forwardData
	if err := gossh.Unmarshal(nc.ExtraData(), &d); err != nil {
		s.metrics.IncRelayStreamRejected("error")
		_ = nc.Reject(gossh.ConnectionFailed, "bad forward request")
		return
	}
	key := contextKey(ctx)
	if _, _, err := s.Mesh.Store.Lookup(key); err != nil {
		s.metrics.IncRelayStreamRejected("unavailable")
		slog.Warn("ssh -J lookup failed", "err", err)
		_ = nc.Reject(gossh.ConnectionFailed, store.ErrUnavailable.Error())
		return
	}
	// A paired device reaches every node of its room, as through the relay:
	// openTarget's Mesh.Resolve applies mesh.Allowed.
	// Resolve, then open and confirm the stream before accepting the
	// channel: a node held by another edge is reached
	// through the splice, and every failure is a reject with the same
	// codes as on one edge. The dest may carry the resume marker, which
	// selects the StreamSSHResume node stream so a resumed session is routed
	// explicitly (no node-side preface sniff) — the resume magic still stays
	// end to end.
	dest, kind := d.DestAddr, proto.StreamSSH
	if h, ok := strings.CutPrefix(dest, proto.ResumeTargetPrefix); ok {
		dest, kind = h, proto.StreamSSHResume
	}
	t, stream, err := s.openTarget(key, dest, kind)
	if err != nil {
		s.metrics.IncRelayStreamRejected(relayStreamRejectReason(err))
		reason := gossh.ConnectionFailed
		if errors.Is(err, mesh.ErrDenied) {
			reason = gossh.Prohibited
		}
		_ = nc.Reject(reason, err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		stream.Close()
		return
	}
	go gossh.DiscardRequests(reqs)
	// This edge granted the session, so it ends it when a room change
	// revokes the grant.
	pk, _ := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey)
	sess := &callerSession{
		caller: key, node: t.NodeKey(), fingerprint: fingerprint(pk),
		// Off the notifying goroutine: a slow caller connection must not
		// stall the admin's action or the event subscription.
		close: func() { go func() { _ = ch.Close(); stream.Close() }() },
	}
	remove := s.callers.add(t.Room(), sess)
	defer remove()
	stream.Relay(ch, ch.CloseWrite)
	// The session has ended. If the node closed it — the node enforces the
	// caller keys too, and its close tears the caller's splice down — before
	// this edge's re-check ran, the re-check found nothing to end and logged
	// nothing; record the revocation here so it is never lost.
	s.callers.closed(t.Room(), sess)
}

// openTarget resolves host for key and opens a stream of kind to it.
func (s *Server) openTarget(key, host, kind string) (*mesh.Target, *mesh.Stream, error) {
	t, err := s.Mesh.Resolve(key, host)
	if err != nil {
		return nil, nil, err
	}
	st, err := s.Mesh.Open(t, kind)
	return t, st, err
}

func fingerprint(pk ssh.PublicKey) string {
	if pk == nil {
		return "?"
	}
	return gossh.FingerprintSHA256(pk)
}

func relayStreamRejectReason(err error) string {
	switch {
	case errors.Is(err, mesh.ErrTooManyStreams):
		return "stream_cap"
	case errors.Is(err, mesh.ErrOffline):
		return "node_offline"
	case errors.Is(err, mesh.ErrDenied):
		return "unauthorized"
	case errors.Is(err, mesh.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

func isProxyProtoError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, proxyproto.ErrCantReadVersion1Header) ||
		errors.Is(err, proxyproto.ErrVersion1HeaderTooLong) ||
		errors.Is(err, proxyproto.ErrLineMustEndWithCrlf) ||
		errors.Is(err, proxyproto.ErrCantReadProtocolVersionAndCommand) ||
		errors.Is(err, proxyproto.ErrCantReadAddressFamilyAndProtocol) ||
		errors.Is(err, proxyproto.ErrCantReadLength) ||
		errors.Is(err, proxyproto.ErrCantResolveSourceUnixAddress) ||
		errors.Is(err, proxyproto.ErrCantResolveDestinationUnixAddress) ||
		errors.Is(err, proxyproto.ErrNoProxyProtocol) ||
		errors.Is(err, proxyproto.ErrUnknownProxyProtocolVersion) ||
		errors.Is(err, proxyproto.ErrUnsupportedProtocolVersionAndCommand) ||
		errors.Is(err, proxyproto.ErrUnsupportedAddressFamilyAndProtocol) ||
		errors.Is(err, proxyproto.ErrInvalidLength) ||
		errors.Is(err, proxyproto.ErrInvalidAddress) ||
		errors.Is(err, proxyproto.ErrInvalidPortNumber) ||
		errors.Is(err, proxyproto.ErrSuperfluousProxyHeader) ||
		strings.Contains(err.Error(), "proxyproto:")
}
