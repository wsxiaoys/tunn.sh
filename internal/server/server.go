// Package server is the tunn.sh SSH service: the Wish room TUI, the
// `connect` / `info` / `download` commands, the node subsystem, and the
// `ssh -J` (direct-tcpip) blind relay. It also builds the tunn.sh HTTP
// server (internal/edgehttp) sharing the same mesh.
//
// Device keys have full room authority (open the room TUI, administer the
// room, run `push` / `node`, and reach every node); node keys are machine
// identities with no room management authority.
package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	wishtea "charm.land/wish/v2/bubbletea"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/sync/singleflight"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/expose"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
	"tunn.sh/internal/tui"
	"tunn.sh/internal/x/stun"
)

// Config configures the server.
type Config struct {
	Addr            string // listen address
	HostKeyPath     string // generated on first run if absent
	HostKeyPEM      []byte // inline private key; alternative to HostKeyPath
	RoomsDir        string // room-<id>.json files ("" = in memory)
	RedisURL        string // keep rooms in this Redis instead; alternative to RoomsDir
	ClientPath      string // single `tunn` client binary (server OS/arch)
	ClientsDir      string // directory of tunn-<os>-<arch> binaries, manifest.json, or SHA256SUMS (overrides ClientPath)
	DownloadBaseURL string // external HTTPS base URL for client binary downloads ("" = local files or default in manifest-only mode)
	Public          string // how clients reach us: "tunn.sh" or "host:port"
	EdgeAddr        string // inter-edge HOST:PORT, bound and advertised verbatim, or "auto" ("" = none); needs RedisURL
	EdgeRegion      string // this edge's region, shown on the nodes it holds ("" = none); used with RedisURL only
	NodeRate        int    // bytes per second per node across its relayed data streams, both directions together (0 = no limit)
	NodeBurst       int    // bytes a node moves before NodeRate applies (0 = mesh.DefaultNodeBurst); no flag

	WebAddr          string   // tunn.sh HTTP listen address ("" = off)
	WebOrigins       []string // allowed page origins (default: AppURL's origin)
	AppURL           string   // the page, e.g. "https://app.tunn.sh" (pairing links)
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
	// ExecUpstreams, when non-empty, maps SSH usernames to HTTP(S) upstream
	// specifications for `ssh <user>@tunn.sh`. Requests are signed with the
	// server's Ed25519 SSH host private key.
	ExecUpstreams map[string]ExecUpstreamSpec
	// OIDCIssuers, when non-empty, maps canonical external OIDC issuer URLs to
	// their static JWKS URI, required room-rule claims, and node TTL.
	OIDCIssuers map[string]ExternalOIDCIssuerSpec
	// MetricsAddr is the listen address for the dedicated Prometheus /metrics
	// HTTP server ("" = off). Never mounted on WebAddr.
	MetricsAddr string
	// ExposeDomain is the dedicated public domain for ssh -R web expose
	// (e.g. "expose.example.com"). Empty disables public expose completely.
	ExposeDomain string

	// Unexported per-server test overrides for expose timing/hooks.
	exposeGraceWindow        time.Duration
	exposeSessionForwardWait time.Duration
	exposeBeforeRegisterHook func(roomID, bindName string)

	// Unexported per-server test overrides for SSH session/connection guards.
	sessionPreExecTimeout     time.Duration
	sessionPreExecTimeoutHook func()
	sessionCloseAckTimeout    time.Duration
	sessionCloseGrace         time.Duration
	sshUnauthIdleTimeout      time.Duration
	sshKeylessMaxLifetime     time.Duration
	sshUnknownMaxLifetime     time.Duration
	sshMaxUnauthConns         int
}

