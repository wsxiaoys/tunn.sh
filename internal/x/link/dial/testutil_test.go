package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/stun"
)

type (
	fakeClock          = linktest.FakeClock
	testNode           = linktest.TestNode
	nodeSim            = linktest.NodeSim
	simV3              = linktest.SimV3
	simStream          = linktest.SimStream
	delayPC            = linktest.DelayPacketConn
	stubRelayTransport = linktest.StubRelayTransport
	halfClosePipe      = linktest.HalfClosePipe
	nopDuplex          = linktest.NopDuplex
	memCacheStore      = linktest.MemCacheStore
)

var (
	eventually               = linktest.Eventually
	newFakeClock             = linktest.NewFakeClock
	testHostKey              = linktest.TestHostKey
	authKeyLine              = linktest.AuthKeyLine
	selfSignedCert           = linktest.SelfSignedCert
	echoBackend              = linktest.EchoBackend
	startTestNode            = linktest.StartTestNode
	startSim                 = linktest.StartSim
	startSimV3               = linktest.StartSimV3
	newDelayPC               = linktest.NewDelayPacketConn
	hasALPN3                 = linktest.HasALPN3
	startFakeGeneveRelay     = linktest.StartFakeGeneveRelay
	startFakeExitGeneveRelay = linktest.StartFakeExitGeneveRelay
	newMemCacheStore         = linktest.NewMemCacheStore
)

// fakeRelayTransport is an in-process pure-Go RelayTransport for unit tests:
// it answers punch with punchResp JSON and (when relayBanner is true) serves
// an echo relay pipe prefixed with "SSH-2.0-fake\r\n".
type fakeRelayTransport struct {
	*linktest.StubRelayTransport
	relayDialed atomic.Int32
}

func newFakeRelayTransport(punchResp string, relayBanner bool) *fakeRelayTransport {
	f := &fakeRelayTransport{}
	f.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return linktest.JSONPunch(punchResp), nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			f.relayDialed.Add(1)
			if !relayBanner {
				return nil, errors.New("fake relay closed")
			}
			return linktest.EchoRelayPipe("SSH-2.0-fake\r\n"), nil
		},
	}
	return f
}

// bufWriter is a mutex-guarded buffer for synchronized test output and log
// capture, with optional waiter notifications.
type bufWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
}

func (w *bufWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	ch := w.notify
	w.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (w *bufWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *bufWriter) Contains(sub string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Contains(w.buf.String(), sub)
}

func (w *bufWriter) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Len()
}

// waitFor blocks until at least n bytes have arrived or d elapses.
func (w *bufWriter) waitFor(n int, d time.Duration) bool {
	w.mu.Lock()
	if w.buf.Len() >= n {
		w.mu.Unlock()
		return true
	}
	if w.notify == nil {
		w.notify = make(chan struct{}, 1)
	}
	ch := w.notify
	w.mu.Unlock()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		if w.len() >= n {
			return true
		}
		select {
		case <-ch:
		case <-timer.C:
			return w.len() >= n
		}
	}
}

// roamRunOpts configures startRoamRun for end-to-end Run() roam/migration tests.
type roamRunOpts struct {
	initialFP       string
	useFakeClock    bool
	subscribe       bool
	blackholeSocket func(sockNum int32) bool
	customize       func(cfg *Config, h *roamRunHarness)
}

// roamRunHarness wraps an end-to-end Run() resume session with tracked UDP
// sockets, controllable fingerprint / netmon / Probe channels, and echo helpers.
type roamRunHarness struct {
	key         ed25519.PrivateKey
	mgr         *resume.Manager
	node        *testNode
	clock       *fakeClock
	fp          atomic.Value
	nextBH      atomic.Bool
	learns      atomic.Int32
	sockNum     atomic.Int32
	netChanges  chan link.NetChange
	probeCh     chan struct{}
	subscribed  chan struct{}
	seeded      chan struct{}
	roamHandled chan struct{}
	migrateDone chan bool
	pw          *io.PipeWriter
	out         *bufWriter
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan error
	expectedOut int

	mu        sync.Mutex
	nodeConns []net.Conn
	sockets   []*trackingPacketConn
}

