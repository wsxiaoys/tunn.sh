package dial

import (
	"fmt"
	"sync"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
)

func TestPathControllerSameEpochProbeDedupAndWakeLiveness(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathDirect)
	pc.setRouteKind("direct-wan")

	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	// Genuine fingerprint change bumps epoch 1, retires pool, runs one action + ProbeNow.
	dec1 := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "wifi-2",
		at:     t0,
	}, cfg)
	if !dec1.newEpoch || dec1.epoch != 1 || !dec1.retirePool || !dec1.tryMigrate || !dec1.probeNow || dec1.kickUpgrade {
		t.Fatalf("dec1 = %+v, want newEpoch=true epoch=1 retirePool=true tryMigrate=true probeNow=true", dec1)
	}

	// Paired late Probe arriving 1.5s later on the SAME fingerprint ("wifi-2")
	// must NOT repeat tryMigrate or kickUpgrade, but MUST still allow ProbeNow
	// for same-network wake/foreground liveness probing.
	dec2 := pc.onRoamEvent(roamEvent{
		source: roamSourceProbe,
		fp:     "wifi-2",
		at:     t0.Add(1500 * time.Millisecond),
	}, cfg)
	if dec2.newEpoch || dec2.epoch != 1 || dec2.retirePool || dec2.tryMigrate || dec2.kickUpgrade || !dec2.probeNow {
		t.Fatalf("dec2 (1.5s same-epoch probe) = %+v, want tryMigrate=false kickUpgrade=false probeNow=true", dec2)
	}

	// Back-to-back trigger inside 150ms probeDebounceWindow suppresses ProbeNow too.
	dec3 := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeWake,
		fp:     "wifi-2",
		at:     t0.Add(1550 * time.Millisecond),
	}, cfg)
	if dec3.probeNow || dec3.tryMigrate || dec3.kickUpgrade {
		t.Fatalf("dec3 (within 150ms debounce) = %+v, want all actions suppressed", dec3)
	}

	// Outside 150ms debounce on same epoch (e.g. lock-screen wake 10s later):
	// ProbeNow runs again while expensive path action stays suppressed.
	dec4 := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeWake,
		fp:     "wifi-2",
		at:     t0.Add(10 * time.Second),
	}, cfg)
	if !dec4.probeNow || !dec4.retirePool || dec4.tryMigrate || dec4.kickUpgrade {
		t.Fatalf("dec4 (same-epoch wake at 10s) = %+v, want probeNow=true retirePool=true only", dec4)
	}
}

func TestPathControllerMigrateFailureCooldownAccounting(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathDirect)

	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	// Simulate an initial migrate probe timeout/failure before any roam epoch.
	pc.recordMigrateResult(0, false, outcomeProbeFailed, t0, cfg.migrateCooldown)
	if !pc.inActiveMigrateCooldown(t0.Add(100*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("expected migrateCooldown active immediately after probe failure")
	}

	// A same-network Probe 1s later must NOT trigger another migrate timeout,
	// while still running ProbeNow for liveness.
	dec := pc.onRoamEvent(roamEvent{
		source: roamSourceProbe,
		fp:     "wifi-1",
		at:     t0.Add(1 * time.Second),
	}, cfg)
	if dec.tryMigrate || !dec.probeNow {
		t.Fatalf("same-epoch probe during migrate failure cooldown = %+v, want tryMigrate=false probeNow=true", dec)
	}

	// Success records lastDirectAt and activates migrate cooldown too.
	pc.recordMigrateResult(1, false, outcomeSuccess, t0.Add(2*time.Second), cfg.migrateCooldown)
	if !pc.inActiveMigrateCooldown(t0.Add(4*time.Second), cfg.migrateCooldown) {
		t.Fatal("expected migrateCooldown active 2s after migrate success")
	}

	// Gate rejection escalates failure streak cooldown cleanly, and a genuine
	// newEpoch overrides stale cooldown so the new network migrates immediately.
	pc.recordMigrateResult(1, false, outcomeRejected, t0.Add(6*time.Second), cfg.migrateCooldown)
	if !pc.inActiveMigrateCooldown(t0.Add(9*time.Second), cfg.migrateCooldown) {
		t.Fatal("expected migrateCooldown active after gate rejection")
	}
	decNew := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     t0.Add(9 * time.Second),
	}, cfg)
	if !decNew.newEpoch || !decNew.tryMigrate {
		t.Fatalf("newEpoch after cooldown = %+v, want newEpoch=true tryMigrate=true", decNew)
	}
}

