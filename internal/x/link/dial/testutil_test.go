package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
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
		cfg.Subscribe = func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(h.subscribed) })
			return h.netChanges, func() {}
		}
		cfg.snapshotFn = func() string { return h.fp.Load().(string) }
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