func startRoamRun(t *testing.T, opts roamRunOpts) *roamRunHarness {
	t.Helper()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, "")

	h := &roamRunHarness{
		key:         key,
		mgr:         mgr,
		netChanges:  make(chan link.NetChange),
		probeCh:     make(chan struct{}),
		subscribed:  make(chan struct{}),
		seeded:      make(chan struct{}),
		roamHandled: make(chan struct{}, 8),
		migrateDone: make(chan bool, 8),
		out:         &bufWriter{},
	}
	initFP := opts.initialFP
	if initFP == "" {
		initFP = "pre-roam"
	}
	h.fp.Store(initFP)
	if opts.useFakeClock {
		h.clock = newFakeClock(time.Unix(1_700_000_000, 0))
	}

	h.node = startTestNode(t, key, "", func(c net.Conn) {
		h.mu.Lock()
		h.nodeConns = append(h.nodeConns, c)
		h.mu.Unlock()
		_ = mgr.Serve(c)
	})

	newSocket := func() (net.PacketConn, error) {
		n := h.sockNum.Add(1)
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		bh := h.nextBH.Load()
		if opts.blackholeSocket != nil {
			bh = opts.blackholeSocket(n)
		}
		tc := newTrackingPacketConn(pc, bh)
		h.mu.Lock()
		h.sockets = append(h.sockets, tc)
		h.mu.Unlock()
		return tc, nil
	}

	pr, pw := io.Pipe()
	h.pw = pw
	var subOnce sync.Once
	baseLearn := resumePeerSeam(key, h.node.Port, true)

	cfg := Config{
		Relay:                "relay",
		Target:               "gpu.tunn",
		Port:                 "22",
		StunPrimary:          "off",
		Log:                  io.Discard,
		HeadStart:            3 * time.Second,
		ActiveMigrateTimeout: 2 * time.Second,
		Probe:                h.probeCh,
		newSocket:            newSocket,
		learnPeer: func(ctx context.Context) (peer, error) {
			h.learns.Add(1)
			return baseLearn(ctx)
		},
		startRelayFn:    func(context.Context, chan<- *winner) {},
		onActiveMigrate: func(ok bool) { h.migrateDone <- ok },
		onRoamHandled:   func() { h.roamHandled <- struct{}{} },
	}
	if opts.subscribe {
		var subDone atomic.Bool
		var seededOnce sync.Once
		cfg.Subscribe = func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() {
				subDone.Store(true)
				close(h.subscribed)
			})
			return h.netChanges, func() {}
		}
		cfg.snapshotFn = func() string {
			v := h.fp.Load().(string)
			if subDone.Load() {
				seededOnce.Do(func() { close(h.seeded) })
			}
			return v
		}
	}
	if h.clock != nil {
		cfg.now = h.clock.Now
		cfg.newTimer = h.clock.NewTimer
	}
	if opts.customize != nil {
		opts.customize(&cfg, h)
	}

	h.ctx, h.cancel = context.WithCancel(context.Background())
	t.Cleanup(h.cancel)
	h.done = make(chan error, 1)
	go func() { h.done <- runDialSplice(h.ctx, cfg, pr, h.out) }()
	return h
}

// runDialSplice dials cfg via Dial and splices stdin/stdout to the returned
// net.Conn until the remote side closes or ctx is canceled, mirroring the
// legacy Run(ctx, cfg) stdio behaviour for tests.
func runDialSplice(ctx context.Context, cfg Config, stdin io.Reader, stdout io.Writer) error {
	conn, err := Dial(ctx, cfg)
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	defer conn.Close()

	if stdin != nil {
		go func() {
			_, _ = io.Copy(conn, stdin)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	_, err = io.Copy(stdout, conn)
	_ = conn.Close()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (h *roamRunHarness) writeAndWait(t *testing.T, msg string, timeout time.Duration) {
	t.Helper()
	if _, err := h.pw.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	h.expectedOut += len(msg)
	if !h.out.waitFor(h.expectedOut, timeout) {
		t.Fatalf("timed out waiting for %q; got %q", msg, h.out.String())
	}
}

func (h *roamRunHarness) waitSubscribed(t *testing.T) {
	t.Helper()
	select {
	case <-h.subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	select {
	case <-h.seeded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to snapshot initial fingerprint")
	}
}

func (h *roamRunHarness) sockCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sockets)
}

func (h *roamRunHarness) socket(i int) *trackingPacketConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sockets[i]
}

func (h *roamRunHarness) allSockets() []*trackingPacketConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*trackingPacketConn(nil), h.sockets...)
}

func (h *roamRunHarness) nodeConnCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.nodeConns)
}

