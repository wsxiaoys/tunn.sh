package resume

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- transport wrappers -----------------------------------------------------

// cuttableConn wraps a client transport so a test can sever it (simulating a
// link drop) deterministically.
type cuttableConn struct {
	net.Conn
	once      sync.Once
	wireBytes *atomic.Int64
}

func (c *cuttableConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 && c.wireBytes != nil {
		c.wireBytes.Add(int64(n))
	}
	return n, err
}

func (c *cuttableConn) cut() { c.once.Do(func() { c.Conn.Close() }) }

// stallConn wraps a server transport so a test can make it go silently dead:
// while stalled, reads block and writes are dropped, but the sockets stay open
// (no EOF/RST), which is what exercises the heartbeat.
type stallConn struct {
	net.Conn
	mu        sync.Mutex
	stalled   bool
	release   chan struct{}
	wireBytes *atomic.Int64
}

func (c *stallConn) stall() {
	c.mu.Lock()
	c.stalled = true
	c.mu.Unlock()
}

func (c *stallConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	s := c.stalled
	rel := c.release
	c.mu.Unlock()
	if s {
		<-rel
		return 0, io.EOF
	}
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	s = c.stalled
	c.mu.Unlock()
	if s {
		<-rel
		return 0, io.EOF
	}
	return n, err
}

func (c *stallConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	s := c.stalled
	c.mu.Unlock()
	if s {
		return len(p), nil
	}
	n, err := c.Conn.Write(p)
	if n > 0 && c.wireBytes != nil {
		c.wireBytes.Add(int64(n))
	}
	return n, err
}

// hookConn intercepts Read, Write, and/or Close on an underlying net.Conn.
// When onRead or onWrite returns handled=true, the underlying call is skipped
// and the returned (n, err) is used directly.
type hookConn struct {
	net.Conn
	onRead    func([]byte) (int, error, bool)
	afterRead func(int, error)
	onWrite   func([]byte) (int, error, bool)
	onClose   func()
}

func (c *hookConn) Read(p []byte) (int, error) {
	if c.onRead != nil {
		if n, err, handled := c.onRead(p); handled {
			return n, err
		}
	}
	n, err := c.Conn.Read(p)
	if c.afterRead != nil {
		c.afterRead(n, err)
	}
	return n, err
}

func (c *hookConn) Write(p []byte) (int, error) {
	if c.onWrite != nil {
		if n, err, handled := c.onWrite(p); handled {
			return n, err
		}
	}
	return c.Conn.Write(p)
}

func (c *hookConn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.Conn.Close()
}

func closeNotify(c net.Conn, closed chan struct{}) net.Conn {
	var once sync.Once
	return &hookConn{
		Conn:    c,
		onClose: func() { once.Do(func() { close(closed) }) },
	}
}

func delayOK(c net.Conn, delay time.Duration, onOK func()) net.Conn {
	return &hookConn{
		Conn: c,
		onWrite: func(b []byte) (int, error, bool) {
			if len(b) >= 5 && b[0] == frameOK {
				if onOK != nil {
					onOK()
				}
				time.Sleep(delay)
			}
			return 0, nil, false
		},
	}
}

// noDeadlineConn wraps a net.Conn and makes Set*Deadline no-ops, modeling
// transports like Windows os.Pipe where Close is the only way to abort I/O.
type noDeadlineConn struct {
	net.Conn
}

