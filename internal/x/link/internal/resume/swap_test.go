package resume

import (
	"bufio"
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
	}, nil)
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
	}, nil)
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

type closeBeforeDelayOKConn struct {
	net.Conn
	delay time.Duration
	onOK  func()
}

func (c *closeBeforeDelayOKConn) Write(b []byte) (int, error) {
	if len(b) >= 5 && b[0] == frameOK {
		if c.onOK != nil {
			c.onOK()
		}
		time.Sleep(c.delay)
	}
	return c.Conn.Write(b)
}

type gatedWriteConn struct {
	net.Conn
	armed   atomic.Bool
	inWrite chan struct{}
	gate    chan struct{}
}

func (c *gatedWriteConn) Write(b []byte) (int, error) {
	if c.armed.Load() {
		select {
		case c.inWrite <- struct{}{}:
		default:
		}
		<-c.gate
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
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			h.track(c1)
			h.serve(s1)
			h.start(oneShotDial(c1), ClientDefaults())
			h.confirmOpen()

			var downs atomic.Int32
			h.cl.OnTransport(func(up bool) {
				if !up {
					downs.Add(1)
				}
			})

			// Delay server frameOK on s2 so server's setReattach closes s1 (causing
			// client readLoop(gen1) to hit EOF) BEFORE client receives frameOK on c2.
			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(&delayOKConn{Conn: s2, delay: 40 * time.Millisecond})

			sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
			defer scancel()
			if _, err := h.cl.SwapTransportIf(sctx, c2, nil, nil); err != nil {
				t.Fatalf("SwapTransportIf: %v", err)
			}
			if d := downs.Load(); d != 0 {
				t.Fatalf("observed %d OnTransport(false) events during swap, want 0", d)
			}
			if !h.cl.Connected() {
				t.Fatal("client not connected after swap")
			}
			if _, err := h.cl.Conn().Write([]byte("post-swap")); err != nil {
				t.Fatalf("write after swap: %v", err)
			}
			if got := string(readN(t, h.sc, len("post-swap"))); got != "post-swap" {
				t.Fatalf("read after swap = %q, want post-swap", got)
			}
			h.cl.OnTransport(nil)
			h.close()
		})
	})

	t.Run("old-close-before-delayed-frameOK-no-deadlock", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			gc1 := &gatedWriteConn{
				Conn:    c1,
				inWrite: make(chan struct{}, 1),
				gate:    make(chan struct{}),
			}
			h.track(gc1)
			h.serve(s1)
			h.start(oneShotDial(gc1), ClientDefaults())
			h.confirmOpen()

			// Put writeLoop mid-Write on the old transport so closing c1 while
			// frozen forces writeLoop to exit alongside readLoop.
			gc1.armed.Store(true)
			if _, err := h.cl.Conn().Write([]byte("inflight")); err != nil {
				t.Fatalf("write inflight: %v", err)
			}
			<-gc1.inWrite

			var closeOnce sync.Once
			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(&closeBeforeDelayOKConn{
				Conn:  s2,
				delay: 40 * time.Millisecond,
				onOK: func() {
					closeOnce.Do(func() {
						_ = c1.Close()
						close(gc1.gate)
					})
				},
			})

			sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
			defer scancel()
			if _, err := h.cl.SwapTransportIf(sctx, c2, nil, nil); err != nil {
				t.Fatalf("SwapTransportIf: %v", err)
			}
			if !h.cl.Connected() {
				t.Fatal("client not connected after swap")
			}
			if _, err := h.cl.Conn().Write([]byte("post-swap")); err != nil {
				t.Fatalf("write after swap: %v", err)
			}
			if got := string(readN(t, h.sc, len("inflightpost-swap"))); got != "inflightpost-swap" {
				t.Fatalf("read after swap = %q, want inflightpost-swap", got)
			}
			h.close()
		})
	})

	t.Run("swap-failed-after-old-died-detaches", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			h.track(c1)
			redialed := make(chan struct{}, 1)
			var dialN atomic.Int32
			h.start(func() (net.Conn, error) {
				if dialN.Add(1) == 1 {
					h.serve(s1)
					return c1, nil
				}
				select {
				case redialed <- struct{}{}:
				default:
				}
				c3, s3 := net.Pipe()
				h.track(c3)
				h.serve(s3)
				return c3, nil
			}, ClientDefaults())
			h.confirmOpen()

			downCh := make(chan struct{}, 4)
			h.cl.OnTransport(func(up bool) {
				if !up {
					select {
					case downCh <- struct{}{}:
					default:
					}
				}
			})

			// Fake server peer on s2: answer the pre-lock probeRTT PING with PONG,
			// then read the client's REATTACH (at which point the client has frozen
			// the old transport), kill c1 and wait for the deferred detach to be
			// recorded, then close s2 to fail the swap.
			c2, s2 := net.Pipe()
			h.track(c2, s2)
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				defer s2.Close()
				br := bufio.NewReader(s2)
				if err := readMagic(br); err != nil {
					return
				}
				typ, _, err := readFrame(br)
				if err != nil || typ != framePing {
					return
				}
				if err := writeFrame(s2, framePong, nil); err != nil {
					return
				}
				if _, _, err := readFrame(br); err != nil {
					return
				}
				_ = c1.Close()
				if !waitFor(3*time.Second, func() bool {
					h.cl.s.mu.Lock()
					defer h.cl.s.mu.Unlock()
					return h.cl.s.detachPendingGen != 0
				}) {
					t.Error("session did not record deferred detach while frozen")
				}
			}()
			sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
			defer scancel()
			if _, err := h.cl.SwapTransportIf(sctx, c2, nil, nil); err == nil {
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
			<-peerDone
			h.cl.OnTransport(nil)
			h.close()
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
		h := newSynctestHarness(t)
		c1, s1 := newDelayedPipe(fastOneWay)
		h.track(c1)
		h.serve(s1)
		h.start(oneShotDial(c1), ClientDefaults())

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
					if _, err := h.sc.Write(b); err != nil {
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
			conn := h.cl.Conn()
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
		h.track(slowC)
		h.serve(slowS)

		sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
		_, swapErr := h.cl.SwapTransportIf(sctx, slowC, func(rtt time.Duration) bool {
			return false
		}, nil)
		scancel()

		// Let a couple more frames flow after rejection so any stall is captured.
		time.Sleep(3 * sendEvery)

		close(stopStream)
		<-writerDone
		h.close()
		<-readerDone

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
		h := newSynctestHarness(t)
		releaseC1 := make(chan struct{})
		c2Closed := make(chan struct{})

		c1Raw, s1 := net.Pipe()
		c1 := &gatedCloseConn{Conn: c1Raw, gate: releaseC1}
		h.track(c1Raw)
		h.serve(s1)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		h.start(oneShotDial(c1), cfg)
		h.confirmOpen()

		// Swap #1: installs c2 in swapCh while c1's Close() is gated so
		// serveTransport cannot exit serve(c1) and drain swapCh yet.
		c2Raw, s2 := net.Pipe()
		c2 := &closeNotifyConn{Conn: c2Raw, closed: c2Closed}
		h.track(c2Raw)
		h.serve(s2)
		if err := h.cl.SwapTransport(h.ctx, c2); err != nil {
			t.Fatalf("first SwapTransport: %v", err)
		}

		// Swap #2 while c2 is still sitting unread in swapCh: must not deadlock,
		// and must close the superseded unread c2.
		c3, s3 := net.Pipe()
		h.track(c3)
		h.serve(s3)
		if err := h.cl.SwapTransport(h.ctx, c3); err != nil {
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
		if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
			t.Fatalf("write after double swap: %v", err)
		}
		if got := string(readN(t, h.sc, len(msg))); got != msg {
			t.Fatalf("server read = %q, want %q", got, msg)
		}

		h.close()
	})
}

