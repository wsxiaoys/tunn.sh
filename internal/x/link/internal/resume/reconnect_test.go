package resume

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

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

// TestGraceTTLExpiry checks that a detached session is reaped after its grace
// window and that a blocked writer is released.
func TestGraceTTLExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
		synctest.Wait()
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
	})
}

// TestPreAuthGraceTTLExpiry verifies that a detached session without an
// attached owner (pre-SSH authentication) is reaped after PreAuthGraceTTL
// rather than holding a slot for the full 15m GraceTTL, while an authenticated
// session (owner attached) survives past the pre-auth window and reattaches.
func TestPreAuthGraceTTLExpiry(t *testing.T) {
	t.Parallel()
	t.Run("unauthenticated_reaped_and_slot_reusable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			scfg := ServerDefaults()
			scfg.MaxSessions = 1

			ccfg := ClientDefaults()
			ccfg.GraceTTL = time.Hour

			h, cl1, sc1, cancel1 := connect(t, scfg, ccfg)
			if got := h.m.SessionCount(); got != 1 {
				t.Fatalf("SessionCount after connect = %d, want 1", got)
			}

			// Transport drops before AttachOwner is ever called.
			h.setOffline(true)
			h.cut()
			synctest.Wait()

			// Advance virtual time past DefaultPreAuthGraceTTL (5s) plus the
			// default reaper cadence (<= 15s total, far sooner than
			// DefaultGraceTTL = 15m).
			time.Sleep(2 * DefaultPreAuthGraceTTL)
			synctest.Wait()

			if got := h.m.SessionCount(); got != 0 {
				t.Fatalf("SessionCount after pre-auth grace = %d, want 0", got)
			}
			_ = sc1.SetReadDeadline(time.Now().Add(time.Second))
			var buf [16]byte
			_, err := sc1.Read(buf[:])
			if !errors.Is(err, ErrGraceExpired) {
				t.Fatalf("read on reaped pre-auth session = %v, want ErrGraceExpired", err)
			}

			cancel1()
			_ = cl1.Close()

			// The single MaxSessions=1 slot is now free for a new session.
			h.setOffline(false)
			cl2, err := NewClient(h.dial, ccfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx2, cancel2 := context.WithCancel(context.Background())
			go cl2.Run(ctx2)
			t.Cleanup(func() {
				cancel2()
				_ = cl2.Close()
			})
			select {
			case <-cl2.Ready():
			case <-time.After(3 * time.Second):
				t.Fatal("second client never became ready after pre-auth slot reap")
			}
			sc2 := h.serverConn(t, 3*time.Second)
			if _, err := cl2.Conn().Write([]byte("fresh")); err != nil {
				t.Fatalf("write on second session: %v", err)
			}
			if got := string(readN(t, sc2, len("fresh"))); got != "fresh" {
				t.Fatalf("read on second session = %q, want %q", got, "fresh")
			}
		})
	})

	t.Run("authenticated_survives_past_pre_auth_window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			scfg := ServerDefaults()

			ccfg := ClientDefaults()
			ccfg.GraceTTL = time.Hour
			ccfg.Backoff = []time.Duration{50 * time.Millisecond}

			h, cl, sc, _ := connect(t, scfg, ccfg)
			if !h.m.AttachOwner(sc.SID(), "ssh:SHA256:test-owner") {
				t.Fatal("AttachOwner returned false")
			}

			h.setOffline(true)
			h.cut()
			synctest.Wait()

			// Advance virtual time well past DefaultPreAuthGraceTTL (5s) while
			// staying inside DefaultGraceTTL (15m).
			time.Sleep(6 * DefaultPreAuthGraceTTL)
			synctest.Wait()

			if got := h.m.SessionCount(); got != 1 {
				t.Fatalf("authenticated session reaped early: SessionCount = %d, want 1", got)
			}
			if !sc.s.isDetached() {
				t.Fatalf("authenticated session not detached (closed=%v connected=%v)", sc.s.isClosed(), sc.s.isConnected())
			}

			// Bring the link back and confirm the session reattaches and flows.
			h.setOffline(false)
			if !waitFor(3*time.Second, func() bool {
				return cl.Connected() && sc.s.isConnected()
			}) {
				t.Fatal("authenticated session did not reattach")
			}
			if _, err := cl.Conn().Write([]byte("resumed")); err != nil {
				t.Fatalf("write after reattach: %v", err)
			}
			if got := string(readN(t, sc, len("resumed"))); got != "resumed" {
				t.Fatalf("read after reattach = %q, want %q", got, "resumed")
			}
		})
	})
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

type testFatalErr struct{ msg string }

func (e testFatalErr) Error() string { return e.msg }
func (e testFatalErr) Fatal() bool   { return true }

