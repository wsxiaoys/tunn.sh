package dial

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

type roamPoolEvent struct {
	kind string
	at   time.Time
}

type roamPoolRecordingTransport struct {
	*stubRelayTransport
	now    func() time.Time
	probed chan struct{}
	mu     sync.Mutex
	events []roamPoolEvent
}

func newRoamPoolRecordingTransport(now func() time.Time, probed chan struct{}) *roamPoolRecordingTransport {
	t := &roamPoolRecordingTransport{now: now, probed: probed}
	t.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return prPunch{}, nil
		},
		RetireStalePoolFn: func(before time.Time) {
			t.mu.Lock()
			t.events = append(t.events, roamPoolEvent{kind: "retire", at: before})
			t.mu.Unlock()
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			t.mu.Lock()
			t.events = append(t.events, roamPoolEvent{kind: "dial", at: t.now()})
			t.mu.Unlock()
			return nopDuplex{}, nil
		},
	}
	return t
}

func (t *roamPoolRecordingTransport) recordProbe() {
	t.mu.Lock()
	t.events = append(t.events, roamPoolEvent{kind: "probe", at: t.now()})
	t.mu.Unlock()
	select {
	case t.probed <- struct{}{}:
	default:
	}
}

func (t *roamPoolRecordingTransport) snapshot() []roamPoolEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]roamPoolEvent, len(t.events))
	copy(out, t.events)
	return out
}

// TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial verifies that an
// interface roam (link.NetChangeIface) retires the cached relay pool strictly
// before calling ProbeNow (and therefore before ProbeNow's hedged dial dials),
// while a same-network Probe trigger fires ProbeNow without retiring the pool.
func TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	// seeded closes on probeOnNetworkChange's first startup fingerprint read
	// (resume_runner.go:31), so waiting on it before fp.Store("post-roam")
	// guarantees initFP latches "pre-roam" regardless of goroutine scheduling.
	seeded := make(chan struct{})
	var seededOnce sync.Once
	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	tr := newRoamPoolRecordingTransport(clock.Now, make(chan struct{}, 8))
	cl, _ := loopbackResumeClientWithConfig(t, 0, func(cfg *resume.Config) {
		cfg.OnProbe = tr.recordProbe
	})
	handled := make(chan struct{}, 8)
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		onRoamHandled: func() { handled <- struct{}{} },
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.snapshotFn = func() string {
		v := fp.Load().(string)
		seededOnce.Do(func() { close(seeded) })
		return v
	}
	r.setPathTier(pathRelay)

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		r.probeOnNetworkChange(ctx1, cl)
	}()
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	select {
	case <-seeded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to snapshot initial fingerprint")
	}

	roamAt := clock.Now()
	fp.Store("post-roam")
	select {
	case netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface")
	}
	select {
	case <-tr.probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ProbeNow after ReasonIface")
	}
	select {
	case <-r.upgradeKick:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonIface handleChange to finish")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonIface onRoamHandled")
	}
	cancel1()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out stopping probeOnNetworkChange after ReasonIface")
	}

	got := tr.snapshot()
	if len(got) != 2 || got[0].kind != "retire" || got[1].kind != "probe" {
		t.Fatalf("events after ReasonIface = %+v, want [retire, probe]", got)
	}
	if got[0].at.IsZero() || got[0].at.Before(roamAt) {
		t.Fatalf("RetireStalePool cutoff = %v, want non-zero and >= %v", got[0].at, roamAt)
	}

	// A following hedged dial must see the pool already retired.
	conn, _, err := r.hedgeDial(context.Background())
	if err != nil {
		t.Fatalf("hedgeDial: %v", err)
	}
	defer conn.Close()

	got = tr.snapshot()
	if len(got) != 3 || got[0].kind != "retire" || got[1].kind != "probe" || got[2].kind != "dial" {
		t.Fatalf("events after hedgeDial = %+v, want [retire, probe, dial]", got)
	}

	// A same-network Probe trigger (after the debounce window) must fire
	// ProbeNow without retiring the pool and without repeating kickUpgrade.
	clock.Advance(probeDebounceWindow + 50*time.Millisecond)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		r.probeOnNetworkChange(ctx2, cl)
	}()

	select {
	case netProbe <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending same-network probe")
	}
	select {
	case <-tr.probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ProbeNow after same-network probe")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for same-network probe handleRoamEvent to finish")
	}
	select {
	case <-r.upgradeKick:
		t.Fatal("same-network probe unexpectedly re-fired upgradeKick in the same epoch")
	default:
	}
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out stopping probeOnNetworkChange after same-network probe")
	}

	got = tr.snapshot()
	if len(got) != 4 || got[0].kind != "retire" || got[1].kind != "probe" || got[2].kind != "dial" || got[3].kind != "probe" {
		t.Fatalf("events after same-network probe = %+v, want [retire, probe, dial, probe] (no extra retire)", got)
	}
}