// noDeadlineConn wraps a net.Conn and makes SetDeadline / SetReadDeadline /
// SetWriteDeadline no-ops, modeling transports like Windows os.Pipe where
// closing the conn (via the cancel watcher) is the only way to abort blocked I/O.
type noDeadlineConn struct {
	net.Conn
}

func (c *noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (c *noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (c *noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }

// TestSwapTransportRapidConcurrentGenerations (B8) proves that serveTransport
// uses swapConn.gen (not c.s.genOf()) across rapid/back-to-back swaps so an
// older superseded transport closing never detaches a newer generation, and
// bidirectional streaming delivers every byte exactly once with zero down events.
func TestSwapTransportRapidConcurrentGenerations(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()

	var downs atomic.Int32
	cl.OnTransport(func(up bool) {
		if !up {
			downs.Add(1)
		}
	})
	defer cl.OnTransport(nil)

	cData := pattern(100, 200000)
	sData := pattern(200, 200000)
	gotC := make(chan []byte, 1)
	gotS := make(chan []byte, 1)
	go func() { x, _ := readNErr(sc, len(cData)); gotC <- x }()
	go func() { x, _ := readNErr(cc, len(sData)); gotS <- x }()

	var writeWG sync.WaitGroup
	writeWG.Add(2)
	go func() { defer writeWG.Done(); _, _ = cc.Write(cData) }()
	go func() { defer writeWG.Done(); _, _ = sc.Write(sData) }()

	// Fire 8 concurrent swaps to stress swapConn.gen handoff vs serveTransport.
	var swapWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		swapWG.Add(1)
		go func() {
			defer swapWG.Done()
			c, s := net.Pipe()
			go func() { _ = h.m.Serve(s) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := cl.SwapTransport(ctx, c); err != nil {
				t.Errorf("SwapTransport: %v", err)
			}
		}()
	}
	swapWG.Wait()
	writeWG.Wait()

	select {
	case x := <-gotC:
		if !bytes.Equal(x, cData) {
			t.Fatal("client->server bytes corrupted across rapid concurrent swaps")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out reading client->server bytes")
	}
	select {
	case x := <-gotS:
		if !bytes.Equal(x, sData) {
			t.Fatal("server->client bytes corrupted across rapid concurrent swaps")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out reading server->client bytes")
	}
	if d := downs.Load(); d != 0 {
		t.Fatalf("observed %d OnTransport(false) events during rapid swaps, want 0", d)
	}
	if !cl.Connected() {
		t.Fatal("client detached after rapid swaps")
	}
}

// TestSwapTransportCtxCancelDuringProbeAndReattach (B9) proves that cancelling
// ctx during either pre-lock probeRTT or locked reattachLockedHook aborts
// promptly and closes newTr even on a transport without deadline support,
// leaving the live session unfrozen and healthy.
func TestSwapTransportCtxCancelDuringProbeAndReattach(t *testing.T) {
	t.Parallel()

	t.Run("cancel-during-probeRTT", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			h.track(c1)
			h.serve(s1)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.HandshakeTimeout = 10 * time.Second
			cfg.ProbeTimeout = 5 * time.Second
			h.start(oneShotDial(c1), cfg)
			h.confirmOpen()

			// Peer reads the PING and then stalls forever without replying.
			c2Raw, s2 := net.Pipe()
			c2Closed := make(chan struct{})
			c2 := &noDeadlineConn{Conn: &closeNotifyConn{Conn: c2Raw, closed: c2Closed}}
			h.track(c2Raw, s2)
			pingRead := make(chan struct{})
			go func() {
				br := bufio.NewReader(s2)
				if err := readMagic(br); err != nil {
					return
				}
				if _, _, err := readFrame(br); err != nil {
					return
				}
				close(pingRead)
				<-h.ctx.Done()
			}()

			sctx, scancel := context.WithCancel(h.ctx)
			errCh := make(chan error, 1)
			go func() {
				_, err := h.cl.SwapTransportIf(sctx, c2, nil, nil)
				errCh <- err
			}()

			<-pingRead
			scancel()

			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("SwapTransportIf err = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("SwapTransportIf did not unblock on ctx cancel during probeRTT")
			}
			select {
			case <-c2Closed:
			case <-time.After(time.Second):
				t.Fatal("newTr was not closed on ctx cancel during probeRTT")
			}

			// Live session must remain healthy and unfrozen.
			if _, err := h.cl.Conn().Write([]byte("alive1")); err != nil {
				t.Fatalf("write after cancelled probe: %v", err)
			}
			if got := string(readN(t, h.sc, 6)); got != "alive1" {
				t.Fatalf("read = %q, want alive1", got)
			}
			h.close()
		})
	})

	t.Run("cancel-during-reattach", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			h.track(c1)
			h.serve(s1)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.HandshakeTimeout = 10 * time.Second
			h.start(oneShotDial(c1), cfg)
			h.confirmOpen()

			// Peer answers PING with PONG, reads REATTACH, then stalls forever.
			c2Raw, s2 := net.Pipe()
			c2Closed := make(chan struct{})
			c2 := &noDeadlineConn{Conn: &closeNotifyConn{Conn: c2Raw, closed: c2Closed}}
			h.track(c2Raw, s2)
			reattachRead := make(chan struct{})
			go func() {
				br := bufio.NewReader(s2)
				if err := readMagic(br); err != nil {
					return
				}
				typ, _, err := readFrame(br)
				if err != nil || typ != framePing {
					return
				}
				if err := writeFrame(s2, framePong, nil); err != nil {
					return
				}
				if _, _, err := readFrame(br); err != nil {
					return
				}
				close(reattachRead)
				<-h.ctx.Done()
			}()

			sctx, scancel := context.WithCancel(h.ctx)
			errCh := make(chan error, 1)
			go func() {
				_, err := h.cl.SwapTransportIf(sctx, c2, nil, nil)
				errCh <- err
			}()

			<-reattachRead
			scancel()

			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("SwapTransportIf err = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("SwapTransportIf did not unblock on ctx cancel during reattach")
			}
			select {
			case <-c2Closed:
			case <-time.After(time.Second):
				t.Fatal("newTr was not closed on ctx cancel during reattach")
			}

			// Live session must be unfrozen and still pass bytes.
			if _, err := h.cl.Conn().Write([]byte("alive2")); err != nil {
				t.Fatalf("write after cancelled reattach: %v", err)
			}
			if got := string(readN(t, h.sc, 6)); got != "alive2" {
				t.Fatalf("read = %q, want alive2", got)
			}
			h.close()
		})
	})
}