func (c *noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (c *noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (c *noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }

// gatePongConn gates the next outgoing framePong write until releaseNow is
// called, and can be re-armed for subsequent probes on the same transport.
type gatePongConn struct {
	net.Conn
	mu      sync.Mutex
	armed   bool
	seenCh  chan struct{}
	release chan struct{}
}

func newGatePongConn(c net.Conn) *gatePongConn {
	return &gatePongConn{
		Conn:    c,
		armed:   true,
		seenCh:  make(chan struct{}, 4),
		release: make(chan struct{}),
	}
}

func (c *gatePongConn) releaseNow() {
	c.mu.Lock()
	if c.release != nil {
		close(c.release)
		c.release = nil
	}
	c.armed = false
	c.mu.Unlock()
}

func (c *gatePongConn) rearm() {
	c.mu.Lock()
	c.release = make(chan struct{})
	c.armed = true
	c.mu.Unlock()
}

func (c *gatePongConn) Write(b []byte) (int, error) {
	if len(b) == 5 && b[0] == framePong {
		c.mu.Lock()
		var rel chan struct{}
		if c.armed {
			c.armed = false
			rel = c.release
		}
		c.mu.Unlock()
		if rel != nil {
			select {
			case c.seenCh <- struct{}{}:
			default:
			}
			<-rel
		}
	}
	return c.Conn.Write(b)
}

// --- test harnesses ---------------------------------------------------------

type transportCtrl struct {
	release   chan struct{}
	dials     atomic.Int64
	wireBytes atomic.Int64

	mu         sync.Mutex
	offline    bool
	lastClient *cuttableConn
	lastServer *stallConn
}

func (tc *transportCtrl) setOffline(v bool) {
	tc.mu.Lock()
	tc.offline = v
	tc.mu.Unlock()
}

func (tc *transportCtrl) cut() {
	tc.mu.Lock()
	c := tc.lastClient
	tc.mu.Unlock()
	if c != nil {
		c.cut()
	}
}

func (tc *transportCtrl) stall() {
	tc.mu.Lock()
	s := tc.lastServer
	tc.mu.Unlock()
	if s != nil {
		s.stall()
	}
}

func (tc *transportCtrl) dialPair(countWire bool) (*cuttableConn, *stallConn, error) {
	tc.dials.Add(1)
	tc.mu.Lock()
	off := tc.offline
	tc.mu.Unlock()
	if off {
		return nil, nil, errors.New("harness: offline")
	}
	cc, sc := net.Pipe()
	var wb *atomic.Int64
	if countWire {
		wb = &tc.wireBytes
	}
	client := &cuttableConn{Conn: cc, wireBytes: wb}
	server := &stallConn{Conn: sc, release: tc.release, wireBytes: wb}
	tc.mu.Lock()
	tc.lastClient = client
	tc.lastServer = server
	tc.mu.Unlock()
	return client, server, nil
}

type harness struct {
	transportCtrl
	t      *testing.T
	m      *Manager
	connCh chan *VirtualConn
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := &harness{
		transportCtrl: transportCtrl{release: make(chan struct{})},
		t:             t,
		m:             NewManager(cfg),
		connCh:        make(chan *VirtualConn, 8),
	}
	go func() {
		for {
			c, err := h.m.Accept()
			if err != nil {
				return
			}
			h.connCh <- c
		}
	}()
	t.Cleanup(func() {
		h.m.Close()
		close(h.release)
	})
	return h
}

func (h *harness) dial() (net.Conn, error) {
	client, server, err := h.dialPair(true)
	if err != nil {
		return nil, err
	}
	go h.m.Serve(server)
	return client, nil
}

func (h *harness) serverConn(t *testing.T, d time.Duration) *VirtualConn {
	t.Helper()
	select {
	case c := <-h.connCh:
		return c
	case <-time.After(d):
		t.Fatal("server never accepted a session")
		return nil
	}
}

type synctestHarness struct {
	transportCtrl
	t           *testing.T
	m           *Manager
	cl          *Client
	sc          net.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	runDone     chan error
	serveWG     sync.WaitGroup
	releaseOnce sync.Once
	conns       []net.Conn
}

func newSynctestHarness(t *testing.T) *synctestHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return &synctestHarness{
		transportCtrl: transportCtrl{release: make(chan struct{})},
		t:             t,
		m:             NewManager(ServerDefaults()),
		ctx:           ctx,
		cancel:        cancel,
		runDone:       make(chan error, 1),
	}
}

func (h *synctestHarness) dial() (net.Conn, error) {
	client, server, err := h.dialPair(false)
	if err != nil {
		return nil, err
	}
	h.track(client)
	h.serve(server)
	return client, nil
}

func (h *synctestHarness) track(conns ...net.Conn) {
	h.mu.Lock()
	h.conns = append(h.conns, conns...)
	h.mu.Unlock()
}

func (h *synctestHarness) serve(s net.Conn) {
	h.track(s)
	h.serveWG.Add(1)
	go func() {
		defer h.serveWG.Done()
		_ = h.m.Serve(s)
	}()
}

func (h *synctestHarness) newClient(dial DialFunc, cfg Config) *Client {
	h.t.Helper()
	cl, err := NewClient(dial, cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.cl = cl
	return cl
}

func (h *synctestHarness) run() {
	go func() { h.runDone <- h.cl.Run(h.ctx) }()
}

func (h *synctestHarness) waitReady() {
	h.t.Helper()
	select {
	case <-h.cl.Ready():
	case <-time.After(2 * time.Second):
		h.t.Fatal("client never became ready")
	}
}

func (h *synctestHarness) accept() net.Conn {
	h.t.Helper()
	sc, err := h.m.Accept()
	if err != nil {
		h.t.Fatalf("m.Accept: %v", err)
	}
	h.sc = sc
	return sc
}

func (h *synctestHarness) start(dial DialFunc, cfg Config) {
	h.t.Helper()
	h.newClient(dial, cfg)
	h.run()
	h.waitReady()
	h.accept()
}

func (h *synctestHarness) confirmOpen() {
	h.t.Helper()
	assertDeliver(h.t, h.sc, h.cl.Conn(), "ok")
}

func (h *synctestHarness) pipe() (net.Conn, net.Conn) {
	c, s := net.Pipe()
	h.track(c)
	h.serve(s)
	return c, s
}

func (h *synctestHarness) pipeGatedPong() (net.Conn, net.Conn, *gatePongConn) {
	c, s := net.Pipe()
	h.track(c, s)
	gp := newGatePongConn(s)
	h.serve(gp)
	return c, s, gp
}

func (h *synctestHarness) startOneShot(cfg Config) (net.Conn, net.Conn) {
	h.t.Helper()
	c, s := h.pipe()
	h.start(oneShotDial(c), cfg)
	h.confirmOpen()
	return c, s
}

func (h *synctestHarness) close() {
	if h.sc != nil {
		_ = h.sc.Close()
	}
	h.cancel()
	if h.cl != nil {
		_ = h.cl.Close()
		<-h.runDone
	}
	h.mu.Lock()
	conns := h.conns
	h.conns = nil
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	h.releaseOnce.Do(func() { close(h.release) })
	h.serveWG.Wait()
	_ = h.m.Close()
}

type fakeSwapPeer struct {
	stallOnPing     bool
	stallOnReattach bool
	onPing          func()
	onReattach      func()
}

// serveFakeSwapPeer handles the raw swap wire protocol (magic -> PING -> PONG
// -> REATTACH) on s, stalling or invoking hooks as configured. Registered with
// h.serveWG so h.close() waits for clean shutdown inside synctest.
func (h *synctestHarness) serveFakeSwapPeer(s net.Conn, cfg fakeSwapPeer) <-chan struct{} {
	h.track(s)
	done := make(chan struct{})
	h.serveWG.Add(1)
	go func() {
		defer h.serveWG.Done()
		defer close(done)
		defer s.Close()
		br := bufio.NewReader(s)
		if err := readMagic(br); err != nil {
			return
		}
		typ, _, err := readFrame(br)
		if err != nil {
			return
		}
		if cfg.onPing != nil {
			cfg.onPing()
		}
		if cfg.stallOnPing {
			<-h.ctx.Done()
			return
		}
		if typ != framePing {
			return
		}
		if err := writeFrame(s, framePong, nil); err != nil {
			return
		}
		if _, _, err := readFrame(br); err != nil {
			return
		}
		if cfg.onReattach != nil {
			cfg.onReattach()
		}
		if cfg.stallOnReattach {
			<-h.ctx.Done()
		}
	}()
	return done
}

// --- composable test helpers ------------------------------------------------

func quietClientConfig() Config {
	cfg := ClientDefaults()
	cfg.PingInterval = time.Hour
	cfg.DeadTimeout = time.Hour
	return cfg
}

func oneShotDial(c net.Conn) DialFunc {
	var dialed atomic.Bool
	return func() (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("unexpected redial")
		}
		return c, nil
	}
}

func respondInvalid(s net.Conn, code byte) {
	go func() {
		defer s.Close()
		if err := readMagic(s); err != nil {
			return
		}
		if _, _, err := readFrame(s); err != nil {
			return
		}
		_ = writeFrame(s, frameInvalid, []byte{code})
	}()
}

func serveEchoAccept(m *Manager) {
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			go func(c *VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()
}

// startClient creates a Client, starts Run, registers clean teardown, and waits
// for Ready (and optionally initial OPEN confirmation). The returned done
// channel closes when Run returns and may be awaited by multiple callers.
func startClient(t *testing.T, dial DialFunc, ccfg Config, waitConfirm bool) (*Client, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr atomic.Pointer[error]
	go func() {
		err := cl.Run(ctx)
		runErr.Store(&err)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		_ = cl.Close()
		<-done
	})
	select {
	case <-cl.Ready():
	case <-done:
		var rerr error
		if p := runErr.Load(); p != nil {
			rerr = *p
		}
		t.Fatalf("cl.Run exited before Ready: %v", rerr)
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	if waitConfirm {
		if !waitFor(3*time.Second, func() bool {
			_, openPending, _ := cl.s.connectedAndGen()
			return !openPending
		}) {
			t.Fatal("client never confirmed initial OPEN")
		}
	}
	return cl, cancel, done
}

// connectWithDial wires a harness, Client (using dialFn if non-nil, else
// h.dial), and running Run loop, waiting for server Accept and OPEN confirm.
func connectWithDial(t *testing.T, scfg, ccfg Config, dialFn func(*harness) DialFunc) (*harness, *Client, *VirtualConn, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	h := newHarness(t, scfg)
	dial := h.dial
	if dialFn != nil {
		dial = dialFn(h)
	}
	cl, cancel, done := startClient(t, dial, ccfg, false)
	sc := h.serverConn(t, 5*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}
	return h, cl, sc, cancel, done
}

func connect(t *testing.T, scfg, ccfg Config) (*harness, *Client, *VirtualConn, context.CancelFunc) {
	t.Helper()
	h, cl, sc, cancel, _ := connectWithDial(t, scfg, ccfg, nil)
	return h, cl, sc, cancel
}

type trackedSession struct {
	cl          *Client
	sc          *VirtualConn
	cut         func()
	allowRedial func(bool)
	cancel      context.CancelFunc
	done        <-chan struct{}
	dials       *atomic.Int64
}

// openTrackedSession opens a fresh Client against h.m on its own controllable
// transport without interfering with h's single-client fields.
func openTrackedSession(t *testing.T, h *harness, ccfg Config) *trackedSession {
	t.Helper()
	var (
		mu      sync.Mutex
		offline bool
		last    *cuttableConn
		dials   atomic.Int64
	)
	dial := func() (net.Conn, error) {
		dials.Add(1)
		mu.Lock()
		off := offline
		mu.Unlock()
		if off {
			return nil, errors.New("test: offline")
		}
		cc, scPipe := net.Pipe()
		c := &cuttableConn{Conn: cc}
		mu.Lock()
		last = c
		mu.Unlock()
		go func() { _ = h.m.Serve(scPipe) }()
		return c, nil
	}
	cl, cancel, done := startClient(t, dial, ccfg, false)
	sc := h.serverConn(t, 5*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}
	return &trackedSession{
		cl: cl,
		sc: sc,
		cut: func() {
			mu.Lock()
			offline = true
			c := last
			mu.Unlock()
			if c != nil {
				c.cut()
			}
		},
		allowRedial: func(v bool) {
			mu.Lock()
			offline = !v
			mu.Unlock()
		},
		cancel: cancel,
		done:   done,
		dials:  &dials,
	}
}

func waitServerDetached(t *testing.T, m *Manager, id SID) {
	t.Helper()
	if !waitFor(3*time.Second, func() bool {
		m.mu.Lock()
		s := m.sessions[id]
		m.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		detached := !s.closed && !s.connected && !s.detachedAt.IsZero()
		s.mu.Unlock()
		return detached
	}) {
		t.Fatalf("session %x never became detached", id)
	}
}

type sessionSnap struct {
	gen      uint64
	send     uint64
	sent     uint64
	acked    uint64
	recv     uint64
	recvSeq  uint64
	outStart uint64
	outSize  int
	incLen   int
	openPend bool
	frozen   bool
}

func snapSession(s *session) sessionSnap {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sessionSnap{
		gen:      s.gen,
		send:     s.sendOffset,
		sent:     s.sentOffset,
		acked:    s.peerAckedOffset,
		recv:     s.recvOffset,
		recvSeq:  s.recvSeq,
		outStart: s.out.start,
		outSize:  s.out.size(),
		incLen:   s.inc.len(),
		openPend: s.openPending,
		frozen:   s.frozen,
	}
}

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// without wall-clock sleeps.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{now: start} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func pattern(seed, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((seed+i)*131 + 7)
	}
	return b
}