// The hosted page and relay. A pairing link names the relay only when it
// differs from DefaultRelayURL (the page's default).
const (
	DefaultAppURL          = "https://app.tunn.sh"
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
	Expose   *expose.Registry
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
	ExposeDomain    string // normalized public expose domain ("" = disabled)

	// StunAddr is the bound STUN UDP address ("" = off). It is the real bound
	// address, so a wildcard or an ingress-preserving address resolves to what
	// the socket actually listens on.
	StunAddr string

	relayURL string

	stunPC         net.PacketConn
	stunStop       context.CancelFunc
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	meshStop       func()

	// Per-server overrides for package-level expose timing/test hooks so tests
	// can run in parallel without mutating package globals.
	exposeGraceWindow        time.Duration
	exposeSessionForwardWait atomic.Int64
	exposeBeforeRegisterHook atomic.Pointer[func(roomID, bindName string)]
	sweepStop                func()
	stopOnce                 sync.Once
	sshListenersMu           sync.Mutex
	sshListeners             []net.Listener

	clients                   *clientSet
	callers                   *callerSessions // the live ssh -J sessions this edge granted
	tea                       ssh.Handler
	ptySnapshots              sync.Map     // ssh.Session -> ptySnapshot (charmbracelet/ssh#58 mitigation)
	ptySnapshotCount          atomic.Int64 // pending entries in ptySnapshots
	activeSessions            atomic.Int64
	activeNodeSubsystems      atomic.Int64
	sessionPreExecTimeout     time.Duration
	sessionPreExecTimeoutHook func()
	sessionCloseAckTimeout    time.Duration
	sessionCloseGrace         time.Duration
	sshUnauthIdleTimeout      time.Duration
	sshKeylessMaxLifetime     time.Duration
	sshUnknownMaxLifetime     time.Duration
	proxyProtocol             bool
	sshLimiter                *sshConnLimiter
	roomCreateLimiter         *roomCreateLimiter
	oidcLimiter               *roomCreateLimiter
	metrics                   *metrics.Metrics

	execUpstreams map[string]*ExecUpstream
	oidcIssuers   map[string]oidcIssuer
	jwksCache     *jwksCache
	execSigner    ed25519.PrivateKey
	execClient    *http.Client
	exposeHostKey []byte

	wakeGroup   singleflight.Group
	wakeTimeout time.Duration
}

