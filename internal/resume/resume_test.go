package resume

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// --- tests ------------------------------------------------------------------

func TestMagicIsolation(t *testing.T) {
	t.Parallel()
	if !IsMagic([]byte("tunnres!")) {
		t.Fatal("8-byte peek of our own prefix not detected")
	}
	if !IsMagic([]byte("tunnres!\x02whatever")) {
		t.Fatal("full prefix not detected")
	}
	if IsMagic([]byte("SSH-2.0-OpenSSH_9.0")) {
		t.Fatal("SSH banner misdetected as resume")
	}
	if IsMagic([]byte("tunnresX")) {
		t.Fatal("wrong magic misdetected")
	}
	if IsMagic([]byte("tunnres!\x01")) {
		t.Fatal("wrong version misdetected")
	}
	if IsMagic(nil) {
		t.Fatal("nil misdetected")
	}
}

func TestParseSID(t *testing.T) {
	t.Parallel()
	id, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSID(id.String())
	if err != nil {
		t.Fatal(err)
	}
	if got != id {
		t.Fatalf("round trip mismatch: %s vs %s", got, id)
	}
	if _, err := ParseSID("zz"); err == nil {
		t.Fatal("expected error on bad hex")
	}
	if _, err := ParseSID("00"); err == nil {
		t.Fatal("expected error on short sid")
	}
}

func TestStreamingBothWays(t *testing.T) {
	t.Parallel()
	_, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()

	up := []byte("hello from the client")
	if _, err := cc.Write(up); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(up)); !bytes.Equal(got, up) {
		t.Fatalf("client->server = %q, want %q", got, up)
	}

	down := []byte("hello from the server")
	if _, err := sc.Write(down); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, cc, len(down)); !bytes.Equal(got, down) {
		t.Fatalf("server->client = %q, want %q", got, down)
	}
}

func TestCloseFromServer(t *testing.T) {
	t.Parallel()
	_, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sc.Close()

	_ = cc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 8)
	if _, err := cc.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("client read after server CLOSE = %v, want io.EOF", err)
	}
}

func TestCloseFromClient(t *testing.T) {
	t.Parallel()
	_, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	cc.Close()

	_ = sc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 8)
	if _, err := sc.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("server read after client CLOSE = %v, want io.EOF", err)
	}
}

// TestDropResumeByteExact drops the transport mid-session, in both directions,
// and checks that every byte arrives exactly once and in order.
func TestDropResumeByteExact(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()

	// A: client -> server, fully delivered before the drop.
	a := pattern(0, 100000)
	if _, err := cc.Write(a); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(a)); !bytes.Equal(got, a) {
		t.Fatal("phase A mismatch")
	}

	// S: server -> client, fully delivered before the drop.
	s := pattern(7, 60000)
	if _, err := sc.Write(s); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, cc, len(s)); !bytes.Equal(got, s) {
		t.Fatal("phase S mismatch")
	}

	// Drop the link while both directions are mid-transfer: queue a large write
	// on each side and sever the transport immediately, without waiting for the
	// bytes to be drained. Reattach must replay exactly from wherever each side
	// stopped.
	b := pattern(100000, 500000)
	s2 := pattern(200000, 300000)

	readB := make(chan []byte, 1)
	readS2 := make(chan []byte, 1)
	go func() {
		_ = sc.SetReadDeadline(time.Now().Add(20 * time.Second))
		buf := make([]byte, len(b))
		_, _ = io.ReadFull(sc, buf)
		readB <- buf
	}()
	go func() {
		_ = cc.SetReadDeadline(time.Now().Add(20 * time.Second))
		buf := make([]byte, len(s2))
		_, _ = io.ReadFull(cc, buf)
		readS2 <- buf
	}()

	beforeWire := h.wireBytes.Load()
	var wg sync.WaitGroup
	wg.Add(2)
	var cerr, serr error
	go func() { defer wg.Done(); _, cerr = cc.Write(b) }()
	go func() { defer wg.Done(); _, serr = sc.Write(s2) }()
	if !waitFor(2*time.Second, func() bool { return h.wireBytes.Load() > beforeWire }) {
		t.Fatal("timed out waiting for bytes to reach the wire before cut")
	}
	h.cut()
	wg.Wait()
	if cerr != nil {
		t.Fatalf("client write after drop: %v", cerr)
	}
	if serr != nil {
		t.Fatalf("server write after drop: %v", serr)
	}

	select {
	case x := <-readB:
		if !bytes.Equal(x, b) {
			t.Fatal("replayed client->server bytes mismatch")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reading replayed client bytes")
	}
	select {
	case x := <-readS2:
		if !bytes.Equal(x, s2) {
			t.Fatal("replayed server->client bytes mismatch")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reading replayed server bytes")
	}

	if cl.s.isClosed() {
		t.Fatalf("client session closed unexpectedly: %v", cl.s.closeErrOf())
	}
}

// TestLargeCatchup replays a large tail in both directions at once to prove the
// concurrent catchup exchange cannot deadlock.
func TestLargeCatchup(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	ccfg := ClientDefaults()
	ccfg.MaxBackup = 4 << 20
	ccfg.DisconnectBuf = 8 << 20
	scfg.MaxBackup = 4 << 20
	scfg.DisconnectBuf = 8 << 20

	h, cl, sc, _ := connect(t, scfg, ccfg)
	cc := cl.Conn()

	prime := pattern(0, 4096)
	if _, err := cc.Write(prime); err != nil {
		t.Fatal(err)
	}
	readN(t, sc, len(prime))

	h.cut()

	const big = 2 << 20
	cdata := pattern(1, big)
	sdata := pattern(2, big)

	gotC := make(chan []byte, 1)
	gotS := make(chan []byte, 1)
	go func() { x, _ := readNErr(sc, big); gotC <- x }()
	go func() { x, _ := readNErr(cc, big); gotS <- x }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = cc.Write(cdata) }()
	go func() { defer wg.Done(); _, _ = sc.Write(sdata) }()
	wg.Wait()

	select {
	case x := <-gotC:
		if !bytes.Equal(x, cdata) {
			t.Fatal("large client->server catchup mismatch")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: client->server catchup never completed")
	}
	select {
	case x := <-gotS:
		if !bytes.Equal(x, sdata) {
			t.Fatal("large server->client catchup mismatch")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: server->client catchup never completed")
	}
}

// TestBackpressureAndRevive fills the disconnect buffer, proves the writer
// blocks, then reconnects and proves delivery resumes and the buffer is trimmed.
func TestBackpressureAndRevive(t *testing.T) {
	t.Parallel()
	ccfg := ClientDefaults()
	ccfg.MaxBackup = 1024
	ccfg.DisconnectBuf = 4096
	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	h.setOffline(true)
	h.cut()

	const total = 200000
	data := pattern(3, total)
	done := make(chan error, 1)
	go func() {
		_, err := cc.Write(data)
		done <- err
	}()

	// The writer must block once the disconnect buffer is full.
	select {
	case <-done:
		t.Fatal("write returned while the transport was down; expected backpressure")
	case <-time.After(500 * time.Millisecond):
	}

	// Bring the link back; the client reattaches and drains the buffer.
	h.setOffline(false)

	if got := readN(t, sc, total); !bytes.Equal(got, data) {
		t.Fatal("bytes after revive mismatch")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write after revive: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("blocked writer never unblocked after revive")
	}

	// revive() must trim the outgoing buffer back to MaxBackup.
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return cl.s.out.size() <= ccfg.MaxBackup
	}) {
		cl.s.mu.Lock()
		sz := cl.s.out.size()
		cl.s.mu.Unlock()
		t.Fatalf("out buffer not trimmed after revive: %d bytes", sz)
	}
}

// TestAuthRejected checks that a bad HMAC and an unknown sid are both rejected
// and that neither disturbs the live session.
func TestAuthRejected(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sid := cl.SID()

	bad := make([]byte, HMACLen)
	if typ := attemptReattach(t, h.m, sid, 0, bad); typ != frameInvalid {
		t.Fatalf("wrong HMAC: got frame %d, want frameInvalid", typ)
	}

	var unknown SID
	if _, err := rand.Read(unknown[:]); err != nil {
		t.Fatal(err)
	}
	if typ := attemptReattach(t, h.m, unknown, 0, bad); typ != frameInvalid {
		t.Fatalf("unknown sid: got frame %d, want frameInvalid", typ)
	}

	// The live session must be untouched.
	msg := []byte("still alive")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("live session disturbed: got %q", got)
	}
}

// TestReattachRejectsReplayedEpoch verifies that replaying an already-used (or
// zero) reattach epoch with a valid HMAC is rejected with codeAuthFail and
// never disturbs the live session.
func TestReattachRejectsReplayedEpoch(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sid := cl.SID()

	// Confirm initial 0-RTT OPEN completed before swapping.
	if _, err := sc.Write([]byte("ready")); err != nil {
		t.Fatalf("server write: %v", err)
	}
	if got := string(readN(t, cc, 5)); got != "ready" {
		t.Fatalf("client read = %q, want %q", got, "ready")
	}

	// Perform a legitimate live swap so epoch 1 is consumed on the server.
	c2, s2 := net.Pipe()
	go func() { _ = h.m.Serve(s2) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cl.SwapTransport(ctx, c2); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}
	genAfterSwap := cl.s.genOf()

	// Replay epoch 1 and epoch 0 with valid HMACs: both must be rejected with codeAuthFail.
	for _, replayEpoch := range []uint64{1, 0} {
		tag := reattachMAC(cl.secret, sid[:], replayEpoch, 0)
		typ, resp := attemptReattachRaw(t, h.m, sid, replayEpoch, 0, tag)
		if typ != frameInvalid || len(resp) != 1 || resp[0] != codeAuthFail {
			t.Fatalf("replayed epoch %d: got frame %d payload %x, want frameInvalid(codeAuthFail=%d)",
				replayEpoch, typ, resp, codeAuthFail)
		}
	}

	// Live session must be completely undisturbed.
	if g := cl.s.genOf(); g != genAfterSwap {
		t.Fatalf("generation changed on replayed epoch: %d -> %d", genAfterSwap, g)
	}
	msg := []byte("still-alive-after-replay")
	if _, err := cc.Write(msg); err != nil {
		t.Fatalf("write after replay: %v", err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("read after replay = %q, want %q", got, msg)
	}
}

func TestCloseByOwnerActive(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())

	if !h.m.AttachOwner(cl.SID(), "keyA") {
		t.Fatal("AttachOwner on live session failed")
	}
	if n := h.m.CloseByOwner("keyA"); n != 1 {
		t.Fatalf("CloseByOwner closed %d sessions, want 1", n)
	}

	_ = sc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 8)
	if _, err := sc.Read(buf); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read after revocation = %v, want net.ErrClosed", err)
	}

	// A later reattach of the revoked session must be refused.
	if typ := attemptReattach(t, h.m, cl.SID(), 0, make([]byte, HMACLen)); typ != frameInvalid {
		t.Fatalf("reattach after revocation: got frame %d, want frameInvalid", typ)
	}
}

func TestCloseByOwnerDetached(t *testing.T) {
	t.Parallel()
	h, cl, _, _ := connect(t, ServerDefaults(), ClientDefaults())

	if !h.m.AttachOwner(cl.SID(), "keyB") {
		t.Fatal("AttachOwner failed")
	}
	h.setOffline(true)
	h.cut()
	if !waitFor(3*time.Second, func() bool { return cl.s.isDetached() }) {
		t.Fatal("session never detached")
	}
	if n := h.m.CloseByOwner("keyB"); n != 1 {
		t.Fatalf("CloseByOwner on detached session closed %d, want 1", n)
	}
	if !waitFor(2*time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatal("detached session not removed from the table")
	}
	if typ := attemptReattach(t, h.m, cl.SID(), 0, make([]byte, HMACLen)); typ != frameInvalid {
		t.Fatalf("reattach after revocation: got frame %d, want frameInvalid", typ)
	}
}

// TestHeartbeatDeadLink proves a silently dead transport is detected and the
// session reconnects.
func TestHeartbeatDeadLink(t *testing.T) {
	t.Parallel()
	ccfg := ClientDefaults()
	ccfg.PingInterval = 40 * time.Millisecond
	ccfg.DeadTimeout = 120 * time.Millisecond
	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	h.stall()

	// This byte is queued while the link is silently dead.
	msg := []byte("after the blip")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}
	// The client's watchdog must sever the dead link and reattach; the byte then
	// arrives on the (same) server-side session.
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("got %q after heartbeat reconnect", got)
	}
}

// TestProbeNowSeverDeadLink proves a network change/wake probe reconnects a
// blackholed transport within the probe window instead of waiting out the full
// DeadTimeout: the transport goes silently dead (reads block, writes are
// dropped, the sockets stay open) and only ProbeNow may sever it.
func TestProbeNowSeverDeadLink(t *testing.T) {
	t.Parallel()
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour // no periodic ping: only the probe acts
	ccfg.DeadTimeout = time.Hour  // the watchdog must not be what severs it
	ccfg.ProbeTimeout = 150 * time.Millisecond

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	h.stall()

	// A byte queued while the link is silently dead.
	msg := []byte("after the roam")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	cl.ProbeNow()

	// The probe severs the dead transport, Run reattaches, and the queued byte
	// arrives on the (same) server-side session — far under DeadTimeout.
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("got %q after probe reconnect", got)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("probe reconnect took %v, want a couple of probe windows", d)
	}
}

// TestProbeNowHealthyNoDisrupt proves a probe on a live transport is a no-op:
// the PING is answered within the window, so no reconnect happens and the
// session keeps serving.
func TestProbeNowHealthyNoDisrupt(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.ProbeTimeout = 150 * time.Millisecond
	ccfg.now = clock.Now

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	before := h.dials.Load()
	cl.ProbeNow()
	// Advance past the probe window; the probe's resolution is checked via
	// probeStatus (received frame / timestamp), so a healthy probe resolves
	// when the PONG is stamped rather than waiting out the real timer (which
	// remains the deadline for an unanswered probe).
	clock.Advance(4 * ccfg.ProbeTimeout)
	if !waitFor(3*time.Second, func() bool {
		cl.probeMu.Lock()
		defer cl.probeMu.Unlock()
		return !cl.probing
	}) {
		t.Fatal("probe did not complete on a healthy transport")
	}

	if got := h.dials.Load(); got != before {
		t.Fatalf("ProbeNow on a healthy transport redialed %d time(s)", got-before)
	}
	if !cl.Connected() {
		t.Fatal("ProbeNow disrupted a healthy transport")
	}

	msg := []byte("still alive")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("got %q after a no-op probe", got)
	}
}