func readNErr(r net.Conn, n int) ([]byte, error) {
	_ = r.SetReadDeadline(time.Now().Add(20 * time.Second))
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func readN(t *testing.T, r net.Conn, n int) []byte {
	t.Helper()
	b, err := readNErr(r, n)
	if err != nil {
		t.Fatalf("readN(%d): %v", n, err)
	}
	return b
}

func assertDeliver(t *testing.T, w, r net.Conn, msg string) {
	t.Helper()
	assertDeliverBytes(t, w, r, []byte(msg))
}

func assertDeliverBytes(t *testing.T, w, r net.Conn, want []byte) {
	t.Helper()
	if _, err := w.Write(want); err != nil {
		t.Fatalf("write(%d bytes): %v", len(want), err)
	}
	if got := readN(t, r, len(want)); !bytes.Equal(got, want) {
		if len(want) <= 64 {
			t.Fatalf("read = %q, want %q", got, want)
		}
		t.Fatalf("read %d bytes: payload mismatch", len(got))
	}
}

func assertReadErr(t *testing.T, c net.Conn, timeout time.Duration, want error) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	var buf [16]byte
	if _, err := c.Read(buf[:]); !errors.Is(err, want) {
		t.Fatalf("read = %v, want %v", err, want)
	}
}

func assertBidiTransfer(t *testing.T, a, b net.Conn, aToB, bToA []byte, timeout time.Duration, mid func()) {
	t.Helper()
	type res struct {
		data []byte
		err  error
	}
	gotB := make(chan res, 1)
	gotA := make(chan res, 1)
	go func() { x, err := readNErr(b, len(aToB)); gotB <- res{x, err} }()
	go func() { x, err := readNErr(a, len(bToA)); gotA <- res{x, err} }()

	var wg sync.WaitGroup
	var aErr, bErr error
	wg.Add(2)
	go func() { defer wg.Done(); _, aErr = a.Write(aToB) }()
	go func() { defer wg.Done(); _, bErr = b.Write(bToA) }()
	if mid != nil {
		mid()
	}
	wg.Wait()
	if aErr != nil {
		t.Fatalf("bidi write a->b: %v", aErr)
	}
	if bErr != nil {
		t.Fatalf("bidi write b->a: %v", bErr)
	}

	select {
	case r := <-gotB:
		if r.err != nil || !bytes.Equal(r.data, aToB) {
			t.Fatalf("bidi a->b mismatch (err=%v)", r.err)
		}
	case <-time.After(timeout):
		t.Fatal("timed out reading bidi a->b")
	}
	select {
	case r := <-gotA:
		if r.err != nil || !bytes.Equal(r.data, bToA) {
			t.Fatalf("bidi b->a mismatch (err=%v)", r.err)
		}
	case <-time.After(timeout):
		t.Fatal("timed out reading bidi b->a")
	}
}