func TestPathControllerRapidNewEpochHedgeHoldPreservation(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	var pc pathController
	pc.initFP("net-0")

	holdFn := func(streak int) time.Duration {
		if streak == 2 {
			return DefaultUpgradeCooldown // 30s
		}
		return DefaultUpgradeBackoff[min(streak-2, len(DefaultUpgradeBackoff)-1)]
	}
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	// Streak 1: direct -> short-lived -> hedge to relay (0 hold).
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0)
	_, hold1 := pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(2*time.Second), DefaultUpgradeCooldown, holdFn)
	if hold1 != 0 {
		t.Fatalf("streak 1 hold = %s, want 0", hold1)
	}

	// Streak 2: direct -> short-lived -> hedge to relay (30s hold).
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0.Add(2 * time.Second))
	_, hold2 := pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(4*time.Second), DefaultUpgradeCooldown, holdFn)
	if hold2 != 30*time.Second {
		t.Fatalf("streak 2 hold = %s, want 30s", hold2)
	}

	// Rapid newEpoch 10s after hedge (< 30s cooldown): must NOT blindly clear
	// short-cycle hedge hold or set kickUpgrade=true, instead clamping to 15s
	// minHold and flagging rearmHold so upgradeLoop waits the remaining 15s.
	dec := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "net-1",
		at:     t0.Add(14 * time.Second),
	}, cfg)
	if !dec.newEpoch || dec.kickUpgrade || !dec.rearmHold {
		t.Fatalf("rapid newEpoch during short-cycle hedge = %+v, want newEpoch=true kickUpgrade=false rearmHold=true", dec)
	}
	if rem := pc.hedgeHoldRemaining(t0.Add(14 * time.Second)); rem != 15*time.Second {
		t.Fatalf("decayed hedgeHoldRemaining = %s, want 15s", rem)
	}

	// Genuine roam well past DefaultUpgradeCooldown (e.g. +35s from last hedge)
	// clears the expired hedge hold cleanly and defers upgrade kick until probe alive.
	decLate := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "net-2",
		at:     t0.Add(40 * time.Second),
	}, cfg)
	if !decLate.newEpoch || decLate.kickUpgrade || !decLate.kickUpgradeOnAlive {
		t.Fatalf("late newEpoch after cooldown = %+v, want newEpoch=true kickUpgrade=false kickUpgradeOnAlive=true", decLate)
	}
	if !pc.consumePendingUpgrade(decLate.epoch, cfg.upgradeCooldown, t0.Add(40*time.Second)) {
		t.Fatal("consumePendingUpgrade = false after late roam, want true")
	}
	if rem := pc.hedgeHoldRemaining(t0.Add(40 * time.Second)); rem != 0 {
		t.Fatalf("hedgeHoldRemaining after late roam = %s, want 0", rem)
	}
}

func TestPathControllerSingleRouteExitOrdering(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	var pc pathController
	pc.setPathTier(pathDirect)
	pc.setRouteKind("direct-wan")

	// While link is down, hedge commit parks the new route instead of publishing.
	pc.onLinkDown()
	if kind, amp, down := pc.liveRouteState(); !down || kind != "direct-wan" || amp {
		t.Fatalf("liveRouteState after onLinkDown = (%q, %v, %v), want (direct-wan, false, true)", kind, amp, down)
	}

	toPub, _ := pc.commitHedgeFallback(&winner{kind: "relay"}, t0, DefaultUpgradeCooldown, func(int) time.Duration { return 0 })
	if toPub != nil {
		t.Fatalf("commitHedgeFallback while linkDown returned %+v, want nil (parked)", toPub)
	}
	if kind := pc.currentRouteKind(); kind != "relay" {
		t.Fatalf("currentRouteKind after commitHedgeFallback = %q, want relay", kind)
	}

	// onLinkUp returns the parked route so emitLink(true) can call OnRoute
	// strictly BEFORE OnLink(true). Subsequent onLinkUp returns nil.
	flushed := pc.onLinkUp()
	if flushed == nil || flushed.kind != "relay" {
		t.Fatalf("onLinkUp flushed = %+v, want relay", flushed)
	}
	if second := pc.onLinkUp(); second != nil {
		t.Fatalf("second onLinkUp = %+v, want nil", second)
	}
}