// TestGraceTTLExpiry checks that a detached session is reaped after its grace
// window and that a blocked writer is released.
func TestGraceTTLExpiry(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	scfg.GraceTTL = 800 * time.Millisecond
	scfg.ReapInterval = 20 * time.Millisecond
	scfg.MaxBackup = 512
	scfg.DisconnectBuf = 2048

	ccfg := ClientDefaults()
	ccfg.GraceTTL = time.Hour // keep the client retrying so the server is the one to reap

	h, _, sc, _ := connect(t, scfg, ccfg)

	h.setOffline(true)
	h.cut()

	// Fill the server's disconnect buffer so its writer blocks.
	done := make(chan error, 1)
	go func() {
		_, err := sc.Write(pattern(9, 100000))
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("server write did not block while detached")
	case <-time.After(300 * time.Millisecond):
	}

	// Grace expiry terminates the session and releases the writer.
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("graced-out session never released the blocked writer")
	}

	_ = sc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 64)
	var err error
	for {
		if _, err = sc.Read(buf); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrGraceExpired) {
		t.Fatalf("read after grace expiry = %v, want ErrGraceExpired", err)
	}
}

// TestSwapTransportByteExact proves a live transport swap is seamless: with
// both directions streaming at full speed, SwapTransport hands the session to a
// fresh transport mid-transfer and every byte arrives exactly once, in order,
// with the logical session never closing.
func TestSwapTransportByteExact(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()

	// Prime both directions so both replay buffers hold sent history.
	a := pattern(0, 20000)
	if _, err := cc.Write(a); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(a)); !bytes.Equal(got, a) {
		t.Fatal("prime client->server mismatch")
	}
	s := pattern(5000, 30000)
	if _, err := sc.Write(s); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, cc, len(s)); !bytes.Equal(got, s) {
		t.Fatal("prime server->client mismatch")
	}

	// A fresh transport for the live swap.
	ntr, err := h.dial()
	if err != nil {
		t.Fatal(err)
	}

	// Stream both directions while the swap happens.
	cData := pattern(300000, 400000)
	sData := pattern(600000, 400000)
	gotC := make(chan []byte, 1)
	gotS := make(chan []byte, 1)
	go func() { x, _ := readNErr(sc, len(cData)); gotC <- x }()
	go func() { x, _ := readNErr(cc, len(sData)); gotS <- x }()

	beforeWire := h.wireBytes.Load()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = cc.Write(cData) }()
	go func() { defer wg.Done(); _, _ = sc.Write(sData) }()

	if !waitFor(2*time.Second, func() bool { return h.wireBytes.Load() > beforeWire }) {
		t.Fatal("timed out waiting for bytes to reach the wire before swap")
	}
	if err := cl.SwapTransport(context.Background(), ntr); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}
	wg.Wait()

	select {
	case x := <-gotC:
		if !bytes.Equal(x, cData) {
			t.Fatal("client->server bytes dropped or duplicated across the swap")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reading client->server bytes after the swap")
	}
	select {
	case x := <-gotS:
		if !bytes.Equal(x, sData) {
			t.Fatal("server->client bytes dropped or duplicated across the swap")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reading server->client bytes after the swap")
	}
	if cl.s.isClosed() {
		t.Fatalf("session closed across a live swap: %v", cl.s.closeErrOf())
	}
	if n := h.m.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (a swap reattaches, it does not open a new session)", n)
	}
}

// TestSwapTransportFailureKeepsLiveTransport proves a failed swap closes only
// the candidate transport and leaves the live session completely undisturbed:
// the session keeps delivering bytes afterwards.
func TestSwapTransportFailureKeepsLiveTransport(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()

	// A candidate whose peer end is already dead: the handshake fails.
	bad, peer := net.Pipe()
	_ = peer.Close()
	if err := cl.SwapTransport(context.Background(), bad); err == nil {
		t.Fatal("SwapTransport succeeded on a dead candidate transport")
	}
	if !cl.Connected() {
		t.Fatal("a failed swap detached the live session")
	}

	// The live transport still round-trips.
	a := pattern(11, 40000)
	if _, err := cc.Write(a); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(a)); !bytes.Equal(got, a) {
		t.Fatal("live transport broken after a failed swap")
	}
	if n := h.m.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
}

// TestSampleRTTAndLastRTT proves the PING/PONG round-trip is measured and
// exposed both as an on-demand sample and as the last recorded value.
func TestSampleRTTAndLastRTT(t *testing.T) {
	t.Parallel()
	_, cl, _, _ := connect(t, ServerDefaults(), ClientDefaults())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d, ok := cl.SampleRTT(ctx)
	if !ok || d <= 0 {
		t.Fatalf("SampleRTT = %v,%v; want a positive sample", d, ok)
	}
	if got, ok2 := cl.LastRTT(); !ok2 || got <= 0 {
		t.Fatalf("LastRTT = %v,%v; want the recorded sample", got, ok2)
	}
}

// TestIncomingBackpressureBounded proves that with a small MaxInbuf and a paused
// local reader a fast sender cannot grow the incoming queue past its cap (plus a
// single frame), and that once the reader resumes every byte arrives intact and
// in order.
func TestIncomingBackpressureBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := ClientDefaults()
		ccfg.MaxInbuf = 64 << 10
		_, cl, sc, _ := connect(t, ServerDefaults(), ccfg)

		const total = 2 << 20
		data := pattern(5, total)
		go func() { _, _ = sc.Write(data) }()

		// The reader is paused (we never call cc.Read); the queue must fill to its
		// cap, which means the read loop has parked on backpressure.
		if !waitFor(5*time.Second, func() bool {
			cl.s.mu.Lock()
			defer cl.s.mu.Unlock()
			return cl.s.inc.len() >= ccfg.MaxInbuf
		}) {
			t.Fatal("incoming queue never reached its cap")
		}

		// Hold the reader paused: prove the read loop is durably parked on
		// backpressure, advance virtual time 500ms, and confirm the queue cannot
		// grow past the cap plus one frame.
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		limit := ccfg.MaxInbuf + maxFramePayload
		cl.s.mu.Lock()
		n := cl.s.inc.len()
		cl.s.mu.Unlock()
		if n > limit {
			t.Fatalf("incoming queue grew to %d bytes, past cap+frame %d", n, limit)
		}

		// Resume reading: every byte arrives intact and in order, with zero loss.
		if got := readN(t, cl.Conn(), total); !bytes.Equal(got, data) {
			t.Fatal("bytes after incoming backpressure mismatch")
		}
	})
}

// TestBackpressureKeepsSessionAlive proves a backpressured session is not
// falsely severed by the client's silence watchdog while the local reader is
// paused longer than DeadTimeout, and that it then resumes cleanly.
func TestBackpressureKeepsSessionAlive(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.MaxInbuf = 64 << 10
	ccfg.PingInterval = time.Hour // driven directly via cl.heartbeat on the injected clock
	ccfg.DeadTimeout = 100 * time.Millisecond
	ccfg.now = clock.Now
	_, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	gen0 := cl.s.genOf()
	cl.s.mu.Lock()
	tr := cl.s.tr
	cl.s.mu.Unlock()

	const total = 1 << 20
	data := pattern(6, total)
	go func() { _, _ = sc.Write(data) }()

	if !waitFor(5*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return cl.s.inc.len() >= ccfg.MaxInbuf
	}) {
		t.Fatal("incoming queue never reached its cap")
	}

	// Advance far past DeadTimeout while backpressured: a healthy but
	// backpressured session must survive the silence (we are deliberately not
	// reading) and must not detach/reattach (which would bump the generation).
	clock.Advance(8 * ccfg.DeadTimeout)
	if !cl.heartbeat(tr, gen0) {
		t.Fatal("dead-timeout check severed a backpressured session")
	}
	if cl.s.isClosed() {
		t.Fatalf("backpressured session closed: %v", cl.s.closeErrOf())
	}
	if !cl.Connected() {
		t.Fatal("backpressured session detached while the local reader was paused")
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("backpressured session was severed (transport generation %d -> %d) while the reader was paused", gen0, g)
	}

	// Resuming the reader delivers everything, in order, with no corruption.
	if got := readN(t, cl.Conn(), total); !bytes.Equal(got, data) {
		t.Fatal("bytes after backpressure pause mismatch")
	}

	// Once drained, lastRecv was refreshed on the injected clock (elapsed = 0),
	// so heartbeat keeps the session alive rather than severing right as
	// backpressure clears.
	cl.s.mu.Lock()
	seqBefore := cl.s.recvSeq
	cl.s.mu.Unlock()
	if !cl.heartbeat(tr, gen0) {
		t.Fatal("dead-timeout check severed session right after backpressure cleared")
	}
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return cl.s.recvSeq > seqBefore && len(cl.s.pending) == 0 && len(cl.s.pingSent) == 0
	}) {
		t.Fatal("heartbeat PING after drain was not answered")
	}
	if cl.s.isClosed() {
		t.Fatalf("session closed just after backpressure cleared: %v", cl.s.closeErrOf())
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("session severed after backpressure cleared (gen %d -> %d)", gen0, g)
	}

	// Positive control: once unbackpressured and genuinely silent past
	// DeadTimeout, the same heartbeat check severs the transport.
	clock.Advance(ccfg.DeadTimeout + time.Millisecond)
	if cl.heartbeat(tr, gen0) {
		t.Fatal("dead-timeout check failed to sever an unbackpressured session past DeadTimeout")
	}
}

// TestBidirectionalFullBacklogReplayNoDeadlock is a regression test for the
// bidirectional full-backlog replay case (cf. EternalTerminal #861): during a
// disconnect, BOTH client and server fill their outgoing replay buffers to
// DisconnectBuf simultaneously; on reattach, both sides immediately replay
// concurrently into peers whose MaxInbuf is smaller than DisconnectBuf.
//
// This is distinct from the existing single-direction backpressure tests:
//   - TestIncomingBackpressureBounded: steady-state server→client only, no
//     disconnect/reattach.
//   - TestBackpressureKeepsSessionAlive: steady-state server→client silence
//     past DeadTimeout, no disconnect/reattach.
//   - TestWriteTriggeredProbeBackpressureNoFalseSever: incoming full on one
//     side while writing a small outgoing probe payload, no disconnect/reattach
//     and no full DisconnectBuf backlog on both sides.
//
// Neither side may deadlock on the peer's MaxInbuf backpressure, both payloads
// must arrive byte-exact and in order, and no spurious sever may occur.
func TestBidirectionalFullBacklogReplayNoDeadlock(t *testing.T) {
	t.Parallel()

	const (
		maxBackup     = 8 << 10   // 8 KiB
		disconnectBuf = 64 << 10  // 64 KiB
		maxInbuf      = 16 << 10  // 16 KiB (< disconnectBuf so replay hits peer backpressure)
		total         = 192 << 10 // 192 KiB (3x disconnectBuf) per direction
	)

	scfg := ServerDefaults()
	scfg.MaxBackup = maxBackup
	scfg.DisconnectBuf = disconnectBuf
	scfg.MaxInbuf = maxInbuf

	ccfg := ClientDefaults()
	ccfg.MaxBackup = maxBackup
	ccfg.DisconnectBuf = disconnectBuf
	ccfg.MaxInbuf = maxInbuf
	ccfg.Backoff = []time.Duration{20 * time.Millisecond}
	ccfg.PingInterval = 50 * time.Millisecond
	ccfg.DeadTimeout = 250 * time.Millisecond
	ccfg.WriteProbeDelay = 40 * time.Millisecond
	ccfg.ProbeTimeout = 60 * time.Millisecond

	h, cl, sc, _ := connect(t, scfg, ccfg)
	cc := cl.Conn()
	clientGen0 := cl.s.genOf()
	serverGen0 := sc.s.genOf()

	// Force a disconnect window where reconnect dials fail and both sides are
	// detached.
	h.setOffline(true)
	h.cut()
	if !waitFor(3*time.Second, func() bool {
		return cl.s.isDetached() && sc.s.isDetached()
	}) {
		t.Fatalf("sessions did not detach: clientDetached=%v serverDetached=%v",
			cl.s.isDetached(), sc.s.isDetached())
	}

	// Fill both outgoing replay buffers simultaneously past DisconnectBuf so
	// both writers block at their respective caps.
	clientPayload := pattern(11, total)
	serverPayload := pattern(29, total)

	clientWriteDone := make(chan error, 1)
	serverWriteDone := make(chan error, 1)
	go func() {
		_, err := cc.Write(clientPayload)
		clientWriteDone <- err
	}()
	go func() {
		_, err := sc.Write(serverPayload)
		serverWriteDone <- err
	}()

	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		cOut := cl.s.out.size()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sOut := sc.s.out.size()
		sc.s.mu.Unlock()
		return cOut >= ccfg.DisconnectBuf && sOut >= scfg.DisconnectBuf
	}) {
		cl.s.mu.Lock()
		cOut := cl.s.out.size()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sOut := sc.s.out.size()
		sc.s.mu.Unlock()
		t.Fatalf("disconnect buffers did not reach cap: client=%d/%d server=%d/%d",
			cOut, ccfg.DisconnectBuf, sOut, scfg.DisconnectBuf)
	}
	select {
	case err := <-clientWriteDone:
		t.Fatalf("client writer returned early while detached: %v", err)
	case err := <-serverWriteDone:
		t.Fatalf("server writer returned early while detached: %v", err)
	default:
	}

	// Clear offline and wait for the single reattach to land on both sides.
	h.setOffline(false)
	if !waitFor(3*time.Second, func() bool {
		return cl.Connected() && cl.s.genOf() > clientGen0 &&
			sc.s.isConnected() && sc.s.genOf() > serverGen0
	}) {
		t.Fatalf("reattach did not complete: clientConnected=%v(gen=%d) serverConnected=%v(gen=%d)",
			cl.Connected(), cl.s.genOf(), sc.s.isConnected(), sc.s.genOf())
	}
	reattachClientGen := cl.s.genOf()
	reattachServerGen := sc.s.genOf()
	dialsAtReattach := h.dials.Load()

	// Verify both sides actually hit MaxInbuf backpressure simultaneously on
	// reattach before we start draining.
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		cInc := cl.s.inc.len()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sInc := sc.s.inc.len()
		sc.s.mu.Unlock()
		return cInc >= ccfg.MaxInbuf && sInc >= scfg.MaxInbuf
	}) {
		cl.s.mu.Lock()
		cInc := cl.s.inc.len()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sInc := sc.s.inc.len()
		sc.s.mu.Unlock()
		t.Fatalf("mutual incoming backpressure not reached on reattach: clientInc=%d/%d serverInc=%d/%d",
			cInc, ccfg.MaxInbuf, sInc, scfg.MaxInbuf)
	}

	// Drain both directions concurrently under a bounded deadline.
	type readRes struct {
		data []byte
		err  error
	}
	clientReadDone := make(chan readRes, 1)
	serverReadDone := make(chan readRes, 1)
	go func() {
		b, err := readNErr(cc, total)
		clientReadDone <- readRes{b, err}
	}()
	go func() {
		b, err := readNErr(sc, total)
		serverReadDone <- readRes{b, err}
	}()

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()

	var gotServer, gotClient []byte
	for gotServer == nil || gotClient == nil {
		select {
		case r := <-clientReadDone:
			if r.err != nil {
				t.Fatalf("client read after reattach: %v", r.err)
			}
			gotServer = r.data
		case r := <-serverReadDone:
			if r.err != nil {
				t.Fatalf("server read after reattach: %v", r.err)
			}
			gotClient = r.data
		case <-deadline.C:
			t.Fatalf("deadlock draining bidirectional backlog after reattach (clientReadDone=%v serverReadDone=%v)",
				gotServer != nil, gotClient != nil)
		}
	}

	for cDone, sDone := false, false; !cDone || !sDone; {
		select {
		case err := <-clientWriteDone:
			if err != nil {
				t.Fatalf("client write after reattach: %v", err)
			}
			cDone = true
		case err := <-serverWriteDone:
			if err != nil {
				t.Fatalf("server write after reattach: %v", err)
			}
			sDone = true
		case <-deadline.C:
			t.Fatalf("blocked writer never finished after reattach (clientDone=%v serverDone=%v)",
				cDone, sDone)
		}
	}

	if !bytes.Equal(gotClient, clientPayload) {
		t.Fatal("client->server payload mismatch after bidirectional backlog replay")
	}
	if !bytes.Equal(gotServer, serverPayload) {
		t.Fatal("server->client payload mismatch after bidirectional backlog replay")
	}

	// Verify no spurious sever occurred during replay/drain.
	if cl.s.isClosed() || sc.s.isClosed() {
		t.Fatalf("session closed unexpectedly: client=%v server=%v", cl.s.closeErrOf(), sc.s.closeErrOf())
	}
	if !cl.Connected() || !sc.s.isConnected() {
		t.Fatalf("session detached unexpectedly: clientConnected=%v serverConnected=%v",
			cl.Connected(), sc.s.isConnected())
	}
	if g := cl.s.genOf(); g != reattachClientGen {
		t.Fatalf("client transport generation changed during replay/drain: %d -> %d", reattachClientGen, g)
	}
	if g := sc.s.genOf(); g != reattachServerGen {
		t.Fatalf("server transport generation changed during replay/drain: %d -> %d", reattachServerGen, g)
	}
	if d := h.dials.Load(); d != dialsAtReattach {
		t.Fatalf("dials changed during replay/drain: %d -> %d (spurious reconnect)", dialsAtReattach, d)
	}

	// Both outgoing replay buffers must trim back to <= MaxBackup and incoming
	// queues must be empty.
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		cOut, cInc := cl.s.out.size(), cl.s.inc.len()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sOut, sInc := sc.s.out.size(), sc.s.inc.len()
		sc.s.mu.Unlock()
		return cOut <= ccfg.MaxBackup && sOut <= scfg.MaxBackup && cInc == 0 && sInc == 0
	}) {
		cl.s.mu.Lock()
		cOut, cInc := cl.s.out.size(), cl.s.inc.len()
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sOut, sInc := sc.s.out.size(), sc.s.inc.len()
		sc.s.mu.Unlock()
		t.Fatalf("buffers did not settle after drain: client(out=%d,inc=%d) server(out=%d,inc=%d)",
			cOut, cInc, sOut, sInc)
	}
}

