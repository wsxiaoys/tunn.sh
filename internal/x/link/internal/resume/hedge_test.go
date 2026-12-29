package resume

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func hedgeCfg() Config {
	cfg := quietClientConfig()
	cfg.ProbeTimeout = 2 * time.Second
	cfg.HedgeDelay = 400 * time.Millisecond
	return cfg
}

// TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay verifies that a
// healthy transport answering ProbeNow's PING in 50ms (< 400ms HedgeDelay)
// never triggers a speculative second dial().
func TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 25 * time.Millisecond // 50ms RTT < 400ms HedgeDelay
		h := newSynctestHarness(t)

		var dialN atomic.Int32
		h.start(func() (net.Conn, error) {
			dialN.Add(1)
			c, s := newDelayedPipe(oneWay)
			h.track(c)
			h.serve(s)
			return c, nil
		}, hedgeCfg())
		h.confirmOpen()
		gen0 := h.cl.s.genOf()

		h.cl.ProbeNow()
		time.Sleep(600 * time.Millisecond)

		if got := dialN.Load(); got != 1 {
			t.Fatalf("dial count = %d, want 1 (PONG arrived before HedgeDelay)", got)
		}
		if g := h.cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d", gen0, g)
		}
		h.close()
	})
}

// TestProbeNowHedgedDialDiscardsWhenOldTransportRecoversLate verifies that if
// PONG arrives on the old transport after HedgeDelay while a speculative dial
// is in flight (via either primary dial() or Config.HedgeDial), the old
// transport stays active, the hedged net.Conn is closed (or HedgeDial's ctx is
// cancelled without invoking commit), and traffic continues on the old gen.
func TestProbeNowHedgedDialDiscardsWhenOldTransportRecoversLate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		useHedgeDial bool
	}{
		{"primary_dial", false},
		{"hedge_dial", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newSynctestHarness(t)

				var (
					dialN         atomic.Int32
					commitCount   atomic.Int32
					gp            *gatePongConn
					hedgedStarted = make(chan struct{})
					releaseHedge  = make(chan struct{})
					hedgedClosed  = make(chan struct{})
					hedgeCtxDone  = make(chan struct{})
				)

				cfg := hedgeCfg()
				if tc.useHedgeDial {
					cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
						close(hedgedStarted)
						<-hctx.Done()
						close(hedgeCtxDone)
						return nil, func() { commitCount.Add(1) }, hctx.Err()
					}
				}

				h.start(func() (net.Conn, error) {
					if dialN.Add(1) == 1 {
						var c1 net.Conn
						c1, _, gp = h.pipeGatedPong()
						return c1, nil
					}
					if tc.useHedgeDial {
						return nil, errors.New("unexpected primary dial")
					}
					close(hedgedStarted)
					<-releaseHedge
					c2, _ := h.pipe()
					return closeNotify(c2, hedgedClosed), nil
				}, cfg)
				defer gp.releaseNow()
				h.confirmOpen()
				gen0 := h.cl.s.genOf()

				h.cl.ProbeNow()
				waitSig(t, gp.seenCh, time.Second, "server never saw probe PING")
				waitSig(t, hedgedStarted, time.Second, "hedged dial did not start after HedgeDelay")

				// Old transport recovers late while hedged dial is still in flight.
				gp.releaseNow()
				if tc.useHedgeDial {
					waitSig(t, hedgeCtxDone, time.Second, "HedgeDial ctx was not cancelled when old transport recovered")
					if got := commitCount.Load(); got != 0 {
						t.Fatalf("commitCount = %d, want 0", got)
					}
				} else {
					synctest.Wait()
					close(releaseHedge)
					waitSig(t, hedgedClosed, time.Second, "hedged net.Conn was not closed after old transport recovered")
					if got := dialN.Load(); got != 2 {
						t.Fatalf("dial count = %d, want 2", got)
					}
				}

				if g := h.cl.s.genOf(); g != gen0 {
					t.Fatalf("gen changed from %d to %d, want old transport to stay active", gen0, g)
				}
				assertDeliver(t, h.cl.Conn(), h.sc, "still-gen0")
				h.close()
			})
		})
	}
}

