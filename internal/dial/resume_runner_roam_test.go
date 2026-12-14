package dial

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// TestReasonIfaceRoamBeatsMigrateCooldown verifies that a genuine interface
// change (netmon.ReasonIface) bypasses DefaultActiveMigrateCooldown and triggers
// active QUIC connection migration even when lastDirectChange is within the 5s
// cooldown window.
func TestReasonIfaceRoamBeatsMigrateCooldown(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		mu      sync.Mutex
		sockets []*trackingPacketConn
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}
	sockCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sockets)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	migrateDone := make(chan bool, 4)
	probeCh := make(chan struct{})
	netChanges := make(chan netmon.Change)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:            3 * time.Second,
			ActiveMigrateTimeout: 2 * time.Second,
			Probe:                probeCh,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			now:             clock.Now,
			newTimer:        clock.NewTimer,
			snapshotFn:      func() string { return fp.Load().(string) },
			newSocket:       newSocket,
			learnPeer:       resumePeerSeam(key, node.port, true),
			startRelayFn:    func(context.Context, chan<- *winner) {},
			onActiveMigrate: func(ok bool) { migrateDone <- ok },
		})
	}()

	if _, err := pw.Write([]byte("init\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	// Well within DefaultActiveMigrateCooldown (5s): a genuine ReasonIface roam
	// must still reach tryActiveMigrate and migrate onto a fresh UDP socket.
	clock.Advance(1 * time.Second)
	fp.Store("post-roam")
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}

	select {
	case ok := <-migrateDone:
		if !ok {
			t.Fatal("active migrate on ReasonIface returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for active migrate on ReasonIface during cooldown")
	}
	if got := sockCount(); got != 2 {
		t.Fatalf("socket count = %d after ReasonIface migrate, want 2", got)
	}

	if _, err := pw.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nafter\n"), 6*time.Second) {
		t.Fatalf("no echo after ReasonIface migrate; got %q", out.String())
	}

	cancel()
	<-done
}

// TestRoamOnBothSourcesMigratesOnce verifies that when netmon delivers a
// ReasonIface roam and the caller's Probe channel fires immediately after for
// the same roam, coalescing drops the duplicate Probe so only one active
// migration runs (with ActiveMigrateCooldown disabled so cooldown cannot mask
// duplication).
func TestRoamOnBothSourcesMigratesOnce(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		mu      sync.Mutex
		sockets []*trackingPacketConn
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}
	sockCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sockets)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	migrateDone := make(chan bool, 4)
	probeCh := make(chan struct{})
	netChanges := make(chan netmon.Change)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:             3 * time.Second,
			ActiveMigrateTimeout:  2 * time.Second,
			ActiveMigrateCooldown: -1,
			Probe:                 probeCh,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			now:          clock.Now,
			newTimer:     clock.NewTimer,
			snapshotFn:   func() string { return fp.Load().(string) },
			newSocket:    newSocket,
			learnPeer:    resumePeerSeam(key, node.port, true),
			startRelayFn: func(context.Context, chan<- *winner) {},
			onActiveMigrate: func(ok bool) {
				// A handling pass outlives activeChangeCoalesceWindow: handleChange
				// blocks this single goroutine inside tryActiveMigrate for up to
				// ActiveMigrateTimeout, so the paired Probe is still queued when
				// the handling returns. Advancing the clock here is what the fake
				// clock previously could not express. With the window measured
				// from the START of handling (the defect) the queued Probe then
				// falls outside the window and the roam is handled twice.
				clock.Advance(200 * time.Millisecond)
				migrateDone <- ok
			},
		})
	}()

	if _, err := pw.Write([]byte("init\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	clock.Advance(1 * time.Second)
	fp.Store("post-roam")
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}
	select {
	case ok := <-migrateDone:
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
	clock.Advance(2 * time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending coalesced probe %d", i+1)
		}
	}

	select {
	case ok := <-migrateDone:
		t.Fatalf("unexpected second active migrate from coalesced Probe (ok=%v)", ok)
	default:
	}
	if got := sockCount(); got != 2 {
		t.Fatalf("socket count = %d, want 2 (exactly one migration)", got)
	}

	if _, err := pw.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nafter\n"), 6*time.Second) {
		t.Fatalf("no echo after coalesced roam; got %q", out.String())
	}

	cancel()
	<-done
}

// TestReasonIfaceRoamClearsHedgeHoldAcrossRoams verifies that a genuine
// interface change (netmon.ReasonIface) resets hedgeStreak and hedgeHoldUntil
// so a hedged fallback caused by one roam is not counted against a subsequent
// roam ~30s later.
func TestReasonIfaceRoamClearsHedgeHoldAcrossRoams(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	netChanges := make(chan netmon.Change)
	netProbe := make(chan struct{})
	subscribed := make(chan struct{})
	var subOnce sync.Once
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, tr)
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
		r.lastDirectChange.Store(clock.Now().UnixNano())

		select {
		case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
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
