package resume

import (
	"bufio"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay verifies that a
// healthy transport answering ProbeNow's PING in 50ms (< 400ms HedgeDelay)
// never triggers a speculative second dial().
func TestProbeNowHedgedDialSkipsWhenPongArrivesBeforeHedgeDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 25 * time.Millisecond // 50ms RTT < 400ms HedgeDelay
		h := newSynctestHarness(t)

		var dialN atomic.Int32
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond

		h.start(func() (net.Conn, error) {
			dialN.Add(1)
			c, s := newDelayedPipe(oneWay)
			h.track(c)
			h.serve(s)
			return c, nil
		}, cfg)
		h.confirmOpen()
		gen0 := h.cl.s.genOf()

		h.cl.ProbeNow()
		// Wait past HedgeDelay; PONG arrives at ~50ms so no hedge should fire.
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
// PONG arrives on the old transport after HedgeDelay while the hedged dial()
// is still in flight, the old transport stays active and the hedged net.Conn
// is closed cleanly.
func TestProbeNowHedgedDialDiscardsWhenOldTransportRecoversLate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN         atomic.Int32
			pongSeen      = make(chan struct{})
			releasePong   = make(chan struct{})
			hedgedStarted = make(chan struct{})
			releaseHedge  = make(chan struct{})
			hedgedClosed  = make(chan struct{})
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond

		h.start(func() (net.Conn, error) {
			if dialN.Add(1) == 1 {
				c1, s1 := net.Pipe()
				h.track(c1, s1)
				h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
				return c1, nil
			}
			close(hedgedStarted)
			<-releaseHedge
			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(s2)
			return &closeNotifyConn{Conn: c2, closed: hedgedClosed}, nil
		}, cfg)
		h.confirmOpen()
		gen0 := h.cl.s.genOf()

		h.cl.ProbeNow()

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

		if g := h.cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d, want old transport to stay active", gen0, g)
		}
		if got := dialN.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2", got)
		}

		// Verify old transport still carries traffic cleanly.
		if _, err := h.cl.Conn().Write([]byte("still-gen0")); err != nil {
			t.Fatalf("write on gen0: %v", err)
		}
		if got := string(readN(t, h.sc, len("still-gen0"))); got != "still-gen0" {
			t.Fatalf("read on gen0 = %q, want %q", got, "still-gen0")
		}

		h.close()
	})
}

// TestProbeNowHedgedDialHandsOffToRunOnDetach verifies that when the old
// transport detaches while a hedged dial() is in flight, Run() reuses the
// hedged net.Conn instead of calling dial() a third time.
func TestProbeNowHedgedDialHandsOffToRunOnDetach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN         atomic.Int32
			pongSeen      = make(chan struct{})
			releasePong   = make(chan struct{})
			hedgedStarted = make(chan struct{})
			releaseHedge  = make(chan struct{})
			mu            sync.Mutex
			firstC        net.Conn
			firstS        net.Conn
		)

		dialEntered := make(chan struct{}, 1)
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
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
			n := dialN.Add(1)
			if n == 1 {
				c1, s1 := net.Pipe()
				mu.Lock()
				firstC, firstS = c1, s1
				mu.Unlock()
				h.track(c1, s1)
				h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
				return c1, nil
			}
			if n == 2 {
				close(hedgedStarted)
				<-releaseHedge
			}
			c2, s2 := net.Pipe()
			h.track(c2)
			h.serve(s2)
			return c2, nil
		}, cfg)
		h.confirmOpen()

		h.cl.ProbeNow()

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
		// wait until Run() exits Backoff[0] (50ms) and reaches its dial step.
		mu.Lock()
		c1, s1 := firstC, firstS
		mu.Unlock()
		_ = c1.Close()
		_ = s1.Close()
		close(releasePong)
		select {
		case <-dialEntered:
		case <-time.After(time.Second):
			t.Fatal("Run() did not reach dial step after detach")
		}
		synctest.Wait()

		// Release the hedged dial; Run() must reuse it without a 3rd dial().
		close(releaseHedge)

		if _, err := h.cl.Conn().Write([]byte("after-handoff")); err != nil {
			t.Fatalf("write after handoff: %v", err)
		}
		if got := string(readN(t, h.sc, len("after-handoff"))); got != "after-handoff" {
			t.Fatalf("read after handoff = %q, want %q", got, "after-handoff")
		}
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
	// Very high RTT (1500ms -> 1.5x = 2250ms): capped at probeTimeout/2 (1s)
	// so hedging still starts early enough to finish before probeTimeout severs
	// the link.
	s.setRTT(1500*time.Millisecond, false)
	if got := s.effectiveHedgeDelay(2 * time.Second); got != time.Second {
		t.Fatalf("1500ms RTT with 2s probeTimeout: got %s, want 1s (probeTimeout/2 cap)", got)
	}
	// Base HedgeDelay >= probeTimeout disables hedging.
	if got := s.effectiveHedgeDelay(400 * time.Millisecond); got != 0 {
		t.Fatalf("base HedgeDelay == probeTimeout: got %s, want 0", got)
	}
}