// TestProbeNowHedgedDialHandsOffToRunOnDetach verifies that when the old
// transport detaches while a hedged dial() is in flight, Run() reuses the
// hedged net.Conn instead of calling dial() a third time.
func TestProbeNowHedgedDialHandsOffToRunOnDetach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN          atomic.Int32
			gp             *gatePongConn
			hedgedStarted  = make(chan struct{})
			releaseHedge   = make(chan struct{})
			dialEntered    = make(chan struct{}, 1)
			mu             sync.Mutex
			firstC, firstS net.Conn
		)

		cfg := hedgeCfg()
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
		cfg.OnReconnect = func(st ReconnectState) {
			if st.Phase == "dial" {
				select {
				case dialEntered <- struct{}{}:
				default:
				}
			}
		}

		h.start(func() (net.Conn, error) {
			switch dialN.Add(1) {
			case 1:
				var c1, s1 net.Conn
				c1, s1, gp = h.pipeGatedPong()
				mu.Lock()
				firstC, firstS = c1, s1
				mu.Unlock()
				return c1, nil
			case 2:
				close(hedgedStarted)
				<-releaseHedge
			}
			c2, _ := h.pipe()
			return c2, nil
		}, cfg)
		defer gp.releaseNow()
		h.confirmOpen()

		h.cl.ProbeNow()
		waitSig(t, gp.seenCh, time.Second, "server never saw probe PING")
		waitSig(t, hedgedStarted, time.Second, "hedged dial did not start after HedgeDelay")

		mu.Lock()
		c1, s1 := firstC, firstS
		mu.Unlock()
		_ = c1.Close()
		_ = s1.Close()
		gp.releaseNow()
		waitSig(t, dialEntered, time.Second, "Run() did not reach dial step after detach")
		synctest.Wait()

		close(releaseHedge)
		assertDeliver(t, h.cl.Conn(), h.sc, "after-handoff")
		if got := dialN.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2 (Run must reuse hedged net.Conn)", got)
		}
		h.close()
	})
}

// TestEffectiveHedgeDelayAdaptsToRTT verifies that effectiveHedgeDelay scales
// upward to 1.5× measured RTT so healthy high-RTT links answer ProbeNow before
// hedging triggers, and disables hedging when the adapted delay reaches
// probeTimeout.
func TestEffectiveHedgeDelayAdaptsToRTT(t *testing.T) {
	t.Parallel()
	s := newSession(SID{}, make([]byte, SecretLen), hedgeCfg(), roleClient)

	for _, tc := range []struct {
		name         string
		rtt          time.Duration
		probeTimeout time.Duration
		want         time.Duration
	}{
		{"no_rtt", 0, 2 * time.Second, 400 * time.Millisecond},
		{"low_rtt_50ms", 50 * time.Millisecond, 2 * time.Second, 400 * time.Millisecond},
		{"high_rtt_500ms", 500 * time.Millisecond, 2 * time.Second, 750 * time.Millisecond},
		{"very_high_rtt_capped", 1500 * time.Millisecond, 2 * time.Second, time.Second},
		{"base_ge_probeTimeout_disables", 1500 * time.Millisecond, 400 * time.Millisecond, 0},
	} {
		if tc.rtt > 0 {
			s.setRTT(tc.rtt, false)
		}
		if got := s.effectiveHedgeDelay(tc.probeTimeout); got != tc.want {
			t.Fatalf("%s: effectiveHedgeDelay(%s) = %s, want %s", tc.name, tc.probeTimeout, got, tc.want)
		}
	}
}