func waitSig(t *testing.T, ch <-chan struct{}, d time.Duration, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatal(msg)
	}
}

func waitFor(d time.Duration, cond func() bool) bool {
	if cond() {
		return true
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return true
			}
		case <-timer.C:
			return cond()
		}
	}
}

// attemptReattachRaw drives a bare 1-RTT REATTACH handshake with the given
// epoch and MAC tag, returning the server's response frame type and payload.
func attemptReattachRaw(t *testing.T, m *Manager, sid SID, epoch, peerRecv uint64, tag []byte) (byte, []byte) {
	t.Helper()
	cc, sc := net.Pipe()
	defer cc.Close()
	go m.Serve(sc)
	_ = cc.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(cc)
	if tag == nil {
		tag = make([]byte, HMACLen)
	}
	pl := make([]byte, reattachPayloadLen)
	copy(pl[:SidLen], sid[:])
	binary.BigEndian.PutUint64(pl[SidLen:SidLen+8], epoch)
	binary.BigEndian.PutUint64(pl[SidLen+8:SidLen+16], peerRecv)
	copy(pl[SidLen+16:], tag)
	if err := writeMagicAndFrame(cc, frameReattach, pl); err != nil {
		t.Fatal(err)
	}
	typ, resp, err := readFrame(br)
	if err != nil {
		t.Fatalf("reading ok/invalid: %v", err)
	}
	return typ, resp
}

