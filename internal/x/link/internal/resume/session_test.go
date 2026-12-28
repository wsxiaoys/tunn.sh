package resume

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// --- tests ------------------------------------------------------------------

func TestMagicIsolation(t *testing.T) {
	t.Parallel()
	if !IsMagic([]byte("tunnres!")) {
		t.Fatal("8-byte peek of our own prefix not detected")
	}
	if !IsMagic([]byte("tunnres!\x03whatever")) {
		t.Fatal("full prefix not detected")
	}
	if IsMagic([]byte("SSH-2.0-OpenSSH_9.0")) {
		t.Fatal("SSH banner misdetected as resume")
	}
	if IsMagic([]byte("tunnresX")) {
		t.Fatal("wrong magic misdetected")
	}
	if IsMagic([]byte("tunnres!\x02")) {
		t.Fatal("old version v2 misdetected")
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

// TestBackpressureAndRevive fills the disconnect buffer, proves the writer
// blocks, then reconnects and proves delivery resumes and the buffer is trimmed.
func TestBackpressureAndRevive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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

		synctest.Wait()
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
	})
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

// TestVirtualConnOnTransport pins the transport observer a node uses to release
// an exclusive resource (a herdr pane's terminal attach child) when a session
// detaches: registration on a live transport reports "up" at once, a detach
// reports "down", and the reattach reports "up" again.
func TestVirtualConnOnTransport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		allowReattach := make(chan struct{})
		var allowOnce sync.Once
		releaseReattach := func() { allowOnce.Do(func() { close(allowReattach) }) }
		var dialNum atomic.Int32
		gatedDial := func() (net.Conn, error) {
			if dialNum.Add(1) > 1 {
				select {
				case <-allowReattach:
				case <-h.ctx.Done():
					return nil, h.ctx.Err()
				}
			}
			return h.dial()
		}
		h.start(gatedDial, ClientDefaults())
		defer func() {
			releaseReattach()
			h.close()
		}()
		h.confirmOpen()

		vc := h.sc.(*VirtualConn)
		events := make(chan bool, 16)
		vc.OnTransport(func(up bool) { events <- up })
		defer vc.OnTransport(nil)

		if got := nextTransportEvent(t, events); !got {
			t.Fatalf("registration event = %v, want true (a live transport is reported at once)", got)
		}

		h.cut()
		if got := nextTransportEvent(t, events); got {
			t.Fatalf("event after cut = %v, want false (detached)", got)
		}
		releaseReattach()
		if got := nextTransportEvent(t, events); !got {
			t.Fatalf("event after reattach = %v, want true (back up)", got)
		}
	})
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

// TestClientLastDropErr verifies that Client.LastDropErr records the reason a
// live transport detached (so callers can log it during redial) and clears it
// once the session reattaches.
func TestClientLastDropErr(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		c1, s1 := net.Pipe()
		c2, s2 := net.Pipe()
		h.track(c1, s1, c2, s2)

		var (
			dialNum     atomic.Int32
			redialErrCh = make(chan error, 1)
			reattached  = make(chan struct{})
		)
		h.start(func() (net.Conn, error) {
			switch dialNum.Add(1) {
			case 1:
				h.serve(s1)
				return c1, nil
			case 2:
				redialErrCh <- h.cl.LastDropErr()
				h.serve(s2)
				return c2, nil
			default:
				return nil, errors.New("unexpected third dial")
			}
		}, ClientDefaults())
		h.confirmOpen()

		if got := h.cl.LastDropErr(); got != nil {
			t.Fatalf("initial LastDropErr() = %v, want nil", got)
		}

		var sawUpAfterDrop atomic.Bool
		h.cl.OnTransport(func(up bool) {
			if up && dialNum.Load() >= 2 && sawUpAfterDrop.CompareAndSwap(false, true) {
				close(reattached)
			}
		})

		// Sever the first transport; the second dial must observe the drop reason.
		_ = s1.Close()

		select {
		case dropErr := <-redialErrCh:
			if dropErr == nil {
				t.Fatal("LastDropErr() during redial = nil, want non-nil drop reason")
			}
			if !errors.Is(dropErr, io.EOF) && !errors.Is(dropErr, io.ErrClosedPipe) {
				t.Fatalf("LastDropErr() = %v, want EOF or ErrClosedPipe", dropErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for redial after transport drop")
		}

		select {
		case <-reattached:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reattach")
		}

		if got := h.cl.LastDropErr(); got != nil {
			t.Fatalf("LastDropErr() after reattach = %v, want nil", got)
		}
		h.cl.OnTransport(nil)
		h.close()
	})
}