func TestPathControllerConcurrentRaceAndLeafLock(t *testing.T) {
	t.Parallel()
	var pc pathController
	pc.initFP("init")

	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}
	holdFn := func(streak int) time.Duration {
		return time.Duration(streak) * time.Second
	}
	backoffFn := func(idx int) time.Duration {
		return time.Duration(idx+1) * 5 * time.Second
	}

	// Verify return values allow calling back into pc without deadlock
	// (confirming mu is never held past method return).
	pc.onLinkDown()
	if flushed := pc.onLinkUp(); flushed != nil {
		t.Fatalf("unexpected initial flushed route: %+v", flushed)
	}

	const goroutines = 8
	const iters = 150
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			base := time.Unix(1_700_000_000, 0)
			for i := range iters {
				now := base.Add(time.Duration(i*50) * time.Millisecond)
				switch i % 6 {
				case 0:
					fp := fmt.Sprintf("fp-%d-%d", id, i%4)
					dec := pc.onRoamEvent(roamEvent{
						source: roamSourceNetmon,
						kind:   link.NetChangeIface,
						fp:     fp,
						at:     now,
					}, cfg)
					if dec.tryMigrate {
						pc.recordMigrateResult(dec.epoch, false, outcomeSuccess, now, cfg.migrateCooldown)
					}
					// Confirm mu is unlocked when caller acts on dec.
					_ = pc.currentTier()
				case 1:
					_ = pc.canSwitchTo(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: 40 * time.Millisecond}, 90*time.Millisecond, true, DefaultMinDwell, now)
					_ = pc.canDowngradeTo(directDegradeInfo{rtt: 400 * time.Millisecond}, pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: 80 * time.Millisecond}, DefaultMinDwell, now)
					_ = pc.recordUpgradeResult(backoffFn)
				case 2:
					pc.onLinkDown()
					_ = pc.publishRoute(&winner{kind: "direct-wan", rtt: 30 * time.Millisecond})
					_ = pc.onLinkUp()
				case 3:
					_, _ = pc.commitHedgeFallback(&winner{kind: "relay"}, now, cfg.upgradeCooldown, holdFn)
					_ = pc.commitSwap(&winner{kind: "direct-wan", rtt: 25 * time.Millisecond}, now)
				case 4:
					_ = pc.commitDowngrade(&winner{kind: "peer-relay", relayName: "r1", rtt: 90 * time.Millisecond}, directDegradeInfo{rtt: 450 * time.Millisecond, lossDegraded: true}, now)
					_ = pc.skippedPeerRelays(cfg.upgradeCooldown, now)
				case 5:
					_ = pc.isPeerRelayRoamStale()
					_, _, _ = pc.liveRouteState()
					_ = pc.dwellRemaining(DefaultMinDwell, now)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestPathControllerFallbackAndRedialClearStaleDwell(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	holdFn := func(streak int) time.Duration { return 30 * time.Second }

	// Case 1: commitSwap(direct) -> streak-1 commitHedgeFallback within < 5s
	// must clear tierChangedAt so kickUpgrade() is not stalled by the dead path's dwell.
	var pc pathController
	pc.commitSwap(&winner{kind: "direct-wan", rtt: 30 * time.Millisecond}, now)
	if rem := pc.dwellRemaining(DefaultMinDwell, now.Add(time.Second)); rem <= 0 {
		t.Fatalf("expected active dwell after commitSwap, got %s", rem)
	}
	_, hold := pc.commitHedgeFallback(&winner{kind: "relay"}, now.Add(time.Second), 30*time.Second, holdFn)
	if hold != 0 {
		t.Fatalf("streak-1 hedge hold = %s, want 0", hold)
	}
	if rem := pc.dwellRemaining(DefaultMinDwell, now.Add(time.Second)); rem != 0 {
		t.Fatalf("dwellRemaining after streak-1 hedge fallback = %s, want 0", rem)
	}

	// Case 2: commitSwap(peer-relay) -> commitHedgeFallback within < 5s also clears dwell.
	var pc2 pathController
	pc2.commitSwap(&winner{kind: "peer-relay", rtt: 50 * time.Millisecond}, now)
	_, hold2 := pc2.commitHedgeFallback(&winner{kind: "relay"}, now.Add(time.Second), 30*time.Second, holdFn)
	if hold2 != 0 {
		t.Fatalf("peer-relay hedge hold = %s, want 0", hold2)
	}
	if rem := pc2.dwellRemaining(DefaultMinDwell, now.Add(time.Second)); rem != 0 {
		t.Fatalf("dwellRemaining after peer-relay hedge fallback = %s, want 0", rem)
	}

	// Case 3: commitSwap(direct) -> commitRedial(relay) within < 5s clears dwell,
	// whereas commitRedial(direct) anchors a fresh dwell and clears directDegraded.
	var pc3 pathController
	pc3.commitSwap(&winner{kind: "direct-wan", rtt: 30 * time.Millisecond}, now)
	pc3.commitRedial(&winner{kind: "relay"}, true, now.Add(time.Second))
	if pc3.currentTier() != pathRelay || pc3.currentRouteKind() != "relay" {
		t.Fatalf("after commitRedial(relay): tier=%s kind=%s", pc3.currentTier(), pc3.currentRouteKind())
	}
	if rem := pc3.dwellRemaining(DefaultMinDwell, now.Add(time.Second)); rem != 0 {
		t.Fatalf("dwellRemaining after commitRedial(relay) = %s, want 0", rem)
	}
	pc3.markDirectDegraded(directDegradeInfo{rtt: 400 * time.Millisecond}, now.Add(time.Second))
	pc3.commitRedial(&winner{kind: "direct-wan", rtt: 30 * time.Millisecond}, true, now.Add(2*time.Second))
	if _, deg := pc3.directDegradedState(); deg {
		t.Fatal("commitRedial(direct) must clear directDegraded")
	}
	if rem := pc3.dwellRemaining(DefaultMinDwell, now.Add(3*time.Second)); rem != 4*time.Second {
		t.Fatalf("dwellRemaining after commitRedial(direct) = %s, want 4s", rem)
	}
}