// TestTrySwapOrHandoffBlackholedHedgeDoesNotFreezeOrHoldSwapMu (B9) proves
// that a blackholed/stalled hedged net.Conn in trySwapOrHandoff runs probeRTT
// BEFORE acquiring swapMu or freezing the session, aborts within ProbeTimeout
// (well below HandshakeTimeout), and allows ProbeTimeout to sever the dead old
// transport on time.
func TestTrySwapOrHandoffBlackholedHedgeDoesNotFreezeOrHoldSwapMu(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN        atomic.Int32
			gp           *gatePongConn
			hedgePinged  = make(chan struct{})
			hedgeClosed  = make(chan struct{})
			downAt       atomic.Int64
			probeStartAt time.Time
		)

		cfg := hedgeCfg()
		cfg.HandshakeTimeout = 10 * time.Second
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
		cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
			c2Raw, s2 := net.Pipe()
			h.track(c2Raw)
			h.serveFakeSwapPeer(s2, fakeSwapPeer{
				stallOnPing: true,
				onPing:      func() { close(hedgePinged) },
			})
			return &noDeadlineConn{Conn: closeNotify(c2Raw, hedgeClosed)}, nil, nil
		}

		h.start(func() (net.Conn, error) {
			if dialN.Add(1) == 1 {
				var c1 net.Conn
				c1, _, gp = h.pipeGatedPong()
				return c1, nil
			}
			c3, _ := h.pipe()
			return c3, nil
		}, cfg)
		defer gp.releaseNow()
		h.confirmOpen()

		h.cl.OnTransport(func(up bool) {
			if !up {
				downAt.CompareAndSwap(0, time.Now().UnixNano())
			}
		})
		defer h.cl.OnTransport(nil)

		probeStartAt = time.Now()
		h.cl.ProbeNow()

		<-gp.seenCh
		<-hedgePinged

		if !h.cl.swapMu.TryLock() {
			t.Fatal("swapMu is held while hedged probeRTT is in flight")
		}
		h.cl.swapMu.Unlock()
		if snapSession(h.cl.s).frozen {
			t.Fatal("session is frozen while hedged probeRTT is in flight")
		}

		waitSig(t, hedgeClosed, 4*time.Second, "blackholed hedged conn was not aborted within ProbeTimeout")

		if got := downAt.Load(); got == 0 {
			t.Fatal("old transport was never severed by ProbeTimeout")
		} else if elapsed := time.Unix(0, got).Sub(probeStartAt); elapsed > 2500*time.Millisecond {
			t.Fatalf("old transport severed after %v, want ~%v (ProbeTimeout)", elapsed, cfg.ProbeTimeout)
		}

		assertDeliver(t, h.cl.Conn(), h.sc, "recovered")
		gp.releaseNow()
		h.close()
	})
}

// TestHandoffHedgedLockedDiscardsStaleGenAfterReconnect (B14) proves that if
// gen detaches and Run reconnects to gen+1 before trySwapOrHandoff reaches
// handoffHedgedLocked, hr.tr is closed immediately and NOT leaked into hedgedCh.
func TestHandoffHedgedLockedDiscardsStaleGenAfterReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN atomic.Int32
			mu    sync.Mutex
			conns []net.Conn
		)
		cfg := quietClientConfig()
		cfg.HedgeDelay = -1
		cfg.Backoff = []time.Duration{10 * time.Millisecond}

		h.start(func() (net.Conn, error) {
			dialN.Add(1)
			c, s := h.pipe()
			mu.Lock()
			conns = append(conns, c, s)
			mu.Unlock()
			return c, nil
		}, cfg)
		h.confirmOpen()

		snap1 := snapSession(h.cl.s)
		start := time.Now()

		reconnected := make(chan struct{}, 1)
		h.cl.OnTransport(func(up bool) {
			if up && h.cl.s.genOf() > snap1.gen {
				select {
				case reconnected <- struct{}{}:
				default:
				}
			}
		})
		defer h.cl.OnTransport(nil)

		mu.Lock()
		_ = conns[0].Close()
		_ = conns[1].Close()
		mu.Unlock()
		waitSig(t, reconnected, time.Second, "client did not reconnect to gen 2")
		gen2 := h.cl.s.genOf()
		if gen2 <= snap1.gen {
			t.Fatalf("expected gen > %d after reconnect, got %d", snap1.gen, gen2)
		}

		// Case 1: trySwapOrHandoffCtx for stale gen 1 while gen 2 is connected.
		stale1Raw, stale1Peer := net.Pipe()
		stale1Closed := make(chan struct{})
		h.track(stale1Raw, stale1Peer)
		h.cl.trySwapOrHandoffCtx(nil, snap1.gen, start, snap1.recvSeq, time.Second, hedgedResult{
			tr: closeNotify(stale1Raw, stale1Closed),
		})
		select {
		case <-stale1Closed:
		default:
			t.Fatal("stale hedged conn #1 was not closed immediately")
		}

		// Case 2: even if gen 2 is currently detached, handoffHedgedLocked for
		// stale gen 1 must close hr.tr and NOT enqueue into hedgedCh.
		h.cl.s.detach(gen2)
		stale2Raw, stale2Peer := net.Pipe()
		stale2Closed := make(chan struct{})
		h.track(stale2Raw, stale2Peer)
		h.cl.swapMu.Lock()
		h.cl.handoffHedgedLocked(snap1.gen, hedgedResult{
			tr: closeNotify(stale2Raw, stale2Closed),
		})
		h.cl.swapMu.Unlock()
		select {
		case <-stale2Closed:
		default:
			t.Fatal("stale hedged conn #2 was not closed immediately on gen mismatch")
		}
		select {
		case leaked := <-h.cl.hedgedCh:
			_ = leaked.tr.Close()
			t.Fatal("stale hedged conn leaked into hedgedCh")
		default:
		}

		assertDeliver(t, h.cl.Conn(), h.sc, "gen3-ok")
		if got := dialN.Load(); got < 3 {
			t.Fatalf("dialN = %d, want >= 3", got)
		}
		h.close()
	})
}

