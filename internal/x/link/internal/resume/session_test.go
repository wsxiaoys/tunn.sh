package resume

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMagicIsolation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   []byte
		want bool
	}{
		{"8_byte_prefix", []byte("tunnres!"), true},
		{"full_v3_prefix", []byte("tunnres!\x03whatever"), true},
		{"ssh_banner", []byte("SSH-2.0-OpenSSH_9.0"), false},
		{"wrong_magic", []byte("tunnresX"), false},
		{"old_v2", []byte("tunnres!\x02"), false},
		{"wrong_v1", []byte("tunnres!\x01"), false},
		{"nil", nil, false},
	} {
		if got := IsMagic(tc.in); got != tc.want {
			t.Fatalf("%s: IsMagic(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestParseSID(t *testing.T) {
	t.Parallel()
	id, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseSID(id.String()); err != nil || got != id {
		t.Fatalf("round trip = (%s, %v), want (%s, nil)", got, err, id)
	}
	for _, bad := range []string{"zz", "00"} {
		if _, err := ParseSID(bad); err == nil {
			t.Fatalf("ParseSID(%q): expected error, got nil", bad)
		}
	}
}

func TestStreamingBothWays(t *testing.T) {
	t.Parallel()
	_, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	assertDeliver(t, cl.Conn(), sc, "hello from the client")
	assertDeliver(t, sc, cl.Conn(), "hello from the server")
}

func TestClosePropagation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		closeServer bool
	}{
		{"from_server", true},
		{"from_client", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
			closer, reader := net.Conn(cl.Conn()), net.Conn(sc)
			if tc.closeServer {
				closer, reader = sc, cl.Conn()
			}
			_ = closer.Close()
			assertReadErr(t, reader, 3*time.Second, io.EOF)
		})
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
		select {
		case <-done:
			t.Fatal("write returned while the transport was down; expected backpressure")
		case <-time.After(500 * time.Millisecond):
		}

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

		if !waitFor(3*time.Second, func() bool { return snapSession(cl.s).outSize <= ccfg.MaxBackup }) {
			t.Fatalf("out buffer not trimmed after revive: %d bytes", snapSession(cl.s).outSize)
		}
	})
}

func TestCloseByOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		owner    string
		detached bool
	}{
		{"active", "keyA", false},
		{"detached", "keyB", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())

			if !h.m.AttachOwner(cl.SID(), tc.owner) {
				t.Fatal("AttachOwner failed")
			}
			if tc.detached {
				h.setOffline(true)
				h.cut()
				if !waitFor(3*time.Second, func() bool { return cl.s.isDetached() }) {
					t.Fatal("session never detached")
				}
			}
			if n := h.m.CloseByOwner(tc.owner); n != 1 {
				t.Fatalf("CloseByOwner closed %d sessions, want 1", n)
			}
			if tc.detached {
				if !waitFor(2*time.Second, func() bool { return h.m.SessionCount() == 0 }) {
					t.Fatal("detached session not removed from the table")
				}
			} else {
				assertReadErr(t, sc, 3*time.Second, net.ErrClosed)
			}
			if typ := attemptReattach(t, h.m, cl.SID(), 0, make([]byte, HMACLen)); typ != frameInvalid {
				t.Fatalf("reattach after revocation: got frame %d, want frameInvalid", typ)
			}
		})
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

		if !waitFor(5*time.Second, func() bool { return snapSession(cl.s).incLen >= ccfg.MaxInbuf }) {
			t.Fatal("incoming queue never reached its cap")
		}

		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		limit := ccfg.MaxInbuf + maxFramePayload
		if n := snapSession(cl.s).incLen; n > limit {
			t.Fatalf("incoming queue grew to %d bytes, past cap+frame %d", n, limit)
		}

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
	ccfg.PingInterval = time.Hour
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

	if !waitFor(5*time.Second, func() bool { return snapSession(cl.s).incLen >= ccfg.MaxInbuf }) {
		t.Fatal("incoming queue never reached its cap")
	}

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

	if got := readN(t, cl.Conn(), total); !bytes.Equal(got, data) {
		t.Fatal("bytes after backpressure pause mismatch")
	}

	seqBefore := snapSession(cl.s).recvSeq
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

	// Positive control: once unbackpressured and genuinely silent past DeadTimeout,
	// heartbeat severs the transport.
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

	out := make([]byte, len(burst))
	if n := b.read(out); n != len(burst) || !bytes.Equal(out, burst) {
		t.Fatalf("inbuf round trip mismatch: n=%d", n)
	}
	if cap(b.buf) > inbufShrinkCap {
		t.Fatalf("inbuf retained a %d-byte backing array after draining, want <= %d", cap(b.buf), inbufShrinkCap)
	}

	b.push([]byte("again"))
	out2 := make([]byte, 16)
	if n := b.read(out2); string(out2[:n]) != "again" {
		t.Fatalf("inbuf unusable after shrink: %q", out2[:n])
	}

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
// an exclusive resource when a session detaches: registration on a live
// transport reports "up" at once, a detach reports "down", and reattach reports "up".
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

	// 1. detach + immediate setReattach.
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

	pause1st.Store(true)
	detachDone := make(chan struct{})
	go func() {
		s.detach(gen1)
		close(detachDone)
	}()
	waitSig(t, inCB, 2*time.Second, "timed out waiting for detach callback to enter")

	c2, p2 := net.Pipe()
	defer p2.Close()
	reattachDone := make(chan struct{})
	go func() {
		if _, ok := s.setReattach(c2, 0); !ok {
			t.Errorf("setReattach failed")
		}
		close(reattachDone)
	}()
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

	// 2. Registering setConnCallbackWithState on an already-detached session.
	s.setConnCallbackWithState(nil)
	s.detach(s.genOf())
	var detachedReport []bool
	s.setConnCallbackWithState(func(up bool) { detachedReport = append(detachedReport, up) })
	if len(detachedReport) != 1 || detachedReport[0] {
		t.Fatalf("registration on detached session reported %v, want [false]", detachedReport)
	}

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
		go func() { defer wg.Done(); s.detach(gen) }()
		wg.Wait()
		pa.Close()
		rmu.Lock()
		got := last
		rmu.Unlock()
		if want := s.isConnected(); got != want {
			t.Fatalf("iter %d: final observed state = %v, want isConnected() = %v", i, got, want)
		}
	}

	// 3. OnTransport(nil) fences any in-flight callback before returning.
	c3, p3 := net.Pipe()
	defer p3.Close()
	gen3, ok := s.setReattach(c3, 0)
	if !ok {
		t.Fatal("setReattach(c3) failed")
	}
	inFlight := make(chan struct{}, 1)
	unblock := make(chan struct{})
	var unregistered, calledAfterUnregister, armed atomic.Bool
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
	waitSig(t, inFlight, 2*time.Second, "timed out waiting for in-flight callback")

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
	waitSig(t, unregDone, 2*time.Second, "setConnCallbackWithState(nil) did not return after in-flight callback exited")

	s.terminate(ErrClosed)
	if calledAfterUnregister.Load() {
		t.Fatal("onConn callback ran after unregister returned")
	}
}