// TestB2PortHopVsRoamConcurrency verifies that port-hop outcomes never pollute
// roam migrateCooldown/lastDirectAt/lastPathActionEpoch, and that stale
// earlier-epoch migrate results cannot poison a newer roam epoch.
func TestB2PortHopVsRoamConcurrency(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathDirect)

	// Port-hop failure and rejection must NOT activate migrateCooldown or mark
	// lastPathActionValid.
	pc.recordMigrateResult(0, true, outcomeProbeFailed, t0, cfg.migrateCooldown)
	pc.recordMigrateResult(0, true, outcomeRejected, t0.Add(100*time.Millisecond), cfg.migrateCooldown)
	if pc.inActiveMigrateCooldown(t0.Add(200*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("port-hop failure/rejection polluted migrateCooldown")
	}
	if !pc.directSince().IsZero() {
		t.Fatalf("port-hop modified lastDirectAt = %v, want zero", pc.directSince())
	}

	// Advance roamEpoch from 1 -> 2 while a port-hop succeeds: migrateCooldown
	// and lastDirectAt must stay untouched.
	pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "wifi-2", at: t0.Add(1 * time.Second)}, cfg)
	pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "cell-1", at: t0.Add(2 * time.Second)}, cfg)
	if pc.currentRoamEpoch() != 2 {
		t.Fatalf("roamEpoch = %d, want 2", pc.currentRoamEpoch())
	}

	pc.recordMigrateResult(0, true, outcomeSuccess, t0.Add(2500*time.Millisecond), cfg.migrateCooldown)
	if pc.inActiveMigrateCooldown(t0.Add(2600*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("port-hop success polluted migrateCooldown")
	}

	// Stale non-port-hop migrate from epoch 1 completing after roamEpoch moved
	// to 2 must be ignored so it cannot poison epoch 2's cooldown or action state.
	pc.recordMigrateResult(1, false, outcomeSuccess, t0.Add(3*time.Second), cfg.migrateCooldown)
	if pc.inActiveMigrateCooldown(t0.Add(3100*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("stale epoch 1 migrate result poisoned epoch 2 migrateCooldown")
	}

	// Current-epoch (epoch 2) non-port-hop migrate completing sets cooldown.
	pc.recordMigrateResult(2, false, outcomeSuccess, t0.Add(3*time.Second), cfg.migrateCooldown)
	if !pc.inActiveMigrateCooldown(t0.Add(4*time.Second), cfg.migrateCooldown) {
		t.Fatal("expected migrateCooldown active after non-port-hop migrate success")
	}
}

// TestB4EmptyFingerprintOfflineTransition verifies that ev.fp == "" is treated
// as an offline transition that retires the pool and marks rebindNeeded while
// suppressing tryMigrate/kickUpgrade/rearmHold/probeNow, and that returning to
// a non-empty fingerprint triggers normal roam recovery.
func TestB4EmptyFingerprintOfflineTransition(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	for _, tier := range []pathTier{pathDirect, pathPeerRelay, pathRelay} {
		var pc pathController
		pc.initFP("wifi-1")
		pc.setPathTier(tier)
		pc.markDirectDegraded(directDegradeInfo{rtt: 500 * time.Millisecond}, t0)

		// Online -> offline ("").
		decOff := pc.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "",
			at:     t0.Add(time.Second),
		}, cfg)
		if !decOff.newEpoch || decOff.epoch != 1 || !decOff.retirePool {
			t.Fatalf("tier %s offline transition = %+v, want newEpoch=true epoch=1 retirePool=true", tier, decOff)
		}
		if decOff.tryMigrate || decOff.kickUpgrade || decOff.rearmHold || decOff.probeNow {
			t.Fatalf("tier %s offline transition = %+v, want tryMigrate/kickUpgrade/rearmHold/probeNow all false", tier, decOff)
		}
		if _, deg := pc.directDegradedState(); deg {
			t.Fatalf("tier %s: offline transition did not clear stale directDegraded", tier)
		}

		// Repeated offline event ("") -> suppressed.
		decStillOff := pc.onRoamEvent(roamEvent{
			source: roamSourceProbe,
			fp:     "",
			at:     t0.Add(5 * time.Second),
		}, cfg)
		if decStillOff.newEpoch || decStillOff.retirePool || decStillOff.tryMigrate || decStillOff.kickUpgrade || decStillOff.probeNow {
			t.Fatalf("tier %s repeated offline = %+v, want all actions suppressed", tier, decStillOff)
		}

		// Offline ("") -> back online ("cell-1") -> normal roam recovery.
		decBack := pc.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     t0.Add(10 * time.Second),
		}, cfg)
		if !decBack.newEpoch || decBack.epoch != 2 || !decBack.retirePool || !decBack.probeNow {
			t.Fatalf("tier %s recovery = %+v, want newEpoch=true epoch=2 retirePool=true probeNow=true", tier, decBack)
		}
		if tier == pathDirect && !decBack.tryMigrate {
			t.Fatalf("tier direct recovery = %+v, want tryMigrate=true", decBack)
		}
		if tier != pathDirect {
			if decBack.kickUpgrade || !decBack.kickUpgradeOnAlive {
				t.Fatalf("tier %s recovery = %+v, want kickUpgrade=false kickUpgradeOnAlive=true", tier, decBack)
			}
			if !pc.consumePendingUpgrade(decBack.epoch, cfg.upgradeCooldown, t0.Add(10*time.Second)) {
				t.Fatalf("tier %s consumePendingUpgrade = false, want true", tier)
			}
		}
	}
}