// TestProbeNowHedgeDialCommitAndDiscard verifies that Config.HedgeDial's commit
// callback is NOT called when the old transport recovers late (and its ctx is
// cancelled), and IS called only after a hedged swap succeeds.
func TestProbeNowHedgeDialCommitAndDiscard(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			pongSeen     = make(chan struct{})
			releasePong  = make(chan struct{})
			hedgeCtxDone = make(chan struct{})
			hedgeStarted = make(chan struct{})
			commitCount  atomic.Int32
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
		h.start(func() (net.Conn, error) {
			if dialed.Swap(true) {
				return nil, errors.New("unexpected primary dial")
			}
			c1, s1 := net.Pipe()
			h.track(c1, s1)
			h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
			return c1, nil
		}, cfg)
		h.confirmOpen()

		h.cl.ProbeNow()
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

		h.close()
	})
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
			pongSeen     = make(chan struct{})
			releasePong  = make(chan struct{})
			hedgePinged  = make(chan struct{})
			hedgeClosed  = make(chan struct{})
			downAt       atomic.Int64
			probeStartAt time.Time
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.HandshakeTimeout = 10 * time.Second
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			// Return a blackholed conn (no deadline support, peer reads PING
			// and never replies).
			c2Raw, s2 := net.Pipe()
			h.track(c2Raw, s2)
			go func() {
				br := bufio.NewReader(s2)
				if err := readMagic(br); err != nil {
					return
				}
				if _, _, err := readFrame(br); err != nil {
					return
				}
				close(hedgePinged)
				<-h.ctx.Done()
			}()
			return &noDeadlineConn{Conn: &closeNotifyConn{Conn: c2Raw, closed: hedgeClosed}}, nil, nil
		}

		h.start(func() (net.Conn, error) {
			n := dialN.Add(1)
			if n == 1 {
				c1, s1 := net.Pipe()
				h.track(c1, s1)
				h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
				return c1, nil
			}
			c3, s3 := net.Pipe()
			h.track(c3)
			h.serve(s3)
			return c3, nil
		}, cfg)
		h.confirmOpen()

		h.cl.OnTransport(func(up bool) {
			if !up {
				downAt.CompareAndSwap(0, time.Now().UnixNano())
			}
		})
		defer h.cl.OnTransport(nil)

		probeStartAt = time.Now()
		h.cl.ProbeNow()

		<-pongSeen
		<-hedgePinged

		// While the blackholed hedge is stuck in probeRTT, neither swapMu nor
		// s.frozen may be held.
		if !h.cl.swapMu.TryLock() {
			t.Fatal("swapMu is held while hedged probeRTT is in flight")
		}
		h.cl.swapMu.Unlock()
		h.cl.s.mu.Lock()
		frozen := h.cl.s.frozen
		h.cl.s.mu.Unlock()
		if frozen {
			t.Fatal("session is frozen while hedged probeRTT is in flight")
		}

		// Advance past ProbeTimeout (2s) + hedge probeRTT timeout (2s from 400ms
		// = 2.4s), well below HandshakeTimeout (10s).
		select {
		case <-hedgeClosed:
		case <-time.After(4 * time.Second):
			t.Fatal("blackholed hedged conn was not aborted within ProbeTimeout")
		}

		// Old transport must have been severed right around ProbeTimeout (2s).
		if got := downAt.Load(); got == 0 {
			t.Fatal("old transport was never severed by ProbeTimeout")
		} else {
			elapsed := time.Unix(0, got).Sub(probeStartAt)
			if elapsed > 2500*time.Millisecond {
				t.Fatalf("old transport severed after %v, want ~%v (ProbeTimeout)", elapsed, cfg.ProbeTimeout)
			}
		}

		// Reconnect via primary dial (c3) must succeed and deliver bytes.
		if _, err := h.cl.Conn().Write([]byte("recovered")); err != nil {
			t.Fatalf("write after blackholed hedge: %v", err)
		}
		if got := string(readN(t, h.sc, len("recovered"))); got != "recovered" {
			t.Fatalf("read = %q, want recovered", got)
		}
		close(releasePong)
		h.close()
	})
}