// TestClientLastDropErr verifies that Client.LastDropErr records the reason a
// live transport detached and clears it once the session reattaches.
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
		defer h.cl.OnTransport(nil)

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

		waitSig(t, reattached, 5*time.Second, "timed out waiting for reattach")
		if got := h.cl.LastDropErr(); got != nil {
			t.Fatalf("LastDropErr() after reattach = %v, want nil", got)
		}
		h.close()
	})
}

func TestCloseWithFlush(t *testing.T) {
	t.Parallel()

	t.Run("delivers_close_to_server", func(t *testing.T) {
		t.Parallel()
		h, cl, sc, cancel := connect(t, ServerDefaults(), ClientDefaults())

		if err := cl.CloseWithFlush(time.Second); err != nil {
			t.Fatalf("CloseWithFlush: %v", err)
		}
		cancel()

		assertReadErr(t, sc, time.Second, io.EOF)
		if !waitFor(time.Second, func() bool { return h.m.SessionCount() == 0 }) {
			t.Fatalf("SessionCount = %d, want 0", h.m.SessionCount())
		}
	})

	t.Run("waits_when_close_already_sent", func(t *testing.T) {
		t.Parallel()
		var delayed atomic.Bool
		h, cl, sc, cancel, _ := connectWithDial(t, ServerDefaults(), ClientDefaults(), func(h *harness) DialFunc {
			return func() (net.Conn, error) {
				c, err := h.dial()
				if err != nil {
					return nil, err
				}
				return &hookConn{
					Conn: c,
					onWrite: func(p []byte) (int, error, bool) {
						if delayed.Load() && len(p) == frameHeaderLen && p[0] == frameClose {
							time.Sleep(30 * time.Millisecond)
						}
						return 0, nil, false
					},
				}, nil
			}
		})

		delayed.Store(true)
		_ = cl.Conn().Close()
		if err := cl.CloseWithFlush(time.Second); err != nil {
			t.Fatalf("CloseWithFlush: %v", err)
		}
		cancel()

		assertReadErr(t, sc, time.Second, io.EOF)
		if !waitFor(time.Second, func() bool { return h.m.SessionCount() == 0 }) {
			t.Fatalf("SessionCount = %d, want 0", h.m.SessionCount())
		}
	})

	t.Run("not_connected_returns_immediately", func(t *testing.T) {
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
	})

	t.Run("stalled_transport_bounded", func(t *testing.T) {
		t.Parallel()
		var block atomic.Bool
		release := make(chan struct{})
		var closeOnce sync.Once
		_, cl, _, cancel, runDone := connectWithDial(t, ServerDefaults(), ClientDefaults(), func(h *harness) DialFunc {
			return func() (net.Conn, error) {
				c, err := h.dial()
				if err != nil {
					return nil, err
				}
				return &hookConn{
					Conn: c,
					onWrite: func([]byte) (int, error, bool) {
						if block.Load() {
							<-release
							return 0, net.ErrClosed, true
						}
						return 0, nil, false
					},
					onClose: func() { closeOnce.Do(func() { close(release) }) },
				}, nil
			}
		})

		block.Store(true)
		start := time.Now()
		if err := cl.CloseWithFlush(60 * time.Millisecond); err != nil {
			t.Fatalf("CloseWithFlush: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("CloseWithFlush on stalled transport took %v, want bounded <= 500ms", elapsed)
		}
		if !cl.s.isClosed() {
			t.Fatal("session not closed after CloseWithFlush timeout")
		}
		cancel()
		waitSig(t, runDone, time.Second, "Client.Run did not exit after CloseWithFlush timeout")
	})

	for _, tc := range []struct {
		name           string
		peerCloseDelay time.Duration // >0: sleep on close; 0: block until cleanup
		minElapsed     time.Duration
		maxElapsed     time.Duration
		wantZeroSess   bool
	}{
		{
			name:           "waits_for_peer_close",
			peerCloseDelay: 60 * time.Millisecond,
			minElapsed:     45 * time.Millisecond,
			maxElapsed:     500 * time.Millisecond,
			wantZeroSess:   true,
		},
		{
			name:       "peer_never_closes_bounded",
			maxElapsed: 600 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := NewManager(ServerDefaults())
			t.Cleanup(func() { _ = mgr.Close() })
			serveEchoAccept(mgr)

			release := make(chan struct{})
			t.Cleanup(func() { close(release) })

			cl, cancel, runDone := startClient(t, func() (net.Conn, error) {
				c, s := net.Pipe()
				var once sync.Once
				go func() {
					_ = mgr.Serve(&hookConn{
						Conn: s,
						onClose: func() {
							once.Do(func() {
								if tc.peerCloseDelay > 0 {
									time.Sleep(tc.peerCloseDelay)
								} else {
									<-release
								}
							})
						},
					})
				}()
				return c, nil
			}, ClientDefaults(), true)

			start := time.Now()
			if err := cl.CloseWithFlush(time.Second); err != nil {
				t.Fatalf("CloseWithFlush: %v", err)
			}
			elapsed := time.Since(start)
			cancel()

			if tc.minElapsed > 0 && elapsed < tc.minElapsed {
				t.Fatalf("CloseWithFlush returned after %v, want >= %v", elapsed, tc.minElapsed)
			}
			if elapsed > tc.maxElapsed {
				t.Fatalf("CloseWithFlush took %v, want <= %v", elapsed, tc.maxElapsed)
			}
			if !cl.s.isClosed() {
				t.Fatal("session not closed after CloseWithFlush")
			}
			if tc.wantZeroSess && !waitFor(time.Second, func() bool { return mgr.SessionCount() == 0 }) {
				t.Fatalf("SessionCount = %d, want 0", mgr.SessionCount())
			}
			waitSig(t, runDone, time.Second, "Client.Run did not exit")
		})
	}

	t.Run("drains_queued_data_before_close", func(t *testing.T) {
		t.Parallel()
		h, cl, sc, cancel := connect(t, ServerDefaults(), ClientDefaults())
		defer cancel()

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
	})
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

	active := openTrackedSession(t, h, ClientDefaults())
	detached := openTrackedSession(t, h, ClientDefaults())

	detached.cut()
	waitServerDetached(t, h.m, detached.cl.SID())

	if got := h.m.SessionCount(); got != 2 {
		t.Fatalf("SessionCount before CloseGracefulAll = %d, want 2", got)
	}

	preCloseDials := active.dials.Load()
	start := time.Now()
	if n := h.m.CloseGracefulAll(); n != 2 {
		t.Fatalf("CloseGracefulAll closed %d sessions, want 2", n)
	}

	// Active session observes clean io.EOF and exits Run without redialing.
	assertReadErr(t, active.cl.Conn(), 3*time.Second, io.EOF)
	waitSig(t, active.done, 3*time.Second, "active Client.Run did not exit after CloseGracefulAll")
	if got := active.dials.Load(); got != preCloseDials {
		t.Fatalf("active client redialed after CloseGracefulAll: dials=%d, want %d", got, preCloseDials)
	}

	// Detached session removed immediately without waiting for GraceTTL (30s).
	if !waitFor(2*time.Second, func() bool { return h.m.SessionCount() == 0 }) {
		t.Fatalf("sessions not removed from manager table (remaining=%d)", h.m.SessionCount())
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("CloseGracefulAll waited %v (expected immediate termination << 30s GraceTTL)", elapsed)
	}

	for _, id := range []SID{detached.cl.SID(), active.cl.SID()} {
		if typ := attemptReattach(t, h.m, id, 0, make([]byte, HMACLen)); typ != frameInvalid {
			t.Fatalf("reattach %x: got frame %d, want frameInvalid", id, typ)
		}
	}
}