// New builds a tunn.sh server. Call ListenAndServeSSH or SSH.Serve(WrapSSHListener(ln)).
func New(cfg Config) (*Server, error) {
	var m *metrics.Metrics
	if cfg.MetricsAddr != "" {
		m = metrics.New(cfg.EdgeRegion)
	}
	if cfg.AppURL == "" {
		cfg.AppURL = DefaultAppURL
	}
	cfg.AppURL = strings.TrimRight(cfg.AppURL, "/")
	pub := ParsePublic(cfg.Public)
	execUpstreams, oidcIssuers, err := parseExecUpstreams(cfg.ExecUpstreams, pub)
	if err != nil {
		return nil, err
	}
	oidcIssuers, err = parseExternalOIDCIssuers(cfg.OIDCIssuers, oidcIssuers)
	if err != nil {
		return nil, err
	}
	var execClient *http.Client
	if len(execUpstreams) > 0 {
		execClient = newExecHTTPClient()
	}
	var jwks *jwksCache
	if len(oidcIssuers) > 0 {
		jwks = newJWKSCache(execClient)
	}
	sshLimiter := defaultSSHConnLimiter()
	if cfg.sshMaxUnauthConns > 0 {
		sshLimiter.maxUnauthConns = cfg.sshMaxUnauthConns
	}
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	s := &Server{
		Public:            pub,
		AppURL:            cfg.AppURL,
		ExposeDomain:      expose.NormalizeDomain(cfg.ExposeDomain),
		relayURL:          cfg.RelayURL,
		shutdownCtx:       shutdownCtx,
		shutdownCancel:    shutdownCancel,
		proxyProtocol:     cfg.SSHProxyProtocol,
		sshLimiter:        sshLimiter,
		roomCreateLimiter: defaultRoomCreateLimiter(),
		oidcLimiter:       defaultOIDCLimiter(),
		metrics:           m,
		execUpstreams:     execUpstreams,
		oidcIssuers:       oidcIssuers,
		jwksCache:         jwks,
		execClient:        execClient,
	}
	var lv live
	lvAttached := false
	ok := false
	defer func() {
		if !ok {
			if !lvAttached {
				lv.close()
			}
			_ = s.Close()
		}
	}()
	if err := s.initSSH(cfg); err != nil {
		return nil, err
	}
	lv, err = openLive(cfg, m, s.exposeHostKey)
	if err != nil {
		return nil, err
	}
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
	s.Mesh = lv.mesh
	s.Pair = lv.pair
	s.Expose = lv.expose
	s.InterEdge = lv.interEdge
	s.Peers = lv.peers
	s.EdgeAddr = lv.edgeAddr
	s.Live = lv.desc
	s.meshStop = lv.stopMesh
	lvAttached = true
	s.DownloadBaseURL = dlBaseURL
	s.exposeGraceWindow = cfg.exposeGraceWindow
	s.sessionPreExecTimeout = cfg.sessionPreExecTimeout
	s.sessionPreExecTimeoutHook = cfg.sessionPreExecTimeoutHook
	s.sessionCloseAckTimeout = cfg.sessionCloseAckTimeout
	s.sessionCloseGrace = cfg.sessionCloseGrace
	s.sshUnauthIdleTimeout = cfg.sshUnauthIdleTimeout
	s.sshKeylessMaxLifetime = cfg.sshKeylessMaxLifetime
	s.sshUnknownMaxLifetime = cfg.sshUnknownMaxLifetime
	if cfg.exposeSessionForwardWait > 0 {
		s.exposeSessionForwardWait.Store(int64(cfg.exposeSessionForwardWait))
	}
	if cfg.exposeBeforeRegisterHook != nil {
		fn := cfg.exposeBeforeRegisterHook
		s.exposeBeforeRegisterHook.Store(&fn)
	}
	s.clients = clients
	s.callers = newCallerSessions(lv.mesh.Store)
	s.Mesh.Metrics = m
	s.initMetrics(cfg, m)
	s.Mesh.OnRoomChanged(s.callers.recheck)
	s.Expose.WatchRoomChanges(s.Mesh)
	s.Expose.WatchExposeRevokes(s.Mesh)
	s.Mesh.SetSignalHandler(s.ServeSignalStream)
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
	if err := s.initPush(m); err != nil {
		return nil, err
	}
	if err := s.initWeb(cfg, m); err != nil {
		return nil, err
	}
	if err := s.initSTUN(cfg, m); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

func (s *Server) initMetrics(cfg Config, m *metrics.Metrics) {
	if m == nil {
		return
	}
	m.RegisterGauges(
		func() float64 { return float64(s.Mesh.HeldNodes()) },
		func() float64 { return float64(s.callers.Count()) },
	)
	m.RegisterExposeGauge(func() float64 {
		if s.Expose == nil {
			return 0
		}
		return float64(s.Expose.Count())
	})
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

func (s *Server) initPush(m *metrics.Metrics) error {
	pushProv, err := push.NewFromEnv()
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	if pushProv == nil {
		slog.Info("push disabled", "reason", "APNs/FCM env not configured")
		return nil
	}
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
	s.LivePush = push.NewLiveCoordinator(s.Mesh.Store, sender, s.Mesh.RoomPresenceCounters, push.LiveOptions{})
	if s.LivePush != nil {
		s.Mesh.SetLiveObserver(s.LivePush)
	}
	return nil
}

func (s *Server) initSSH(cfg Config) error {
	s.tea = func(sess ssh.Session) {
		var cleanup func()
		defer func() {
			if cleanup != nil {
				cleanup()
			}
		}()
		wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
			key := sessionKey(sess)
			res, ok, err := s.Mesh.LookupAuthoritative(key)
			if err != nil {
				slog.Warn("ssh tui lookup failed", "fp", fingerprint(sess.PublicKey()), "err", err)
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", store.ErrUnavailable)
				_ = sess.Exit(1)
				return nil, nil
			}
			if !ok {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)\r\n")
				_ = sess.Exit(1)
				return nil, nil
			}
			if !res.IsDevice() {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only a device key manages the room. Try: %s connect | sh  or  %s info\r\n",
					res.Name(), s.Public.SSH(), s.Public.SSH())
				_ = sess.Exit(1)
				return nil, nil
			}
			m := tui.New(s.Mesh, res.Room.ID, res.Name(), key, s.Public.SSH())
			m = m.WithPairing(s.Pair, s.PairLink) // invites and pairing share the registry
			m = m.WithBrowser(s.Web != nil)       // browser pairing needs the relay
			m = m.WithWakeable(s.nodeWakeable)    // offline exec-upstream nodes show as sleeping
			cleanup = m.Cleanup
			// Bubble Tea's default SIGINT/SIGTERM handlers would trap the
			// *server's* signals while anyone is connected.
			opts := []tea.ProgramOption{tea.WithoutSignalHandler()}
			if ctx := sess.Context(); ctx != nil {
				opts = append(opts, tea.WithContext(ctx))
			}
			return m, opts
		})(func(ssh.Session) {})(sess)
	}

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
		// Keyless onboarding fallback: clients with an SSH key try publickey
		// first (OpenSSH default PreferredAuthentications); clients with no key
		// fall through to keyboard-interactive without prompting and enter with
		// sess.PublicKey() == nil. Never enable NoClientAuth, which would bypass
		// publickey for keyed clients.
		wish.WithKeyboardInteractiveAuth(func(ctx ssh.Context, _ gossh.KeyboardInteractiveChallenge) bool {
			if s.shutdownCtx != nil && s.shutdownCtx.Err() != nil {
				return false
			}
			return connGuardFromContext(ctx).armKeyless()
		}),
		wish.WithMiddleware(func(ssh.Handler) ssh.Handler { return s.handleSession }),
		wish.WithSubsystem(proto.Subsystem, s.handleNode),
		wish.WithSubsystem("sftp", s.handleSFTP),
	}
	// One host key source: an inline key lets instances boot with the same
	// identity and no file on disk. Two sources are ambiguous, not a
	// precedence rule.
	keyCfg := cfg
	switch {
	case len(cfg.HostKeyPEM) > 0 && cfg.HostKeyPath != "":
		return errors.New("config: HostKeyPath and HostKeyPEM are both set; use one")
	case len(cfg.HostKeyPEM) > 0:
		opts = append(opts, wish.WithHostKeyPEM(cfg.HostKeyPEM))
	case cfg.HostKeyPath != "":
		opts = append(opts, wish.WithHostKeyPath(cfg.HostKeyPath))
	default:
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return fmt.Errorf("generate ephemeral host key: %w", err)
		}
		block, err := gossh.MarshalPrivateKey(priv, "")
		if err != nil {
			return fmt.Errorf("marshal ephemeral host key: %w", err)
		}
		keyCfg.HostKeyPEM = pem.EncodeToMemory(block)
		opts = append(opts, wish.WithHostKeyPEM(keyCfg.HostKeyPEM))
	}
	srv, err := wish.NewServer(opts...)
	if err != nil {
		return fmt.Errorf("build ssh server: %w", err)
	}
	keyMat, err := loadHostKeyMaterial(keyCfg)
	if err != nil {
		return fmt.Errorf("load host key material: %w", err)
	}
	if len(s.execUpstreams) > 0 && len(keyMat.execSigner) != ed25519.PrivateKeySize {
		return errors.New("config: --exec-upstreams requires an Ed25519 SSH host key")
	}
	s.exposeHostKey = keyMat.exposeHostKey
	s.execSigner = keyMat.execSigner
	// Presence for the TUI's devices tab: attach only after the client proves
	// possession of a known room member's key (VerifiedPublicKeyCallback), not
	// during PublicKeyCallback which also runs on unauthenticated key-query
	// probes. The connection's context is canceled when it closes, covering TUI
	// sessions, `ssh -J` forwards and one-shot commands alike.
	srv.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		return &gossh.ServerConfig{
			AuthLogCallback: func(_ gossh.ConnMetadata, method string, err error) {
				if err != nil && method != "none" && !connGuardFromContext(ctx).isUnauthCapRejected() {
					s.metrics.IncSSHConnRejected("auth_failed")
				}
			},
			VerifiedPublicKeyCallback: func(_ gossh.ConnMetadata, pk gossh.PublicKey, perms *gossh.Permissions, _ string) (*gossh.Permissions, error) {
				if s.shutdownCtx != nil && s.shutdownCtx.Err() != nil {
					return nil, errors.New("server shutting down")
				}
				guard := connGuardFromContext(ctx)
				if pk != nil {
					key := store.KeyString(pk)
					if _, ok, err := s.Mesh.Store.Lookup(key); err == nil && ok {
						guard.markKnown()
						detach := s.Mesh.AttachSSH(key)
						go func() { <-ctx.Done(); detach() }()
					} else if !guard.armUnknownKey(key) {
						return nil, errUnauthCapReached
					}
				}
				return perms, nil
			},
		}
	}
	// Only sessions (TUI, commands, node/sftp subsystems) and ProxyJump forwards.
	srv.ChannelHandlers = map[string]ssh.ChannelHandler{
		"session":      s.handleSessionChannel,
		"direct-tcpip": s.handleDirectTCPIP,
		"default":      s.handleUnknownChannel,
	}
	srv.RequestHandlers = map[string]ssh.RequestHandler{
		"tcpip-forward":        s.handleExposeTCPIPForward,
		"cancel-tcpip-forward": s.handleExposeCancelTCPIPForward,
	}
	srv.SessionRequestCallback = s.snapshotSessionPty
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
	return nil
}