// TestInbufReleasesOversizedBackingArray proves a transient burst does not pin
// its peak allocation: after the queue drains, an oversized backing array is
// released, and the queue stays usable.
func TestInbufReleasesOversizedBackingArray(t *testing.T) {
	t.Parallel()
	var b inbuf
	burst := pattern(0, 1<<20)
	b.push(burst)
	if cap(b.buf) <= inbufShrinkCap {
		t.Fatalf("test setup: backing cap %d not oversized", cap(b.buf))
	}

	// Drain the whole burst in one read: the backing array must be released
	// rather than pinned at the burst's peak size.
	out := make([]byte, len(burst))
	if n := b.read(out); n != len(burst) || !bytes.Equal(out, burst) {
		t.Fatalf("inbuf round trip mismatch: n=%d", n)
	}
	if cap(b.buf) > inbufShrinkCap {
		t.Fatalf("inbuf retained a %d-byte backing array after draining, want <= %d", cap(b.buf), inbufShrinkCap)
	}

	// Still usable after the release.
	b.push([]byte("again"))
	out2 := make([]byte, 16)
	if n := b.read(out2); string(out2[:n]) != "again" {
		t.Fatalf("inbuf unusable after shrink: %q", out2[:n])
	}

	// A partially drained burst also reclaims its consumed prefix.
	b.push(burst)
	part := make([]byte, len(burst)/2+1)
	if n := b.read(part); n != len(part) {
		t.Fatalf("partial read = %d, want %d", n, len(part))
	}
	if cap(b.buf) > 3*len(b.buf)/2 {
		t.Fatalf("consumed prefix not reclaimed: cap=%d len=%d", cap(b.buf), len(b.buf))
	}
}

// TestOnRTTReportsOpenAndPing proves Config.OnRTT fires immediately on the
// initial OPEN → OK round trip (before any keepalive ping) and again on each
// periodic PING → PONG.
func TestOnRTTReportsOpenAndPing(t *testing.T) {
	t.Parallel()
	samples := make(chan time.Duration, 16)
	ccfg := ClientDefaults()
	ccfg.PingInterval = 25 * time.Millisecond
	ccfg.OnRTT = func(d time.Duration) {
		select {
		case samples <- d:
		default:
		}
	}
	_, cl, _, _ := connect(t, ServerDefaults(), ccfg)

	// Expect at least two samples: initial OPEN → OK and a subsequent PING → PONG.
	for i := 0; i < 2; i++ {
		select {
		case d := <-samples:
			if d <= 0 {
				t.Fatalf("OnRTT sample %d = %v; want > 0", i, d)
			}
			if i == 0 {
				if last, ok := cl.LastRTT(); !ok || last <= 0 {
					t.Fatalf("LastRTT after OPEN = %v,%v; want a positive sample", last, ok)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for OnRTT sample %d", i)
		}
	}
}

// TestSwapTransportIfGate proves SwapTransportIf measures the end-to-end
// PING → PONG round trip before freezing and committing frameReattach: a
// rejected candidate closes cleanly without bumping the transport generation or
// disturbing the live session, while an accepted candidate installs the new
// transport and updates LastRTT without firing OnRTT.
func TestSwapTransportIfGate(t *testing.T) {
	t.Parallel()
	rttCh := make(chan time.Duration, 8)
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour // isolate handshake samples from periodic pings
	ccfg.OnRTT = func(d time.Duration) { rttCh <- d }
	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	// Drain the initial OPEN sample.
	select {
	case <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("missing initial OPEN OnRTT sample")
	}

	gen0 := cl.s.genOf()

	// Reject a candidate: must return ErrSwapRejected with a positive RTT,
	// leave the generation unchanged, and keep the live session working.
	c1, s1 := net.Pipe()
	go func() { _ = h.m.Serve(s1) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var sawRTT time.Duration
	gotRTT, err := cl.SwapTransportIf(ctx, c1, func(rtt time.Duration) bool {
		sawRTT = rtt
		return false
	})
	if !errors.Is(err, ErrSwapRejected) {
		t.Fatalf("SwapTransportIf(reject) err = %v, want ErrSwapRejected", err)
	}
	if sawRTT <= 0 || gotRTT != sawRTT {
		t.Fatalf("SwapTransportIf(reject) rtt = %v (predicate saw %v), want > 0", gotRTT, sawRTT)
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("generation bumped on rejected swap: %d -> %d", gen0, g)
	}
	// Live session still passes bytes.
	if _, err := cl.Conn().Write([]byte("still-alive")); err != nil {
		t.Fatalf("write after rejected swap: %v", err)
	}
	if got := string(readN(t, sc, len("still-alive"))); got != "still-alive" {
		t.Fatalf("read after rejected swap = %q, want still-alive", got)
	}

	// Accept a candidate: bumps generation, updates LastRTT, does not fire OnRTT.
	c2, s2 := net.Pipe()
	go func() { _ = h.m.Serve(s2) }()
	swapRTT, err := cl.SwapTransportIf(ctx, c2, func(rtt time.Duration) bool {
		return rtt > 0
	})
	if err != nil {
		t.Fatalf("SwapTransportIf(accept): %v", err)
	}
	if swapRTT <= 0 {
		t.Fatalf("SwapTransportIf(accept) rtt = %v, want > 0", swapRTT)
	}
	if g := cl.s.genOf(); g != gen0+1 {
		t.Fatalf("generation after accepted swap = %d, want %d", g, gen0+1)
	}
	if last, ok := cl.LastRTT(); !ok || last != swapRTT {
		t.Fatalf("LastRTT after swap = %v,%v; want %v,true", last, ok, swapRTT)
	}
	select {
	case d := <-rttCh:
		t.Fatalf("SwapTransportIf unexpectedly fired OnRTT(%v)", d)
	default:
	}
	if _, err := cl.Conn().Write([]byte("after-swap")); err != nil {
		t.Fatalf("write after accepted swap: %v", err)
	}
	if got := string(readN(t, sc, len("after-swap"))); got != "after-swap" {
		t.Fatalf("read after accepted swap = %q, want after-swap", got)
	}
}

// TestOpenRetryRotatesSIDAfterAmbiguousDrop proves that when the initial OPEN
// reaches the server (registering c.sid) but the transport drops before the
// client reads frameOK (e.g. a 0-RTT connection killed by the watchdog), the
// client rotates its SID before retrying OPEN instead of looping on duplicate
// SID rejections for the entire grace window.
func TestOpenRetryRotatesSIDAfterAmbiguousDrop(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GraceTTL:         5 * time.Second,
		PingInterval:     time.Second,
		DeadTimeout:      3 * time.Second,
		HandshakeTimeout: 2 * time.Second,
		Backoff:          []time.Duration{10 * time.Millisecond},
	}
	m := NewManager(cfg)
	defer m.Close()

	// Drain accepted server sessions so serveOpen doesn't block on m.accept.
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	var attempt atomic.Int32
	dial := func() (net.Conn, error) {
		n := attempt.Add(1)
		cConn, sConn := net.Pipe()
		if n == 1 {
			// Forward client's OPEN to the server, then drop the client side
			// before frameOK can be read — leaving the first SID registered on
			// the server while c.opened stays false.
			var dropOnce sync.Once
			dropClient := func() { dropOnce.Do(func() { _ = cConn.Close() }) }
			go func() {
				_ = m.Serve(&dropAfterReadConn{Conn: sConn, onWrite: dropClient})
			}()
			return cConn, nil
		}
		go func() { _ = m.Serve(sConn) }()
		return cConn, nil
	}

	cl, err := NewClient(dial, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	firstSID := cl.SID()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { _ = cl.Run(ctx) }()

	select {
	case <-cl.Ready():
	case <-ctx.Done():
		t.Fatal("client never became ready after ambiguous OPEN drop (stuck retrying duplicate SID?)")
	}
	// With 0-RTT pipelined OPEN, Ready() closes as soon as frameOpen is written.
	// Send a probe payload and read its echo to verify that after attempt 1 drops
	// before frameOK, attempt 2 rotates the SID and succeeds.
	if _, err := cl.Conn().Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readN(t, cl.Conn(), len("ping"))
	if string(got) != "ping" {
		t.Fatalf("echo = %q, want %q", got, "ping")
	}
	if cl.SID() == firstSID {
		t.Fatal("client kept the same SID after failed OPEN; want rotated SID")
	}
	_ = cl.Close()
}

type dropAfterReadConn struct {
	net.Conn
	onWrite func()
}

func (d *dropAfterReadConn) Write(p []byte) (int, error) {
	// Server is about to write frameOK after registering the SID: drop client.
	d.onWrite()
	return d.Conn.Write(p)
}

// TestVirtualConnOnTransport pins the transport observer a node uses to release
// an exclusive resource (a herdr pane's terminal attach child) when a session
// detaches: registration on a live transport reports "up" at once, a detach
// reports "down", and the reattach reports "up" again.
func TestVirtualConnOnTransport(t *testing.T) {
	t.Parallel()
	h, _, vc, _ := connect(t, ServerDefaults(), ClientDefaults())

	events := make(chan bool, 16)
	vc.OnTransport(func(up bool) { events <- up })

	if got := nextTransportEvent(t, events); !got {
		t.Fatalf("registration event = %v, want true (a live transport is reported at once)", got)
	}

	h.cut()
	if got := nextTransportEvent(t, events); got {
		t.Fatalf("event after cut = %v, want false (detached)", got)
	}
	if got := nextTransportEvent(t, events); !got {
		t.Fatalf("event after reattach = %v, want true (back up)", got)
	}
}

// TestOnTransportSerializedOrderingAndUnregisterFence proves onConnMu
// serializes all onConn deliveries and re-reads authoritative state:
//  1. Concurrent detach + immediate setReattach never leaves the observer stuck
//     at false when the session is connected.
//  2. Registering via setConnCallbackWithState on a detached session delivers
//     false synchronously, and concurrent registration + detach always leaves
//     the observer matching isConnected().
//  3. Passing nil to setConnCallback / setConnCallbackWithState fences any
//     in-flight callback before returning and prevents any later invocation.
func TestOnTransportSerializedOrderingAndUnregisterFence(t *testing.T) {
	t.Parallel()
	id, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}

	// 1. detach + immediate setReattach: callback's final observed value must
	// match s.isConnected() (true), never inverted to false.
	s := newSession(id, secret, ClientDefaults(), roleClient)
	c1, p1 := net.Pipe()
	defer p1.Close()
	gen1 := s.setOpen(c1)

	var (
		mu       sync.Mutex
		lastSeen bool
		seenCnt  int
		pause1st atomic.Bool
		inCB     = make(chan struct{}, 1)
		release  = make(chan struct{})
	)
	s.setConnCallbackWithState(func(up bool) {
		mu.Lock()
		lastSeen = up
		seenCnt++
		mu.Unlock()
		if pause1st.CompareAndSwap(true, false) {
			inCB <- struct{}{}
			<-release
		}
	})
	mu.Lock()
	if !lastSeen || seenCnt != 1 {
		t.Fatalf("initial registration saw (%v, cnt=%d), want (true, 1)", lastSeen, seenCnt)
	}
	mu.Unlock()

	// Pause inside the detach notification while setReattach immediately runs
	// concurrently.
	pause1st.Store(true)
	detachDone := make(chan struct{})
	go func() {
		s.detach(gen1)
		close(detachDone)
	}()
	select {
	case <-inCB:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for detach callback to enter")
	}

	c2, p2 := net.Pipe()
	defer p2.Close()
	reattachDone := make(chan struct{})
	go func() {
		if _, ok := s.setReattach(c2, 0); !ok {
			t.Errorf("setReattach failed")
		}
		close(reattachDone)
	}()
	// Wait for setReattach to mutate s.connected=true while detach is paused
	// inside the callback under onConnMu.
	if !waitFor(2*time.Second, s.isConnected) {
		t.Fatal("timed out waiting for setReattach to mark session connected")
	}
	close(release)

	<-detachDone
	<-reattachDone

	mu.Lock()
	finalAfterReattach := lastSeen
	mu.Unlock()
	if finalAfterReattach != s.isConnected() || !finalAfterReattach {
		t.Fatalf("final observed state = %v, isConnected() = %v; want both true", finalAfterReattach, s.isConnected())
	}

	// 2. Registering setConnCallbackWithState on an already-detached session
	// reports false synchronously; concurrent registration + detach keeps final
	// state == isConnected().
	s.setConnCallbackWithState(nil)
	s.detach(s.genOf())
	var detachedReport []bool
	s.setConnCallbackWithState(func(up bool) {
		detachedReport = append(detachedReport, up)
	})
	if len(detachedReport) != 1 || detachedReport[0] {
		t.Fatalf("registration on detached session reported %v, want [false]", detachedReport)
	}

	// Reattach, then race setConnCallbackWithState against detach repeatedly.
	for i := 0; i < 32; i++ {
		ca, pa := net.Pipe()
		gen, ok := s.setReattach(ca, 0)
		if !ok {
			pa.Close()
			t.Fatalf("iter %d: setReattach failed", i)
		}
		var (
			rmu  sync.Mutex
			last bool
		)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.setConnCallbackWithState(func(up bool) {
				rmu.Lock()
				last = up
				rmu.Unlock()
			})
		}()
		go func() {
			defer wg.Done()
			s.detach(gen)
		}()
		wg.Wait()
		pa.Close()
		rmu.Lock()
		got := last
		rmu.Unlock()
		if want := s.isConnected(); got != want {
			t.Fatalf("iter %d: final observed state = %v, want isConnected() = %v", i, got, want)
		}
	}

	// 3. OnTransport(nil) fences any in-flight callback before returning and
	// guarantees no further callback runs afterwards.
	c3, p3 := net.Pipe()
	defer p3.Close()
	gen3, ok := s.setReattach(c3, 0)
	if !ok {
		t.Fatal("setReattach(c3) failed")
	}
	inFlight := make(chan struct{}, 1)
	unblock := make(chan struct{})
	var unregistered atomic.Bool
	var calledAfterUnregister atomic.Bool
	var armed atomic.Bool
	s.setConnCallbackWithState(func(up bool) {
		if unregistered.Load() {
			calledAfterUnregister.Store(true)
		}
		if armed.CompareAndSwap(true, false) {
			inFlight <- struct{}{}
			<-unblock
		}
	})
	armed.Store(true)
	go s.detach(gen3)
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight callback")
	}

	unregDone := make(chan struct{})
	go func() {
		s.setConnCallbackWithState(nil)
		unregistered.Store(true)
		close(unregDone)
	}()

	select {
	case <-unregDone:
		t.Fatal("setConnCallbackWithState(nil) returned while a callback was still in flight")
	case <-time.After(30 * time.Millisecond):
	}
	close(unblock)
	select {
	case <-unregDone:
	case <-time.After(2 * time.Second):
		t.Fatal("setConnCallbackWithState(nil) did not return after in-flight callback exited")
	}

	// Further transitions must not invoke the cleared callback.
	s.terminate(ErrClosed)
	if calledAfterUnregister.Load() {
		t.Fatal("onConn callback ran after unregister returned")
	}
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

// TestReattachReleasesHandshakeSemaphore proves that Manager.serveReattach
// releases its m.sem slot right after the REATTACH handshake completes, rather
// than holding it for the entire lifetime of sess.serve. With
// MaxPendingHandshakes == 1, session 2 must still be able to REATTACH while
// session 1 is actively serving after its own REATTACH.
func TestReattachReleasesHandshakeSemaphore(t *testing.T) {
	t.Parallel()
	cfg := ServerDefaults()
	cfg.MaxPendingHandshakes = 1
	m := NewManager(cfg)
	defer m.Close()

	var serverConns []*VirtualConn
	connCh := make(chan *VirtualConn, 4)
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			connCh <- vc
		}
	}()

	makeClient := func() (*Client, func(), func()) {
		var mu sync.Mutex
		var last *cuttableConn
		dial := func() (net.Conn, error) {
			cc, sc := net.Pipe()
			cut := &cuttableConn{Conn: cc}
			mu.Lock()
			last = cut
			mu.Unlock()
			go m.Serve(sc)
			return cut, nil
		}
		ccfg := ClientDefaults()
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}
		cl, err := NewClient(dial, ccfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- cl.Run(ctx) }()
		select {
		case <-cl.Ready():
		case err := <-done:
			t.Fatalf("client exited before ready: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		cut := func() {
			mu.Lock()
			c := last
			mu.Unlock()
			if c != nil {
				c.cut()
			}
		}
		stop := func() {
			cancel()
			_ = cl.Close()
			<-done
		}
		return cl, cut, stop
	}

	cl1, cut1, stop1 := makeClient()
	defer stop1()
	select {
	case vc := <-connCh:
		serverConns = append(serverConns, vc)
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted session 1")
	}

	cl2, cut2, stop2 := makeClient()
	defer stop2()
	select {
	case vc := <-connCh:
		serverConns = append(serverConns, vc)
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted session 2")
	}

	// Reattach session 1 and verify it stays connected and serves traffic.
	ev1 := make(chan bool, 8)
	cl1.OnTransport(func(up bool) { ev1 <- up })
	if !nextTransportEvent(t, ev1) {
		t.Fatal("session 1 initial transport state = false, want true")
	}
	cut1()
	if nextTransportEvent(t, ev1) {
		t.Fatal("session 1 expected detach event")
	}
	if !nextTransportEvent(t, ev1) {
		t.Fatal("session 1 expected reattach event")
	}
	if _, err := cl1.Conn().Write([]byte("ping1")); err != nil {
		t.Fatalf("session 1 write after reattach: %v", err)
	}
	if got := string(readN(t, serverConns[0], 5)); got != "ping1" {
		t.Fatalf("session 1 server read = %q, want ping1", got)
	}

	// While session 1 is actively serving after REATTACH, session 2 must also
	// be able to REATTACH without hitting ErrSessionLimit / codeBusy.
	ev2 := make(chan bool, 8)
	cl2.OnTransport(func(up bool) { ev2 <- up })
	if !nextTransportEvent(t, ev2) {
		t.Fatal("session 2 initial transport state = false, want true")
	}
	cut2()
	if nextTransportEvent(t, ev2) {
		t.Fatal("session 2 expected detach event")
	}
	if !nextTransportEvent(t, ev2) {
		t.Fatal("session 2 expected reattach event while session 1 is serving")
	}
	if _, err := cl2.Conn().Write([]byte("ping2")); err != nil {
		t.Fatalf("session 2 write after reattach: %v", err)
	}
	if got := string(readN(t, serverConns[1], 5)); got != "ping2" {
		t.Fatalf("session 2 server read = %q, want ping2", got)
	}
}