func attemptReattach(t *testing.T, m *Manager, sid SID, peerRecv uint64, tag []byte) byte {
	t.Helper()
	typ, _ := attemptReattachRaw(t, m, sid, 1, peerRecv, tag)
	return typ
}

func nextTransportEvent(t *testing.T, events <-chan bool) bool {
	t.Helper()
	select {
	case got := <-events:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no transport event arrived")
		return false
	}
}

// --- delayed-pipe helper (synctest-compatible) ------------------------------

type delayedChunk struct {
	at   time.Time
	data []byte
}

type delayedHalf struct {
	mu           sync.Mutex
	delay        time.Duration
	inFlight     []delayedChunk
	ready        []byte
	closed       bool
	readDeadline time.Time
	wake         chan struct{}
}

func (h *delayedHalf) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *delayedHalf) enqueue(p []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return net.ErrClosed
	}
	if len(p) == 0 {
		return nil
	}
	h.inFlight = append(h.inFlight, delayedChunk{
		at:   time.Now().Add(h.delay),
		data: bytes.Clone(p),
	})
	h.signal()
	return nil
}

func (h *delayedHalf) closeHalf() {
	h.mu.Lock()
	h.closed = true
	h.signal()
	h.mu.Unlock()
}

func (h *delayedHalf) setReadDeadline(t time.Time) {
	h.mu.Lock()
	h.readDeadline = t
	h.signal()
	h.mu.Unlock()
}