// TestFreezePreservesLastRecvAndHeartbeatSkipsFrozen (B9) proves that freezing
// a session does not overwrite s.lastRecv (even if a DATA frame arrives and
// parks while frozen), and that heartbeat skips DeadTimeout while frozen.
func TestFreezePreservesLastRecvAndHeartbeatSkipsFrozen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		c1, s1 := net.Pipe()
		h.track(c1)
		h.serve(s1)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = 5 * time.Second
		h.start(oneShotDial(c1), cfg)
		h.confirmOpen()

		h.cl.s.mu.Lock()
		gen := h.cl.s.gen
		lastRecvBefore := h.cl.s.lastRecv
		recvSeqBefore := h.cl.s.recvSeq
		h.cl.s.mu.Unlock()

		// Advance past DeadTimeout so a non-frozen heartbeat would sever.
		time.Sleep(cfg.DeadTimeout + time.Second)

		if !h.cl.s.freeze(gen) {
			t.Fatal("freeze returned false")
		}
		if got := h.cl.s.lastRecvTime(); !got.Equal(lastRecvBefore) {
			t.Fatalf("freeze mutated lastRecv: got %v, want %v", got, lastRecvBefore)
		}
		if h.cl.s.receivedSince(lastRecvBefore, recvSeqBefore) {
			t.Fatal("receivedSince reported true after freeze with no frame received")
		}

		// Send a DATA frame from server while frozen so readLoop parks in
		// parkLocked due to s.frozen (not backpressure); lastRecv must stay unchanged.
		if _, err := h.sc.Write([]byte("parked")); err != nil {
			t.Fatalf("server write while frozen: %v", err)
		}
		synctest.Wait()
		if got := h.cl.s.lastRecvTime(); !got.Equal(lastRecvBefore) {
			t.Fatalf("parkLocked while frozen mutated lastRecv: got %v, want %v", got, lastRecvBefore)
		}

		// Heartbeat while frozen past DeadTimeout must NOT sever the transport.
		if !h.cl.heartbeat(c1, gen) {
			t.Fatal("heartbeat returned false while frozen")
		}
		if !h.cl.Connected() {
			t.Fatal("heartbeat severed frozen transport")
		}

		// Unfreeze and confirm the parked DATA frame is delivered cleanly.
		h.cl.s.unfreeze()
		if got := string(readN(t, h.cl.Conn(), len("parked"))); got != "parked" {
			t.Fatalf("read after unfreeze = %q, want parked", got)
		}
		h.close()
	})
}

