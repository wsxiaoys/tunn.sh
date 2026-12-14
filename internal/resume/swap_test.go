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
		})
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