func TestCloseWithFlushDeliversCloseToServer(t *testing.T) {
	t.Parallel()
	h, cl, sc, cancel := connect(t, ServerDefaults(), ClientDefaults())

	if err := cl.CloseWithFlush(time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	// Mirror resumeConn.Close(): cancel Run's context right after CloseWithFlush.
	cancel()

	_ = sc.SetReadDeadline(time.Now().Add(time.Second))
	var buf [8]byte
	if _, err := sc.Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("server read after CloseWithFlush = %v, want io.EOF", err)
	}
	if !waitFor(time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatalf("SessionCount = %d, want 0", h.m.SessionCount())
	}
}

type stalledWriteConn struct {
	net.Conn
	block   atomic.Bool
	release chan struct{}
	once    sync.Once
}

func (c *stalledWriteConn) Write(p []byte) (int, error) {
	if c.block.Load() {
		<-c.release
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stalledWriteConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return c.Conn.Close()
}

func TestCloseWithFlushWaitsWhenCloseAlreadySent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())
	var delayed atomic.Bool
	dial := func() (net.Conn, error) {
		c, err := h.dial()
		if err != nil {
			return nil, err
		}
		return &delayCloseWriteConn{Conn: c, delay: 30 * time.Millisecond, armed: &delayed}, nil
	}
	cl, err := NewClient(dial, ClientDefaults())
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

	delayed.Store(true)
	// Queue frameClose via VirtualConn.Close() (sets closeSent=true without waiting).
	_ = cl.Conn().Close()
	// CloseWithFlush must wait for the in-flight frameClose rather than terminating early.
	if err := cl.CloseWithFlush(time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	cancel()

	_ = sc.SetReadDeadline(time.Now().Add(time.Second))
	var buf [8]byte
	if _, err := sc.Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("server read after CloseWithFlush = %v, want io.EOF", err)
	}
	if !waitFor(time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatalf("SessionCount = %d, want 0", h.m.SessionCount())
	}
}

type delayCloseWriteConn struct {
	net.Conn
	delay time.Duration
	armed *atomic.Bool
}

func (c *delayCloseWriteConn) Write(p []byte) (int, error) {
	if c.armed.Load() && len(p) == frameHeaderLen && p[0] == frameClose {
		time.Sleep(c.delay)
	}
	return c.Conn.Write(p)
}

func TestCloseWithFlushNotConnectedReturnsImmediately(t *testing.T) {
	t.Parallel()
	h, cl, _, _ := connect(t, ServerDefaults(), ClientDefaults())

	h.setOffline(true)
	h.cut()
	if !waitFor(3*time.Second, func() bool { return !cl.Connected() }) {
		t.Fatal("client never detached")
	}

	start := time.Now()
	if err := cl.CloseWithFlush(5 * time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("CloseWithFlush while detached took %v, want immediate return", elapsed)
	}
	if !cl.s.isClosed() {
		t.Fatal("session not closed after CloseWithFlush while detached")
	}
}

func TestCloseWithFlushStalledTransportBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())
	var bc *stalledWriteConn
	dial := func() (net.Conn, error) {
		c, err := h.dial()
		if err != nil {
			return nil, err
		}
		bc = &stalledWriteConn{Conn: c, release: make(chan struct{})}
		return bc, nil
	}
	cl, err := NewClient(dial, ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	t.Cleanup(cancel)

	select {
	case <-cl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}
	_ = h.serverConn(t, 3*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}

	bc.block.Store(true)
	start := time.Now()
	if err := cl.CloseWithFlush(60 * time.Millisecond); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("CloseWithFlush on stalled transport took %v, want bounded <= 500ms", elapsed)
	}
	if !cl.s.isClosed() {
		t.Fatal("session not closed after CloseWithFlush timeout")
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("Client.Run did not exit after CloseWithFlush timeout")
	}
}

type delayCloseConn struct {
	net.Conn
	delay   time.Duration
	blockCh chan struct{}
	once    sync.Once
}

func (c *delayCloseConn) Close() error {
	c.once.Do(func() {
		if c.blockCh != nil {
			<-c.blockCh
		} else if c.delay > 0 {
			time.Sleep(c.delay)
		}
	})
	return c.Conn.Close()
}

func TestCloseWithFlushWaitsForPeerClose(t *testing.T) {
	t.Parallel()
	mgr := NewManager(ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go func(c *VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	const peerCloseDelay = 60 * time.Millisecond
	cl, err := NewClient(func() (net.Conn, error) {
		c, s := net.Pipe()
		go func() {
			_ = mgr.Serve(&delayCloseConn{Conn: s, delay: peerCloseDelay})
		}()
		return c, nil
	}, ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	t.Cleanup(cancel)

	select {
	case <-cl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}

	start := time.Now()
	if err := cl.CloseWithFlush(time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	elapsed := time.Since(start)
	cancel()

	if elapsed < 45*time.Millisecond {
		t.Fatalf("CloseWithFlush returned after %v, want >= 45ms (must wait for peer close, not just local write)", elapsed)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("CloseWithFlush took %v, want < 500ms", elapsed)
	}
	if !waitFor(time.Second, func() bool { return mgr.SessionCount() == 0 }) {
		t.Fatalf("SessionCount = %d, want 0", mgr.SessionCount())
	}
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("Client.Run did not exit")
	}
}

func TestCloseWithFlushPeerNeverClosesBounded(t *testing.T) {
	t.Parallel()
	mgr := NewManager(ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go func(c *VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	cl, err := NewClient(func() (net.Conn, error) {
		c, s := net.Pipe()
		go func() {
			_ = mgr.Serve(&delayCloseConn{Conn: s, blockCh: release})
		}()
		return c, nil
	}, ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	t.Cleanup(cancel)

	select {
	case <-cl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}

	start := time.Now()
	if err := cl.CloseWithFlush(time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}
	elapsed := time.Since(start)
	cancel()

	if elapsed > 600*time.Millisecond {
		t.Fatalf("CloseWithFlush with non-closing peer took %v, want bounded by closePeerAckTimeout (~250ms)", elapsed)
	}
	if !cl.s.isClosed() {
		t.Fatal("session not closed after peer-close wait timeout")
	}
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("Client.Run did not exit")
	}
}

func TestCloseGracefulAll(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	scfg.GraceTTL = 30 * time.Second
	scfg.PreAuthGraceTTL = 30 * time.Second
	h := newHarness(t, scfg)

	if n := h.m.CloseGracefulAll(); n != 0 {
		t.Fatalf("CloseGracefulAll on empty manager = %d, want 0", n)
	}

	// Active client: stays connected and counts its dial attempts.
	var activeDials atomic.Int64
	activeCl, err := NewClient(func() (net.Conn, error) {
		activeDials.Add(1)
		cc, sc := net.Pipe()
		go h.m.Serve(sc)
		return cc, nil
	}, ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	activeCtx, activeCancel := context.WithCancel(context.Background())
	t.Cleanup(activeCancel)
	activeRunDone := make(chan error, 1)
	go func() { activeRunDone <- activeCl.Run(activeCtx) }()
	select {
	case <-activeCl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("active client never became ready")
	}
	_ = h.serverConn(t, 3*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := activeCl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("active client never confirmed initial OPEN")
	}

	// Detached client: will have its transport severed while offline.
	var detMu sync.Mutex
	var detOffline bool
	var detConn net.Conn
	detachedCl, err := NewClient(func() (net.Conn, error) {
		detMu.Lock()
		off := detOffline
		detMu.Unlock()
		if off {
			return nil, errors.New("offline")
		}
		cc, sc := net.Pipe()
		detMu.Lock()
		detConn = cc
		detMu.Unlock()
		go h.m.Serve(sc)
		return cc, nil
	}, ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	detCtx, detCancel := context.WithCancel(context.Background())
	t.Cleanup(detCancel)
	go detachedCl.Run(detCtx)
	select {
	case <-detachedCl.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("detached client never became ready")
	}
	_ = h.serverConn(t, 3*time.Second)
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := detachedCl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("detached client never confirmed initial OPEN")
	}

	// Detach the second session and wait until the server-side entry is detached.
	detMu.Lock()
	detOffline = true
	c := detConn
	detMu.Unlock()
	_ = c.Close()
	if !waitFor(3*time.Second, func() bool {
		h.m.mu.Lock()
		s := h.m.sessions[detachedCl.SID()]
		h.m.mu.Unlock()
		return s != nil && !s.isConnected()
	}) {
		t.Fatal("server-side detached session never detached")
	}

	if got := h.m.SessionCount(); got != 2 {
		t.Fatalf("SessionCount before CloseGracefulAll = %d, want 2", got)
	}

	preCloseDials := activeDials.Load()
	start := time.Now()
	if n := h.m.CloseGracefulAll(); n != 2 {
		t.Fatalf("CloseGracefulAll closed %d sessions, want 2", n)
	}

	// Active session: client observes clean io.EOF (not ErrGraceExpired) and
	// Client.Run returns without redialing.
	cc := activeCl.Conn()
	_ = cc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 8)
	if _, err := cc.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("active client Read after CloseGracefulAll = %v, want io.EOF", err)
	}
	select {
	case <-activeRunDone:
	case <-time.After(3 * time.Second):
		t.Fatal("active Client.Run did not exit after CloseGracefulAll")
	}
	if got := activeDials.Load(); got != preCloseDials {
		t.Fatalf("active client redialed after CloseGracefulAll: dials=%d, want %d", got, preCloseDials)
	}

	// Detached session: removed immediately without waiting for GraceTTL (30s).
	if !waitFor(2*time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatalf("sessions not removed from manager table (remaining=%d)", h.m.SessionCount())
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("CloseGracefulAll waited %v (expected immediate termination << 30s GraceTTL)", elapsed)
	}

	// Both sessions must reject subsequent reattach attempts.
	if typ := attemptReattach(t, h.m, detachedCl.SID(), 0, make([]byte, HMACLen)); typ != frameInvalid {
		t.Fatalf("reattach detached session: got frame %d, want frameInvalid", typ)
	}
	if typ := attemptReattach(t, h.m, activeCl.SID(), 0, make([]byte, HMACLen)); typ != frameInvalid {
		t.Fatalf("reattach active session: got frame %d, want frameInvalid", typ)
	}
}

func TestCloseWithFlushDrainsQueuedDataBeforeClose(t *testing.T) {
	t.Parallel()
	h, cl, sc, cancel := connect(t, ServerDefaults(), ClientDefaults())
	defer cancel()

	// Write bytes and immediately call CloseWithFlush without waiting for a peer
	// reply; writeLoop must deliver all queued bytes ahead of frameClose.
	const payload = "final-bytes-before-stdin-eof"
	if _, err := cl.Conn().Write([]byte(payload)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := cl.CloseWithFlush(time.Second); err != nil {
		t.Fatalf("CloseWithFlush: %v", err)
	}

	_ = sc.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(sc)
	if err != nil {
		t.Fatalf("server ReadAll = %v, want clean EOF", err)
	}
	if string(got) != payload {
		t.Fatalf("server read = %q, want %q", got, payload)
	}
	if !waitFor(time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatalf("SessionCount = %d, want 0", h.m.SessionCount())
	}
}