func TestClientRunTerminatesImmediatelyOnFatalDialError(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	fatalErr := testFatalErr{msg: "permission denied"}
	ccfg := ClientDefaults()
	ccfg.GraceTTL = time.Minute
	ccfg.Backoff = []time.Duration{5 * time.Millisecond}

	cl, err := NewClient(func() (net.Conn, error) {
		n := attempts.Add(1)
		if n == 1 {
			return nil, errors.New("transient dial error")
		}
		return nil, fatalErr
	}, ccfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	runErr := make(chan error, 1)
	start := time.Now()
	go func() { runErr <- cl.Run(context.Background()) }()

	// Blocked reader must wake immediately once fatal dial error terminates Run.
	readDone := make(chan error, 1)
	go func() {
		var buf [16]byte
		_, err := cl.Conn().Read(buf[:])
		readDone <- err
	}()

	select {
	case err := <-runErr:
		if !errors.Is(err, fatalErr) {
			t.Fatalf("Run err = %v, want %v", err, fatalErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Client.Run did not terminate promptly on fatal dial error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Client.Run took %v, want immediate termination without GraceTTL wait", d)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("dial attempts = %d, want 2 (1 transient retry + 1 fatal stop)", got)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("blocked Read returned nil after fatal termination")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Read did not wake after fatal termination")
	}
}

// TestFirstDetachHealthyTransportImmediateRedial verifies that Client.Run
// immediately checks hedgedCh / dials with 0ms delay on the first detach of a
// healthy transport (received frames OR lived >= minHealthyTransportAge), while
// still applying Backoff[attempt] on failed redials and escalating backoff on
// rapid zero-frame flaps.
func TestFirstDetachHealthyTransportImmediateRedial(t *testing.T) {
	t.Parallel()

	t.Run("healthy-with-frames-immediate-dial", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			var (
				dialN    atomic.Int32
				dial2At  atomic.Int64
				phasesMu sync.Mutex
				phases   []string
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.Backoff = []time.Duration{10 * time.Second, 20 * time.Second}
			cfg.OnReconnect = func(st ReconnectState) {
				phasesMu.Lock()
				phases = append(phases, st.Phase)
				phasesMu.Unlock()
			}

			h.start(func() (net.Conn, error) {
				if dialN.Add(1) == 2 {
					dial2At.Store(time.Now().UnixNano())
				}
				return h.dial()
			}, cfg)
			h.confirmOpen() // delivers steady-state frameData -> healthy transport

			cutAt := time.Now()
			h.cut()
			synctest.Wait()

			if dialN.Load() != 2 {
				t.Fatalf("dials = %d, want 2", dialN.Load())
			}
			elapsed := time.Unix(0, dial2At.Load()).Sub(cutAt)
			if elapsed != 0 {
				t.Fatalf("first redial after healthy detach delayed by %v, want 0s (Backoff[0]=10s)", elapsed)
			}
			phasesMu.Lock()
			gotPhases := append([]string(nil), phases...)
			phasesMu.Unlock()
			for _, p := range gotPhases {
				if p == "backoff" {
					t.Fatalf("unexpected backoff phase on healthy first detach: phases=%v", gotPhases)
				}
			}
			h.close()
		})
	})

	t.Run("healthy-idle-past-1s-immediate-dial", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			var (
				dialN   atomic.Int32
				dial2At atomic.Int64
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.Backoff = []time.Duration{10 * time.Second}

			h.start(func() (net.Conn, error) {
				if dialN.Add(1) == 2 {
					dial2At.Store(time.Now().UnixNano())
				}
				return h.dial()
			}, cfg)
			// Wait for initial OPEN frameOK (no steady-state frames exchanged).
			if !waitFor(2*time.Second, func() bool {
				_, openPending, _ := h.cl.s.connectedAndGen()
				return !openPending
			}) {
				t.Fatal("OPEN never confirmed")
			}

			// Stay idle for >= minHealthyTransportAge (1s) with zero steady-state frames.
			time.Sleep(minHealthyTransportAge + 100*time.Millisecond)
			cutAt := time.Now()
			h.cut()
			synctest.Wait()

			if dialN.Load() != 2 {
				t.Fatalf("dials = %d, want 2", dialN.Load())
			}
			elapsed := time.Unix(0, dial2At.Load()).Sub(cutAt)
			if elapsed != 0 {
				t.Fatalf("first redial after idle >= 1s detach delayed by %v, want 0s", elapsed)
			}
			h.close()
		})
	})

	t.Run("healthy-hedgedCh-immediate-handoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			var dialN atomic.Int32
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.Backoff = []time.Duration{10 * time.Second}

			h.start(func() (net.Conn, error) {
				dialN.Add(1)
				return h.dial()
			}, cfg)
			h.confirmOpen()

			// Pre-populate hedgedCh as if a speculative hedged dial completed
			// right as the active transport dropped.
			hc, hs := net.Pipe()
			h.track(hc)
			h.serve(hs)
			h.cl.hedgedCh <- hedgedResult{tr: hc}

			cutAt := time.Now()
			genBefore := h.cl.s.genOf()
			h.cut()
			synctest.Wait()

			if !h.cl.Connected() || h.cl.s.genOf() <= genBefore {
				t.Fatalf("client did not reattach via hedgedCh immediately (connected=%v gen=%d)", h.cl.Connected(), h.cl.s.genOf())
			}
			if elapsed := time.Since(cutAt); elapsed != 0 {
				t.Fatalf("hedgedCh handoff after healthy detach took %v, want 0s", elapsed)
			}
			if got := dialN.Load(); got != 1 {
				t.Fatalf("primary dial called %d times, want 1 (must reuse hedgedCh without dialing)", got)
			}
			h.close()
		})
	})

	t.Run("failed-redial-applies-backoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			var (
				dialN   atomic.Int32
				dial2At atomic.Int64
				dial3At atomic.Int64
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.Backoff = []time.Duration{3 * time.Second, 6 * time.Second}

			h.start(func() (net.Conn, error) {
				switch dialN.Add(1) {
				case 1:
					return h.dial()
				case 2:
					dial2At.Store(time.Now().UnixNano())
					return nil, errors.New("transient dial error")
				case 3:
					dial3At.Store(time.Now().UnixNano())
					return h.dial()
				default:
					return nil, errors.New("unexpected dial")
				}
			}, cfg)
			h.confirmOpen()

			cutAt := time.Now()
			h.cut()
			synctest.Wait()

			// Attempt 1 (dial #2) must fire immediately at 0ms and fail,
			// entering Backoff[0] = 3s.
			if got := dialN.Load(); got != 2 {
				t.Fatalf("dials right after detach = %d, want 2", got)
			}
			if d := time.Unix(0, dial2At.Load()).Sub(cutAt); d != 0 {
				t.Fatalf("Attempt 1 dial delay = %v, want 0s", d)
			}

			// After 2.9s, Attempt 2 (dial #3) must NOT have fired yet.
			time.Sleep(2900 * time.Millisecond)
			synctest.Wait()
			if got := dialN.Load(); got != 2 {
				t.Fatalf("dials before Backoff[0] elapsed = %d, want 2", got)
			}

			// After crossing 3s, Attempt 2 fires and succeeds.
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
			if got := dialN.Load(); got != 3 {
				t.Fatalf("dials after Backoff[0] elapsed = %d, want 3", got)
			}
			if gap := time.Unix(0, dial3At.Load()).Sub(time.Unix(0, dial2At.Load())); gap != 3*time.Second {
				t.Fatalf("backoff between failed Attempt 1 and Attempt 2 = %v, want 3s", gap)
			}
			h.close()
		})
	})

	t.Run("rapid-zero-frame-flap-applies-escalating-backoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			var (
				dialN    atomic.Int32
				dialAtMu sync.Mutex
				dialAt   []time.Time
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.Backoff = []time.Duration{2 * time.Second, 5 * time.Second}

			h.start(func() (net.Conn, error) {
				n := dialN.Add(1)
				dialAtMu.Lock()
				dialAt = append(dialAt, time.Now())
				dialAtMu.Unlock()
				c, err := h.dial()
				if err != nil {
					return nil, err
				}
				if n == 2 || n == 3 {
					// Simulate a flapping transport that completes REATTACH
					// (frameOK) and immediately dies in 10ms with 0 steady-state
					// frames received.
					go func(conn net.Conn) {
						time.Sleep(10 * time.Millisecond)
						_ = conn.Close()
					}(c)
				}
				return c, nil
			}, cfg)
			h.confirmOpen()

			cutAt := time.Now()
			h.cut()

			// Wait for dial #4 to connect cleanly after both flaps back off.
			if !waitFor(10*time.Second, func() bool {
				return dialN.Load() >= 4 && h.cl.Connected()
			}) {
				t.Fatalf("did not reach stable dial #4 (dialN=%d connected=%v)", dialN.Load(), h.cl.Connected())
			}

			dialAtMu.Lock()
			times := append([]time.Time(nil), dialAt...)
			dialAtMu.Unlock()
			if len(times) != 4 {
				t.Fatalf("dial count = %d, want 4", len(times))
			}
			// Dial #2: immediate (0ms) after healthy transport #1 detached.
			if d := times[1].Sub(cutAt); d != 0 {
				t.Fatalf("dial #2 delay after healthy detach = %v, want 0s", d)
			}
			// Dial #3: transport #2 flapped after 10ms with 0 frames -> Backoff[0] (2s).
			if gap1 := times[2].Sub(times[1]); gap1 < 2*time.Second || gap1 > 2100*time.Millisecond {
				t.Fatalf("flap #1 gap (dial #2 -> #3) = %v, want ~2.01s (10ms + Backoff[0])", gap1)
			}
			// Dial #4: transport #3 flapped after 10ms with 0 frames -> Backoff[1] (5s).
			if gap2 := times[3].Sub(times[2]); gap2 < 5*time.Second || gap2 > 5100*time.Millisecond {
				t.Fatalf("flap #2 gap (dial #3 -> #4) = %v, want ~5.01s (10ms + Backoff[1])", gap2)
			}
			h.close()
		})
	})
}
