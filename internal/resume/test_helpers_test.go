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

// --- test harness -----------------------------------------------------------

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

type harness struct {
	t       *testing.T
	m       *Manager
	connCh  chan *VirtualConn
	release chan struct{}

	dials     atomic.Int64
	wireBytes atomic.Int64

	mu         sync.Mutex
	offline    bool
	lastClient *cuttableConn
	lastServer *stallConn
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := &harness{
		t:       t,
		m:       NewManager(cfg),
		connCh:  make(chan *VirtualConn, 8),
		release: make(chan struct{}),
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

func (h *harness) setOffline(v bool) {
	h.mu.Lock()
	h.offline = v
	h.mu.Unlock()
}

// dial is the DialFunc a Client uses: it builds an in-memory transport pair,
// serves the server end, and returns the (cuttable) client end.
func (h *harness) dial() (net.Conn, error) {
	h.dials.Add(1)
	h.mu.Lock()
	off := h.offline
	h.mu.Unlock()
	if off {
		return nil, errors.New("harness: offline")
	}
	cc, sc := net.Pipe()
	client := &cuttableConn{Conn: cc, wireBytes: &h.wireBytes}
	server := &stallConn{Conn: sc, release: h.release, wireBytes: &h.wireBytes}
	h.mu.Lock()
	h.lastClient = client
	h.lastServer = server
	h.mu.Unlock()
	go h.m.Serve(server)
	return client, nil
}

// cut severs the current transport from the client side.
func (h *harness) cut() {
	h.mu.Lock()
	c := h.lastClient
	h.mu.Unlock()
	if c != nil {
		c.cut()
	}
}

// stall makes the current server transport go silently dead.
func (h *harness) stall() {
	h.mu.Lock()
	s := h.lastServer
	h.mu.Unlock()
	if s != nil {
		s.stall()
	}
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

// rawConn opens a transport straight to the Manager, bypassing any Client, for
// handshake-level tests.
func (h *harness) rawConn(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	cc, sc := net.Pipe()
	go h.m.Serve(sc)
	t.Cleanup(func() { cc.Close() })
	if err := cc.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return cc, bufio.NewReader(cc)
}

// --- helpers ----------------------------------------------------------------

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// without wall-clock sleeps.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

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

// connect wires a harness, a Client and a running Run loop, and waits for the
// first session to be accepted.
func connect(t *testing.T, scfg, ccfg Config) (*harness, *Client, *VirtualConn, context.CancelFunc) {
	t.Helper()
	h := newHarness(t, scfg)
	cl, err := NewClient(h.dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go cl.Run(ctx)
	t.Cleanup(cancel)
	select {
	case <-cl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := h.serverConn(t, 3*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}
	return h, cl, sc, cancel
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

// attemptReattach drives a bare 1-RTT REATTACH handshake and returns the final
// frame type the server answers with (frameOK or frameInvalid).
func attemptReattach(t *testing.T, m *Manager, sid SID, peerRecv uint64, tag []byte) byte {
	t.Helper()
	typ, _ := attemptReattachRaw(t, m, sid, 1, peerRecv, tag)
	return typ
}

// nextTransportEvent returns the next transport up/down event, or fails if none
// arrives.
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

type gatePongConn struct {
	net.Conn
	mu      sync.Mutex
	gated   bool
	seenCh  chan struct{}
	release chan struct{}
}

func (c *gatePongConn) Write(b []byte) (int, error) {
	if len(b) == 5 && b[0] == framePong {
		c.mu.Lock()
		first := !c.gated
		if first {
			c.gated = true
		}
		c.mu.Unlock()
		if first {
			close(c.seenCh)
			<-c.release
		}
	}
	return c.Conn.Write(b)
}

// --- delayed-pipe helper and latency/freeze regression tests ----------------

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
	a := &delayedPipeConn{name: "client", rx: bToA, tx: aToB}
	b := &delayedPipeConn{name: "server", rx: aToB, tx: bToA}
	return a, b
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

func (c *delayedPipeConn) LocalAddr() net.Addr  { return delayedPipeAddr(c.name) }
func (c *delayedPipeConn) RemoteAddr() net.Addr { return delayedPipeAddr("peer") }
func (c *delayedPipeConn) SetDeadline(t time.Time) error {
	c.rx.setReadDeadline(t)
	return nil
}
func (c *delayedPipeConn) SetReadDeadline(t time.Time) error {
	c.rx.setReadDeadline(t)
	return nil
}
func (c *delayedPipeConn) SetWriteDeadline(time.Time) error { return nil }

type synctestHarness struct {
	t           *testing.T
	m           *Manager
	cl          *Client
	sc          net.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	runDone     chan error
	serveWG     sync.WaitGroup
	release     chan struct{}
	releaseOnce sync.Once
	dials       atomic.Int64
	mu          sync.Mutex
	conns       []net.Conn
	lastClient  *cuttableConn
	lastServer  *stallConn
}

func newSynctestHarness(t *testing.T) *synctestHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return &synctestHarness{
		t:       t,
		m:       NewManager(ServerDefaults()),
		ctx:     ctx,
		cancel:  cancel,
		runDone: make(chan error, 1),
		release: make(chan struct{}),
	}
}

func (h *synctestHarness) dial() (net.Conn, error) {
	h.dials.Add(1)
	cc, sc := net.Pipe()
	client := &cuttableConn{Conn: cc}
	server := &stallConn{Conn: sc, release: h.release}
	h.mu.Lock()
	h.lastClient = client
	h.lastServer = server
	h.mu.Unlock()
	h.track(client)
	h.serve(server)
	return client, nil
}

func (h *synctestHarness) cut() {
	h.mu.Lock()
	c := h.lastClient
	h.mu.Unlock()
	if c != nil {
		c.cut()
	}
}

func (h *synctestHarness) stall() {
	h.mu.Lock()
	s := h.lastServer
	h.mu.Unlock()
	if s != nil {
		s.stall()
	}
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
	if _, err := h.sc.Write([]byte("ok")); err != nil {
		h.t.Fatalf("server write: %v", err)
	}
	if got := string(readN(h.t, h.cl.Conn(), 2)); got != "ok" {
		h.t.Fatalf("client read = %q, want %q", got, "ok")
	}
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

func oneShotDial(c net.Conn) DialFunc {
	var dialed atomic.Bool
	return func() (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("unexpected redial")
		}
		return c, nil
	}
}

type closeNotifyConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeNotifyConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