// TestStartHedgedDialAtomicWithDetach (B14) proves startHedgedDial checks
// shouldHedge under probeMu atomically with hedgedDone registration, so a
// detached generation never launches a parallel hedged dial.
func TestStartHedgedDialAtomicWithDetach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		var hedgeCalls atomic.Int32
		cfg := quietClientConfig()
		cfg.HedgeDelay = -1
		cfg.Backoff = []time.Duration{time.Hour}
		cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
			hedgeCalls.Add(1)
			return nil, nil, errors.New("should not be called")
		}
		h.startOneShot(cfg)

		snap := snapSession(h.cl.s)
		h.cl.s.detach(snap.gen)
		h.cl.startHedgedDial(snap.gen, time.Now(), snap.recvSeq, time.Second)

		if hd, _ := h.cl.activeHedgedDial(); hd != nil {
			t.Fatal("activeHedgedDial is non-nil after detached startHedgedDial")
		}
		if got := hedgeCalls.Load(); got != 0 {
			t.Fatalf("HedgeDial called %d times on detached gen, want 0", got)
		}
		h.close()
	})
}

// TestTrySwapOrHandoffDetachMidProbeReusesBrWithoutDoubleMagic (B9 + B14)
// proves that when gen detaches while trySwapOrHandoff is running probeRTT on
// the hedged transport, the completed hr (carrying br and probeRTT) is handed
// off to Run and reattached cleanly without resending magic.
func TestTrySwapOrHandoffDetachMidProbeReusesBrWithoutDoubleMagic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN          atomic.Int32
			commitN        atomic.Int32
			oldGP, hedgeGP *gatePongConn
			mu             sync.Mutex
			firstC, firstS net.Conn
			hedgeReady     = make(chan struct{})
		)

		cfg := hedgeCfg()
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
		cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
			c2, _, gp := h.pipeGatedPong()
			mu.Lock()
			hedgeGP = gp
			mu.Unlock()
			close(hedgeReady)
			return c2, func() { commitN.Add(1) }, nil
		}

		h.start(func() (net.Conn, error) {
			if dialN.Add(1) > 1 {
				return nil, errors.New("unexpected primary redial")
			}
			var c1, s1 net.Conn
			c1, s1, oldGP = h.pipeGatedPong()
			mu.Lock()
			firstC, firstS = c1, s1
			mu.Unlock()
			return c1, nil
		}, cfg)
		defer func() {
			oldGP.releaseNow()
			mu.Lock()
			hg := hedgeGP
			mu.Unlock()
			if hg != nil {
				hg.releaseNow()
			}
		}()
		h.confirmOpen()

		h.cl.ProbeNow()
		<-oldGP.seenCh
		<-hedgeReady
		<-hedgeGP.seenCh

		mu.Lock()
		c1, s1 := firstC, firstS
		mu.Unlock()
		_ = c1.Close()
		_ = s1.Close()
		oldGP.releaseNow()
		synctest.Wait()

		hedgeGP.releaseNow()
		assertDeliver(t, h.cl.Conn(), h.sc, "mid-probe-handoff-ok")
		if got := dialN.Load(); got != 1 {
			t.Fatalf("primary dialN = %d, want 1 (Run must reuse pre-probed hedged conn)", got)
		}
		if got := commitN.Load(); got != 1 {
			t.Fatalf("commitN = %d, want 1", got)
		}
		h.close()
	})
}

