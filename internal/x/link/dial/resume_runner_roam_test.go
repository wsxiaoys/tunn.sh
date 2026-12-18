package dial

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
)

// TestReasonIfaceRoamBeatsMigrateCooldown verifies that a genuine interface
// change (link.NetChangeIface) bypasses DefaultActiveMigrateCooldown and triggers
// active QUIC connection migration even when lastDirectChange is within the 5s
// cooldown window.
func TestReasonIfaceRoamBeatsMigrateCooldown(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{useFakeClock: true, subscribe: true})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	// Well within DefaultActiveMigrateCooldown (5s): a genuine ReasonIface roam
	// must still reach tryActiveMigrate and migrate onto a fresh UDP socket.
	h.clock.Advance(1 * time.Second)
	h.fp.Store("post-roam")
	select {
	case h.netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}

	select {
	case ok := <-h.migrateDone:
		if !ok {
			t.Fatal("active migrate on ReasonIface returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for active migrate on ReasonIface during cooldown")
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d after ReasonIface migrate, want 2", got)
	}

	h.writeAndWait(t, "after\n", 6*time.Second)
	h.stop()
}

// TestRoamOnBothSourcesMigratesOnce verifies that when netmon delivers a
// ReasonIface roam and the caller's Probe channel fires immediately after for
// the same roam, coalescing drops the duplicate Probe so only one active
// migration runs (with ActiveMigrateCooldown disabled so cooldown cannot mask
// duplication).
func TestRoamOnBothSourcesMigratesOnce(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{
		useFakeClock: true,
		subscribe:    true,
		customize: func(cfg *Config, h *roamRunHarness) {
			cfg.ActiveMigrateCooldown = -1
			cfg.onActiveMigrate = func(ok bool) {
				// A handling pass outlives activeChangeCoalesceWindow: advancing
				// the clock here verifies the coalesce window is measured from
				// completion rather than start of handling.
				h.clock.Advance(200 * time.Millisecond)
				h.migrateDone <- ok
			}
		},
	})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	h.clock.Advance(1 * time.Second)
	h.fp.Store("post-roam")
	select {
	case h.netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}
	select {
	case ok := <-h.migrateDone:
		if !ok {
			t.Fatal("first active migrate returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for first active migrate")
	}

	// Same roam reported on Probe while/just after that slow netmon handling:
	// even though handling took 200ms (> activeChangeCoalesceWindow), the
	// paired Probe must still be coalesced. Send a second Probe on the
	// unbuffered channel to prove the first Probe was consumed and returned
	// from handle before we assert.
	h.clock.Advance(2 * time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case h.probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending coalesced probe %d", i+1)
		}
	}

	select {
	case ok := <-h.migrateDone:
		t.Fatalf("unexpected second active migrate from coalesced Probe (ok=%v)", ok)
	default:
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d, want 2 (exactly one migration)", got)
	}

	h.writeAndWait(t, "after\n", 6*time.Second)
	h.stop()
}

// TestReasonIfaceRoamClearsHedgeHoldAcrossRoams verifies that a genuine
// interface change (link.NetChangeIface) resets hedgeStreak and hedgeHoldUntil
// so a hedged fallback caused by one roam is not counted against a subsequent
// roam ~30s later.
func TestReasonIfaceRoamClearsHedgeHoldAcrossRoams(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	subscribed := make(chan struct{})
	var subOnce sync.Once
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, &stubRelayTransport{})
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	var curFP atomic.Value
	curFP.Store("pre-roam")
	r.snapshotFn = func() string { return curFP.Load().(string) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.probeOnNetworkChange(ctx, cl)
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	for i := 0; i < 2; i++ {
		if i > 0 {
			clock.Advance(30 * time.Second)
		}
		curFP.Store(fmt.Sprintf("roam-%d", i+1))
		r.setPathTier(pathDirect)
		r.pathCtrl.setDirectSince(clock.Now())

		select {
		case netChanges <- link.NetChange{Reason: link.NetChangeIface}:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: timed out sending ReasonIface", i+1)
		}
		// Synchronize on the unbuffered Probe channel so ReasonIface is
		// guaranteed to have completed handleChange before we advance the clock.
		select {
		case netProbe <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: timed out synchronizing probe", i+1)
		}

		clock.Advance(2 * time.Second)
		conn, commit, err := r.hedgeDial(ctx)
		if err != nil {
			t.Fatalf("iteration %d: hedgeDial: %v", i+1, err)
		}
		defer conn.Close()
		commit()
	}

	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("hedgeHoldRemaining after second roam fallback = %s, want 0", rem)
	}
}