func (h *delayedHalf) read(p []byte) (int, error) {
	for {
		h.mu.Lock()
		now := time.Now()
		for len(h.inFlight) > 0 && !h.inFlight[0].at.After(now) {
			h.ready = append(h.ready, h.inFlight[0].data...)
			h.inFlight = h.inFlight[1:]
		}
		if len(h.ready) > 0 {
			n := copy(p, h.ready)
			h.ready = h.ready[n:]
			if len(h.ready) == 0 {
				h.ready = nil
			}
			h.mu.Unlock()
			return n, nil
		}
		if h.closed {
			h.mu.Unlock()
			return 0, io.EOF
		}
		if !h.readDeadline.IsZero() && !now.Before(h.readDeadline) {
			h.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		var waitUntil time.Time
		if len(h.inFlight) > 0 {
			waitUntil = h.inFlight[0].at
		}
		if !h.readDeadline.IsZero() && (waitUntil.IsZero() || h.readDeadline.Before(waitUntil)) {
			waitUntil = h.readDeadline
		}
		h.mu.Unlock()

		if waitUntil.IsZero() {
			<-h.wake
			continue
		}
		d := waitUntil.Sub(now)
		if d <= 0 {
			continue
		}
		timer := time.NewTimer(d)
		select {
		case <-timer.C:
		case <-h.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

type delayedPipeAddr string

func (a delayedPipeAddr) Network() string { return "pipe" }
func (a delayedPipeAddr) String() string  { return string(a) }

// delayedPipeConn is a deterministic, zero-goroutine in-memory net.Conn whose
// writes propagate to the peer after oneWay virtual time (compatible with
// testing/synctest). It also counts Write calls issued before the first Read
// returns.
type delayedPipeConn struct {
	name string
	rx   *delayedHalf
	tx   *delayedHalf

	closed           atomic.Bool
	readSeen         atomic.Bool
	writesBeforeRead atomic.Int32
}

func newDelayedPipe(oneWay time.Duration) (*delayedPipeConn, *delayedPipeConn) {
	aToB := &delayedHalf{delay: oneWay, wake: make(chan struct{}, 1)}
	bToA := &delayedHalf{delay: oneWay, wake: make(chan struct{}, 1)}
	return &delayedPipeConn{name: "client", rx: bToA, tx: aToB},
		&delayedPipeConn{name: "server", rx: aToB, tx: bToA}
}

func (c *delayedPipeConn) Read(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.rx.read(p)
	if n > 0 {
		c.readSeen.Store(true)
	}
	return n, err
}

func (c *delayedPipeConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if !c.readSeen.Load() {
		c.writesBeforeRead.Add(1)
	}
	if err := c.tx.enqueue(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *delayedPipeConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.rx.closeHalf()
	c.tx.closeHalf()
	return nil
}

func (c *delayedPipeConn) LocalAddr() net.Addr               { return delayedPipeAddr(c.name) }
func (c *delayedPipeConn) RemoteAddr() net.Addr              { return delayedPipeAddr("peer") }
func (c *delayedPipeConn) SetDeadline(t time.Time) error     { c.rx.setReadDeadline(t); return nil }
func (c *delayedPipeConn) SetReadDeadline(t time.Time) error { c.rx.setReadDeadline(t); return nil }
func (c *delayedPipeConn) SetWriteDeadline(time.Time) error  { return nil }