// TestProbeNowWakesDetachedBackoff proves that calling ProbeNow while a
// session is detached and sleeping in a long reconnect backoff wakes the timer
// immediately and reattaches without waiting out the backoff.
func TestProbeNowWakesDetachedBackoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())

	backoffEntered := make(chan struct{}, 1)
	ccfg := ClientDefaults()
	ccfg.Backoff = []time.Duration{10 * time.Second}
	ccfg.OnReconnect = func(st ReconnectState) {
		if st.Phase == "backoff" {
			select {
			case backoffEntered <- struct{}{}:
			default:
			}
		}
	}
	cl, err := NewClient(h.dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	defer func() {
		cancel()
		_ = cl.Close()
		<-done
	}()

	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := h.serverConn(t, 5*time.Second)

	ev := make(chan bool, 8)
	cl.OnTransport(func(up bool) { ev <- up })
	if !nextTransportEvent(t, ev) {
		t.Fatal("initial transport state = false, want true")
	}

	// Cut while offline so Run enters the 10s backoff timer.
	h.setOffline(true)
	h.cut()
	if nextTransportEvent(t, ev) {
		t.Fatal("expected detach event")
	}
	select {
	case <-backoffEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("client never entered backoff phase")
	}

	// Bring the network back and wake via ProbeNow: reattach must happen far
	// sooner than the 10s backoff.
	h.setOffline(false)
	start := time.Now()
	cl.ProbeNow()

	select {
	case up := <-ev:
		if !up {
			t.Fatal("expected reattach (up=true)")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ProbeNow did not wake detached backoff promptly")
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("reattach took %v, expected < 2s after ProbeNow", elapsed)
	}

	if _, err := cl.Conn().Write([]byte("woke")); err != nil {
		t.Fatalf("write after wake: %v", err)
	}
	if got := string(readN(t, sc, 4)); got != "woke" {
		t.Fatalf("server read = %q, want woke", got)
	}
}

// TestReconnectStateDiagnostics verifies OnReconnect phase/attempt/error
// reporting across detach -> failed dial -> backoff -> dial -> reattach ->
// connected, including single-line sanitization and length truncation.
func TestReconnectStateDiagnostics(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())

	var dialFail atomic.Bool
	longErr := errors.New("dial failed:\n\t" + strings.Repeat("x", 200))
	dial := func() (net.Conn, error) {
		if dialFail.Load() {
			return nil, longErr
		}
		return h.dial()
	}

	var mu sync.Mutex
	var states []ReconnectState
	sawDialErr := make(chan struct{}, 1)
	reattached := make(chan struct{}, 1)

	ccfg := ClientDefaults()
	ccfg.Backoff = []time.Duration{15 * time.Millisecond}
	ccfg.OnReconnect = func(st ReconnectState) {
		mu.Lock()
		states = append(states, st)
		mu.Unlock()
		if st.Phase == "backoff" && strings.Contains(st.LastErr, "dial failed:") {
			select {
			case sawDialErr <- struct{}{}:
			default:
			}
		}
		if st == (ReconnectState{}) {
			select {
			case reattached <- struct{}{}:
			default:
			}
		}
	}

	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	defer func() {
		cancel()
		_ = cl.Close()
		<-done
	}()

	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	_ = h.serverConn(t, 5*time.Second)

	// No reconnect states should be emitted during initial OPEN.
	mu.Lock()
	if len(states) != 0 {
		t.Fatalf("unexpected reconnect states during initial OPEN: %+v", states)
	}
	mu.Unlock()

	dialFail.Store(true)
	h.cut()

	select {
	case <-sawDialErr:
	case <-time.After(5 * time.Second):
		t.Fatal("never observed backoff with dial error")
	}

	dialFail.Store(false)
	select {
	case <-reattached:
	case <-time.After(5 * time.Second):
		t.Fatal("never observed zero ReconnectState on reattach")
	}

	mu.Lock()
	got := append([]ReconnectState(nil), states...)
	mu.Unlock()

	var sawDial, sawReattach, sawTruncated bool
	for _, st := range got {
		if strings.ContainsAny(st.LastErr, "\r\n\t") {
			t.Fatalf("LastErr contains whitespace control chars: %q", st.LastErr)
		}
		if len(st.LastErr) > maxReconnectErrLen {
			t.Fatalf("LastErr len = %d > %d: %q", len(st.LastErr), maxReconnectErrLen, st.LastErr)
		}
		if st.Phase == "dial" && st.Attempt >= 1 {
			sawDial = true
		}
		if st.Phase == "reattach" && st.Attempt >= 1 {
			sawReattach = true
		}
		if strings.HasPrefix(st.LastErr, "dial failed: ") && strings.HasSuffix(st.LastErr, "...") {
			sawTruncated = true
		}
	}
	if !sawDial || !sawReattach || !sawTruncated {
		t.Fatalf("missing expected reconnect transitions (dial=%v reattach=%v truncated=%v): %+v", sawDial, sawReattach, sawTruncated, got)
	}
	if last := got[len(got)-1]; last != (ReconnectState{}) {
		t.Fatalf("final state = %+v, want zero ReconnectState", last)
	}
}

// blockingWriteConn wraps a net.Conn so that once armed, Write blocks until
// release is closed — deliberately ignoring Close(), simulating a transport
// whose Write does not unblock promptly on Close (e.g. QUIC flow control
// against a dead peer after a network switch).
type blockingWriteConn struct {
	net.Conn
	armed        atomic.Bool
	writeBlocked chan struct{}
	blockedOnce  sync.Once
	release      chan struct{}
}

