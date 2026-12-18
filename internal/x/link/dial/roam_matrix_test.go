package dial

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
)

type roamArrivalOrder string

const (
	orderNetmonFirst roamArrivalOrder = "netmon-first"
	orderProbeFirst  roamArrivalOrder = "probe-first"
)

type roamScenario string

const (
	scenarioSingleRoam      roamScenario = "single-roam"
	scenarioSecondRoam1800  roamScenario = "second-roam-1.8s"
	scenarioSameNetworkWake roamScenario = "same-network-wake"
)

type roamMatrixCounts struct {
	migrateCalls       int32
	stalePoolRetires   int32
	hedgeHoldCleared   bool
	degradeHoldCleared bool
	tempSocketProbes   int32
	freshSockets       int32
}

func runRoamMatrixCase(t *testing.T, tier pathTier, scenario roamScenario, order roamArrivalOrder) roamMatrixCounts {
	t.Helper()

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("net-0")
	snapshotFn := func() string { return fp.Load().(string) }

	var (
		migrateCalls     atomic.Int32
		tempSocketProbes atomic.Int32
		freshSockets     atomic.Int32
	)
	newSocket := func() (net.PacketConn, error) {
		freshSockets.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	subscribed := make(chan struct{})
	var subOnce sync.Once
	handled := make(chan struct{}, 16)
	probeRan := make(chan struct{}, 16)

	tr := &stubRelayTransport{}
	cl, _ := loopbackResumeClient(t)

	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       10 * time.Millisecond,
		PeerRelayWindow: 30 * time.Millisecond,
		UpgradeDelay:    10 * time.Millisecond,
		UpgradeWindow:   150 * time.Millisecond,
		UpgradeCooldown: 30 * time.Second,
		Probe:           netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		newSocket:  newSocket,
		snapshotFn: snapshotFn,
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
		onActiveMigrate:   func(bool) { migrateCalls.Add(1) },
		onTempSocketProbe: func() { tempSocketProbes.Add(1) },
		onRoamHandled:     func() { handled <- struct{}{} },
	}, tr)
	r.udpTransport.newSocket = newSocket
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.snapshotFn = snapshotFn
	// Seed the baseline fingerprint synchronously before starting
	// probeOnNetworkChange: subscribed closes inside Subscribe before initFP
	// runs, so without this the test can mutate fp to "net-1" first, causing
	// initFP to seed "net-1", classify the first roam as same-FP, and leave
	// directDegradeHold uncleared.
	r.pathCtrl.initFP(r.snapshotFP())
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeRan <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}

	// Arm a 30s hedge hold (streak 2) so every cell can observe whether the
	// scenario decays/preserves or clears the hold.
	for i := 0; i < 2; i++ {
		r.setPathTier(pathDirect)
		r.pathCtrl.setDirectSince(clock.Now())
		clock.Advance(2 * time.Second)
		conn, commit, err := r.hedgeDial(context.Background())
		if err != nil {
			t.Fatalf("hedgeDial %d: %v", i+1, err)
		}
		defer conn.Close()
		commit()
	}
	if rem := r.hedgeHoldRemaining(); rem != 30*time.Second {
		t.Fatalf("initial hedgeHoldRemaining = %s, want 30s", rem)
	}
	select {
	case <-r.upgradeKick:
	default:
	}

	r.setPathTier(tier)
	if tier == pathDirect {
		r.pathCtrl.setDirectSince(clock.Now())
	} else {
		// Also arm a 30s direct-degrade hold so every non-direct cell verifies
		// that a genuine roam clears directDegradeHoldRemaining while a
		// same-network wake preserves it.
		r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var upgradeDone chan struct{}
	if tier != pathDirect {
		upgradeDone = make(chan struct{})
		go func() {
			defer close(upgradeDone)
			r.upgradeLoop(ctx, cl)
		}()
		// Advance past UpgradeDelay so upgradeLoop parks on the 30s hedge hold.
		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		clock.WaitForDuration(t, 30*time.Second-10*time.Millisecond)
	}

	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		r.probeOnNetworkChange(ctx, cl)
	}()
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	waitHandled := func() {
		select {
		case <-handled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleRoamEvent to finish")
		}
	}
	sendNetmon := func(reason link.NetChangeReason, curFP string) {
		select {
		case netChanges <- link.NetChange{Reason: reason, Fingerprint: curFP}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending netmon %q", reason)
		}
		waitHandled()
	}
	sendProbe := func() {
		select {
		case netProbe <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out sending Probe")
		}
		waitHandled()
	}
	deliverPair := func(reason link.NetChangeReason, curFP string) {
		switch order {
		case orderNetmonFirst:
			sendNetmon(reason, curFP)
			clock.Advance(20 * time.Millisecond)
			sendProbe()
		case orderProbeFirst:
			sendProbe()
			clock.Advance(20 * time.Millisecond)
			sendNetmon(reason, curFP)
		default:
			t.Fatalf("unknown order %q", order)
		}
	}
	waitUpgradeProbe := func() {
		if tier == pathDirect {
			return
		}
		select {
		case <-probeRan:
		case <-time.After(3 * time.Second):
			t.Fatalf("upgradeLoop did not run probe on tier %s", tier)
		}
	}

	finishFirstRoamHold := func() {
		if tier != pathDirect {
			if rem := r.directDegradeHoldRemaining(30 * time.Second); rem != 0 {
				t.Fatalf("tier %s order %s: directDegradeHoldRemaining after roam = %s, want 0", tier, order, rem)
			}
			select {
			case <-probeRan:
				t.Fatalf("tier %s order %s: upgradeLoop probed immediately despite preserved hedge hold", tier, order)
			default:
			}
		}
		wantRem := 15*time.Second - 20*time.Millisecond
		if rem := r.hedgeHoldRemaining(); rem != wantRem {
			t.Fatalf("tier %s order %s: hedgeHoldRemaining after 10s roam = %s, want %s", tier, order, rem, wantRem)
		}
		if tier != pathDirect {
			clock.WaitForDurationRange(t, 14*time.Second, 15*time.Second)
		}
		clock.Advance(15 * time.Second)
		waitUpgradeProbe()
	}

	switch scenario {
	case scenarioSingleRoam:
		// Advance past DefaultActiveMigrateCooldown (5s) while staying inside
		// the 30s hedge hold. A newEpoch decays the remaining ~20s hold down
		// to upgradeCooldown/2 (15s) instead of blindly wiping short-cycle
		// protection; once those 15s elapse, upgradeLoop probes cleanly.
		clock.Advance(10 * time.Second)
		fp.Store("net-1")
		deliverPair(link.NetChangeIface, "net-1")
		finishFirstRoamHold()

	case scenarioSecondRoam1800:
		clock.Advance(10 * time.Second)
		fp.Store("net-1")
		deliverPair(link.NetChangeIface, "net-1")
		finishFirstRoamHold()

		// A second genuine roam 1.8s later (inside DefaultActiveMigrateCooldown
		// if a migration just happened, and after the decayed hold elapsed):
		// must bump a second epoch and run a second action immediately.
		clock.Advance(1800 * time.Millisecond)
		fp.Store("net-2")
		deliverPair(link.NetChangeIface, "net-2")
		waitUpgradeProbe()

	case scenarioSameNetworkWake:
		// Within DefaultActiveMigrateCooldown (5s) and same fingerprint ("net-0"):
		// no epoch bump, no invalidation, no migration, no temp-socket probe,
		// and full ~29s hedge + direct-degrade holds preserved.
		clock.Advance(1 * time.Second)
		deliverPair(link.NetChangeWake, "net-0")
		if tier != pathDirect {
			if rem := r.directDegradeHoldRemaining(30 * time.Second); rem <= 0 {
				t.Fatalf("tier %s order %s: directDegradeHoldRemaining after same-network wake = %s, want > 0", tier, order, rem)
			}
		}

	default:
		t.Fatalf("unknown scenario %q", scenario)
	}

	cancel()
	select {
	case <-probeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to exit")
	}
	if upgradeDone != nil {
		select {
		case <-upgradeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upgradeLoop to exit")
		}
	}

	return roamMatrixCounts{
		migrateCalls:       migrateCalls.Load(),
		stalePoolRetires:   tr.Retires.Load(),
		hedgeHoldCleared:   r.hedgeHoldRemaining() == 0,
		degradeHoldCleared: r.directDegradeHoldRemaining(30*time.Second) == 0,
		tempSocketProbes:   tempSocketProbes.Load(),
		freshSockets:       freshSockets.Load(),
	}
}