func (h *roamRunHarness) closeNodeConns() {
	h.mu.Lock()
	conns := append([]net.Conn(nil), h.nodeConns...)
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (h *roamRunHarness) stop() {
	h.cancel()
	<-h.done
}

// newDirectQUICRunner creates a runner with an established loopback direct QUIC
// connection installed as activeDirect on pathDirect.
func newDirectQUICRunner(t *testing.T, cfg Config, tok string, newSocket func() (net.PacketConn, error)) (*runner, *quic.Conn, context.Context) {
	t.Helper()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, tok, func(c net.Conn) {
		_ = mgr.Serve(c)
	})
	if newSocket == nil {
		newSocket = func() (net.PacketConn, error) {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		}
	}
	if cfg.Target == "" {
		cfg.Target = "x"
	}
	if cfg.ActiveMigrateTimeout == 0 {
		cfg.ActiveMigrateTimeout = 2 * time.Second
	}
	cfg.newSocket = newSocket

	r := newPeerRelayRunner(t, cfg, &stubRelayTransport{})
	r.udpTransport.newSocket = newSocket

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	t.Cleanup(r.shutdownUDP)

	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	defer dcancel()
	qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), tok, 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	t.Cleanup(func() { _ = qconn.CloseWithError(0, "done") })
	<-qconn.HandshakeComplete()

	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: &quicPipe{conn: qconn}, rtt: 10 * time.Millisecond})
	return r, qconn, ctx
}

// pipeDuplex adapts a net.Conn to link.Duplex with a no-op CloseWrite.
type pipeDuplex struct{ net.Conn }

func (pipeDuplex) CloseWrite() error { return nil }

// mustLoopback binds an ephemeral IPv4 loopback UDP socket.
func mustLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// newProbeRunner builds a runner with a driven QUIC transport over a delayed
// socket, the minimal state probeQUIC touches.
func newProbeRunner(t *testing.T, d time.Duration) *runner {
	t.Helper()
	pc := newDelayPC(mustLoopback(t), d)
	r := &runner{cfg: Config{Log: io.Discard}}
	r.installLocked(newTransportBundle(&quic.Transport{Conn: pc}, pc))
	t.Cleanup(r.shutdownUDP)
	return r
}

// newTestProber builds an initialized Prober bound to a loopback UDP socket.
func newTestProber(t *testing.T, cache link.CacheStore) *Prober {
	t.Helper()
	pc := mustLoopback(t)
	p := NewProber(ProberConfig{
		Cache:     cache,
		NewSocket: func() (net.PacketConn, error) { return pc, nil },
	})
	if err := p.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatalf("Prober.Init: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// trackingPacketConn wraps a net.PacketConn to record packet activity,
// optional blackholing (drops all outgoing packets and blocks reads until
// closed), and close notifications.
type trackingPacketConn struct {
	net.PacketConn
	blackhole atomic.Bool
	writes    atomic.Int64
	reads     atomic.Int64
	closed    chan struct{}
	closeOnce sync.Once
}

func newTrackingPacketConn(pc net.PacketConn, blackhole bool) *trackingPacketConn {
	tc := &trackingPacketConn{
		PacketConn: pc,
		closed:     make(chan struct{}),
	}
	tc.blackhole.Store(blackhole)
	return tc
}

func (c *trackingPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		if c.blackhole.Load() {
			continue
		}
		c.reads.Add(1)
		return n, addr, nil
	}
}

func (c *trackingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.blackhole.Load() {
		return len(p), nil
	}
	n, err := c.PacketConn.WriteTo(p, addr)
	if err == nil {
		c.writes.Add(1)
	}
	return n, err
}

func (c *trackingPacketConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.PacketConn.Close()
}

func (c *trackingPacketConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// exitSockPool allocates loopback trackingPacketConn instances and tracks them.
type exitSockPool struct {
	mu      sync.Mutex
	socks   []*trackingPacketConn
	bhAt    map[int]bool // socket index (0-based) to blackhole
	onBound func(idx int, pc *trackingPacketConn)
}

func (p *exitSockPool) newSocket() (net.PacketConn, error) {
	raw, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	idx := len(p.socks)
	bh := p.bhAt != nil && p.bhAt[idx]
	tc := newTrackingPacketConn(raw, bh)
	p.socks = append(p.socks, tc)
	cb := p.onBound
	p.mu.Unlock()
	if cb != nil {
		cb(idx, tc)
	}
	return tc, nil
}

func (p *exitSockPool) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.socks)
}