// TestSwapTransportIfBeforeAttach (B10 prep) proves SwapTransportIf invokes
// beforeAttach while swapMu is held and strictly before OnTransport(true), and
// never invokes it when accept rejects or reattach fails.
func TestSwapTransportIfBeforeAttach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		c1, s1 := net.Pipe()
		h.track(c1)
		h.serve(s1)
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		h.start(oneShotDial(c1), cfg)
		h.confirmOpen()

		var (
			mu     sync.Mutex
			events []string
		)
		h.cl.OnTransport(func(up bool) {
			mu.Lock()
			if up {
				events = append(events, "onTransport:true")
			} else {
				events = append(events, "onTransport:false")
			}
			mu.Unlock()
		})
		defer h.cl.OnTransport(nil)

		// Clear the initial synchronous OnTransport(true) registration event.
		mu.Lock()
		events = nil
		mu.Unlock()

		// 1. Rejected by accept: beforeAttach must NOT be called.
		cRej, sRej := net.Pipe()
		h.track(cRej)
		h.serve(sRej)
		var rejHookCalled atomic.Bool
		_, err := h.cl.SwapTransportIf(h.ctx, cRej, func(time.Duration) bool { return false }, func() {
			rejHookCalled.Store(true)
		})
		if !errors.Is(err, ErrSwapRejected) {
			t.Fatalf("reject swap err = %v, want ErrSwapRejected", err)
		}
		if rejHookCalled.Load() {
			t.Fatal("beforeAttach was called when accept rejected")
		}

		// 2. Reattach fails after probeRTT: beforeAttach must NOT be called.
		cFail, sFail := net.Pipe()
		h.track(cFail, sFail)
		go func() {
			defer sFail.Close()
			br := bufio.NewReader(sFail)
			if err := readMagic(br); err != nil {
				return
			}
			if typ, _, err := readFrame(br); err != nil || typ != framePing {
				return
			}
			_ = writeFrame(sFail, framePong, nil)
			_, _, _ = readFrame(br) // read REATTACH then close without OK
		}()
		var failHookCalled atomic.Bool
		if _, err := h.cl.SwapTransportIf(h.ctx, cFail, nil, func() {
			failHookCalled.Store(true)
		}); err == nil {
			t.Fatal("expected reattach failure")
		}
		if failHookCalled.Load() {
			t.Fatal("beforeAttach was called when reattach failed")
		}

		// 3. Accepted swap: beforeAttach runs with swapMu held and strictly
		// before OnTransport(true).
		cOK, sOK := net.Pipe()
		h.track(cOK)
		h.serve(sOK)
		var swapMuHeld atomic.Bool
		if _, err := h.cl.SwapTransportIf(h.ctx, cOK, nil, func() {
			if h.cl.swapMu.TryLock() {
				h.cl.swapMu.Unlock()
			} else {
				swapMuHeld.Store(true)
			}
			mu.Lock()
			events = append(events, "beforeAttach")
			mu.Unlock()
		}); err != nil {
			t.Fatalf("SwapTransportIf(accept): %v", err)
		}
		if !swapMuHeld.Load() {
			t.Fatal("swapMu was not held during beforeAttach")
		}
		mu.Lock()
		got := append([]string(nil), events...)
		mu.Unlock()
		if len(got) != 2 || got[0] != "beforeAttach" || got[1] != "onTransport:true" {
			t.Fatalf("event order = %v, want [beforeAttach onTransport:true]", got)
		}

		h.close()
	})
}

