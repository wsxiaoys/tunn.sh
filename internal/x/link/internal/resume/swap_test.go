package resume

import (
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

	assertDeliverBytes(t, cc, sc, pattern(0, 20000))
	assertDeliverBytes(t, sc, cc, pattern(5000, 30000))

	ntr, err := h.dial()
	if err != nil {
		t.Fatal(err)
	}

	beforeWire := h.wireBytes.Load()
	assertBidiTransfer(t, cc, sc, pattern(300000, 400000), pattern(600000, 400000), 20*time.Second, func() {
		if !waitFor(2*time.Second, func() bool { return h.wireBytes.Load() > beforeWire }) {
			t.Fatal("timed out waiting for bytes to reach the wire before swap")
		}
		if err := cl.SwapTransport(context.Background(), ntr); err != nil {
			t.Fatalf("SwapTransport: %v", err)
		}
	})
	if cl.s.isClosed() {
		t.Fatalf("session closed across a live swap: %v", cl.s.closeErrOf())
	}
	if n := h.m.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (a swap reattaches, it does not open a new session)", n)
	}
}

// TestSwapTransportFailureKeepsLiveTransport proves a failed swap closes only
// the candidate transport and leaves the live session completely undisturbed.
func TestSwapTransportFailureKeepsLiveTransport(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())

	bad, peer := net.Pipe()
	_ = peer.Close()
	if err := cl.SwapTransport(context.Background(), bad); err == nil {
		t.Fatal("SwapTransport succeeded on a dead candidate transport")
	}
	if !cl.Connected() {
		t.Fatal("a failed swap detached the live session")
	}

	assertDeliverBytes(t, cl.Conn(), sc, pattern(11, 40000))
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
	ccfg.PingInterval = time.Hour
	ccfg.OnRTT = func(d time.Duration) { rttCh <- d }
	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)

	select {
	case <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("missing initial OPEN OnRTT sample")
	}
	gen0 := cl.s.genOf()

	// Reject a candidate.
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
	assertDeliver(t, cl.Conn(), sc, "still-alive")

	// Accept a candidate: bumps generation, updates LastRTT, does not fire OnRTT.
	c2, s2 := net.Pipe()
	go func() { _ = h.m.Serve(s2) }()
	swapRTT, err := cl.SwapTransportIf(ctx, c2, func(rtt time.Duration) bool { return rtt > 0 }, nil)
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
	assertDeliver(t, cl.Conn(), sc, "after-swap")
}

// TestSwapTransportOldCloseDuringHandshakeNoDetach pins that when the server
// closes the old transport upon authenticating REATTACH before the client reads
// frameOK, the client suppresses the transient detach while frozen and emits
// zero OnTransport(false) events. Conversely, if the swap fails after the old
// transport died, unfreeze fires the deferred detach so the reconnect loop recovers.
func TestSwapTransportOldCloseDuringHandshakeNoDetach(t *testing.T) {
	t.Parallel()

	t.Run("swap-succeeds-zero-down-events", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			h.startOneShot(ClientDefaults())

			var downs atomic.Int32
			h.cl.OnTransport(func(up bool) {
				if !up {
					downs.Add(1)
				}
			})
			defer h.cl.OnTransport(nil)

			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(delayOK(s2, 40*time.Millisecond, nil))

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
			assertDeliver(t, h.cl.Conn(), h.sc, "post-swap")
			h.close()
		})
	})

	t.Run("old-close-before-delayed-frameOK-no-deadlock", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			var armed atomic.Bool
			inWrite := make(chan struct{}, 1)
			gate := make(chan struct{})
			gc1 := &hookConn{
				Conn: c1,
				onWrite: func([]byte) (int, error, bool) {
					if armed.Load() {
						select {
						case inWrite <- struct{}{}:
						default:
						}
						<-gate
					}
					return 0, nil, false
				},
			}
			h.track(gc1)
			h.serve(s1)
			h.start(oneShotDial(gc1), ClientDefaults())
			h.confirmOpen()

			armed.Store(true)
			if _, err := h.cl.Conn().Write([]byte("inflight")); err != nil {
				t.Fatalf("write inflight: %v", err)
			}
			<-inWrite

			var closeOnce sync.Once
			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(delayOK(s2, 40*time.Millisecond, func() {
				closeOnce.Do(func() {
					_ = c1.Close()
					close(gate)
				})
			}))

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
				c3, _ := h.pipe()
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
			defer h.cl.OnTransport(nil)

			c2, s2 := net.Pipe()
			h.track(c2)
			peerDone := h.serveFakeSwapPeer(s2, fakeSwapPeer{
				onReattach: func() {
					_ = c1.Close()
					if !waitFor(3*time.Second, func() bool {
						h.cl.s.mu.Lock()
						defer h.cl.s.mu.Unlock()
						return h.cl.s.detachPendingGen != 0
					}) {
						t.Error("session did not record deferred detach while frozen")
					}
				},
			})
			sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
			defer scancel()
			if _, err := h.cl.SwapTransportIf(sctx, c2, nil, nil); err == nil {
				t.Fatal("SwapTransportIf unexpectedly succeeded after peer closed s2")
			}
			waitSig(t, downCh, 3*time.Second, "expected deferred OnTransport(false) after failed swap with dead old transport")
			waitSig(t, redialed, 3*time.Second, "client did not redial after deferred detach")
			<-peerDone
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
			for reads := 0; ; {
				if _, err := io.ReadFull(conn, buf); err != nil {
					return
				}
				now := time.Now()
				reads++
				if reads == 3 {
					close(warmed)
				}
				if reads > 3 {
					if gap := now.Sub(lastRead); gap > maxGap {
						gapMu.Lock()
						if gap > maxGap {
							maxGap = gap
						}
						gapMu.Unlock()
					}
				}
				lastRead = now
			}
		}()

		<-warmed

		slowC, slowS := newDelayedPipe(slowOneWay)
		h.track(slowC)
		h.serve(slowS)

		sctx, scancel := context.WithTimeout(h.ctx, 5*time.Second)
		_, swapErr := h.cl.SwapTransportIf(sctx, slowC, func(time.Duration) bool { return false }, nil)
		scancel()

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