func (p *exitSockPool) get(i int) *trackingPacketConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.socks[i]
}

func (p *exitSockPool) assertAllClosed(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	socks := append([]*trackingPacketConn(nil), p.socks...)
	p.mu.Unlock()
	for i, s := range socks {
		if !s.isClosed() {
			t.Errorf("socket #%d (%s) was NOT closed", i, s.LocalAddr())
		}
	}
}

// blackholeDuplex wraps a duplex so once blackholed it silently drops writes
// and blocks reads until Close (no FIN/RST).
type blackholeDuplex struct {
	duplex
	bh     atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newBlackholeDuplex(d duplex) *blackholeDuplex {
	return &blackholeDuplex{duplex: d, closed: make(chan struct{})}
}

func (b *blackholeDuplex) blackhole() { b.bh.Store(true) }

func (b *blackholeDuplex) Read(p []byte) (int, error) {
	if b.bh.Load() {
		<-b.closed
		return 0, io.EOF
	}
	type res struct {
		n   int
		err error
	}
	ch := make(chan res, 1)
	go func() {
		n, err := b.duplex.Read(p)
		ch <- res{n, err}
	}()
	select {
	case r := <-ch:
		if b.bh.Load() {
			<-b.closed
			return 0, io.EOF
		}
		return r.n, r.err
	case <-b.closed:
		return 0, io.EOF
	}
}

func (b *blackholeDuplex) Write(p []byte) (int, error) {
	if b.bh.Load() {
		return len(p), nil
	}
	return b.duplex.Write(p)
}

func (b *blackholeDuplex) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.duplex.Close()
}

func (b *blackholeDuplex) LocalAddr() net.Addr           { return b.duplex.(net.Conn).LocalAddr() }
func (b *blackholeDuplex) RemoteAddr() net.Addr          { return b.duplex.(net.Conn).RemoteAddr() }
func (b *blackholeDuplex) SetDeadline(t time.Time) error { return b.duplex.(net.Conn).SetDeadline(t) }
func (b *blackholeDuplex) SetReadDeadline(t time.Time) error {
	return b.duplex.(net.Conn).SetReadDeadline(t)
}
func (b *blackholeDuplex) SetWriteDeadline(t time.Time) error {
	return b.duplex.(net.Conn).SetWriteDeadline(t)
}

// fakeExitCertAndTLS mints an Ed25519 self-signed cert and DirectALPNExit TLS
// config gated on wantToken (empty accepts any valid direct SNI).
func fakeExitCertAndTLS(t *testing.T, wantToken string) (ed25519.PublicKey, ed25519.PrivateKey, tls.Certificate, *tls.Config) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfSignedCert(priv)
	if err != nil {
		t.Fatal(err)
	}
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPNExit},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			tok, _, ok := link.ParseDirectSNI(hello.ServerName)
			if !ok || (wantToken != "" && tok != wantToken) {
				return nil, errors.New("bad token")
			}
			return exitTLS, nil
		},
	}
	return pub, priv, cert, tlsConf
}

// countingStun is a loopback STUN endpoint with configurable reply behavior.
type countingStun struct {
	addr *net.UDPAddr
	reqs atomic.Int64
}

type testStunOpts struct {
	port      int
	silent    bool
	lying     bool
	mapped    netip.AddrPort
	respondFn func(reqNum int64, from *net.UDPAddr) (netip.AddrPort, bool)
}

func startTestStun(t *testing.T, opts testStunOpts) *countingStun {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: opts.port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	la := pc.LocalAddr().(*net.UDPAddr)
	cs := &countingStun{addr: la}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			reqN := cs.reqs.Add(1)
			if opts.silent {
				continue
			}
			var mapped netip.AddrPort
			switch {
			case opts.respondFn != nil:
				var ok bool
				mapped, ok = opts.respondFn(reqN, from)
				if !ok {
					continue
				}
			case opts.mapped.IsValid():
				mapped = opts.mapped
			case opts.lying:
				mapped = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(la.Port))
			default:
				mapped, err = netip.ParseAddrPort(from.String())
				if err != nil {
					continue
				}
			}
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return cs
}

func startCountingStun(t *testing.T, port int) *countingStun {
	t.Helper()
	return startTestStun(t, testStunOpts{port: port})
}

func startSilentStun(t *testing.T, port int) *countingStun {
	t.Helper()
	return startTestStun(t, testStunOpts{port: port, silent: true})
}

