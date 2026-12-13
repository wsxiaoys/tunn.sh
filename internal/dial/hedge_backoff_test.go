package dial

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// TestHedgeFallbackDefaultBackoffSchedule verifies the production hedge-fallback
// hold schedule: streak 1 has no hold (allowing a genuine one-time roam to
// rebind UDP and recover direct promptly), streaks 2..4+ escalate 30s -> 1m ->
// 2m (repeating), and a direct path surviving >= 2*UpgradeCooldown resets the
// streak to 1 (no hold).
func TestHedgeFallbackDefaultBackoffSchedule(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	r := &runner{
		now:      clock.Now,
		newTimer: clock.NewTimer, // disables random jitter for deterministic assertions
	}

	// Streak 1: single roam gets immediate retry (0 hold).
	directStart := clock.Now()
	clock.Advance(5 * time.Second)
	if got := r.recordHedgeFallback(directStart); got != 0 {
		t.Fatalf("streak 1 hold = %s, want 0", got)
	}
	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("streak 1 remaining = %s, want 0", rem)
	}

	// Streak 2: repeated quick failure holds for DefaultUpgradeCooldown (30s).
	directStart = clock.Now()
	clock.Advance(5 * time.Second)
	if got := r.recordHedgeFallback(directStart); got != DefaultUpgradeCooldown {
		t.Fatalf("streak 2 hold = %s, want %s", got, DefaultUpgradeCooldown)
	}
	if rem := r.hedgeHoldRemaining(); rem != DefaultUpgradeCooldown {
		t.Fatalf("streak 2 remaining = %s, want %s", rem, DefaultUpgradeCooldown)
	}

	// Streak 3: escalates to DefaultUpgradeBackoff[1] (1m).
	clock.Advance(DefaultUpgradeCooldown)
	directStart = clock.Now()
	clock.Advance(5 * time.Second)
	if got := r.recordHedgeFallback(directStart); got != DefaultUpgradeBackoff[1] {
		t.Fatalf("streak 3 hold = %s, want %s", got, DefaultUpgradeBackoff[1])
	}

	// Streak 4: escalates to DefaultUpgradeBackoff[2] (2m).
	clock.Advance(DefaultUpgradeBackoff[1])
	directStart = clock.Now()
	clock.Advance(5 * time.Second)
	if got := r.recordHedgeFallback(directStart); got != DefaultUpgradeBackoff[2] {
		t.Fatalf("streak 4 hold = %s, want %s", got, DefaultUpgradeBackoff[2])
	}

	// Streak 5: repeats the cap (2m).
	clock.Advance(DefaultUpgradeBackoff[2])
	directStart = clock.Now()
	clock.Advance(5 * time.Second)
	if got := r.recordHedgeFallback(directStart); got != DefaultUpgradeBackoff[2] {
		t.Fatalf("streak 5 hold = %s, want %s", got, DefaultUpgradeBackoff[2])
	}

	// A direct path that survives >= 2*UpgradeCooldown resets the streak to 1 (0 hold).
	clock.Advance(DefaultUpgradeBackoff[2])
	directStart = clock.Now()
	clock.Advance(2 * DefaultUpgradeCooldown)
	if got := r.recordHedgeFallback(directStart); got != 0 {
		t.Fatalf("post-stable hold = %s, want 0", got)
	}
	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("post-stable remaining = %s, want 0", rem)
	}
}