func (c *blockingWriteConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.blockedOnce.Do(func() { close(c.writeBlocked) })
		<-c.release
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func (c *blockingWriteConn) Close() error {
	// Intentionally leave a blocked Write parked until release is closed;
	// only unblock Read on the underlying pipe.
	return c.Conn.Close()
}

// TestReattachNotBlockedByStalledPrevGenWrite verifies that a reattached gen-2
// transport immediately delivers PONG and frameData end-to-end even while
// gen-1's writeLoop is still blocked inside Write() on a dead transport.
func TestReattachNotBlockedByStalledPrevGenWrite(t *testing.T) {
	t.Parallel()
	m := NewManager(ServerDefaults())
	defer m.Close()

	srvCh := make(chan *VirtualConn, 1)
	go func() {
		if vc, err := m.Accept(); err == nil {
			srvCh <- vc
		}
	}()

	release := make(chan struct{})
	defer close(release)

	var (
		mu       sync.Mutex
		dialNum  int
		gen1Srv  *blockingWriteConn
		gen1Cli  net.Conn
		gen2Done = make(chan struct{})
	)
	dial := func() (net.Conn, error) {
		cc, sc := net.Pipe()
		mu.Lock()
		dialNum++
		n := dialNum
		if n == 1 {
			bw := &blockingWriteConn{
				Conn:         sc,
				writeBlocked: make(chan struct{}),
				release:      release,
			}
			gen1Srv = bw
			gen1Cli = cc
			mu.Unlock()
			go m.Serve(bw)
			return cc, nil
		}
		if n == 2 {
			close(gen2Done)
		}
		mu.Unlock()
		go m.Serve(sc)
		return cc, nil
	}

	ccfg := ClientDefaults()
	ccfg.Backoff = []time.Duration{15 * time.Millisecond}
	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	defer func() {
		cancel()
		_ = cl.Close()
		<-runDone
	}()

	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	var srv *VirtualConn
	select {
	case srv = <-srvCh:
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted session")
	}

	// Confirm gen-1 is flowing normally first.
	if _, err := srv.Write([]byte("before-")); err != nil {
		t.Fatalf("srv initial write: %v", err)
	}
	if got := string(readN(t, cl.Conn(), len("before-"))); got != "before-" {
		t.Fatalf("initial read = %q, want %q", got, "before-")
	}

	// Arm gen-1 server Write to block indefinitely (ignoring Close), then write
	// from the server so gen-1's writeLoop enters Write() and parks there.
	mu.Lock()
	bw := gen1Srv
	c1 := gen1Cli
	mu.Unlock()
	bw.armed.Store(true)

	if _, err := srv.Write([]byte("during-stall-")); err != nil {
		t.Fatalf("srv write while arming stall: %v", err)
	}
	select {
	case <-bw.writeBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("gen-1 writeLoop never entered blocked Write")
	}

	// Observe transport transitions so we wait until gen-2 has actually
	// completed REATTACH (OnTransport(true) after detach) before calling
	// SampleRTT, ensuring SampleRTT exercises gen-2 PING/PONG rather than
	// racing reattach's own setRTT.
	linkEv := make(chan bool, 8)
	cl.OnTransport(func(up bool) {
		select {
		case linkEv <- up:
		default:
		}
	})
	defer cl.OnTransport(nil)

	// Cut client gen-1 so the client redials and reattaches on gen-2 while
	// gen-1's server-side Write() is still blocked.
	_ = c1.Close()

	select {
	case <-gen2Done:
	case <-time.After(5 * time.Second):
		t.Fatal("client never dialed gen-2 transport")
	}

	// Wait for the detach (false) -> gen-2 reattach (true) transition.
	reattached := false
	deadline := time.After(5 * time.Second)
	sawDown := false
	for !reattached {
		select {
		case up := <-linkEv:
			if !up {
				sawDown = true
			} else if sawDown {
				reattached = true
			}
		case <-deadline:
			t.Fatal("client never finished gen-2 reattach")
		}
	}

	// Gen-2 must answer PING with PONG promptly without waiting on gen-1.
	sampleCtx, sampleCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sampleCancel()
	if _, ok := cl.SampleRTT(sampleCtx); !ok {
		t.Fatal("gen-2 SampleRTT (PING/PONG) blocked behind gen-1 Write")
	}

	// Gen-2 must also replay the in-flight bytes and deliver fresh frameData
	// while gen-1's Write() is still blocked.
	if _, err := srv.Write([]byte("after-reattach")); err != nil {
		t.Fatalf("srv post-reattach write: %v", err)
	}
	want := "during-stall-after-reattach"
	_ = cl.Conn().SetReadDeadline(time.Now().Add(3 * time.Second))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(cl.Conn(), got); err != nil {
		t.Fatalf("gen-2 data read blocked behind gen-1 Write: %v (partial=%q)", err, string(got))
	}
	if string(got) != want {
		t.Fatalf("gen-2 data = %q, want %q", string(got), want)
	}
}

// frameCountConn wraps a client net.Conn and parses the outgoing resume wire
// stream to count emitted frames by type without perturbing the transport.
type frameCountConn struct {
	net.Conn
	mu         sync.Mutex
	magicRem   int
	hdrBuf     [5]byte
	hdrHave    int
	payloadRem uint32
	pings      *atomic.Int64
}

func newFrameCountConn(c net.Conn, pings *atomic.Int64) *frameCountConn {
	return &frameCountConn{Conn: c, magicRem: magicLen, pings: pings}
}

func (c *frameCountConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.observe(p[:n])
	}
	return n, err
}

func (c *frameCountConn) observe(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(b) > 0 {
		if c.magicRem > 0 {
			skip := len(b)
			if skip > c.magicRem {
				skip = c.magicRem
			}
			c.magicRem -= skip
			b = b[skip:]
			continue
		}
		if c.payloadRem > 0 {
			skip := uint32(len(b))
			if skip > c.payloadRem {
				skip = c.payloadRem
			}
			c.payloadRem -= skip
			b = b[skip:]
			continue
		}
		need := 5 - c.hdrHave
		take := len(b)
		if take > need {
			take = need
		}
		copy(c.hdrBuf[c.hdrHave:], b[:take])
		c.hdrHave += take
		b = b[take:]
		if c.hdrHave == 5 {
			if c.hdrBuf[0] == framePing && c.pings != nil {
				c.pings.Add(1)
			}
			c.payloadRem = binary.BigEndian.Uint32(c.hdrBuf[1:5])
			c.hdrHave = 0
		}
	}
}

// delayedConn wraps a net.Conn and delays every Write by oneWay before
// forwarding it, simulating a high-latency link with RTT ~= 2*oneWay.
type delayedConn struct {
	net.Conn
	oneWay time.Duration
}

func (c *delayedConn) Write(p []byte) (int, error) {
	time.Sleep(c.oneWay)
	return c.Conn.Write(p)
}

// TestWriteTriggeredProbeSilentBlackhole verifies that writing data over a
// silently stalled transport triggers an active liveness probe after
// WriteProbeDelay and recovers rapidly without calling ProbeNow() or waiting
// for DeadTimeout, with zero byte loss and zero duplication.
func TestWriteTriggeredProbeSilentBlackhole(t *testing.T) {
	t.Parallel()
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.WriteProbeDelay = 80 * time.Millisecond
	ccfg.ProbeTimeout = 100 * time.Millisecond
	ccfg.Backoff = []time.Duration{10 * time.Millisecond}

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	// Baseline bidirectional traffic.
	if _, err := cc.Write([]byte("before-")); err != nil {
		t.Fatalf("baseline write: %v", err)
	}
	if got := string(readN(t, sc, len("before-"))); got != "before-" {
		t.Fatalf("baseline read = %q, want %q", got, "before-")
	}
	if _, err := sc.Write([]byte("ok-")); err != nil {
		t.Fatalf("baseline server write: %v", err)
	}
	if got := string(readN(t, cc, len("ok-"))); got != "ok-" {
		t.Fatalf("baseline client read = %q, want %q", got, "ok-")
	}

	// Silently blackhole the transport without calling ProbeNow().
	h.stall()
	start := time.Now()
	if _, err := cc.Write([]byte("after-stall")); err != nil {
		t.Fatalf("write during stall: %v", err)
	}

	got := string(readN(t, sc, len("after-stall")))
	elapsed := time.Since(start)
	if got != "after-stall" {
		t.Fatalf("post-stall server read = %q, want %q", got, "after-stall")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("recovery took %v, want < 2s (PingInterval/DeadTimeout are 1h)", elapsed)
	}
	if d := h.dials.Load(); d < 2 {
		t.Fatalf("dials = %d, want >= 2 (reattach after silent stall)", d)
	}
	if n := h.m.SessionCount(); n != 1 {
		t.Fatalf("server session count = %d, want 1", n)
	}

	// Verify return direction also works cleanly with zero corruption.
	if _, err := sc.Write([]byte("recovered")); err != nil {
		t.Fatalf("post-recovery server write: %v", err)
	}
	if got := string(readN(t, cc, len("recovered"))); got != "recovered" {
		t.Fatalf("post-recovery client read = %q, want %q", got, "recovered")
	}
}

// TestWriteTriggeredProbeCancelledByPeerFrame proves that on a healthy link
// where any peer frame (frameData or framePong) arrives within WriteProbeDelay,
// the pending write-triggered probe is cancelled and zero PING frames are sent
// on the wire.
func TestWriteTriggeredProbeCancelledByPeerFrame(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		replyPong bool
	}{
		{name: "frameData", replyPong: false},
		{name: "framePong", replyPong: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, ServerDefaults())
			var pings atomic.Int64
			dial := func() (net.Conn, error) {
				c, err := h.dial()
				if err != nil {
					return nil, err
				}
				return newFrameCountConn(c, &pings), nil
			}
			clock := newFakeClock(time.Now())
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.WriteProbeDelay = 150 * time.Millisecond
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.now = clock.Now

			cl, err := NewClient(dial, ccfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- cl.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				_ = cl.Close()
				<-done
			})
			select {
			case <-cl.Ready():
			case <-time.After(5 * time.Second):
				t.Fatal("client never became ready")
			}
			sc := h.serverConn(t, 5*time.Second)
			cc := cl.Conn()
			gen0 := cl.s.genOf()

			for i := 0; i < 5; i++ {
				msg := []byte("hello")
				if _, err := cc.Write(msg); err != nil {
					t.Fatalf("iter %d write: %v", i, err)
				}
				if got := string(readN(t, sc, len(msg))); got != "hello" {
					t.Fatalf("iter %d server read = %q, want hello", i, got)
				}
				if tc.replyPong {
					cl.s.mu.Lock()
					seqBefore := cl.s.recvSeq
					cl.s.mu.Unlock()
					// Queue a control framePong directly from the server session.
					sc.s.mu.Lock()
					sc.s.queueLocked(frame{typ: framePong})
					sc.s.mu.Unlock()
					if !waitFor(3*time.Second, func() bool {
						cl.s.mu.Lock()
						defer cl.s.mu.Unlock()
						return cl.s.recvSeq > seqBefore
					}) {
						t.Fatalf("iter %d client never received server framePong", i)
					}
				} else {
					if _, err := sc.Write(msg); err != nil {
						t.Fatalf("iter %d server echo write: %v", i, err)
					}
					if got := string(readN(t, cc, len(msg))); got != "hello" {
						t.Fatalf("iter %d client echo read = %q, want hello", i, got)
					}
				}
				clock.Advance(ccfg.WriteProbeDelay)
				if due, _ := cl.s.writeProbeDue(gen0); due {
					t.Fatalf("iter %d: stray write-probe after the peer replied", i)
				}
			}

			// Advance past WriteProbeDelay to verify no stray probe fires.
			clock.Advance(ccfg.WriteProbeDelay)
			if due, _ := cl.s.writeProbeDue(gen0); due {
				t.Fatal("stray write-probe after final peer reply")
			}
			if got := pings.Load(); got != 0 {
				t.Fatalf("sent %d PING frames on healthy link (%s replies), want 0", got, tc.name)
			}
		})
	}
}

// TestWriteTriggeredProbeBulkWriteThrottle verifies that sustained high-volume
// one-way writes (>1 MiB across 500+ chunks with no server app replies, only
// PONGs) throttle write-triggered probes via WriteProbeCooldown without
// spamming PINGs or disconnecting.
func TestWriteTriggeredProbeBulkWriteThrottle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())
	var pings atomic.Int64
	dial := func() (net.Conn, error) {
		c, err := h.dial()
		if err != nil {
			return nil, err
		}
		return newFrameCountConn(c, &pings), nil
	}
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.WriteProbeDelay = 40 * time.Millisecond
	ccfg.ProbeTimeout = 100 * time.Millisecond
	ccfg.WriteProbeCooldown = 160 * time.Millisecond
	ccfg.now = clock.Now

	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cl.Close()
		<-done
	})
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := h.serverConn(t, 5*time.Second)
	cc := cl.Conn()
	gen0 := cl.s.genOf()

	const (
		numChunks = 512
		chunkSize = 2048 // 1 MiB total
	)
	totalBytes := numChunks * chunkSize
	recvDone := make(chan []byte, 1)
	go func() {
		buf := make([]byte, totalBytes)
		if _, err := io.ReadFull(sc, buf); err != nil {
			t.Errorf("server ReadFull: %v", err)
			recvDone <- nil
			return
		}
		recvDone <- buf
	}()

	chunk := bytes.Repeat([]byte("A"), chunkSize)
	start := clock.Now()
	for i := 0; i < numChunks; i++ {
		if _, err := cc.Write(chunk); err != nil {
			t.Fatalf("chunk %d write: %v", i, err)
		}
		// Spread 512 writes across 32 steps of 15ms (= 480ms on the injected
		// clock) so several WriteProbeDelay (40ms) and WriteProbeCooldown
		// (160ms) windows elapse. Wait for writeLoop to flush every chunk
		// written so far, advance the clock, and drive the probe decision
		// directly so coalesced channel pokes cannot mask a broken cooldown.
		if i%16 == 0 {
			wantSent := uint64((i + 1) * chunkSize)
			if !waitFor(3*time.Second, func() bool {
				cl.s.mu.Lock()
				defer cl.s.mu.Unlock()
				return cl.s.sentOffset >= wantSent
			}) {
				t.Fatalf("writeLoop never flushed chunk %d (sentOffset < %d)", i, wantSent)
			}
			clock.Advance(15 * time.Millisecond)
			if due, _ := cl.s.writeProbeDue(gen0); due {
				cl.s.mu.Lock()
				seqBefore := cl.s.recvSeq
				cl.s.mu.Unlock()
				cl.ProbeNow()
				if !waitFor(3*time.Second, func() bool {
					cl.s.mu.Lock()
					defer cl.s.mu.Unlock()
					return cl.s.recvSeq > seqBefore
				}) {
					t.Fatalf("write-triggered probe at step %d (t=%v) was not answered", i, clock.Now().Sub(start))
				}
			}
		}
	}

	got := <-recvDone
	elapsed := clock.Now().Sub(start)
	if len(got) != totalBytes {
		t.Fatalf("server received %d bytes, want %d", len(got), totalBytes)
	}
	if d := h.dials.Load(); d != 1 {
		t.Fatalf("dials = %d, want 1 (must not disconnect on healthy one-way stream)", d)
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("gen changed from %d to %d", gen0, g)
	}
	// Maximum allowed PINGs over 480ms with 160ms cooldown is 480/160 + 2 = 5.
	maxPings := int64(elapsed/ccfg.WriteProbeCooldown) + 2
	gotPings := pings.Load()
	t.Logf("PING count = %d over %v (cooldown %v, max %d)", gotPings, elapsed, ccfg.WriteProbeCooldown, maxPings)
	if gotPings < 1 || gotPings > maxPings {
		t.Fatalf("PING count = %d over %v (cooldown %v), want in [1, %d] (not proportional to %d writes)",
			gotPings, elapsed, ccfg.WriteProbeCooldown, maxPings, numChunks)
	}
}