func startLyingCountingStun(t *testing.T) *countingStun {
	t.Helper()
	return startTestStun(t, testStunOpts{lying: true})
}

func startMappedStun(t *testing.T, mapped netip.AddrPort) *net.UDPAddr {
	t.Helper()
	return startTestStun(t, testStunOpts{mapped: mapped}).addr
}

// countStunWrites wraps r's active STUN ChanConn write path so tests can assert
// synchronous outbound STUN write counts without racing a remote UDP server's
// asynchronous ReadFromUDP goroutine. Must be called before starting any STUN
// probe on r.
func countStunWrites(r *runner) *atomic.Int64 {
	var sent atomic.Int64
	b := r.currentBundle()
	orig := b.stunPC
	b.stunPC = stun.NewChanConn(func(p []byte, addr net.Addr) (int, error) {
		sent.Add(1)
		return orig.WriteTo(p, addr)
	}, orig.LocalAddr, b.stunCh, b.closed)
	return &sent
}

// newCacheRunner builds a runner with an explicit NAT CacheStore and a bound
// loopback UDP socket with readNonQUIC warmed up.
func newCacheRunner(t *testing.T, store link.CacheStore, primary, secondary string) *runner {
	t.Helper()
	pc := mustLoopback(t)
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{StunPrimary: primary, StunSecondary: secondary, Cache: store}}
	b := wireUDP(ctx, pc, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		cancel()
		r.shutdownUDP()
	})
	la := pc.LocalAddr().(*net.UDPAddr)
	warmCh, unwatch := r.watchPunchCleanup("warmup")
	func() {
		defer unwatch()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, _ = b.tr.WriteTo(link.EncodePunchProbe(link.PunchKindPing, "warmup"), la)
			select {
			case <-warmCh:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatal("readNonQUIC did not become ready")
	}()
	return r
}

// startRealListener starts a real listener.Listener with STUN & mDNS disabled.
func startRealListener(t *testing.T, key ed25519.PrivateKey, onStream func(context.Context, net.Conn)) (*listener.Listener, context.Context) {
	t.Helper()
	dl, err := listener.New(listener.Config{
		HostKey:     key,
		Stun:        listener.StunConfig{Primary: "off"},
		DisableMDNS: true,
		Log:         io.Discard,
		OnStream:    onStream,
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	dlCtx, dlCancel := context.WithCancel(context.Background())
	go dl.Start(dlCtx)
	t.Cleanup(func() {
		dlCancel()
		_ = dl.Close()
	})
	return dl, dlCtx
}

// newUpgradeTestConfig applies CI-safe probe/window defaults to cfg when unset
// and attaches a debug bufWriter (dumped via t.Cleanup on failure) so hybrid
// FakeClock + real loopback QUIC tests survive -race CPU contention and emit
// actionable diagnostics if they ever fail.
func newUpgradeTestConfig(t *testing.T, cfg Config) Config {
	t.Helper()
	if cfg.LANDialTimeout == 0 {
		cfg.LANDialTimeout = 3 * time.Second
	}
	if cfg.UpgradeWindow == 0 {
		cfg.UpgradeWindow = 3 * time.Second
	}
	if cfg.PeerRelayWindow == 0 {
		cfg.PeerRelayWindow = 2 * time.Second
	}
	if cfg.Log == nil {
		var logBuf bufWriter
		cfg.Log = &logBuf
		cfg.Debug = true
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("dial debug log:\n%s", logBuf.String())
			}
		})
	} else {
		cfg.Debug = true
	}
	return cfg
}

// awaitRouteWithFakeClock waits for a route on routes matching match (or any
// route when match is nil) while periodically advancing clock by step so
// transient real-socket QUIC probe failures or RTT-gate rejections that arm a
// FakeClock backoff timer retry instead of deadlocking until timeout.
func awaitRouteWithFakeClock(
	t *testing.T,
	routes <-chan link.Route,
	clock *fakeClock,
	step, timeout time.Duration,
	match func(link.Route) bool,
) link.Route {
	t.Helper()
	if step <= 0 {
		step = 20 * time.Millisecond
	}
	poll := step
	if poll > 50*time.Millisecond {
		poll = 50 * time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		select {
		case rt := <-routes:
			if match == nil || match(rt) {
				return rt
			}
		case <-tick.C:
			clock.Advance(step)
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for matching route", timeout)
			return link.Route{}
		}
	}
}