// TestB17RemHoldSetsLastPathActionEpoch verifies that when a newEpoch roam on
// a non-direct tier is held by remHold > 0 (including rearmHold), pathController
// records lastPathActionEpoch/Valid so subsequent same-epoch Wake/Probe events
// do not bypass hold/backoff or re-trigger rebindNeeded/kickUpgrade.
func TestB17RemHoldSetsLastPathActionEpoch(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}
	holdFn := func(streak int) time.Duration {
		return DefaultUpgradeCooldown // 30s
	}

	var pc pathController
	pc.initFP("net-0")

	// Arm a 30s hedge hold (streak 2) on pathRelay.
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0)
	pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(2*time.Second), cfg.upgradeCooldown, holdFn)
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0.Add(2 * time.Second))
	_, hold := pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(4*time.Second), cfg.upgradeCooldown, holdFn)
	if hold != 30*time.Second {
		t.Fatalf("hedge hold = %s, want 30s", hold)
	}

	// Roam at +10s: remHold decays to 15s (rearmHold=true, kickUpgrade=false).
	decRoam := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "net-1",
		at:     t0.Add(14 * time.Second),
	}, cfg)
	if !decRoam.newEpoch || decRoam.kickUpgrade || !decRoam.rearmHold {
		t.Fatalf("decRoam = %+v, want newEpoch=true kickUpgrade=false rearmHold=true", decRoam)
	}

	// Same-epoch Wake 1s later while remHold > 0: must NOT set kickUpgrade.
	decWake1 := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeWake,
		fp:     "net-1",
		at:     t0.Add(15 * time.Second),
	}, cfg)
	if decWake1.kickUpgrade || !decWake1.probeNow {
		t.Fatalf("decWake1 (during hold) = %+v, want kickUpgrade=false probeNow=true", decWake1)
	}

	// Same-epoch Probe after the 15s hold expires: STILL must NOT re-trigger
	// kickUpgrade in the same epoch.
	decWake2 := pc.onRoamEvent(roamEvent{
		source: roamSourceProbe,
		fp:     "net-1",
		at:     t0.Add(35 * time.Second),
	}, cfg)
	if decWake2.kickUpgrade || !decWake2.probeNow {
		t.Fatalf("decWake2 (after hold) = %+v, want kickUpgrade=false probeNow=true", decWake2)
	}
}