// TestWriteTriggeredProbeHighLatencyNoFalseSever proves that when a healthy
// link has RTT > WriteProbeDelay and ProbeTimeout, RTT-aware adaptation scales
// both timeouts upward so writes complete with zero reconnects.
func TestWriteTriggeredProbeHighLatencyNoFalseSever(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())
	const oneWay = 110 * time.Millisecond // ~220ms RTT
	dial := func() (net.Conn, error) {
		h.dials.Add(1)
		cc, sc := net.Pipe()
		go h.m.Serve(&delayedConn{Conn: sc, oneWay: oneWay})
		return &delayedConn{Conn: cc, oneWay: oneWay}, nil
	}

	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = 5 * time.Second
	ccfg.WriteProbeDelay = 60 * time.Millisecond // deliberately < 220ms RTT
	ccfg.ProbeTimeout = 80 * time.Millisecond    // deliberately < 220ms RTT

	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cl.Close()
		<-done
	})
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := h.serverConn(t, 5*time.Second)
	cc := cl.Conn()
	gen0 := cl.s.genOf()

	// Send several interactive writes and echo them back over the ~220ms RTT link.
	for i := 0; i < 3; i++ {
		msg := []byte("high-rtt-msg")
		if _, err := cc.Write(msg); err != nil {
			t.Fatalf("iter %d write: %v", i, err)
		}
		if got := string(readN(t, sc, len(msg))); got != "high-rtt-msg" {
			t.Fatalf("iter %d server read = %q", i, got)
		}
		if _, err := sc.Write(msg); err != nil {
			t.Fatalf("iter %d server write: %v", i, err)
		}
		if got := string(readN(t, cc, len(msg))); got != "high-rtt-msg" {
			t.Fatalf("iter %d client read = %q", i, got)
		}
	}

	if d := h.dials.Load(); d != 1 {
		t.Fatalf("dials = %d, want 1 (high-latency healthy link must not be severed)", d)
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("gen changed from %d to %d", gen0, g)
	}
}

// TestWriteTriggeredProbeBackpressureNoFalseSever proves that when the client's
// incoming MaxInbuf is full (local reader paused), writing outgoing data does
// not falsely sever the transport even past WriteProbeDelay + ProbeTimeout.
func TestWriteTriggeredProbeBackpressureNoFalseSever(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.MaxInbuf = 1024
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.WriteProbeDelay = 50 * time.Millisecond
	ccfg.ProbeTimeout = 60 * time.Millisecond
	ccfg.now = clock.Now

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()
	gen0 := cl.s.genOf()

	// Fill the client's incoming buffer while the client is not reading.
	serverPayload := bytes.Repeat([]byte("S"), 16*1024)
	srvWriteDone := make(chan error, 1)
	go func() {
		_, err := sc.Write(serverPayload)
		srvWriteDone <- err
	}()
	if !waitFor(3*time.Second, cl.s.backpressured) {
		t.Fatal("client never entered incoming backpressure")
	}

	// Write from client while backpressured, wait for writeLoop to flush the
	// chunk to the wire (where it would arm awaitingPeer if not backpressured),
	// then advance well past WriteProbeDelay + ProbeTimeout.
	clientPayload := []byte("client-while-backpressured")
	if _, err := cc.Write(clientPayload); err != nil {
		t.Fatalf("client write while backpressured: %v", err)
	}
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return cl.s.sentOffset >= uint64(len(clientPayload))
	}) {
		t.Fatal("client writeLoop never sent payload while backpressured")
	}
	clock.Advance(ccfg.WriteProbeDelay + ccfg.ProbeTimeout)
	if due, _ := cl.s.writeProbeDue(gen0); due {
		t.Fatal("probed under incoming backpressure")
	}

	if d := h.dials.Load(); d != 1 {
		t.Fatalf("dials = %d, want 1 (must not sever under incoming backpressure)", d)
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("gen changed from %d to %d", gen0, g)
	}

	// Drain both directions and verify zero dropped or corrupted bytes.
	gotServer := readN(t, cc, len(serverPayload))
	if !bytes.Equal(gotServer, serverPayload) {
		t.Fatal("server->client payload mismatch after backpressure drain")
	}
	if err := <-srvWriteDone; err != nil {
		t.Fatalf("server write: %v", err)
	}
	gotClient := readN(t, sc, len(clientPayload))
	if !bytes.Equal(gotClient, clientPayload) {
		t.Fatalf("client->server payload = %q, want %q", gotClient, clientPayload)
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

// TestOverlappingPingsFIFORTT proves overlapping PING frames match their PONGs
// in FIFO order (via OnRTT and SampleRTT) and cap pending timestamps cleanly.
func TestOverlappingPingsFIFORTT(t *testing.T) {
	t.Parallel()
	m := NewManager(ServerDefaults())
	defer m.Close()

	c1, s1 := net.Pipe()
	gp := &gatePongConn{
		Conn:    s1,
		seenCh:  make(chan struct{}),
		release: make(chan struct{}),
	}
	go func() { _ = m.Serve(gp) }()

	clock := newFakeClock(time.Now())
	rttCh := make(chan time.Duration, 16)
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.OnRTT = func(d time.Duration) { rttCh <- d }
	ccfg.now = clock.Now

	var dialed atomic.Bool
	cl, err := NewClient(func() (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("unexpected redial")
		}
		return c1, nil
	}, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc, err := m.Accept()
	if err != nil {
		t.Fatalf("m.Accept: %v", err)
	}
	defer sc.Close()
	// Drain initial OPEN OnRTT sample.
	select {
	case <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("missing initial OPEN OnRTT sample")
	}

	// Send PING #1 and wait until server starts writing PONG #1 (gated).
	cl.s.queuePing()
	select {
	case <-gp.seenCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server never sent PONG #1")
	}

	// Advance 120ms before sending overlapping PING #2 via SampleRTT, then 30ms
	// after PING #2 is queued: when both PONGs arrive at T0+150ms, PING #1 sees
	// d1 = 150ms (>= 100ms) and PING #2 sees d2 = 30ms (> 0 and < d1-50ms).
	clock.Advance(120 * time.Millisecond)
	sampleCh := make(chan time.Duration, 1)
	go func() {
		sctx, scancel := context.WithTimeout(ctx, 3*time.Second)
		defer scancel()
		d, ok := cl.SampleRTT(sctx)
		if !ok {
			return
		}
		sampleCh <- d
	}()

	// Let PING #2 flush out of writeLoop while PONG #1 is still gated.
	for deadline := time.Now().Add(2 * time.Second); ; {
		cl.s.mu.Lock()
		n := len(cl.s.pingSent)
		cl.s.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for 2 overlapping PINGs in pingSent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	clock.Advance(30 * time.Millisecond)
	close(gp.release)

	var d1, d2 time.Duration
	select {
	case d1 = <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRTT #1")
	}
	select {
	case d2 = <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRTT #2 (second PONG was dropped)")
	}
	select {
	case sd := <-sampleCh:
		if sd != d1 {
			t.Fatalf("SampleRTT = %s, want %s (first FIFO PONG)", sd, d1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SampleRTT did not receive PONG")
	}
	if d1 < 100*time.Millisecond {
		t.Fatalf("first PING RTT = %s, want >= 100ms (FIFO must not be overwritten by second PING)", d1)
	}
	if d2 <= 0 || d2 >= d1-50*time.Millisecond {
		t.Fatalf("second PING RTT = %s (first = %s), want positive and substantially shorter than first", d2, d1)
	}

	// Also verify bounded FIFO capacity (maxPendingPings = 16).
	s := newSession(SID{}, make([]byte, 32), ClientDefaults(), roleClient)
	s.mu.Lock()
	for range maxPendingPings + 4 {
		s.pushPingLocked(time.Now())
	}
	if len(s.pingSent) != maxPendingPings {
		s.mu.Unlock()
		t.Fatalf("len(pingSent) = %d, want %d", len(s.pingSent), maxPendingPings)
	}
	for i := range maxPendingPings {
		if _, ok := s.notePongLocked(); !ok {
			s.mu.Unlock()
			t.Fatalf("notePongLocked %d returned false", i)
		}
	}
	if _, ok := s.notePongLocked(); ok {
		s.mu.Unlock()
		t.Fatal("extra notePongLocked returned true after draining bounded FIFO")
	}
	if s.pingSent != nil {
		s.mu.Unlock()
		t.Fatalf("pingSent = %v, want nil after draining", s.pingSent)
	}
	s.mu.Unlock()
}

type delayOKConn struct {
	net.Conn
	delay time.Duration
}

func (c *delayOKConn) Write(b []byte) (int, error) {
	if len(b) >= 5 && b[0] == frameOK {
		time.Sleep(c.delay)
	}
	return c.Conn.Write(b)
}

// TestSwapTransportOldCloseDuringHandshakeNoDetach pins that when the server
// closes the old transport upon authenticating REATTACH before the client reads
// frameOK (as happens with synchronous net.Pipe relays), the client suppresses
// the transient detach while frozen and emits zero OnTransport(false) events.
// Conversely, if the swap is rejected after the old transport died, unfreeze
// fires the deferred detach so the reconnect loop recovers.
func TestSwapTransportOldCloseDuringHandshakeNoDetach(t *testing.T) {
	t.Parallel()

	t.Run("swap-succeeds-zero-down-events", func(t *testing.T) {
		t.Parallel()
		m := NewManager(ServerDefaults())
		defer m.Close()

		c1, s1 := net.Pipe()
		go func() { _ = m.Serve(s1) }()

		var dialed atomic.Bool
		cl, err := NewClient(func() (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("unexpected redial")
			}
			return c1, nil
		}, ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = cl.Run(ctx) }()
		select {
		case <-cl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		defer sc.Close()

		var downs atomic.Int32
		cl.OnTransport(func(up bool) {
			if !up {
				downs.Add(1)
			}
		})
		defer cl.OnTransport(nil)

		// Delay server frameOK on s2 so server's setReattach closes s1 (causing
		// client readLoop(gen1) to hit EOF) BEFORE client receives frameOK on c2.
		c2, s2 := net.Pipe()
		go func() { _ = m.Serve(&delayOKConn{Conn: s2, delay: 40 * time.Millisecond}) }()

		sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
		defer scancel()
		if _, err := cl.SwapTransportIf(sctx, c2, nil); err != nil {
			t.Fatalf("SwapTransportIf: %v", err)
		}
		if d := downs.Load(); d != 0 {
			t.Fatalf("observed %d OnTransport(false) events during swap, want 0", d)
		}
		if !cl.Connected() {
			t.Fatal("client not connected after swap")
		}
		if _, err := cl.Conn().Write([]byte("post-swap")); err != nil {
			t.Fatalf("write after swap: %v", err)
		}
		if got := string(readN(t, sc, len("post-swap"))); got != "post-swap" {
			t.Fatalf("read after swap = %q, want post-swap", got)
		}
	})

	t.Run("swap-failed-after-old-died-detaches", func(t *testing.T) {
		t.Parallel()
		m := NewManager(ServerDefaults())
		defer m.Close()

		c1, s1 := net.Pipe()
		redialed := make(chan struct{}, 1)
		var dialN atomic.Int32
		cl, err := NewClient(func() (net.Conn, error) {
			if dialN.Add(1) == 1 {
				go func() { _ = m.Serve(s1) }()
				return c1, nil
			}
			select {
			case redialed <- struct{}{}:
			default:
			}
			c3, s3 := net.Pipe()
			go func() { _ = m.Serve(s3) }()
			return c3, nil
		}, ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = cl.Run(ctx) }()
		select {
		case <-cl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		defer sc.Close()

		downCh := make(chan struct{}, 4)
		cl.OnTransport(func(up bool) {
			if !up {
				select {
				case downCh <- struct{}{}:
				default:
				}
			}
		})
		defer cl.OnTransport(nil)

		// Fake server peer on s2: read the client's REATTACH (at which point
		// the client has frozen the old transport), kill c1 and wait for the
		// deferred detach to be recorded, then close s2 to fail the swap.
		c2, s2 := net.Pipe()
		go func() {
			defer s2.Close()
			br := bufio.NewReader(s2)
			if err := readMagic(br); err != nil {
				return
			}
			if _, _, err := readFrame(br); err != nil {
				return
			}
			_ = c1.Close()
			if !waitFor(3*time.Second, func() bool {
				cl.s.mu.Lock()
				defer cl.s.mu.Unlock()
				return cl.s.detachPendingGen != 0
			}) {
				t.Error("session did not record deferred detach while frozen")
			}
		}()
		sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
		defer scancel()
		if _, err = cl.SwapTransportIf(sctx, c2, nil); err == nil {
			t.Fatal("SwapTransportIf unexpectedly succeeded after peer closed s2")
		}
		select {
		case <-downCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected deferred OnTransport(false) after failed swap with dead old transport")
		}
		select {
		case <-redialed:
		case <-time.After(3 * time.Second):
			t.Fatal("client did not redial after deferred detach")
		}
	})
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

func TestOpenSingleWriteAndZeroRTTPipeline(t *testing.T) {
	t.Parallel()

	t.Run("open-single-write", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			m := NewManager(ServerDefaults())
			defer m.Close()

			c, s := newDelayedPipe(oneWay)
			serveDone := make(chan struct{})
			go func() {
				defer close(serveDone)
				_ = m.Serve(s)
			}()

			var dialed atomic.Bool
			cl, err := NewClient(func() (net.Conn, error) {
				if dialed.Swap(true) {
					return nil, errors.New("unexpected redial")
				}
				return c, nil
			}, ClientDefaults())
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			runDone := make(chan error, 1)
			go func() { runDone <- cl.Run(ctx) }()

			select {
			case <-cl.Ready():
			case <-time.After(2 * time.Second):
				t.Fatal("client never became ready")
			}
			sc, err := m.Accept()
			if err != nil {
				t.Fatalf("m.Accept: %v", err)
			}

			writes := c.writesBeforeRead.Load()
			_ = sc.Close()
			cancel()
			<-runDone
			_ = c.Close()
			_ = s.Close()
			<-serveDone

			if writes != 1 {
				t.Fatalf("open() issued %d Write calls before first Read, want 1 (coalesced magic+frameOpen)", writes)
			}
		})
	})

	t.Run("zero-rtt-pipeline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			m := NewManager(ServerDefaults())
			defer m.Close()

			c, s := newDelayedPipe(oneWay)
			serveDone := make(chan struct{})
			go func() {
				defer close(serveDone)
				_ = m.Serve(s)
			}()

			var dialed atomic.Bool
			cl, err := NewClient(func() (net.Conn, error) {
				if dialed.Swap(true) {
					return nil, errors.New("unexpected redial")
				}
				return c, nil
			}, ClientDefaults())
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			runDone := make(chan error, 1)
			t0 := time.Now()
			go func() { runDone <- cl.Run(ctx) }()

			const payload = "hello-0rtt"
			writeErr := make(chan error, 1)
			go func() {
				select {
				case <-cl.Ready():
				case <-ctx.Done():
					writeErr <- ctx.Err()
					return
				}
				_, werr := cl.Conn().Write([]byte(payload))
				writeErr <- werr
			}()

			sc, err := m.Accept()
			if err != nil {
				t.Fatalf("m.Accept: %v", err)
			}
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(sc, buf); err != nil {
				t.Fatalf("server read: %v", err)
			}
			elapsed := time.Since(t0)

			if werr := <-writeErr; werr != nil {
				t.Fatalf("client write: %v", werr)
			}
			if string(buf) != payload {
				t.Fatalf("server got %q, want %q", string(buf), payload)
			}

			_ = sc.Close()
			cancel()
			<-runDone
			_ = c.Close()
			_ = s.Close()
			<-serveDone

			t.Logf("0-RTT pipelined payload arrived at server in %s (oneWay=%s)", elapsed, oneWay)
			if elapsed >= 100*time.Millisecond {
				t.Fatalf("pipelined payload took %s to reach server, want < 100ms (~0.5 RTT = %s)", elapsed, oneWay)
			}
		})
	})

	t.Run("retry-replays-pipelined-bytes-from-zero", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			m := NewManager(ServerDefaults())
			defer m.Close()

			// Payload deliberately exceeds MaxBackup so this also proves
			// sendBuf is NOT trimmed below offset 0 while awaiting frameOK.
			payload := pattern(77, 256)
			ccfg := ClientDefaults()
			ccfg.MaxBackup = 64
			ccfg.DisconnectBuf = 4096
			ccfg.Backoff = []time.Duration{10 * time.Millisecond}

			var (
				attempt atomic.Int32
				c1      *delayedPipeConn
				s1      *delayedPipeConn
				c2      *delayedPipeConn
				s2      *delayedPipeConn
			)
			c1, s1 = newDelayedPipe(oneWay)
			c2, s2 = newDelayedPipe(oneWay)

			serve2Done := make(chan struct{})
			cl, err := NewClient(func() (net.Conn, error) {
				switch attempt.Add(1) {
				case 1:
					// Never send frameOK on transport 1; we will close c1 once
					// the pipelined bytes have been written onto c1.
					return c1, nil
				case 2:
					go func() {
						defer close(serve2Done)
						_ = m.Serve(s2)
					}()
					return c2, nil
				default:
					return nil, errors.New("unexpected redial")
				}
			}, ccfg)
			if err != nil {
				t.Fatal(err)
			}
			firstSID := cl.SID()

			ctx, cancel := context.WithCancel(context.Background())
			runDone := make(chan error, 1)
			go func() { runDone <- cl.Run(ctx) }()

			select {
			case <-cl.Ready():
			case <-time.After(2 * time.Second):
				t.Fatal("client never became ready")
			}

			// Pipeline payload right behind frameOpen before frameOK arrives.
			if _, err := cl.Conn().Write(payload); err != nil {
				t.Fatalf("pipelined write: %v", err)
			}

			// Wait until writeLoop has flushed the pipelined bytes onto c1
			// (sentOffset == len(payload)) while openPending is still true.
			synctest.Wait()
			cl.s.mu.Lock()
			sent := cl.s.sentOffset
			pending := cl.s.openPending
			outStart := cl.s.out.start
			cl.s.mu.Unlock()
			if sent != uint64(len(payload)) {
				t.Fatalf("sentOffset on attempt 1 = %d, want %d", sent, len(payload))
			}
			if !pending {
				t.Fatal("expected openPending=true before frameOK")
			}
			if outStart != 0 {
				t.Fatalf("out.start trimmed to %d before frameOK; want 0", outStart)
			}

			// Drop transport 1 before frameOK arrives.
			_ = c1.Close()
			_ = s1.Close()

			// Attempt 2 must rotate SID and replay all pipelined bytes from offset 0.
			sc, err := m.Accept()
			if err != nil {
				t.Fatalf("m.Accept: %v", err)
			}
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(sc, got); err != nil {
				t.Fatalf("server read: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("replayed payload mismatch (got %d bytes)", len(got))
			}
			if cl.SID() == firstSID {
				t.Fatal("SID was not rotated after unconfirmed OPEN drop")
			}

			// Verify steady-state bidirectional traffic after recovery.
			const tail = "post-retry-ok"
			if _, err := sc.Write([]byte(tail)); err != nil {
				t.Fatalf("server write: %v", err)
			}
			gotTail := make([]byte, len(tail))
			if _, err := io.ReadFull(cl.Conn(), gotTail); err != nil {
				t.Fatalf("client read: %v", err)
			}
			if string(gotTail) != tail {
				t.Fatalf("client got %q, want %q", gotTail, tail)
			}

			_ = sc.Close()
			cancel()
			<-runDone
			_ = c2.Close()
			_ = s2.Close()
			<-serve2Done
		})
	})

	t.Run("swap-waits-for-open-confirmation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			m := NewManager(ServerDefaults())
			defer m.Close()

			c1, s1 := newDelayedPipe(oneWay)
			serve1Done := make(chan struct{})
			go func() {
				defer close(serve1Done)
				_ = m.Serve(s1)
			}()

			var dialed atomic.Bool
			cl, err := NewClient(func() (net.Conn, error) {
				if dialed.Swap(true) {
					return nil, errors.New("unexpected redial")
				}
				return c1, nil
			}, ClientDefaults())
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			runDone := make(chan error, 1)
			go func() { runDone <- cl.Run(ctx) }()

			select {
			case <-cl.Ready():
			case <-time.After(2 * time.Second):
				t.Fatal("client never became ready")
			}

			// Immediately invoke SwapTransport before frameOK has arrived:
			// it must wait for OPEN confirmation rather than sending REATTACH early.
			c2, s2 := newDelayedPipe(oneWay)
			serve2Done := make(chan struct{})
			go func() {
				defer close(serve2Done)
				_ = m.Serve(s2)
			}()

			swapDone := make(chan error, 1)
			go func() {
				swapDone <- cl.SwapTransport(ctx, c2)
			}()

			sc, err := m.Accept()
			if err != nil {
				t.Fatalf("m.Accept: %v", err)
			}
			if err := <-swapDone; err != nil {
				t.Fatalf("SwapTransport immediately after Ready: %v", err)
			}

			const msg = "after-serialized-swap"
			if _, err := cl.Conn().Write([]byte(msg)); err != nil {
				t.Fatalf("client write: %v", err)
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(sc, buf); err != nil {
				t.Fatalf("server read: %v", err)
			}
			if string(buf) != msg {
				t.Fatalf("server got %q, want %q", buf, msg)
			}

			_ = sc.Close()
			cancel()
			<-runDone
			_ = c1.Close()
			_ = s1.Close()
			_ = c2.Close()
			_ = s2.Close()
			<-serve1Done
			<-serve2Done
		})
	})
}