// TestHandoffHedgedLockedDiscardsStaleGenAfterReconnect (B14) proves that if
// gen detaches and Run reconnects to gen+1 before trySwapOrHandoff reaches
// handoffHedgedLocked, hr.tr is closed immediately and NOT leaked into hedgedCh
// (so a later disconnect does not reuse the stale transport).
func TestHandoffHedgedLockedDiscardsStaleGenAfterReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			dialN atomic.Int32
			mu    sync.Mutex
			conns []net.Conn
		)
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.HedgeDelay = -1 // drive trySwapOrHandoff / handoffHedgedLocked directly
		cfg.Backoff = []time.Duration{10 * time.Millisecond}

		h.start(func() (net.Conn, error) {
			dialN.Add(1)
			c, s := net.Pipe()
			mu.Lock()
			conns = append(conns, c, s)
			mu.Unlock()
			h.track(c)
			h.serve(s)
			return c, nil
		}, cfg)
		h.confirmOpen()

		gen1 := h.cl.s.genOf()
		start := time.Now()
		h.cl.s.mu.Lock()
		recvSeq1 := h.cl.s.recvSeq
		h.cl.s.mu.Unlock()

		// Disconnect gen 1 and let Run reconnect to gen 2.
		reconnected := make(chan struct{}, 1)
		h.cl.OnTransport(func(up bool) {
			if up && h.cl.s.genOf() > gen1 {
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
		select {
		case <-reconnected:
		case <-time.After(time.Second):
			t.Fatal("client did not reconnect to gen 2")
		}
		gen2 := h.cl.s.genOf()
		if gen2 <= gen1 {
			t.Fatalf("expected gen > %d after reconnect, got %d", gen1, gen2)
		}

		// Case 1: trySwapOrHandoff for stale gen 1 while gen 2 is connected.
		stale1Raw, stale1Peer := net.Pipe()
		stale1Closed := make(chan struct{})
		h.track(stale1Raw, stale1Peer)
		h.cl.trySwapOrHandoff(gen1, start, recvSeq1, time.Second, hedgedResult{
			tr: &closeNotifyConn{Conn: stale1Raw, closed: stale1Closed},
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
		h.cl.handoffHedgedLocked(gen1, hedgedResult{
			tr: &closeNotifyConn{Conn: stale2Raw, closed: stale2Closed},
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

		// Run should reconnect via primary dial (dial #3) cleanly.
		if _, err := h.cl.Conn().Write([]byte("gen3-ok")); err != nil {
			t.Fatalf("write after stale handoff: %v", err)
		}
		if got := string(readN(t, h.sc, len("gen3-ok"))); got != "gen3-ok" {
			t.Fatalf("read = %q, want gen3-ok", got)
		}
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
		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.HedgeDelay = -1
		cfg.Backoff = []time.Duration{time.Hour}
		cfg.HedgeDial = func(ctx context.Context) (net.Conn, func(), error) {
			hedgeCalls.Add(1)
			return nil, nil, errors.New("should not be called")
		}

		c1, s1 := net.Pipe()
		h.track(c1)
		h.serve(s1)
		h.start(oneShotDial(c1), cfg)
		h.confirmOpen()

		h.cl.s.mu.Lock()
		gen := h.cl.s.gen
		recvSeq := h.cl.s.recvSeq
		h.cl.s.mu.Unlock()
		start := time.Now()

		// Detach gen before startHedgedDial runs.
		h.cl.s.detach(gen)
		h.cl.startHedgedDial(gen, start, recvSeq, time.Second)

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
			dialN           atomic.Int32
			commitN         atomic.Int32
			oldPongSeen     = make(chan struct{})
			releaseOldPong  = make(chan struct{})
			hedgePongSeen   = make(chan struct{})
			releaseHedgePng = make(chan struct{})
			mu              sync.Mutex
			firstC, firstS  net.Conn
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			c2, s2 := net.Pipe()
			h.track(c2, s2)
			h.serve(&gatePongConn{Conn: s2, seenCh: hedgePongSeen, release: releaseHedgePng})
			return c2, func() { commitN.Add(1) }, nil
		}

		h.start(func() (net.Conn, error) {
			if dialN.Add(1) > 1 {
				return nil, errors.New("unexpected primary redial")
			}
			c1, s1 := net.Pipe()
			mu.Lock()
			firstC, firstS = c1, s1
			mu.Unlock()
			h.track(c1, s1)
			h.serve(&gatePongConn{Conn: s1, seenCh: oldPongSeen, release: releaseOldPong})
			return c1, nil
		}, cfg)
		h.confirmOpen()

		h.cl.ProbeNow()
		<-oldPongSeen
		// Wait for HedgeDelay (400ms) -> HedgeDial -> trySwapOrHandoff -> probeRTT
		// sending magic+PING on c2 and server gating PONG on s2.
		<-hedgePongSeen

		// Detach old transport mid-probeRTT! Run will wait on activeHedgedDial().
		mu.Lock()
		c1, s1 := firstC, firstS
		mu.Unlock()
		_ = c1.Close()
		_ = s1.Close()
		close(releaseOldPong)
		synctest.Wait()

		// Release PONG on hedged s2: probeRTT finishes with hr.br != nil,
		// trySwapOrHandoff sees hedgeDetached and hands hr off to Run, which
		// must reattach using hr.br without resending magic.
		close(releaseHedgePng)

		const msg = "mid-probe-handoff-ok"
		if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
			t.Fatalf("write after mid-probe handoff: %v", err)
		}
		if got := string(readN(t, h.sc, len(msg))); got != msg {
			t.Fatalf("read = %q, want %q", got, msg)
		}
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
// reconnect dial past that window (for example, up to internal/device/relayssh's 5s
// relaySetupTimeout on a half-open pooled relay connection).
func TestHedgeDialTimeoutBoundsReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			pongSeen    = make(chan struct{})
			releasePong = make(chan struct{})
			releaseOnce sync.Once
			hedgeAt     = make(chan time.Time, 1)
			hedgeErr    = make(chan error, 1)
			redialAt    = make(chan time.Time, 1)
		)
		unblockPong := func() { releaseOnce.Do(func() { close(releasePong) }) }
		defer unblockPong()

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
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
				c1, s1 := net.Pipe()
				h.track(c1, s1)
				h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
				return c1, nil
			case 2:
				redialAt <- time.Now()
				c2, s2 := net.Pipe()
				h.track(c2, s2)
				h.serve(s2)
				return c2, nil
			default:
				return nil, errors.New("unexpected third dial")
			}
		}, cfg)
		h.confirmOpen()

		h.cl.ProbeNow()
		select {
		case <-pongSeen:
		case <-time.After(time.Second):
			t.Fatal("server never saw probe PING")
		}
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
		// Run aborts the stuck hedge after hedgeHandoffWait post-detach (well
		// below hedgeDialTimeout).
		maxWant := cfg.ProbeTimeout - cfg.HedgeDelay + cfg.Backoff[0] + hedgeHandoffWait + 100*time.Millisecond
		if elapsed > maxWant || elapsed > hedgeDialTimeout {
			t.Fatalf("elapsed from hedge start to Run reconnect dial = %s, want <= %s",
				elapsed, maxWant)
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

		unblockPong()
		h.close()
	})
}