func TestPathControllerActivePeerRelayTracking(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	var pc pathController

	if got := pc.activePeerRelayName(); got != "" {
		t.Fatalf("initial activePeerRelayName = %q, want empty", got)
	}

	// commitSwap to pathPeerRelay sets activePeerRelayName.
	pc.commitSwap(&winner{kind: "peer-relay", relayName: "r1"}, now)
	if got := pc.activePeerRelayName(); got != "r1" {
		t.Fatalf("after commitSwap(r1): activePeerRelayName = %q, want r1", got)
	}

	// Lateral swap to another peer relay updates activePeerRelayName.
	pc.commitSwap(&winner{kind: "peer-relay", relayName: "r2"}, now.Add(time.Second))
	if got := pc.activePeerRelayName(); got != "r2" {
		t.Fatalf("after lateral commitSwap(r2): activePeerRelayName = %q, want r2", got)
	}

	// Transition to pathDirect clears activePeerRelayName.
	pc.commitSwap(&winner{kind: "direct-wan"}, now.Add(2*time.Second))
	if got := pc.activePeerRelayName(); got != "" {
		t.Fatalf("after commitSwap(direct-wan): activePeerRelayName = %q, want empty", got)
	}

	// commitDowngrade to pathPeerRelay records relayName.
	pc.commitDowngrade(&winner{kind: "peer-relay", relayName: "r3"}, directDegradeInfo{rtt: 400 * time.Millisecond}, now.Add(3*time.Second))
	if got := pc.activePeerRelayName(); got != "r3" {
		t.Fatalf("after commitDowngrade(r3): activePeerRelayName = %q, want r3", got)
	}

	// commitHedgeFallback transitions to pathRelay and clears activePeerRelayName.
	pc.commitHedgeFallback(&winner{kind: "relay"}, now.Add(4*time.Second), DefaultUpgradeCooldown, func(int) time.Duration { return 0 })
	if got := pc.activePeerRelayName(); got != "" {
		t.Fatalf("after commitHedgeFallback: activePeerRelayName = %q, want empty", got)
	}

	// commitRedial to pathPeerRelay records relayName; commitRedial to relay clears it.
	pc.commitRedial(&winner{kind: "peer-relay", relayName: "r4"}, true, now.Add(5*time.Second))
	if got := pc.activePeerRelayName(); got != "r4" {
		t.Fatalf("after commitRedial(r4): activePeerRelayName = %q, want r4", got)
	}
	pc.commitRedial(&winner{kind: "relay"}, true, now.Add(6*time.Second))
	if got := pc.activePeerRelayName(); got != "" {
		t.Fatalf("after commitRedial(relay): activePeerRelayName = %q, want empty", got)
	}

	// setActivePeerRelay only returns non-empty when tier == pathPeerRelay, and setPathTier clears on non-peer-relay.
	pc.setPathTier(pathPeerRelay)
	pc.setActivePeerRelay("r5")
	if got := pc.activePeerRelayName(); got != "r5" {
		t.Fatalf("after setActivePeerRelay(r5): activePeerRelayName = %q, want r5", got)
	}
	pc.setPathTier(pathDirect)
	if got := pc.activePeerRelayName(); got != "" {
		t.Fatalf("after setPathTier(pathDirect): activePeerRelayName = %q, want empty", got)
	}
}