// TestHedgeFallbackFromDirectHoldsAndEscalatesBackoff verifies that a first
// hedged fallback from pathDirect kicks upgrade immediately (one-time roam),
// consecutive short-lived direct cycles hold and escalate (1x -> 2x cooldown),
// and a stable direct period (>= 2*UpgradeCooldown) resets the streak to 1.
func TestHedgeFallbackFromDirectHoldsAndEscalatesBackoff(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var probes atomic.Int32
	probeCh := make(chan struct{}, 8)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            10 * time.Millisecond,
		PeerRelayWindow:      20 * time.Millisecond,
		UpgradeDelay:         10 * time.Millisecond,
		UpgradeWindow:        200 * time.Millisecond,
		UpgradeCooldown:      100 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		select {
		case probeCh <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}

	r.setPathTier(pathDirect)
	r.lastDirectChange.Store(clock.Now().UnixNano())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	// Wait for initial UpgradeDelay (10ms) and advance into pathDirect steady-state.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	clock.WaitForDuration(t, 20*time.Millisecond)

	// Streak 1: first hedged fallback from direct allows immediate re-probe.
	conn1, commit1, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial 1: %v", err)
	}
	defer conn1.Close()
	commit1()

	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier after hedge commit 1 = %v, want relay", got)
	}
	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("hedgeHoldRemaining 1 = %s, want 0", rem)
	}
	select {
	case <-probeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not probe promptly on streak-1 hedge fallback")
	}

	// Streak 2: land back on direct and hedge again after only 10ms (< 200ms).
	// Must hold for 1x UpgradeCooldown (100ms) and ignore kicks during the hold.
	r.setPathTier(pathDirect)
	r.lastDirectChange.Store(clock.Now().UnixNano())
	clock.Advance(10 * time.Millisecond)

	conn2, commit2, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial 2: %v", err)
	}
	defer conn2.Close()
	commit2()

	if rem := r.hedgeHoldRemaining(); rem != 100*time.Millisecond {
		t.Fatalf("hedgeHoldRemaining 2 = %s, want 100ms", rem)
	}

	// Even kicking 1ms before hold expiry must still hold for the remaining 1ms.
	clock.Advance(99 * time.Millisecond)
	r.kickUpgrade()
	clock.WaitForDuration(t, 1*time.Millisecond)
	if n := probes.Load(); n != 1 {
		t.Fatalf("probed %d time(s) during hedge hold 2, want 1", n)
	}

	// Crossing the 100ms hold allows the second probe to run.
	clock.Advance(1 * time.Millisecond)
	select {
	case <-probeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not probe after hedge hold 2 expired")
	}

	// Streak 3: land back on direct and hedge again after 10ms.
	// Hold must escalate to 2x UpgradeCooldown (200ms).
	r.setPathTier(pathDirect)
	r.lastDirectChange.Store(clock.Now().UnixNano())
	clock.Advance(10 * time.Millisecond)

	conn3, commit3, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial 3: %v", err)
	}
	defer conn3.Close()
	commit3()

	if rem := r.hedgeHoldRemaining(); rem != 200*time.Millisecond {
		t.Fatalf("hedgeHoldRemaining 3 = %s, want 200ms", rem)
	}
	clock.Advance(150 * time.Millisecond)
	r.kickUpgrade()
	clock.WaitForDuration(t, 50*time.Millisecond)
	if n := probes.Load(); n != 2 {
		t.Fatalf("probed %d time(s) during escalated hedge hold 3, want 2", n)
	}
	clock.Advance(50 * time.Millisecond)
	select {
	case <-probeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not probe after escalated hedge hold 3 expired")
	}

	// Stable direct path (>= 2*UpgradeCooldown = 200ms): streak resets to 1 (0 hold).
	r.setPathTier(pathDirect)
	r.lastDirectChange.Store(clock.Now().UnixNano())
	clock.Advance(200 * time.Millisecond)

	conn4, commit4, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial 4: %v", err)
	}
	defer conn4.Close()
	commit4()

	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("hedgeHoldRemaining 4 after stable direct = %s, want 0", rem)
	}
}