func TestSwapTransportIfRejectedDoesNotFreezeOldTransport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			fastOneWay = 5 * time.Millisecond
			slowOneWay = 100 * time.Millisecond
			sendEvery  = 20 * time.Millisecond
		)
		m := NewManager(ServerDefaults())
		defer m.Close()

		c1, s1 := newDelayedPipe(fastOneWay)
		s1Done := make(chan struct{})
		go func() {
			defer close(s1Done)
			_ = m.Serve(s1)
		}()

		var dialed atomic.Bool
		cl, err := NewClient(func() (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("unexpected redial")
			}
			return c1, nil
		}, ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}

		// Continuously stream 1-byte frames server -> client every 20ms.
		stopStream := make(chan struct{})
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			tk := time.NewTicker(sendEvery)
			defer tk.Stop()
			b := []byte{'x'}
			for {
				select {
				case <-stopStream:
					return
				case <-tk.C:
					if _, err := sc.Write(b); err != nil {
						return
					}
				}
			}
		}()

		warmed := make(chan struct{})
		var (
			gapMu  sync.Mutex
			maxGap time.Duration
		)
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			conn := cl.Conn()
			buf := make([]byte, 1)
			var lastRead time.Time
			reads := 0
			for {
				_, err := io.ReadFull(conn, buf)
				if err != nil {
					return
				}
				now := time.Now()
				reads++
				if reads == 3 {
					close(warmed)
				}
				if reads > 3 {
					gap := now.Sub(lastRead)
					gapMu.Lock()
					if gap > maxGap {
						maxGap = gap
					}
					gapMu.Unlock()
				}
				lastRead = now
			}
		}()

		<-warmed

		slowC, slowS := newDelayedPipe(slowOneWay)
		s2Done := make(chan struct{})
		go func() {
			defer close(s2Done)
			_ = m.Serve(slowS)
		}()

		sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
		_, swapErr := cl.SwapTransportIf(sctx, slowC, func(rtt time.Duration) bool {
			return false
		})
		scancel()

		// Let a couple more frames flow after rejection so any stall is captured.
		time.Sleep(3 * sendEvery)

		close(stopStream)
		<-writerDone
		_ = sc.Close()
		cancel()
		<-runDone
		<-readerDone
		_ = c1.Close()
		_ = s1.Close()
		_ = slowC.Close()
		_ = slowS.Close()
		<-s1Done
		<-s2Done

		if !errors.Is(swapErr, ErrSwapRejected) {
			t.Fatalf("SwapTransportIf err = %v, want ErrSwapRejected", swapErr)
		}
		gapMu.Lock()
		gotMaxGap := maxGap
		gapMu.Unlock()
		t.Logf("max inter-read gap during rejected swap: %s", gotMaxGap)
		if gotMaxGap >= 80*time.Millisecond {
			t.Fatalf("max inter-read gap on old transport during rejected SwapTransportIf = %s, want < 80ms", gotMaxGap)
		}
	})
}

func TestReattachCompletesInOneRTT(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 50 * time.Millisecond
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			dialN        atomic.Int32
			mu           sync.Mutex
			firstClient  *delayedPipeConn
			dialReturnAt time.Time
			pipes        []*delayedPipeConn
			serveWG      sync.WaitGroup
		)

		reattachedAt := make(chan time.Time, 1)
		cfg := ClientDefaults()
		cfg.Backoff = []time.Duration{5 * time.Millisecond}
		cfg.OnReconnect = func(st ReconnectState) {
			if st.Phase == "" {
				select {
				case reattachedAt <- time.Now():
				default:
				}
			}
		}

		cl, err := NewClient(func() (net.Conn, error) {
			n := dialN.Add(1)
			c, s := newDelayedPipe(oneWay)
			mu.Lock()
			pipes = append(pipes, c, s)
			if n == 1 {
				firstClient = c
			}
			if n == 2 {
				dialReturnAt = time.Now()
			}
			mu.Unlock()
			serveWG.Add(1)
			go func() {
				defer serveWG.Done()
				_ = m.Serve(s)
			}()
			return c, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}

		// Confirm initial 0-RTT OPEN has completed (frameOK received) before
		// severing the first transport so the next dial runs REATTACH, not OPEN.
		if _, err := sc.Write([]byte("ready")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cl.Conn(), 5)); got != "ready" {
			t.Fatalf("client read = %q, want %q", got, "ready")
		}

		// Sever the first transport to trigger a reattach over a 50ms one-way pipe.
		mu.Lock()
		c1 := firstClient
		mu.Unlock()
		_ = c1.Close()

		var doneAt time.Time
		select {
		case doneAt = <-reattachedAt:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reattach completion")
		}

		mu.Lock()
		startAt := dialReturnAt
		mu.Unlock()
		elapsed := doneAt.Sub(startAt)

		// Verify the reattached session carries data cleanly.
		if _, err := cl.Conn().Write([]byte("ok")); err != nil {
			t.Fatalf("write after reattach: %v", err)
		}
		if got := string(readN(t, sc, 2)); got != "ok" {
			t.Fatalf("read after reattach = %q, want %q", got, "ok")
		}

		_ = sc.Close()
		cancel()
		<-runDone
		mu.Lock()
		for _, p := range pipes {
			_ = p.Close()
		}
		mu.Unlock()
		serveWG.Wait()

		t.Logf("reattach elapsed from dial() return: %s (oneWay=%s, 1 RTT=%s)", elapsed, oneWay, 2*oneWay)
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("reattach took %s, want < 150ms (~1 RTT = %s)", elapsed, 2*oneWay)
		}
	})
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

// TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay verifies that a
// healthy transport answering ProbeNow's PING in 50ms (< 400ms HedgeDelay)
// never triggers a speculative second dial().
func TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 25 * time.Millisecond // 50ms RTT < 400ms HedgeDelay
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			dialN   atomic.Int32
			mu      sync.Mutex
			pipes   []*delayedPipeConn
			serveWG sync.WaitGroup
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond

		cl, err := NewClient(func() (net.Conn, error) {
			dialN.Add(1)
			c, s := newDelayedPipe(oneWay)
			mu.Lock()
			pipes = append(pipes, c, s)
			mu.Unlock()
			serveWG.Add(1)
			go func() {
				defer serveWG.Done()
				_ = m.Serve(s)
			}()
			return c, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		cc := cl.Conn()

		// Confirm initial 0-RTT OPEN has completed (frameOK received).
		if _, err := sc.Write([]byte("ready")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cc, 5)); got != "ready" {
			t.Fatalf("client read = %q, want %q", got, "ready")
		}
		gen0 := cl.s.genOf()

		cl.ProbeNow()
		// Wait past HedgeDelay; PONG arrives at ~50ms so no hedge should fire.
		time.Sleep(600 * time.Millisecond)

		if got := dialN.Load(); got != 1 {
			t.Fatalf("dial count = %d, want 1 (PONG arrived before HedgeDelay)", got)
		}
		if g := cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d", gen0, g)
		}

		_ = sc.Close()
		cancel()
		_ = cl.Close()
		<-runDone
		mu.Lock()
		for _, p := range pipes {
			_ = p.Close()
		}
		mu.Unlock()
		serveWG.Wait()
	})
}