// TestProbeNowRoamCancelsFailingHedgeAndRetries verifies that when a second
// ProbeNow arrives (e.g. a new iface roam) while an earlier HedgeDial is stuck
// failing on the old network, the old HedgeDial's context is cancelled and a
// fresh HedgeDial is started and can complete the live swap.
func TestProbeNowRoamCancelsFailingHedgeAndRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			pongSeen        = make(chan struct{})
			releasePong     = make(chan struct{})
			releaseOnce     sync.Once
			hedge1Started   = make(chan struct{})
			hedge1Cancelled = make(chan struct{})
			hedge2Started   = make(chan struct{})
			hedgeCall       atomic.Int32
			commitCount     atomic.Int32
		)
		unblockPong := func() { releaseOnce.Do(func() { close(releasePong) }) }
		defer unblockPong()

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			switch hedgeCall.Add(1) {
			case 1:
				close(hedge1Started)
				<-hctx.Done()
				close(hedge1Cancelled)
				return nil, nil, hctx.Err()
			case 2:
				close(hedge2Started)
				c2, s2 := net.Pipe()
				h.track(c2, s2)
				h.serve(s2)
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
			c1, s1 := net.Pipe()
			h.track(c1, s1)
			h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
			return c1, nil
		}, cfg)
		h.confirmOpen()

		// Roam #1 triggers ProbeNow -> HedgeDial #1 starts at 400ms and stalls.
		h.cl.ProbeNow()
		<-pongSeen
		<-hedge1Started

		// Roam #2 arrives while HedgeDial #1 is stuck: ProbeNow must cancel
		// HedgeDial #1 and immediately launch HedgeDial #2, which swaps live.
		h.cl.ProbeNow()

		select {
		case <-hedge1Cancelled:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial #1 was not cancelled on second ProbeNow")
		}
		select {
		case <-hedge2Started:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial #2 did not start on second ProbeNow")
		}
		synctest.Wait()

		const msg = "roam-retry-hedge-ok"
		if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
			t.Fatalf("write after second hedge swap: %v", err)
		}
		if got := string(readN(t, h.sc, len(msg))); got != msg {
			t.Fatalf("read = %q, want %q", got, msg)
		}
		if got := commitCount.Load(); got != 1 {
			t.Fatalf("commitCount = %d, want 1", got)
		}
		if got := dialN.Load(); got != 1 {
			t.Fatalf("primary dialN = %d, want 1 (live swap should avoid redial)", got)
		}

		unblockPong()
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
			hedgeCall     atomic.Int32
			commitCount   atomic.Int32
			hedge1Failed  = make(chan struct{})
			hedge2Started = make(chan struct{})
			mu            sync.Mutex
			gateActive    = true
			pongSeen      = make(chan struct{}, 2)
			releasePong   = make(chan struct{})
		)

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			if hedgeCall.Add(1) == 1 {
				close(hedge1Failed)
				return nil, nil, errors.New("transient hedge failure")
			}
			close(hedge2Started)
			c2, s2 := net.Pipe()
			h.track(c2, s2)
			h.serve(s2)
			return c2, func() { commitCount.Add(1) }, nil
		}

		h.start(func() (net.Conn, error) {
			c1, s1 := net.Pipe()
			h.track(c1, s1)
			h.serve(&dynamicGatePongConn{
				Conn: s1,
				shouldGate: func() (bool, chan struct{}, chan struct{}) {
					mu.Lock()
					defer mu.Unlock()
					return gateActive, pongSeen, releasePong
				},
			})
			return c1, nil
		}, cfg)
		h.confirmOpen()

		// First ProbeNow: HedgeDial #1 fails transiently, then old transport
		// answers PONG so the session stays on gen 1.
		gen1 := h.cl.s.genOf()
		probe1Alive := make(chan struct{}, 1)
		h.cl.ProbeNowWithAlive(func() {
			select {
			case probe1Alive <- struct{}{}:
			default:
			}
		})
		<-pongSeen
		select {
		case <-hedge1Failed:
		case <-time.After(time.Second):
			t.Fatal("first HedgeDial did not run")
		}
		synctest.Wait()
		if got := hedgeCall.Load(); got != 1 {
			t.Fatalf("after first probe: hedgeCall = %d, want 1", got)
		}

		// Let the old transport recover on gen 1.
		mu.Lock()
		gateActive = false
		close(releasePong)
		mu.Unlock()
		select {
		case <-probe1Alive:
		case <-time.After(time.Second):
			t.Fatal("first probe did not resolve after releasing PONG")
		}
		synctest.Wait()

		if got := h.cl.s.genOf(); got != gen1 {
			t.Fatalf("gen changed from %d to %d after old transport recovered", gen1, got)
		}

		// Second ProbeNow on the SAME gen 1: must NOT be locked out of hedging.
		mu.Lock()
		releasePong = make(chan struct{})
		gateActive = true
		mu.Unlock()
		defer func() {
			mu.Lock()
			if gateActive {
				gateActive = false
				close(releasePong)
			}
			mu.Unlock()
		}()

		h.cl.ProbeNow()
		<-pongSeen
		select {
		case <-hedge2Started:
		case <-time.After(time.Second):
			t.Fatal("second HedgeDial did not start on same gen")
		}
		synctest.Wait()

		const msg = "second-hedge-same-gen"
		if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
			t.Fatalf("write after second hedge: %v", err)
		}
		if got := string(readN(t, h.sc, len(msg))); got != msg {
			t.Fatalf("read = %q, want %q", got, msg)
		}
		if got := hedgeCall.Load(); got != 2 {
			t.Fatalf("hedgeCall = %d, want 2", got)
		}
		if got := commitCount.Load(); got != 1 {
			t.Fatalf("commitCount = %d, want 1", got)
		}

		mu.Lock()
		if gateActive {
			gateActive = false
			close(releasePong)
		}
		mu.Unlock()
		h.close()
	})
}

type dynamicGatePongConn struct {
	net.Conn
	shouldGate func() (bool, chan struct{}, chan struct{})
}

func (g *dynamicGatePongConn) Write(p []byte) (int, error) {
	if len(p) == 5 && p[0] == framePong {
		if active, seen, rel := g.shouldGate(); active {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-rel
		}
	}
	return g.Conn.Write(p)
}