// TestSwapTransportIfReattachBoundedByProbeTimeout proves that if a swap
// candidate blackholes after probeRTT succeeds (while the live session is
// frozen in reattachLockedHook), SwapTransportIf times out within
// effectiveProbeTimeout rather than freezing the healthy live transport for the
// full HandshakeTimeout (10s).
func TestSwapTransportIfReattachBoundedByProbeTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		c1, s1 := net.Pipe()
		h.track(c1)
		h.serve(s1)
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.HandshakeTimeout = 10 * time.Second
		cfg.ProbeTimeout = 500 * time.Millisecond
		h.start(oneShotDial(c1), cfg)
		h.confirmOpen()

		// Peer answers PING with PONG (so probeRTT succeeds), reads REATTACH
		// (so the live session is now frozen), and then stalls forever.
		c2Raw, s2 := net.Pipe()
		c2Closed := make(chan struct{})
		c2 := &noDeadlineConn{Conn: &closeNotifyConn{Conn: c2Raw, closed: c2Closed}}
		h.track(c2Raw, s2)
		reattachRead := make(chan struct{})
		go func() {
			br := bufio.NewReader(s2)
			if err := readMagic(br); err != nil {
				return
			}
			typ, _, err := readFrame(br)
			if err != nil || typ != framePing {
				return
			}
			if err := writeFrame(s2, framePong, nil); err != nil {
				return
			}
			if _, _, err := readFrame(br); err != nil {
				return
			}
			close(reattachRead)
			<-h.ctx.Done()
		}()

		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := h.cl.SwapTransportIf(h.ctx, c2, nil, nil)
			errCh <- err
		}()

		<-reattachRead
		select {
		case err := <-errCh:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("SwapTransportIf err = %v, want context.DeadlineExceeded", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("SwapTransportIf took %s, want ~ProbeTimeout (500ms) rather than HandshakeTimeout (10s)", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("SwapTransportIf stalled past ProbeTimeout (likely waited for HandshakeTimeout)")
		}
		select {
		case <-c2Closed:
		case <-time.After(time.Second):
			t.Fatal("stalled candidate newTr was not closed on timeout")
		}

		// Live session must be unfrozen and continue passing bytes bidirectionally.
		if _, err := h.cl.Conn().Write([]byte("still-alive")); err != nil {
			t.Fatalf("client write after timed-out swap: %v", err)
		}
		if got := string(readN(t, h.sc, len("still-alive"))); got != "still-alive" {
			t.Fatalf("server read = %q, want still-alive", got)
		}
		if _, err := h.sc.Write([]byte("echo-back")); err != nil {
			t.Fatalf("server write after timed-out swap: %v", err)
		}
		if got := string(readN(t, h.cl.Conn(), len("echo-back"))); got != "echo-back" {
			t.Fatalf("client read = %q, want echo-back", got)
		}
		h.close()
	})
}