// TestHedgeDialTimeoutBoundsReconnect verifies that a speculative hedged dial
// that hangs is aborted after hedgeDialTimeout so it cannot hold up Run's
// reconnect dial past that window.
func TestHedgeDialTimeoutBoundsReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			gp       *gatePongConn
			hedgeAt  = make(chan time.Time, 1)
			hedgeErr = make(chan error, 1)
			redialAt = make(chan time.Time, 1)
		)

		cfg := hedgeCfg()
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			hedgeAt <- time.Now()
			<-hctx.Done()
			err := hctx.Err()
			hedgeErr <- err
			return nil, nil, err
		}

		var dialNum atomic.Int32
		h.start(func() (net.Conn, error) {
			switch dialNum.Add(1) {
			case 1:
				var c1 net.Conn
				c1, _, gp = h.pipeGatedPong()
				return c1, nil
			case 2:
				redialAt <- time.Now()
				c2, _ := h.pipe()
				return c2, nil
			default:
				return nil, errors.New("unexpected third dial")
			}
		}, cfg)
		defer gp.releaseNow()
		h.confirmOpen()

		h.cl.ProbeNow()
		waitSig(t, gp.seenCh, time.Second, "server never saw probe PING")
		var hStart time.Time
		select {
		case hStart = <-hedgeAt:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial did not start after HedgeDelay")
		}

		// 5s is internal/device/relayssh.relaySetupTimeout, the duration an unbounded
		// hedged dial stuck on a half-open pooled connection holds Run for.
		var rStart time.Time
		select {
		case rStart = <-redialAt:
		case <-time.After(5 * time.Second):
			t.Fatal("Run's reconnect dial stalled past 5s (internal/device/relayssh.relaySetupTimeout): hedged dial outlived its bound")
		}

		elapsed := rStart.Sub(hStart)
		maxWant := cfg.ProbeTimeout - cfg.HedgeDelay + cfg.Backoff[0] + hedgeHandoffWait + 100*time.Millisecond
		if elapsed > maxWant || elapsed > hedgeDialTimeout {
			t.Fatalf("elapsed from hedge start to Run reconnect dial = %s, want <= %s", elapsed, maxWant)
		}

		var hErr error
		select {
		case hErr = <-hedgeErr:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial did not report its context error")
		}
		if !errors.Is(hErr, context.Canceled) && !errors.Is(hErr, context.DeadlineExceeded) {
			t.Fatalf("HedgeDial hctx.Err() = %v, want Canceled or DeadlineExceeded", hErr)
		}

		gp.releaseNow()
		h.close()
	})
}

