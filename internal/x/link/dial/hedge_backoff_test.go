package dial

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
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

// TestHedgeFallbackFromDirectHoldsAndEscalatesBackoff verifies that
// upgradeLoop honors the hedge-fallback hold: streak 1 probes immediately,
// while streak 2 holds for 1x UpgradeCooldown, ignores kicks during the hold,
// and probes once the hold expires. (The full 1x/2x/cap/reset schedule is
// verified by TestHedgeFallbackDefaultBackoffSchedule.)
func TestHedgeFallbackFromDirectHoldsAndEscalatesBackoff(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var probes atomic.Int32
	probeCh := make(chan struct{}, 8)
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
	}, &stubRelayTransport{})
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
	r.pathCtrl.setDirectSince(clock.Now())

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
	r.pathCtrl.setDirectSince(clock.Now())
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
}

// TestHedgeFallbackFromNonDirectKicksUpgrade verifies that a hedged fallback
// while NOT riding pathDirect (e.g. from pathPeerRelay) still kicks upgradeLoop
// immediately with no hedge hold.
func TestHedgeFallbackFromNonDirectKicksUpgrade(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	probeCh := make(chan struct{}, 4)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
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

	const wantRem = 30*time.Second - 10*time.Millisecond
	cases := []struct {
		name         string
		upgradeDelay time.Duration
		setupHold    func(t *testing.T, r *runner, clock *fakeClock)
		holdRem      func(r *runner) time.Duration
		expectProbe  bool
		probeAfter   time.Duration
	}{
		{
			name:         "hedge-hold-preserved",
			upgradeDelay: 10 * time.Millisecond,
			setupHold: func(t *testing.T, r *runner, clock *fakeClock) {
				for i := 0; i < 2; i++ {
					r.setPathTier(pathDirect)
					r.pathCtrl.setDirectSince(clock.Now())
					clock.Advance(2 * time.Second)
					conn, commit, err := r.hedgeDial(context.Background())
					if err != nil {
						t.Fatalf("hedgeDial %d: %v", i+1, err)
					}
					t.Cleanup(func() { _ = conn.Close() })
					commit()
				}
				if rem := r.hedgeHoldRemaining(); rem != 30*time.Second {
					t.Fatalf("hedgeHoldRemaining = %s, want 30s", rem)
				}
				select {
				case <-r.upgradeKick:
				default:
				}
			},
			holdRem:    func(r *runner) time.Duration { return r.hedgeHoldRemaining() },
			probeAfter: wantRem,
		},
		{
			name:         "direct-degrade-hold-preserved",
			upgradeDelay: 10 * time.Millisecond,
			setupHold: func(_ *testing.T, r *runner, _ *fakeClock) {
				r.setPathTier(pathPeerRelay)
				r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})
			},
			holdRem: func(r *runner) time.Duration { return r.directDegradeHoldRemaining(30 * time.Second) },
		},
		{
			name:         "no-hold-kicks-upgrade",
			upgradeDelay: 10 * time.Second,
			setupHold: func(_ *testing.T, r *runner, _ *fakeClock) {
				r.setPathTier(pathRelay)
			},
			expectProbe: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl, _ := loopbackResumeClient(t)

			clock := newFakeClock(time.Unix(1_700_000_000, 0))
			probeCh := make(chan struct{}, 4)
			netProbe := make(chan struct{})
			r := newPeerRelayRunner(t, Config{
				Target:          "x",
				UpgradeDelay:    tc.upgradeDelay,
				UpgradeWindow:   200 * time.Millisecond,
				UpgradeCooldown: 30 * time.Second,
				Probe:           netProbe,
				startRelayFn: func(_ context.Context, ch chan<- *winner) {
					ch <- &winner{kind: "relay", rw: nopDuplex{}}
				},
			}, &stubRelayTransport{})
			r.now = clock.Now
			r.newTimer = clock.NewTimer
			r.cfg.learnPeer = func(context.Context) (peer, error) {
				select {
				case probeCh <- struct{}{}:
				default:
				}
				return peer{}, errors.New("no direct")
			}
			tc.setupHold(t, r, clock)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go r.upgradeLoop(ctx, cl)
			go r.probeOnNetworkChange(ctx, cl)

			clock.WaitForDuration(t, tc.upgradeDelay)
			if tc.expectProbe {
				select {
				case netProbe <- struct{}{}:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out sending probe")
				}
				select {
				case <-probeCh:
				case <-time.After(3 * time.Second):
					t.Fatal("upgradeLoop did not probe promptly on network change when no hold is active")
				}
				return
			}

			clock.Advance(tc.upgradeDelay)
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
			if rem := tc.holdRem(r); rem != wantRem {
				t.Fatalf("hold remaining after network change = %s, want %s", rem, wantRem)
			}
			select {
			case <-r.upgradeKick:
				t.Fatal("upgradeKick was signaled during active hold")
			default:
			}
			select {
			case <-probeCh:
				t.Fatal("upgradeLoop probed during active hold")
			default:
			}
			if tc.probeAfter > 0 {
				clock.Advance(tc.probeAfter)
				select {
				case <-probeCh:
				case <-time.After(3 * time.Second):
					t.Fatal("upgradeLoop did not probe after hold expired")
				}
			}
		})
	}
}

// TestProbeUpgradeRebindKeepsUDPCtxAlive verifies that when probeUpgrade
// rebinds the runner's UDP socket, the new socket's context is bound to the
// session context (not probeUpgrade's ephemeral pctx) so readNonQUIC stays
// alive after probeUpgrade returns.
func TestProbeUpgradeRebindKeepsUDPCtxAlive(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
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
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 50 * time.Millisecond,
			UpgradeWindow:   5 * time.Second,
			startRelayFn:    func(context.Context, chan<- *winner) {},
		}, tr)
		r.setPathTier(pathRelay)
		// Populate lastPeer so a buggy probeUpgrade that ignores pctx.Err()
		// would fall back to lastPeer and stall inside raceMode.
		r.lastPeer = peer{
			cands: []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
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
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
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
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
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

		// Wait until probeUpgrade has registered its cancel func (and is now
		// blocked on raceMu), then simulate detach before releasing raceMu.
		eventually(t, 2*time.Second, "upgradeProbeCancel registered", func() bool {
			r.upgradeProbeMu.Lock()
			registered := r.upgradeProbeCancel != nil
			r.upgradeProbeMu.Unlock()
			return registered
		})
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
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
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