// TestSwapTransportBackToBackBeforeDrainNoDeadlock exercises two back-to-back
// SwapTransport calls while serveTransport has not yet unwound the first
// transport to drain swapCh.
func TestSwapTransportBackToBackBeforeDrainNoDeadlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		releaseC1 := make(chan struct{})
		c2Closed := make(chan struct{})

		c1Raw, s1 := net.Pipe()
		c1 := &hookConn{Conn: c1Raw, onClose: func() { <-releaseC1 }}
		h.track(c1Raw)
		h.serve(s1)

		h.start(oneShotDial(c1), quietClientConfig())
		h.confirmOpen()

		c2Raw, _ := h.pipe()
		if err := h.cl.SwapTransport(h.ctx, closeNotify(c2Raw, c2Closed)); err != nil {
			t.Fatalf("first SwapTransport: %v", err)
		}

		c3, _ := h.pipe()
		if err := h.cl.SwapTransport(h.ctx, c3); err != nil {
			t.Fatalf("second SwapTransport: %v", err)
		}

		waitSig(t, c2Closed, time.Second, "superseded unread swap transport c2 was not closed")
		close(releaseC1)

		assertDeliver(t, h.cl.Conn(), h.sc, "after-double-swap")
		h.close()
	})
}

// TestSwapTransportRapidConcurrentGenerations (B8) proves that serveTransport
// uses swapConn.gen (not c.s.genOf()) across rapid/back-to-back swaps so an
// older superseded transport closing never detaches a newer generation, and
// bidirectional streaming delivers every byte exactly once with zero down events.
func TestSwapTransportRapidConcurrentGenerations(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())

	var downs atomic.Int32
	cl.OnTransport(func(up bool) {
		if !up {
			downs.Add(1)
		}
	})
	defer cl.OnTransport(nil)

	assertBidiTransfer(t, cl.Conn(), sc, pattern(100, 200000), pattern(200, 200000), 15*time.Second, func() {
		var swapWG sync.WaitGroup
		for range 8 {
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
	})
	if d := downs.Load(); d != 0 {
		t.Fatalf("observed %d OnTransport(false) events during rapid swaps, want 0", d)
	}
	if !cl.Connected() {
		t.Fatal("client detached after rapid swaps")
	}
}