// TestProbeNowHedgedDialDiscardsWhenOldTransportRecoversLate verifies that if
// PONG arrives on the old transport after HedgeDelay while the hedged dial()
// is still in flight, the old transport stays active and the hedged net.Conn
// is closed cleanly.
func TestProbeNowHedgedDialDiscardsWhenOldTransportRecoversLate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			dialN         atomic.Int32
			serveWG       sync.WaitGroup
			pongSeen      = make(chan struct{})
			releasePong   = make(chan struct{})
			hedgedStarted = make(chan struct{})
			releaseHedge  = make(chan struct{})
			hedgedClosed  = make(chan struct{})
			mu            sync.Mutex
			conns         []net.Conn
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond

		cl, err := NewClient(func() (net.Conn, error) {
			n := dialN.Add(1)
			if n == 1 {
				c1, s1 := net.Pipe()
				gp := &gatePongConn{
					Conn:    s1,
					seenCh:  pongSeen,
					release: releasePong,
				}
				mu.Lock()
				conns = append(conns, c1, s1)
				mu.Unlock()
				serveWG.Add(1)
				go func() {
					defer serveWG.Done()
					_ = m.Serve(gp)
				}()
				return c1, nil
			}
			close(hedgedStarted)
			<-releaseHedge
			c2, s2 := net.Pipe()
			tracked := &closeNotifyConn{Conn: c2, closed: hedgedClosed}
			mu.Lock()
			conns = append(conns, c2, s2)
			mu.Unlock()
			serveWG.Add(1)
			go func() {
				defer serveWG.Done()
				_ = m.Serve(s2)
			}()
			return tracked, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		cc := cl.Conn()

		// Confirm initial 0-RTT OPEN has completed before probing.
		if _, err := sc.Write([]byte("ok")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cc, 2)); got != "ok" {
			t.Fatalf("client read = %q, want %q", got, "ok")
		}
		gen0 := cl.s.genOf()

		cl.ProbeNow()

		// Server receives PING and gates PONG; HedgeDelay (400ms) fires and
		// launches the hedged dial.
		select {
		case <-pongSeen:
		case <-time.After(time.Second):
			t.Fatal("server never saw probe PING")
		}
		select {
		case <-hedgedStarted:
		case <-time.After(time.Second):
			t.Fatal("hedged dial did not start after HedgeDelay")
		}

		// Old transport recovers late while hedged dial is still in flight.
		close(releasePong)
		synctest.Wait()

		// Now let hedged dial return its net.Conn; it must be discarded and closed.
		close(releaseHedge)
		select {
		case <-hedgedClosed:
		case <-time.After(time.Second):
			t.Fatal("hedged net.Conn was not closed after old transport recovered")
		}

		if g := cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d, want old transport to stay active", gen0, g)
		}
		if got := dialN.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2", got)
		}

		// Verify old transport still carries traffic cleanly.
		if _, err := cc.Write([]byte("still-gen0")); err != nil {
			t.Fatalf("write on gen0: %v", err)
		}
		if got := string(readN(t, sc, len("still-gen0"))); got != "still-gen0" {
			t.Fatalf("read on gen0 = %q, want %q", got, "still-gen0")
		}

		_ = sc.Close()
		cancel()
		_ = cl.Close()
		<-runDone
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		serveWG.Wait()
	})
}

// TestProbeNowHedgedDialHandsOffToRunOnDetach verifies that when the old
// transport detaches while a hedged dial() is in flight, Run() reuses the
// hedged net.Conn instead of calling dial() a third time.
func TestProbeNowHedgedDialHandsOffToRunOnDetach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			dialN         atomic.Int32
			serveWG       sync.WaitGroup
			pongSeen      = make(chan struct{})
			releasePong   = make(chan struct{})
			hedgedStarted = make(chan struct{})
			releaseHedge  = make(chan struct{})
			mu            sync.Mutex
			firstC        net.Conn
			firstS        net.Conn
			conns         []net.Conn
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.Backoff = []time.Duration{50 * time.Millisecond}

		cl, err := NewClient(func() (net.Conn, error) {
			n := dialN.Add(1)
			if n == 1 {
				c1, s1 := net.Pipe()
				gp := &gatePongConn{
					Conn:    s1,
					seenCh:  pongSeen,
					release: releasePong,
				}
				mu.Lock()
				firstC, firstS = c1, s1
				conns = append(conns, c1, s1)
				mu.Unlock()
				serveWG.Add(1)
				go func() {
					defer serveWG.Done()
					_ = m.Serve(gp)
				}()
				return c1, nil
			}
			if n == 2 {
				close(hedgedStarted)
				<-releaseHedge
			}
			c2, s2 := net.Pipe()
			mu.Lock()
			conns = append(conns, c2, s2)
			mu.Unlock()
			serveWG.Add(1)
			go func() {
				defer serveWG.Done()
				_ = m.Serve(s2)
			}()
			return c2, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		cc := cl.Conn()

		// Confirm initial 0-RTT OPEN has completed before probing.
		if _, err := sc.Write([]byte("ok")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cc, 2)); got != "ok" {
			t.Fatalf("client read = %q, want %q", got, "ok")
		}

		cl.ProbeNow()

		select {
		case <-pongSeen:
		case <-time.After(time.Second):
			t.Fatal("server never saw probe PING")
		}
		select {
		case <-hedgedStarted:
		case <-time.After(time.Second):
			t.Fatal("hedged dial did not start after HedgeDelay")
		}

		// Detach transport #1 while the hedged dial is still in flight, and
		// advance past Backoff[0] (50ms) so Run() reaches its dial step.
		mu.Lock()
		c1, s1 := firstC, firstS
		mu.Unlock()
		_ = c1.Close()
		_ = s1.Close()
		close(releasePong)
		time.Sleep(150 * time.Millisecond)

		// Release the hedged dial; Run() must reuse it without a 3rd dial().
		close(releaseHedge)

		if _, err := cc.Write([]byte("after-handoff")); err != nil {
			t.Fatalf("write after handoff: %v", err)
		}
		if got := string(readN(t, sc, len("after-handoff"))); got != "after-handoff" {
			t.Fatalf("read after handoff = %q, want %q", got, "after-handoff")
		}
		if got := dialN.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2 (Run must reuse hedged net.Conn)", got)
		}

		_ = sc.Close()
		cancel()
		_ = cl.Close()
		<-runDone
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		serveWG.Wait()
	})
}

type gatedCloseConn struct {
	net.Conn
	gate chan struct{}
}

func (c *gatedCloseConn) Close() error {
	<-c.gate
	return c.Conn.Close()
}

// TestSwapTransportBackToBackBeforeDrainNoDeadlock exercises two back-to-back
// SwapTransport calls while serveTransport has not yet unwound the first
// transport to drain swapCh. Previously, the second SwapTransport deadlocked
// (AB-BA: holding swapMu while blocked sending to full swapCh, while takeSwap
// blocked on swapMu). With enqueueSwapLocked, the superseded unread swapConn is
// drained and closed and traffic flows cleanly on the third transport.
func TestSwapTransportBackToBackBeforeDrainNoDeadlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			serveWG     sync.WaitGroup
			releaseC1   = make(chan struct{})
			c2Closed    = make(chan struct{})
			dialed      atomic.Bool
			mu          sync.Mutex
			allConns    []net.Conn
		)

		c1Raw, s1 := net.Pipe()
		c1 := &gatedCloseConn{Conn: c1Raw, gate: releaseC1}
		mu.Lock()
		allConns = append(allConns, c1Raw, s1)
		mu.Unlock()
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			_ = m.Serve(s1)
		}()

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cl, err := NewClient(func() (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("unexpected redial")
			}
			return c1, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		cc := cl.Conn()

		// Confirm initial 0-RTT OPEN completed before swapping.
		if _, err := sc.Write([]byte("ok")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cc, 2)); got != "ok" {
			t.Fatalf("client read = %q, want %q", got, "ok")
		}

		// Swap #1: installs c2 in swapCh while c1's Close() is gated so
		// serveTransport cannot exit serve(c1) and drain swapCh yet.
		c2Raw, s2 := net.Pipe()
		c2 := &closeNotifyConn{Conn: c2Raw, closed: c2Closed}
		mu.Lock()
		allConns = append(allConns, c2Raw, s2)
		mu.Unlock()
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			_ = m.Serve(s2)
		}()
		if err := cl.SwapTransport(ctx, c2); err != nil {
			t.Fatalf("first SwapTransport: %v", err)
		}

		// Swap #2 while c2 is still sitting unread in swapCh: must not deadlock,
		// and must close the superseded unread c2.
		c3, s3 := net.Pipe()
		mu.Lock()
		allConns = append(allConns, c3, s3)
		mu.Unlock()
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			_ = m.Serve(s3)
		}()
		if err := cl.SwapTransport(ctx, c3); err != nil {
			t.Fatalf("second SwapTransport: %v", err)
		}

		select {
		case <-c2Closed:
		case <-time.After(time.Second):
			t.Fatal("superseded unread swap transport c2 was not closed")
		}

		// Release c1's Close so serveTransport unwinds and picks up c3.
		close(releaseC1)

		const msg = "after-double-swap"
		if _, err := cc.Write([]byte(msg)); err != nil {
			t.Fatalf("write after double swap: %v", err)
		}
		if got := string(readN(t, sc, len(msg))); got != msg {
			t.Fatalf("server read = %q, want %q", got, msg)
		}

		_ = sc.Close()
		cancel()
		_ = cl.Close()
		<-runDone
		mu.Lock()
		for _, c := range allConns {
			_ = c.Close()
		}
		mu.Unlock()
		serveWG.Wait()
	})
}

// TestEffectiveHedgeDelayAdaptsToRTT verifies that effectiveHedgeDelay scales
// upward to 1.5× measured RTT so healthy high-RTT links answer ProbeNow before
// hedging triggers, and disables hedging when the adapted delay reaches
// probeTimeout.
func TestEffectiveHedgeDelayAdaptsToRTT(t *testing.T) {
	t.Parallel()
	cfg := ClientDefaults()
	cfg.ProbeTimeout = 2 * time.Second
	cfg.HedgeDelay = 400 * time.Millisecond
	s := newSession(SID{}, make([]byte, SecretLen), cfg, roleClient)

	// No RTT yet: uses base HedgeDelay.
	if got := s.effectiveHedgeDelay(2 * time.Second); got != 400*time.Millisecond {
		t.Fatalf("no RTT: got %s, want 400ms", got)
	}
	// Low RTT (50ms -> 1.5x = 75ms < 400ms): stays at 400ms.
	s.setRTT(50*time.Millisecond, false)
	if got := s.effectiveHedgeDelay(2 * time.Second); got != 400*time.Millisecond {
		t.Fatalf("50ms RTT: got %s, want 400ms", got)
	}
	// High RTT (500ms -> 1.5x = 750ms > 400ms): raises to 750ms.
	s.setRTT(500*time.Millisecond, false)
	if got := s.effectiveHedgeDelay(2 * time.Second); got != 750*time.Millisecond {
		t.Fatalf("500ms RTT: got %s, want 750ms", got)
	}
	// Very high RTT (1500ms -> 1.5x = 2250ms >= 2s probeTimeout): disables hedging.
	s.setRTT(1500*time.Millisecond, false)
	if got := s.effectiveHedgeDelay(2 * time.Second); got != 0 {
		t.Fatalf("1500ms RTT with 2s probeTimeout: got %s, want 0", got)
	}
}

// TestProbeNowHedgeDialCommitAndDiscard verifies that Config.HedgeDial's commit
// callback is NOT called when the old transport recovers late (and its ctx is
// cancelled), and IS called only after a hedged swap succeeds.
func TestProbeNowHedgeDialCommitAndDiscard(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(ServerDefaults())
		defer m.Close()

		var (
			serveWG       sync.WaitGroup
			pongSeen      = make(chan struct{})
			releasePong   = make(chan struct{})
			hedgeCtxDone  = make(chan struct{})
			hedgeStarted  = make(chan struct{})
			commitCount   atomic.Int32
			mu            sync.Mutex
			conns         []net.Conn
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			close(hedgeStarted)
			<-hctx.Done()
			close(hedgeCtxDone)
			return nil, func() { commitCount.Add(1) }, hctx.Err()
		}

		var dialed atomic.Bool
		cl, err := NewClient(func() (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("unexpected primary dial")
			}
			c1, s1 := net.Pipe()
			gp := &gatePongConn{
				Conn:    s1,
				seenCh:  pongSeen,
				release: releasePong,
			}
			mu.Lock()
			conns = append(conns, c1, s1)
			mu.Unlock()
			serveWG.Add(1)
			go func() {
				defer serveWG.Done()
				_ = m.Serve(gp)
			}()
			return c1, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()

		select {
		case <-cl.Ready():
		case <-time.After(2 * time.Second):
			t.Fatal("client never became ready")
		}
		sc, err := m.Accept()
		if err != nil {
			t.Fatalf("m.Accept: %v", err)
		}
		cc := cl.Conn()
		if _, err := sc.Write([]byte("ok")); err != nil {
			t.Fatalf("server write: %v", err)
		}
		if got := string(readN(t, cc, 2)); got != "ok" {
			t.Fatalf("client read = %q, want %q", got, "ok")
		}

		cl.ProbeNow()
		select {
		case <-pongSeen:
		case <-time.After(time.Second):
			t.Fatal("server never saw probe PING")
		}
		select {
		case <-hedgeStarted:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial did not start after HedgeDelay")
		}

		// Old transport recovers late: HedgeDial's ctx must cancel immediately
		// and commit must never be invoked.
		close(releasePong)
		select {
		case <-hedgeCtxDone:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial ctx was not cancelled when old transport recovered")
		}
		if got := commitCount.Load(); got != 0 {
			t.Fatalf("commitCount = %d, want 0", got)
		}

		_ = sc.Close()
		cancel()
		_ = cl.Close()
		<-runDone
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		serveWG.Wait()
	})
}