func (s *Server) initWeb(cfg Config, m *metrics.Metrics) error {
	if cfg.WebAddr == "" {
		return nil
	}
	origins := cfg.WebOrigins
	if len(origins) == 0 {
		u, err := url.Parse(cfg.AppURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("bad app URL %q", cfg.AppURL)
		}
		origins = []string{u.Scheme + "://" + u.Host}
	}
	rel := edgehttp.New(edgehttp.Config{Mesh: s.Mesh, Pair: s.Pair, Origins: origins,
		Jump: s.Public.Jump(), IPHeader: cfg.WebIPHeader, EdgeRegion: cfg.EdgeRegion,
		HandleSSH: s.HandleConn, Metrics: m,
		ExposeDomain: s.ExposeDomain, Expose: s.Expose, Peers: s.Peers,
		Installer: httpInstaller{pub: s.Public, clients: s.clients, dlBaseURL: s.DownloadBaseURL}})
	s.Web = &http.Server{
		Addr:              cfg.WebAddr,
		Handler:           rel.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	return nil
}

func validExecUser(user string) bool {
	if user == "" {
		return false
	}
	for i := 0; i < len(user); i++ {
		c := user[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if !isAlnum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// Known exec upstream capabilities.
const (
	ExecCapTouch = "touch"
	ExecCapAmp   = "amp"
	ExecCapOIDC  = "oidc"
)

// ExecUpstreamSpec is the configuration form of an exec upstream entry.
type ExecUpstreamSpec struct {
	URL    string   `json:"url"`
	Caps   []string `json:"caps"`
	Issuer string   `json:"issuer"`
}

// ExecUpstream is the validated runtime representation of an exec upstream.
type ExecUpstream struct {
	URL    *url.URL
	Caps   map[string]bool
	Issuer string
}

func (u *ExecUpstream) hasCap(cap string) bool {
	return u != nil && u.Caps[cap]
}

func parseExecUpstream(user string, spec ExecUpstreamSpec) (*ExecUpstream, error) {
	if !validExecUser(user) {
		return nil, fmt.Errorf("bad exec upstream user %q: must match ^[a-z0-9][a-z0-9_-]*$", user)
	}
	if user == skillsUser || user == exposeUser {
		return nil, fmt.Errorf("bad exec upstream user %q: reserved username", user)
	}
	rawURL := spec.URL
	u, err := url.Parse(rawURL)
	if rawURL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("bad exec upstream for %q: %q", user, rawURL)
	}
	u.Path = ""
	u.RawPath = ""

	var caps map[string]bool
	if len(spec.Caps) > 0 {
		caps = make(map[string]bool, len(spec.Caps))
		for _, c := range spec.Caps {
			switch c {
			case ExecCapTouch, ExecCapAmp, ExecCapOIDC:
			default:
				return nil, fmt.Errorf("bad exec upstream for %q: unknown cap %q", user, c)
			}
			if caps[c] {
				return nil, fmt.Errorf("bad exec upstream for %q: duplicate cap %q", user, c)
			}
			caps[c] = true
		}
		if caps[ExecCapTouch] && !caps[ExecCapOIDC] {
			return nil, fmt.Errorf("bad exec upstream for %q: cap %q requires cap %q", user, ExecCapTouch, ExecCapOIDC)
		}
	}

	var issuer string
	if strings.TrimSpace(spec.Issuer) != "" {
		if !caps[ExecCapOIDC] {
			return nil, fmt.Errorf("bad exec upstream for %q: issuer requires cap %q", user, ExecCapOIDC)
		}
		issuer, err = ValidateOIDCIssuer(spec.Issuer)
		if err != nil {
			return nil, fmt.Errorf("bad exec upstream for %q: %w", user, err)
		}
	}
	return &ExecUpstream{
		URL:    u,
		Caps:   caps,
		Issuer: issuer,
	}, nil
}

// ValidateExecUpstream validates an exec upstream username and spec, returning
// the normalized spec (with trailing URL/issuer slashes stripped and empty Caps
// normalized to nil).
func ValidateExecUpstream(user string, spec ExecUpstreamSpec) (ExecUpstreamSpec, error) {
	parsed, err := parseExecUpstream(user, spec)
	if err != nil {
		return ExecUpstreamSpec{}, err
	}
	var caps []string
	if len(spec.Caps) > 0 {
		caps = append([]string(nil), spec.Caps...)
	}
	return ExecUpstreamSpec{
		URL:    parsed.URL.String(),
		Caps:   caps,
		Issuer: parsed.Issuer,
	}, nil
}

func parseExecUpstreams(raw map[string]ExecUpstreamSpec, pub Public) (map[string]*ExecUpstream, map[string]oidcIssuer, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	users := make([]string, 0, len(raw))
	for user := range raw {
		users = append(users, user)
	}
	sort.Strings(users)

	out := make(map[string]*ExecUpstream, len(raw))
	var issuers map[string]oidcIssuer
	host := publicHost(pub)
	for _, user := range users {
		up, err := parseExecUpstream(user, raw[user])
		if err != nil {
			return nil, nil, err
		}
		if up.hasCap(ExecCapOIDC) {
			if up.Issuer == "" {
				up.Issuer = "https://" + user + "." + host
			}
			if issuers == nil {
				issuers = make(map[string]oidcIssuer)
			}
			if prev, dup := issuers[up.Issuer]; dup {
				return nil, nil, fmt.Errorf("bad exec upstream for %q: duplicate OIDC issuer %q (already used by %q)", user, up.Issuer, prev.upstream)
			}
			issuers[up.Issuer] = oidcIssuer{
				issuer:   up.Issuer,
				jwksURL:  up.URL.String() + "/v1/oidc/" + user + "/jwks.json",
				upstream: user,
			}
		}
		out[user] = up
	}
	return out, issuers, nil
}

// initSTUN starts the optional STUN server for the direct (rung 2) path. It
// binds at startup so a bad address (a taken port, a bad --stun-addr) fails
// the process rather than a node discovering it later; it serves for the
// process's life and Drain closes it like the other listeners.
func (s *Server) initSTUN(cfg Config, m *metrics.Metrics) error {
	if cfg.STUNAddr == "" {
		return nil
	}
	pc, err := net.ListenPacket("udp", cfg.STUNAddr)
	if err != nil {
		return fmt.Errorf("stun: %w", err)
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
	return nil
}

// WrapSSHListener wraps a raw TCP listener with the SSH pre-handshake
// concurrency and rate limiter. When Config.SSHProxyProtocol is enabled, it
// enforces the global connection cap inside Accept() and wraps the listener in
// a PROXY protocol listener so per-IP limits run in ConnCallback on the real
// client IP before the SSH handshake.
func (s *Server) WrapSSHListener(ln net.Listener) net.Listener {
	var wrapped net.Listener
	if s.proxyProtocol {
		limitLn := &sshLimitListener{
			Listener:   ln,
			limiter:    s.sshLimiter,
			metrics:    s.metrics,
			deferredIP: true,
		}
		wrapped = &proxyproto.Listener{
			Listener:          limitLn,
			ReadHeaderTimeout: defaultProxyHeaderTimeout,
			Policy: func(net.Addr) (proxyproto.Policy, error) {
				return proxyproto.USE, nil
			},
		}
	} else {
		wrapped = &sshLimitListener{
			Listener: ln,
			limiter:  s.sshLimiter,
			metrics:  s.metrics,
		}
	}
	s.sshListenersMu.Lock()
	s.sshListeners = append(s.sshListeners, wrapped)
	s.sshListenersMu.Unlock()
	return wrapped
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

func (s *Server) sshConnCallback(ctx ssh.Context, conn net.Conn) net.Conn {
	tc := unwrapTrackedConn(conn)
	if tc != nil && tc.needsDeferredIP() {
		if !tc.admitDeferredIP(conn.RemoteAddr()) {
			s.metrics.IncSSHConnRejected("sshlimit")
			return nil
		}
	}
	g := newSSHConnGuard(s, conn)
	ctx.SetValue(sshConnGuardKey{}, g)
	go func() {
		<-ctx.Done()
		g.cleanup()
	}()
	return conn
}

// HandleConn serves an SSH connection directly (e.g. from edgehttp's :443
// WebSocket upgrade) without an intermediate loopback TCP socket.
func (s *Server) HandleConn(conn net.Conn) {
	ent, ok := s.sshLimiter.admitAll(conn.RemoteAddr())
	if !ok {
		s.metrics.IncSSHConnRejected("sshlimit")
		_ = conn.Close()
		return
	}
	s.metrics.IncSSHConnsActive("ws443")
	s.SSH.HandleConn(&trackedConn{
		Conn:        conn,
		limiter:     s.sshLimiter,
		metrics:     s.metrics,
		entry:       ent,
		activeLabel: "ws443",
	})
}

type ptySnapshot struct {
	pty   ssh.Pty
	winch <-chan ssh.Window
	ok    bool
}

type ptySnapshotSession struct {
	ssh.Session
	snap ptySnapshot
}

func (s *ptySnapshotSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) {
	return s.snap.pty, s.snap.winch, s.snap.ok
}

// snapshotSessionPty captures sess.Pty() synchronously on charm.land/ssh's
// single-goroutine handleRequests loop before the session/subsystem handler
// goroutine starts. This mitigates charmbracelet/ssh#58, where a concurrent
// window-change request mutates sess.pty.Window without synchronization while
// sess.Pty() copies *sess.pty on the handler goroutine.
func (s *Server) snapshotSessionPty(sess ssh.Session, requestType string) bool {
	switch requestType {
	case "shell", "exec":
		// Always dispatched to s.handleSession.
	case "subsystem":
		// Only registered subsystems that inspect Pty() pop the snapshot;
		// unknown subsystems are rejected by charm/ssh without running a handler.
		if sess.Subsystem() != "sftp" {
			return true
		}
	default:
		return true
	}
	pty, winch, isPty := sess.Pty()
	if isPty {
		if st, ok := sess.Context().Value(sessionChannelStateKey{}).(*sessionChannelState); ok && st != nil {
			if win, ownWinch, hasPty := st.snapshot(); hasPty {
				pty.Window = win
				winch = ownWinch
			}
		}
	}
	s.ptySnapshots.Store(sess, ptySnapshot{pty: pty, winch: winch, ok: isPty})
	s.ptySnapshotCount.Add(1)
	return true
}

// wrapSessionPty wraps sess so subsequent sess.Pty() calls (including inside
// wish/v2/bubbletea) return the race-free snapshot captured in
// snapshotSessionPty while preserving the live window-change channel.
func (s *Server) wrapSessionPty(sess ssh.Session) ssh.Session {
	if s == nil || s.ptySnapshotCount.Load() == 0 {
		return sess
	}
	if v, ok := s.ptySnapshots.LoadAndDelete(sess); ok {
		s.ptySnapshotCount.Add(-1)
		return &ptySnapshotSession{Session: sess, snap: v.(ptySnapshot)}
	}
	return sess
}

// lifecycleContext returns the server's lifecycle context, which is canceled
// when the server shuts down or closes.
func (s *Server) lifecycleContext() context.Context {
	if s.shutdownCtx != nil {
		return s.shutdownCtx
	}
	return context.Background()
}

// PairLink is the pairing URL for secret: the page's root with the secret
// (and a non-default relay) in the #fragment, so neither reaches a server log.
func (s *Server) PairLink(secret string) string {
	frag := url.Values{"t": {secret}}
	if s.relayURL != "" && s.relayURL != DefaultRelayURL {
		frag.Set("relay", s.relayURL)
	}
	return s.AppURL + "/#" + frag.Encode()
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