// TestProbeNowRoamCancelsFailingHedgeAndRetries verifies that when a second
// ProbeNow arrives while an earlier HedgeDial is stuck failing on the old
// network, the old HedgeDial's context is cancelled and a fresh HedgeDial is
// started and completes the live swap.
func TestProbeNowRoamCancelsFailingHedgeAndRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			gp              *gatePongConn
			hedge1Started   = make(chan struct{})
			hedge1Cancelled = make(chan struct{})
			hedge2Started   = make(chan struct{})
			hedgeCall       atomic.Int32
			commitCount     atomic.Int32
		)

		cfg := hedgeCfg()
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			switch hedgeCall.Add(1) {
			case 1:
				close(hedge1Started)
				<-hctx.Done()
				close(hedge1Cancelled)
				return nil, nil, hctx.Err()
			case 2:
				close(hedge2Started)
				c2, _ := h.pipe()
				return c2, func() { commitCount.Add(1) }, nil
			default:
				return nil, nil, errors.New("unexpected hedge dial")
			}
		}

		var dialN atomic.Int32
		h.start(func() (net.Conn, error) {
			if dialN.Add(1) > 1 {
				return nil, errors.New("unexpected primary redial")
			}
			var c1 net.Conn
			c1, _, gp = h.pipeGatedPong()
			return c1, nil
		}, cfg)
		defer gp.releaseNow()
		h.confirmOpen()

		h.cl.ProbeNow()
		<-gp.seenCh
		<-hedge1Started

		// Roam #2 arrives while HedgeDial #1 is stuck.
		h.cl.ProbeNow()
		waitSig(t, hedge1Cancelled, time.Second, "HedgeDial #1 was not cancelled on second ProbeNow")
		waitSig(t, hedge2Started, time.Second, "HedgeDial #2 did not start on second ProbeNow")
		synctest.Wait()

		assertDeliver(t, h.cl.Conn(), h.sc, "roam-retry-hedge-ok")
		if got := commitCount.Load(); got != 1 {
			t.Fatalf("commitCount = %d, want 1", got)
		}
		if got := dialN.Load(); got != 1 {
			t.Fatalf("primary dialN = %d, want 1 (live swap should avoid redial)", got)
		}

		gp.releaseNow()
		h.close()
	})
}

// TestProbeNowHedgeAllowedAgainOnSameGen verifies that a transport generation
// is not permanently locked out of hedging after one hedge attempt fails or is
// discarded when the old transport recovers.
func TestProbeNowHedgeAllowedAgainOnSameGen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			gp            *gatePongConn
			hedgeCall     atomic.Int32
			commitCount   atomic.Int32
			hedge1Failed  = make(chan struct{})
			hedge2Started = make(chan struct{})
		)

		cfg := hedgeCfg()
		cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
			if hedgeCall.Add(1) == 1 {
				close(hedge1Failed)
				return nil, nil, errors.New("transient hedge failure")
			}
			close(hedge2Started)
			c2, _ := h.pipe()
			return c2, func() { commitCount.Add(1) }, nil
		}

		h.start(func() (net.Conn, error) {
			var c1 net.Conn
			c1, _, gp = h.pipeGatedPong()
			return c1, nil
		}, cfg)
		defer gp.releaseNow()
		h.confirmOpen()

		gen1 := h.cl.s.genOf()
		probe1Alive := make(chan struct{}, 1)
		h.cl.ProbeNowWithAlive(func() {
			select {
			case probe1Alive <- struct{}{}:
			default:
			}
		})
		<-gp.seenCh
		waitSig(t, hedge1Failed, time.Second, "first HedgeDial did not run")
		synctest.Wait()
		if got := hedgeCall.Load(); got != 1 {
			t.Fatalf("after first probe: hedgeCall = %d, want 1", got)
		}

		gp.releaseNow()
		waitSig(t, probe1Alive, time.Second, "first probe did not resolve after releasing PONG")
		synctest.Wait()
		if got := h.cl.s.genOf(); got != gen1 {
			t.Fatalf("gen changed from %d to %d after old transport recovered", gen1, got)
		}

		// Second ProbeNow on the SAME gen 1: must NOT be locked out of hedging.
		gp.rearm()
		h.cl.ProbeNow()
		<-gp.seenCh
		waitSig(t, hedge2Started, time.Second, "second HedgeDial did not start on same gen")
		synctest.Wait()

		assertDeliver(t, h.cl.Conn(), h.sc, "second-hedge-same-gen")
		if got := hedgeCall.Load(); got != 2 {
			t.Fatalf("hedgeCall = %d, want 2", got)
		}
		if got := commitCount.Load(); got != 1 {
			t.Fatalf("commitCount = %d, want 1", got)
		}

		gp.releaseNow()
		h.close()
	})
}