// TestSwapTransportCtxCancelDuringProbeAndReattach (B9) proves that aborting
// SwapTransportIf (via ctx cancel during probeRTT or reattach, or via
// effectiveProbeTimeout bounding a blackholed reattach well below
// HandshakeTimeout) unblocks promptly and closes newTr even without deadline
// support, leaving the live session unfrozen and healthy.
func TestSwapTransportCtxCancelDuringProbeAndReattach(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		stallOnPing  bool
		probeTimeout time.Duration
		cancelOnHook bool
		wantErr      error
		maxWait      time.Duration
		checkEcho    bool
	}{
		{
			name:         "cancel-during-probeRTT",
			stallOnPing:  true,
			probeTimeout: 5 * time.Second,
			cancelOnHook: true,
			wantErr:      context.Canceled,
			maxWait:      time.Second,
		},
		{
			name:         "cancel-during-reattach",
			stallOnPing:  false,
			cancelOnHook: true,
			wantErr:      context.Canceled,
			maxWait:      time.Second,
		},
		{
			name:         "reattach-bounded-by-probeTimeout",
			stallOnPing:  false,
			probeTimeout: 500 * time.Millisecond,
			cancelOnHook: false,
			wantErr:      context.DeadlineExceeded,
			maxWait:      2 * time.Second,
			checkEcho:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newSynctestHarness(t)
				cfg := quietClientConfig()
				cfg.HandshakeTimeout = 10 * time.Second
				if tc.probeTimeout > 0 {
					cfg.ProbeTimeout = tc.probeTimeout
				}
				h.startOneShot(cfg)

				c2Raw, s2 := net.Pipe()
				c2Closed := make(chan struct{})
				c2 := &noDeadlineConn{Conn: closeNotify(c2Raw, c2Closed)}
				h.track(c2Raw)

				reached := make(chan struct{})
				peer := fakeSwapPeer{stallOnPing: tc.stallOnPing, stallOnReattach: !tc.stallOnPing}
				if tc.stallOnPing {
					peer.onPing = func() { close(reached) }
				} else {
					peer.onReattach = func() { close(reached) }
				}
				h.serveFakeSwapPeer(s2, peer)

				sctx, scancel := context.WithCancel(h.ctx)
				defer scancel()
				errCh := make(chan error, 1)
				start := time.Now()
				go func() {
					_, err := h.cl.SwapTransportIf(sctx, c2, nil, nil)
					errCh <- err
				}()

				<-reached
				if tc.cancelOnHook {
					scancel()
				}

				select {
				case err := <-errCh:
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("SwapTransportIf err = %v, want %v", err, tc.wantErr)
					}
					if elapsed := time.Since(start); elapsed > tc.maxWait {
						t.Fatalf("SwapTransportIf took %s, want <= %s", elapsed, tc.maxWait)
					}
				case <-time.After(tc.maxWait):
					t.Fatalf("SwapTransportIf did not abort within %s", tc.maxWait)
				}
				waitSig(t, c2Closed, time.Second, "newTr was not closed on swap abort")

				assertDeliver(t, h.cl.Conn(), h.sc, "still-alive")
				if tc.checkEcho {
					assertDeliver(t, h.sc, h.cl.Conn(), "echo-back")
				}
				h.close()
			})
		})
	}
}

// TestFreezePreservesLastRecvAndHeartbeatSkipsFrozen (B9) proves that freezing
// a session does not overwrite s.lastRecv (even if a DATA frame arrives and
// parks while frozen), and that heartbeat skips DeadTimeout while frozen.
func TestFreezePreservesLastRecvAndHeartbeatSkipsFrozen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		cfg := quietClientConfig()
		cfg.DeadTimeout = 5 * time.Second
		c1, _ := h.startOneShot(cfg)

		h.cl.s.mu.Lock()
		gen := h.cl.s.gen
		lastRecvBefore := h.cl.s.lastRecv
		recvSeqBefore := h.cl.s.recvSeq
		h.cl.s.mu.Unlock()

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

		if _, err := h.sc.Write([]byte("parked")); err != nil {
			t.Fatalf("server write while frozen: %v", err)
		}
		synctest.Wait()
		if got := h.cl.s.lastRecvTime(); !got.Equal(lastRecvBefore) {
			t.Fatalf("parkLocked while frozen mutated lastRecv: got %v, want %v", got, lastRecvBefore)
		}

		if !h.cl.heartbeat(c1, gen) {
			t.Fatal("heartbeat returned false while frozen")
		}
		if !h.cl.Connected() {
			t.Fatal("heartbeat severed frozen transport")
		}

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
		h.startOneShot(quietClientConfig())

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

		mu.Lock()
		events = nil
		mu.Unlock()

		// 1. Rejected by accept: beforeAttach must NOT be called.
		cRej, _ := h.pipe()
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
		h.track(cFail)
		h.serveFakeSwapPeer(sFail, fakeSwapPeer{})
		var failHookCalled atomic.Bool
		if _, err := h.cl.SwapTransportIf(h.ctx, cFail, nil, func() {
			failHookCalled.Store(true)
		}); err == nil {
			t.Fatal("expected reattach failure")
		}
		if failHookCalled.Load() {
			t.Fatal("beforeAttach was called when reattach failed")
		}

		// 3. Accepted swap: beforeAttach runs with swapMu held and strictly before OnTransport(true).
		cOK, _ := h.pipe()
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