// TestHedgeFallbackFromNonDirectKicksUpgrade verifies that a hedged fallback
// while NOT riding pathDirect (e.g. from pathPeerRelay) still kicks upgradeLoop
// immediately with no hedge hold.
func TestHedgeFallbackFromNonDirectKicksUpgrade(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	probeCh := make(chan struct{}, 4)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		UpgradeDelay:    10 * time.Second,
		UpgradeWindow:   200 * time.Millisecond,
		UpgradeCooldown: 5 * time.Second,
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeCh <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}

	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	clock.WaitForDuration(t, 10*time.Second)

	conn, commit, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial: %v", err)
	}
	defer conn.Close()
	commit()

	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("hedgeHoldRemaining = %s, want 0 for non-direct hedge", rem)
	}
	select {
	case <-probeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not probe promptly after non-direct hedge fallback")
	}
}

// TestProbeOnNetworkChangeRespectsUpgradeBackoff verifies that a Probe signal
// (network change) while on a non-direct tier does NOT clear an active hedge
// hold or kick upgradeLoop while a hedge hold or direct-degrade cooldown is in
// flight, while still kicking upgradeLoop when no hold is active.
func TestProbeOnNetworkChangeRespectsUpgradeBackoff(t *testing.T) {
	t.Parallel()

	t.Run("hedge-hold-preserved", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		probeCh := make(chan struct{}, 4)
		netProbe := make(chan struct{})
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			UpgradeDelay:    10 * time.Millisecond,
			UpgradeWindow:   200 * time.Millisecond,
			UpgradeCooldown: 30 * time.Second,
			Probe:           netProbe,
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			select {
			case probeCh <- struct{}{}:
			default:
			}
			return peer{}, errors.New("no direct")
		}

		// Put runner into streak-2 hedge-held relay state (30s hold).
		for i := 0; i < 2; i++ {
			r.setPathTier(pathDirect)
			r.lastDirectChange.Store(clock.Now().UnixNano())
			clock.Advance(2 * time.Second)
			conn, commit, err := r.hedgeDial(context.Background())
			if err != nil {
				t.Fatalf("hedgeDial %d: %v", i+1, err)
			}
			defer conn.Close()
			commit()
		}
		if rem := r.hedgeHoldRemaining(); rem != 30*time.Second {
			t.Fatalf("hedgeHoldRemaining = %s, want 30s", rem)
		}
		// Drain any kick from streak-1 before starting upgradeLoop.
		select {
		case <-r.upgradeKick:
		default:
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)
		go r.probeOnNetworkChange(ctx, cl)

		// Wait for upgradeLoop to arm its initial UpgradeDelay, advance past it so
		// it parks on the 30s hedge hold.
		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		wantRem := 30*time.Second - 10*time.Millisecond
		clock.WaitForDuration(t, wantRem)

		// Send two Probe signals on the unbuffered channel so the first is
		// guaranteed to have completed handleChange before we assert.
		for i := 0; i < 2; i++ {
			select {
			case netProbe <- struct{}{}:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out sending probe %d", i+1)
			}
		}

		if rem := r.hedgeHoldRemaining(); rem != wantRem {
			t.Fatalf("hedgeHoldRemaining after network change = %s, want %s", rem, wantRem)
		}
		select {
		case <-r.upgradeKick:
			t.Fatal("upgradeKick was signaled during active hedge hold")
		default:
		}
		select {
		case <-probeCh:
			t.Fatal("upgradeLoop probed during active hedge hold")
		default:
		}

		// Once the hold expires naturally, upgradeLoop probes as scheduled.
		clock.Advance(wantRem)
		select {
		case <-probeCh:
		case <-time.After(3 * time.Second):
			t.Fatal("upgradeLoop did not probe after hedge hold expired")
		}
	})

	t.Run("direct-degrade-hold-preserved", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		probeCh := make(chan struct{}, 4)
		netProbe := make(chan struct{})
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			UpgradeDelay:    10 * time.Millisecond,
			UpgradeWindow:   200 * time.Millisecond,
			UpgradeCooldown: 30 * time.Second,
			Probe:           netProbe,
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			select {
			case probeCh <- struct{}{}:
			default:
			}
			return peer{}, errors.New("no direct")
		}

		r.setPathTier(pathPeerRelay)
		r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)
		go r.probeOnNetworkChange(ctx, cl)

		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		wantRem := 30*time.Second - 10*time.Millisecond
		clock.WaitForDuration(t, wantRem)

		for i := 0; i < 2; i++ {
			select {
			case netProbe <- struct{}{}:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out sending probe %d", i+1)
			}
		}

		if rem := r.directDegradeHoldRemaining(30 * time.Second); rem != wantRem {
			t.Fatalf("directDegradeHoldRemaining = %s, want %s", rem, wantRem)
		}
		select {
		case <-r.upgradeKick:
			t.Fatal("upgradeKick was signaled during direct-degrade cooldown")
		default:
		}
		select {
		case <-probeCh:
			t.Fatal("upgradeLoop probed during direct-degrade cooldown")
		default:
		}
	})

	t.Run("no-hold-kicks-upgrade", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		probeCh := make(chan struct{}, 4)
		netProbe := make(chan struct{}, 1)
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			UpgradeDelay:    10 * time.Second,
			UpgradeWindow:   200 * time.Millisecond,
			UpgradeCooldown: 30 * time.Second,
			Probe:           netProbe,
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			select {
			case probeCh <- struct{}{}:
			default:
			}
			return peer{}, errors.New("no direct")
		}
		r.setPathTier(pathRelay)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)
		go r.probeOnNetworkChange(ctx, cl)

		clock.WaitForDuration(t, 10*time.Second)

		netProbe <- struct{}{}
		select {
		case <-probeCh:
		case <-time.After(3 * time.Second):
			t.Fatal("upgradeLoop did not probe promptly on network change when no hold is active")
		}
	})
}