// TestRoamEpochMatrix verifies that one roam produces identical decisions and
// counters regardless of whether netmon or the caller's Probe arrives first,
// across all three path tiers (direct, peer-relay, relay) and three scenarios
// (single roam, second roam 1.8s later, same-network wake).
func TestRoamEpochMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		tier     pathTier
		scenario roamScenario
		want     roamMatrixCounts
	}{
		{
			name:     "direct/single-roam",
			tier:     pathDirect,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       1,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   0,
				freshSockets:       0,
			},
		},
		{
			name:     "direct/second-roam-1.8s",
			tier:     pathDirect,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       2,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   0,
				freshSockets:       0,
			},
		},
		{
			name:     "direct/same-network-wake",
			tier:     pathDirect,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   0,
				hedgeHoldCleared:   false,
				degradeHoldCleared: true,
				tempSocketProbes:   0,
				freshSockets:       0,
			},
		},
		{
			name:     "peer-relay/single-roam",
			tier:     pathPeerRelay,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   1,
				freshSockets:       1,
			},
		},
		{
			name:     "peer-relay/second-roam-1.8s",
			tier:     pathPeerRelay,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   2,
				freshSockets:       2,
			},
		},
		{
			name:     "peer-relay/same-network-wake",
			tier:     pathPeerRelay,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   0,
				hedgeHoldCleared:   false,
				degradeHoldCleared: false,
				tempSocketProbes:   0,
				freshSockets:       0,
			},
		},
		{
			name:     "relay/single-roam",
			tier:     pathRelay,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   0,
				freshSockets:       1,
			},
		},
		{
			name:     "relay/second-roam-1.8s",
			tier:     pathRelay,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				tempSocketProbes:   0,
				freshSockets:       2,
			},
		},
		{
			name:     "relay/same-network-wake",
			tier:     pathRelay,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   0,
				hedgeHoldCleared:   false,
				degradeHoldCleared: false,
				tempSocketProbes:   0,
				freshSockets:       0,
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotNetmonFirst := runRoamMatrixCase(t, tc.tier, tc.scenario, orderNetmonFirst)
			gotProbeFirst := runRoamMatrixCase(t, tc.tier, tc.scenario, orderProbeFirst)

			if gotNetmonFirst != tc.want {
				t.Errorf("netmon-first = %+v, want %+v", gotNetmonFirst, tc.want)
			}
			if gotProbeFirst != tc.want {
				t.Errorf("probe-first  = %+v, want %+v", gotProbeFirst, tc.want)
			}
			if gotNetmonFirst != gotProbeFirst {
				t.Errorf("order-dependence detected: netmon-first=%+v != probe-first=%+v", gotNetmonFirst, gotProbeFirst)
			}
		})
	}
}