func TestPathControllerConsumePendingUpgrade(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	// 1. Happy path: newEpoch on non-direct arms pendingUpgrade, consume succeeds once.
	var pc pathController
	pc.initFP("net-0")
	pc.setPathTier(pathRelay)
	dec := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-1", at: t0}, cfg)
	if !dec.kickUpgradeOnAlive || dec.kickUpgrade {
		t.Fatalf("dec = %+v, want kickUpgradeOnAlive=true kickUpgrade=false", dec)
	}
	// Wrong epoch must return false and preserve pending.
	if pc.consumePendingUpgrade(dec.epoch+1, cfg.upgradeCooldown, t0) {
		t.Fatal("consumePendingUpgrade succeeded with mismatched epoch")
	}
	if !pc.consumePendingUpgrade(dec.epoch, cfg.upgradeCooldown, t0) {
		t.Fatal("consumePendingUpgrade = false on matching epoch, want true")
	}
	// Second consume must return false.
	if pc.consumePendingUpgrade(dec.epoch, cfg.upgradeCooldown, t0) {
		t.Fatal("second consumePendingUpgrade = true, want false")
	}

	// 2. Epoch superseded by another newEpoch invalidates old epoch's pending upgrade.
	dec1 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-2", at: t0.Add(time.Second)}, cfg)
	dec2 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-3", at: t0.Add(2 * time.Second)}, cfg)
	if pc.consumePendingUpgrade(dec1.epoch, cfg.upgradeCooldown, t0.Add(2*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded for superseded epoch")
	}
	if !pc.consumePendingUpgrade(dec2.epoch, cfg.upgradeCooldown, t0.Add(2*time.Second)) {
		t.Fatal("consumePendingUpgrade failed for latest epoch")
	}

	// 3. onLinkDown clears pendingUpgrade.
	dec3 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-4", at: t0.Add(3 * time.Second)}, cfg)
	pc.onLinkDown()
	if pc.consumePendingUpgrade(dec3.epoch, cfg.upgradeCooldown, t0.Add(3*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded after onLinkDown")
	}
	pc.onLinkUp()
	if pc.consumePendingUpgrade(dec3.epoch, cfg.upgradeCooldown, t0.Add(3*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded after onLinkDown+onLinkUp (must stay cleared)")
	}

	// 4. Tier changed to pathDirect clears/rejects pendingUpgrade.
	dec4 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-5", at: t0.Add(4 * time.Second)}, cfg)
	pc.commitSwap(&winner{kind: "direct-wan"}, t0.Add(4*time.Second))
	if pc.consumePendingUpgrade(dec4.epoch, cfg.upgradeCooldown, t0.Add(4*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded after commitSwap(direct)")
	}

	// 5. commitHedgeFallback clears pendingUpgrade.
	pc.setPathTier(pathPeerRelay)
	dec5 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-6", at: t0.Add(5 * time.Second)}, cfg)
	pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(5*time.Second), cfg.upgradeCooldown, func(int) time.Duration { return 0 })
	if pc.consumePendingUpgrade(dec5.epoch, cfg.upgradeCooldown, t0.Add(5*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded after commitHedgeFallback")
	}

	// 6. commitRedial clears pendingUpgrade.
	dec6 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "net-7", at: t0.Add(6 * time.Second)}, cfg)
	pc.commitRedial(&winner{kind: "relay"}, false, t0.Add(6*time.Second))
	if pc.consumePendingUpgrade(dec6.epoch, cfg.upgradeCooldown, t0.Add(6*time.Second)) {
		t.Fatal("consumePendingUpgrade succeeded after commitRedial")
	}
}

func TestPathControllerRouteAmpTracking(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	var pc pathController

	// publishRoute sets routeAmp for an amp peer-relay winner.
	pc.publishRoute(&winner{kind: "peer-relay", relayName: "amp-1", amp: true})
	if kind, amp, down := pc.liveRouteState(); kind != "peer-relay" || !amp || down {
		t.Fatalf("after publishRoute(amp): liveRouteState = (%q, %v, %v), want (peer-relay, true, false)", kind, amp, down)
	}

	// setRouteKind resets routeAmp to false.
	pc.setRouteKind("direct")
	if kind, amp, _ := pc.liveRouteState(); kind != "direct" || amp {
		t.Fatalf("after setRouteKind(direct): liveRouteState = (%q, %v), want (direct, false)", kind, amp)
	}

	// setRoute sets both kind and amp.
	pc.setRoute("peer-relay", true)
	if kind, amp, _ := pc.liveRouteState(); kind != "peer-relay" || !amp {
		t.Fatalf("after setRoute(peer-relay, true): liveRouteState = (%q, %v), want (peer-relay, true)", kind, amp)
	}

	// commitSwap to direct resets routeAmp to false.
	pc.commitSwap(&winner{kind: "direct-wan"}, now)
	if kind, amp, _ := pc.liveRouteState(); kind != "direct-wan" || amp {
		t.Fatalf("after commitSwap(direct-wan): liveRouteState = (%q, %v), want (direct-wan, false)", kind, amp)
	}

	// commitDowngrade to amp peer-relay sets routeAmp to true.
	pc.commitDowngrade(&winner{kind: "peer-relay", relayName: "amp-2", amp: true}, directDegradeInfo{rtt: 400 * time.Millisecond}, now.Add(time.Second))
	if kind, amp, _ := pc.liveRouteState(); kind != "peer-relay" || !amp {
		t.Fatalf("after commitDowngrade(amp): liveRouteState = (%q, %v), want (peer-relay, true)", kind, amp)
	}

	// commitHedgeFallback to relay resets routeAmp to false.
	pc.commitHedgeFallback(&winner{kind: "relay"}, now.Add(2*time.Second), DefaultUpgradeCooldown, func(int) time.Duration { return 0 })
	if kind, amp, _ := pc.liveRouteState(); kind != "relay" || amp {
		t.Fatalf("after commitHedgeFallback(relay): liveRouteState = (%q, %v), want (relay, false)", kind, amp)
	}

	// commitRedial to amp peer-relay sets routeAmp; commitRedial to in-room peer-relay clears it.
	pc.commitRedial(&winner{kind: "peer-relay", relayName: "amp-3", amp: true}, false, now.Add(3*time.Second))
	if kind, amp, _ := pc.liveRouteState(); kind != "peer-relay" || !amp {
		t.Fatalf("after commitRedial(amp): liveRouteState = (%q, %v), want (peer-relay, true)", kind, amp)
	}
	pc.commitRedial(&winner{kind: "peer-relay", relayName: "inroom-1", amp: false}, false, now.Add(4*time.Second))
	if kind, amp, _ := pc.liveRouteState(); kind != "peer-relay" || amp {
		t.Fatalf("after commitRedial(in-room): liveRouteState = (%q, %v), want (peer-relay, false)", kind, amp)
	}
}

func TestPathControllerPeerRelayNameNormalization(t *testing.T) {
	t.Parallel()

	var pc pathController
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	pc.setPathTier(pathPeerRelay)
	pc.setActivePeerRelay("  Relay-Alpha  ")
	if got := pc.activePeerRelayName(); got != "relay-alpha" {
		t.Fatalf("activePeerRelayName = %q, want %q", got, "relay-alpha")
	}
	if skip := pc.skippedPeerRelays(DefaultUpgradeCooldown, now); !skip["relay-alpha"] {
		t.Fatalf("skippedPeerRelays = %v, want relay-alpha", skip)
	}

	pc.commitPeerRelayDegrade(&winner{kind: "peer-relay", relayName: " Relay-Beta "}, " RELAY-ALPHA ", directDegradeInfo{rtt: 400 * time.Millisecond}, now)
	if got := pc.activePeerRelayName(); got != "relay-beta" {
		t.Fatalf("activePeerRelayName after degrade = %q, want %q", got, "relay-beta")
	}
	if !pc.isPeerRelayDegraded("Relay-Alpha", DefaultUpgradeCooldown, now.Add(time.Second)) {
		t.Fatal("isPeerRelayDegraded(Relay-Alpha) = false, want true")
	}
	skip := pc.skippedPeerRelays(DefaultUpgradeCooldown, now.Add(time.Second))
	if !skip["relay-alpha"] || !skip["relay-beta"] {
		t.Fatalf("skippedPeerRelays = %v, want both relay-alpha and relay-beta", skip)
	}
}

func (pc *pathController) isPeerRelayRejected(name string, now time.Time) bool {
	name = normalizePeerRelayName(name)
	if name == "" {
		return false
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	until, ok := pc.rejectedPeerRelays[name]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(pc.rejectedPeerRelays, name)
		return false
	}
	return true
}

func (pc *pathController) isPeerRelayDegraded(name string, hold time.Duration, now time.Time) bool {
	name = normalizePeerRelayName(name)
	if name == "" {
		return false
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	at, ok := pc.degradedPeerRelays[name]
	if !ok {
		return false
	}
	if hold > 0 && now.Sub(at) >= hold {
		delete(pc.degradedPeerRelays, name)
		return false
	}
	return true
}

func (pc *pathController) markDirectDegraded(info directDegradeInfo, now time.Time) {
	pc.mu.Lock()
	pc.directDegraded = true
	pc.degradedAt = now
	pc.degradedRTT = info.rtt
	pc.degradedLoss = info.lossDegraded
	pc.mu.Unlock()
}

func (r *runner) markDirectDegraded(info directDegradeInfo) {
	r.pathCtrl.markDirectDegraded(info, r.clockNow())
}

func TestHealthyHopRTT(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		probeRTT time.Duration
		info     directDegradeInfo
		want     bool
	}{
		{
			name:     "zero probe RTT rejected",
			probeRTT: 0,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     false,
		},
		{
			name:     "negative probe RTT rejected",
			probeRTT: -10 * time.Millisecond,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     false,
		},
		{
			name:     "at threshold rejected",
			probeRTT: DirectDegradeRTTThreshold,
			info:     directDegradeInfo{rtt: 500 * time.Millisecond},
			want:     false,
		},
		{
			name:     "above threshold rejected",
			probeRTT: DirectDegradeRTTThreshold + 50*time.Millisecond,
			info:     directDegradeInfo{rtt: 500 * time.Millisecond},
			want:     false,
		},
		{
			name:     "below threshold with unknown direct RTT accepted",
			probeRTT: 50 * time.Millisecond,
			info:     directDegradeInfo{rtt: 0, lossDegraded: true},
			want:     true,
		},
		{
			name:     "below threshold and faster than degraded direct accepted",
			probeRTT: 60 * time.Millisecond,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     true,
		},
		{
			name:     "below threshold and equal to degraded direct accepted",
			probeRTT: 150 * time.Millisecond,
			info:     directDegradeInfo{rtt: 150 * time.Millisecond, lossDegraded: true},
			want:     true,
		},
		{
			name:     "below threshold but slower than degraded direct rejected",
			probeRTT: 200 * time.Millisecond,
			info:     directDegradeInfo{rtt: 150 * time.Millisecond, lossDegraded: true},
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldSwitch(
				pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: tc.info.rtt, LossDeg: tc.info.lossDegraded},
				pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: tc.probeRTT},
				switchOpts{IgnoreDwell: true},
			)
			if got != tc.want {
				t.Fatalf("shouldSwitch(direct(%+v) -> direct(%s)) = %v, want %v", tc.info, tc.probeRTT, got, tc.want)
			}
		})
	}
}