// TestProbeUpgradeRebindKeepsUDPCtxAlive verifies that when probeUpgrade
// rebinds the runner's UDP socket, the new socket's context is bound to the
// session context (not probeUpgrade's ephemeral pctx) so readNonQUIC stays
// alive after probeUpgrade returns.
func TestProbeUpgradeRebindKeepsUDPCtxAlive(t *testing.T) {
	t.Parallel()
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 200 * time.Millisecond,
	}, tr)
	r.setPathTier(pathRelay)
	r.rebindNeeded.Store(true)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{}, errors.New("no direct")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, _ = r.probeUpgrade(ctx, false)

	if r.transportDead() {
		t.Fatal("UDP transport dead after probeUpgrade rebind")
	}
	r.udpMu.Lock()
	uctx := r.udpCtx
	r.udpMu.Unlock()
	if uctx == nil {
		t.Fatal("udpCtx is nil after probeUpgrade rebind")
	}
	if err := uctx.Err(); err != nil {
		t.Fatalf("udpCtx canceled after probeUpgrade returned: %v", err)
	}
}

// TestProbeUpgradeCancelsOnRedialAndDetach verifies that an in-flight
// probeUpgrade aborts immediately when redialWithReason starts or detachAt is
// latched, releasing raceMu without waiting out UpgradeWindow and without
// falling back to lastPeer.
func TestProbeUpgradeCancelsOnRedialAndDetach(t *testing.T) {
	t.Parallel()

	t.Run("redial-cancels-inflight-probe", func(t *testing.T) {
		t.Parallel()
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 50 * time.Millisecond,
			UpgradeWindow:   5 * time.Second,
		}, tr)
		r.setPathTier(pathRelay)
		// Populate lastPeer so a buggy probeUpgrade that ignores pctx.Err()
		// would fall back to lastPeer and stall inside raceMode.
		r.lastPeer = peer{
			cands: []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
		}

		probeInLearn := make(chan struct{})
		redialInLearn := make(chan struct{})
		var learnCalls atomic.Int32
		r.cfg.learnPeer = func(ctx context.Context) (peer, error) {
			if learnCalls.Add(1) == 1 {
				close(probeInLearn)
				<-ctx.Done()
				return peer{}, ctx.Err()
			}
			// Runs under r.raceMu inside redialWithReason: clear lastPeer so
			// redial returns immediately after learn without dialing a relay.
			r.lastPeer = peer{}
			close(redialInLearn)
			return peer{}, errors.New("redial learn done")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		type probeRes struct {
			w   *winner
			err error
		}
		probeDone := make(chan probeRes, 1)
		go func() {
			w, err := r.probeUpgrade(ctx, true)
			probeDone <- probeRes{w: w, err: err}
		}()

		select {
		case <-probeInLearn:
		case <-time.After(2 * time.Second):
			t.Fatal("probeUpgrade did not enter learnPeer")
		}

		start := time.Now()
		redialDone := make(chan error, 1)
		go func() {
			_, err := r.redialWithReason(ctx, errors.New("transport drop"))
			redialDone <- err
		}()

		select {
		case res := <-probeDone:
			if !errors.Is(res.err, context.Canceled) {
				t.Fatalf("probeUpgrade err = %v, want context.Canceled", res.err)
			}
			if res.w != nil {
				_ = res.w.rw.Close()
				t.Fatalf("probeUpgrade returned winner %+v after cancel", res.w)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("probeUpgrade did not abort promptly on redial")
		}

		select {
		case <-redialInLearn:
		case <-time.After(1 * time.Second):
			t.Fatal("redialWithReason did not acquire raceMu promptly")
		}

		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("redial took %s to cancel probeUpgrade and enter learn, want < 1s", elapsed)
		}
		<-redialDone
	})

	t.Run("detachAt-set-before-probeUpgrade", func(t *testing.T) {
		t.Parallel()
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 5 * time.Second,
		}, tr)
		var called atomic.Bool
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			called.Store(true)
			return peer{}, nil
		}

		// Hold raceMu to prove probeUpgrade exits before even trying to lock
		// when detachAt is already latched.
		r.raceMu.Lock()
		defer r.raceMu.Unlock()
		r.detachAt.Store(time.Now().UnixNano())

		w, err := r.probeUpgrade(context.Background(), true)
		if !errors.Is(err, context.Canceled) || w != nil {
			t.Fatalf("probeUpgrade = (%v, %v), want (nil, context.Canceled)", w, err)
		}
		if called.Load() {
			t.Fatal("learnPeer was called despite detachAt != 0")
		}
	})

	t.Run("detach-while-waiting-for-raceMu", func(t *testing.T) {
		t.Parallel()
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 5 * time.Second,
		}, tr)
		var called atomic.Bool
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			called.Store(true)
			return peer{}, nil
		}

		r.raceMu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := r.probeUpgrade(context.Background(), true)
			done <- err
		}()

		// Give probeUpgrade a moment to register its cancel func and block on raceMu,
		// then simulate detach before releasing raceMu.
		time.Sleep(20 * time.Millisecond)
		r.detachAt.Store(time.Now().UnixNano())
		r.cancelUpgradeProbe()
		r.raceMu.Unlock()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("probeUpgrade err = %v, want context.Canceled", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("probeUpgrade did not return after raceMu unlock")
		}
		if called.Load() {
			t.Fatal("learnPeer was called after detach while waiting for raceMu")
		}
	})

	t.Run("already-direct-after-raceMu", func(t *testing.T) {
		t.Parallel()
		tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 5 * time.Second,
		}, tr)
		var called atomic.Bool
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			called.Store(true)
			return peer{}, nil
		}
		r.setPathTier(pathDirect)

		w, err := r.probeUpgrade(context.Background(), true)
		if !errors.Is(err, context.Canceled) || w != nil {
			t.Fatalf("probeUpgrade = (%v, %v), want (nil, context.Canceled)", w, err)
		}
		if called.Load() {
			t.Fatal("learnPeer was called while already on pathDirect")
		}
	})
}
