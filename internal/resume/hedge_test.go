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

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.Backoff = []time.Duration{50 * time.Millisecond}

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