// TestB6InvalidateNAT64OnNewEpoch verifies that handleRoamEvent calls
// netiface.InvalidateNAT64 on dec.newEpoch == true and does NOT call it on
// same-epoch events.
func TestB6InvalidateNAT64OnNewEpoch(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cl, _ := loopbackResumeClient(t)

	var invalidations atomic.Int32
	r := newPeerRelayRunner(t, Config{Target: "x"}, &stubRelayTransport{})
	r.invalidateNAT64 = func() { invalidations.Add(1) }
	r.setPathTier(pathRelay)
	r.pathCtrl.initFP("wifi-1")

	ctx := context.Background()
	// Same-epoch event: must NOT invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceProbe,
		fp:     "wifi-1",
		at:     t0,
	})
	if got := invalidations.Load(); got != 0 {
		t.Fatalf("NAT64 invalidations on same-epoch = %d, want 0", got)
	}

	// New-epoch roam: MUST invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     t0.Add(time.Second),
	})
	if got := invalidations.Load(); got != 1 {
		t.Fatalf("NAT64 invalidations on new-epoch = %d, want 1", got)
	}
}

// TestB7ColdStartWindowRoamDetection verifies that initFP detects a fingerprint
// change occurring between startup (before initUDP) and probeOnNetworkChange,
// and that probeOnNetworkChange immediately dispatches a roamEvent after
// subscribing to netmon.
func TestB7ColdStartWindowRoamDetection(t *testing.T) {
	t.Parallel()

	// Unit check on pathController.initFP.
	var pc pathController
	if pc.initFP("wifi-1") {
		t.Fatal("first initFP returned true, want false")
	}
	if pc.initFP("wifi-1") {
		t.Fatal("same-FP initFP returned true, want false")
	}
	if !pc.initFP("cell-1") {
		t.Fatal("changed-FP initFP returned false, want true")
	}

	// Runner-level check: seed baseline FP as run() does, roam before
	// probeOnNetworkChange starts, and verify subscribe runs BEFORE
	// handleRoamEvent fires for the cold-start roam.
	cl, _ := loopbackResumeClient(t)
	tr := &stubRelayTransport{}
	var fp atomic.Value
	fp.Store("wifi-1")

	var subscribed atomic.Bool
	handled := make(chan bool, 2)
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subscribed.Store(true)
			return make(chan link.NetChange), func() {}
		},
		onRoamHandled: func() {
			handled <- subscribed.Load()
		},
	}, tr)
	r.snapshotFn = func() string { return fp.Load().(string) }
	r.setPathTier(pathRelay)

	// Cold-start baseline seeded before initUDP.
	if r.pathCtrl.initFP(r.snapshotFP()) {
		t.Fatal("initial initFP unexpectedly reported change")
	}
	// Roam occurs during cold start before probeOnNetworkChange starts.
	fp.Store("cell-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.probeOnNetworkChange(ctx, cl)
	}()

	select {
	case wasSubscribed := <-handled:
		if !wasSubscribed {
			t.Fatal("handleRoamEvent fired before netmon Subscribe")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probeOnNetworkChange did not detect cold-start roam")
	}
	if got := tr.retires.Load(); got != 1 {
		t.Fatalf("stalePoolRetires = %d, want 1", got)
	}
	if ep := r.pathCtrl.currentRoamEpoch(); ep != 1 {
		t.Fatalf("roamEpoch = %d, want 1", ep)
	}

	cancel()
	<-done
}
