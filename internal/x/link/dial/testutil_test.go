package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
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
)

// eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// fakeTimer is a single timer or AfterFunc callback registered on fakeClock.
type fakeTimer struct {
	deadline time.Time
	dur      time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
}

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// (e.g. RelayPool idle-reaper, upgradeLoop, migrate, and channelPipe tests)
// without wall-clock sleeps.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
	armed   chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:   start,
		armed: make(chan struct{}, 1),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) notifyArmed() {
	select {
	case c.armed <- struct{}{}:
	default:
	}
}

func (c *fakeClock) removeLocked(target *fakeTimer) {
	for i, ft := range c.waiters {
		if ft == target {
			c.waiters[i] = c.waiters[len(c.waiters)-1]
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			return
		}
	}
}

func (c *fakeClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	if d <= 0 {
		ch <- c.now
		c.mu.Unlock()
		return ch, func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		ch:       ch,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return ch, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		fn:       f,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*fakeTimer
	kept := c.waiters[:0]
	for _, ft := range c.waiters {
		if ft.stopped {
			continue
		}
		if !ft.deadline.After(now) {
			ft.stopped = true
			due = append(due, ft)
		} else {
			kept = append(kept, ft)
		}
	}
	c.waiters = kept
	c.mu.Unlock()

	for _, ft := range due {
		if ft.ch != nil {
			ft.ch <- now
		}
		if ft.fn != nil {
			ft.fn()
		}
	}
}

// fakeClockWaitTimeout bounds how long fakeClock.WaitForDuration and
// WaitForDurationRange wait in wall time for a fake timer to be armed.
// It must stay comfortably above real-time work that tests transitively wait on,
// notably upgrade probe I/O bounded by UpgradeWindow (default 1.5s; tests set
// up to 2s), so the boundary is upgradeWindow() < fakeClockWaitTimeout.
const fakeClockWaitTimeout = 10 * time.Second

// WaitForDuration blocks until an active timer with duration d is registered on
// the clock, failing t if the bounded timeout elapses.
func (c *fakeClock) WaitForDuration(t *testing.T, d time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur == d {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(fakeClockWaitTimeout)
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for fakeClock timer of %s", d)
		}
	}
}

// WaitForDurationRange blocks until an active timer with duration in
// [minD, maxD] is registered on the clock, failing t if the bounded timeout
// elapses.
func (c *fakeClock) WaitForDurationRange(t *testing.T, minD, maxD time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur >= minD && ft.dur <= maxD {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(fakeClockWaitTimeout)
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for fakeClock timer in [%s, %s]", minD, maxD)
		}
	}
}

// deadPort returns a loopback port nothing is listening on.
func deadPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// dialAndSplice returns a HandleSSH callback that forwards each incoming
// WebSocket net.Conn to a test TCP listener at addr.
func dialAndSplice(addr string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		back, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		defer back.Close()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(back, c)
			_ = back.Close()
			_ = c.Close()
			close(done)
		}()
		_, _ = io.Copy(c, back)
		_ = back.Close()
		_ = c.Close()
		<-done
	}
}

// fakeRelayTransport is an in-process pure-Go RelayTransport for unit tests:
// it answers punch with punchResp JSON and (when relayBanner is true) serves
// an echo relay pipe prefixed with "SSH-2.0-fake\r\n".
type fakeRelayTransport struct {
	punchResp   string
	relayBanner bool
	relayDialed atomic.Int32
}

func (f *fakeRelayTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return &fakeRelayPunch{respJSON: f.punchResp}, nil
}

func (f *fakeRelayTransport) DialRelay(context.Context) (duplex, error) {
	f.relayDialed.Add(1)
	if !f.relayBanner {
		return nil, errors.New("fake relay closed")
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		defer outW.Close()
		_, _ = io.WriteString(outW, "SSH-2.0-fake\r\n")
		_, _ = io.Copy(outW, inR)
	}()
	return &halfClosePipe{r: outR, w: inW}, nil
}

func (f *fakeRelayTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{Error: "no peer relay"}, nil
}

type fakeRelayPunch struct {
	respJSON string
}

func (p *fakeRelayPunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	var out link.PunchResp
	if err := json.Unmarshal([]byte(p.respJSON), &out); err != nil {
		return out, err
	}
	if !out.OK {
		return link.PunchResp{}, errors.New(out.Error)
	}
	return out, nil
}

func (p *fakeRelayPunch) Close() error { return nil }

type halfClosePipe struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *halfClosePipe) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *halfClosePipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *halfClosePipe) CloseWrite() error           { return p.w.Close() }
func (p *halfClosePipe) Close() error {
	_ = p.w.Close()
	return p.r.Close()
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

// stubRelayTransport is a configurable RelayTransport (and stalePoolRetirer)
// for tests that only need to override one or two methods.
type stubRelayTransport struct {
	startPunch      func(context.Context) (link.RelayPunch, error)
	dialRelay       func(context.Context) (duplex, error)
	relay           func(context.Context, link.RelayReq) (link.RelayResp, error)
	retireStalePool func(time.Time)
	retires         atomic.Int32
}

func (s *stubRelayTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	if s.startPunch != nil {
		return s.startPunch(ctx)
	}
	return prPunch{}, nil
}

func (s *stubRelayTransport) DialRelay(ctx context.Context) (duplex, error) {
	if s.dialRelay != nil {
		return s.dialRelay(ctx)
	}
	return nopDuplex{}, nil
}

func (s *stubRelayTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	if s.relay != nil {
		return s.relay(ctx, req)
	}
	return link.RelayResp{Error: "no peer relay"}, nil
}

func (s *stubRelayTransport) RetireStalePool(before time.Time) {
	s.retires.Add(1)
	if s.retireStalePool != nil {
		s.retireStalePool(before)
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
	baseLearn := resumePeerSeam(key, h.node.port, true)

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
	qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), tok, 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	t.Cleanup(func() { _ = qconn.CloseWithError(0, "done") })
	<-qconn.HandshakeComplete()

	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: &quicPipe{conn: qconn}, rtt: 10 * time.Millisecond})
	return r, qconn, ctx
}
