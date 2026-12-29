package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/testing/natlab"
)

// TestProbeUpgradeFindsDirect: the background probe races the node's direct
// candidate and returns it (kind direct) with a measured RTT, without starting
// the central relay.
func TestProbeUpgradeFindsDirect(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 100 * time.Millisecond,
		UpgradeWindow: 2 * time.Second,
	}, tr)
	r.resumeMode = true
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			resume:  true,
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.probeUpgrade(ctx, true)
	if err != nil {
		t.Fatalf("probeUpgrade: %v", err)
	}
	if w == nil {
		t.Fatal("probeUpgrade returned no winner")
	}
	defer w.rw.Close()
	if w.kind != "direct" {
		t.Fatalf("probeUpgrade kind = %q, want direct", w.kind)
	}
	if w.rtt <= 0 {
		t.Fatalf("probeUpgrade rtt = %s, want a positive measurement", w.rtt)
	}
}

func peerRelayOffer(name, token string, node *testNode) link.RelayOffer {
	return link.RelayOffer{
		Name:          name,
		VNI:           401,
		Token:         "bind-" + token,
		TargetHostKey: node.HostKeyLine,
		PunchToken:    token,
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
	}
}

// TestProbeUpgradeFindsPeerRelay: with no direct candidate the probe races the
// in-room peer relay the signaling offers and returns it (kind peer-relay).
func TestProbeUpgradeFindsPeerRelay(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{peerRelayOffer("r1", "tokA", relay)}}, 0)

	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: time.Second,
		UpgradeWindow: 3 * time.Second,
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.probeUpgrade(ctx, true)
	if err != nil {
		t.Fatalf("probeUpgrade: %v", err)
	}
	if w == nil {
		t.Fatal("probeUpgrade returned no winner")
	}
	defer w.rw.Close()
	if w.kind != "peer-relay" {
		t.Fatalf("probeUpgrade kind = %q, want peer-relay", w.kind)
	}
}

// TestProbeUpgradeNoPath: with no reachable candidate and no peer relay, the
// probe gives up at the upgrade window instead of blocking on the relay.
func TestProbeUpgradeNoPath(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeWindow: 300 * time.Millisecond,
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{cands: []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}}}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := r.probeUpgrade(ctx, true); err == nil {
		t.Fatal("probeUpgrade returned a winner with no reachable path")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("probeUpgrade took %s; it should end at the upgrade window", d)
	}
}

// TestUpgradeLoopNoWinnerDebugLog verifies that the upgrade loop's no-winner
// branch logs a single neutral debug line naming the backoff delay (without
// claiming the central relay failed), and stays silent on control-flow exits
// (detached session or context cancellation).
// Not parallel: toggles package-global debugEnabled via SetDebug.
func TestUpgradeLoopNoWinnerDebugLog(t *testing.T) {
	runCase := func(t *testing.T, upgradeWin time.Duration, setup func(r *runner), drive func(clock *fakeClock, cancel context.CancelFunc)) string {
		t.Helper()
		SetDebug(true)
		t.Cleanup(func() { SetDebug(false) })

		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

		var buf bytes.Buffer
		r := newPeerRelayRunner(t, Config{
			Target: "x", Log: &buf,
			HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: upgradeWin,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{25 * time.Millisecond},
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		setup(r)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.upgradeLoop(ctx, cl); close(done) }()
		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		drive(clock, cancel)
		<-done
		return buf.String()
	}

	t.Run("no_winner", func(t *testing.T) {
		got := runCase(t, 50*time.Millisecond, func(r *runner) {
			r.cfg.learnPeer = func(context.Context) (peer, error) {
				return peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}}, nil
			}
		}, func(clock *fakeClock, cancel context.CancelFunc) {
			clock.WaitForDuration(t, 25*time.Millisecond)
			cancel()
		})
		if !strings.Contains(got, "upgrade: no faster path") || !strings.Contains(got, "backoff 25ms") {
			t.Fatalf("expected neutral no-winner + backoff 25ms line, got:\n%s", got)
		}
		if strings.Contains(got, "relay failed") {
			t.Fatalf("debug log falsely claimed central relay failed on allowRelay=false race:\n%s", got)
		}
	})

	t.Run("no_path_error_neutral", func(t *testing.T) {
		got := upgradeNoWinnerReason(&noPathError{target: "gpu.tunn"})
		if strings.Contains(got, "relay failed") || got != "no candidate answered" {
			t.Fatalf("upgradeNoWinnerReason(&noPathError) = %q, want %q", got, "no candidate answered")
		}
		if got := upgradeNoWinnerReason(nil); got != "no candidate answered" {
			t.Fatalf("upgradeNoWinnerReason(nil) = %q, want %q", got, "no candidate answered")
		}
		if got := upgradeNoWinnerReason(context.DeadlineExceeded); got != context.DeadlineExceeded.Error() {
			t.Fatalf("upgradeNoWinnerReason(DeadlineExceeded) = %q, want %q", got, context.DeadlineExceeded.Error())
		}
	})

	t.Run("detached_silent", func(t *testing.T) {
		got := runCase(t, 200*time.Millisecond, func(r *runner) {
			r.detachAt.Store(1)
		}, func(clock *fakeClock, cancel context.CancelFunc) {
			clock.WaitForDuration(t, 25*time.Millisecond)
			cancel()
		})
		if strings.Contains(got, "upgrade: no faster path") {
			t.Fatalf("detached control-flow exit must not log no-winner line, got:\n%s", got)
		}
	})

	t.Run("canceled_silent", func(t *testing.T) {
		inProbe := make(chan struct{}, 1)
		got := runCase(t, 200*time.Millisecond, func(r *runner) {
			r.cfg.learnPeer = func(ctx context.Context) (peer, error) {
				select {
				case inProbe <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return peer{}, ctx.Err()
			}
		}, func(_ *fakeClock, cancel context.CancelFunc) {
			<-inProbe
			cancel()
		})
		if strings.Contains(got, "upgrade: no faster path") {
			t.Fatalf("canceled control-flow exit must not log no-winner line, got:\n%s", got)
		}
	})
}

// TestUpgradeLoopStopsOnContext proves the upgrade goroutine shuts down cleanly
// when the session ends, before it has found anything to swap to.
func TestUpgradeLoopStopsOnContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cl, err := resume.NewClient(func() (net.Conn, error) {
			return nil, errors.New("no transport")
		}, resume.ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		r := &runner{cfg: Config{UpgradeDelay: time.Millisecond, Log: io.Discard, UpgradeCooldown: time.Millisecond}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.upgradeLoop(ctx, cl); close(done) }()
		select {
		case <-done:
			t.Fatal("upgradeLoop exited before context cancellation")
		case <-time.After(30 * time.Millisecond):
		}
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("upgradeLoop did not stop on context cancellation")
		}
	})
}

// loopbackResumeClient serves a node-side resume manager over a loopback TCP
// "relay" and returns a Connected client riding it, plus the manager, so a
// background-upgrade test can hand the live session to a direct path whose
// streams the same manager serves (the swap's REATTACH lands on the session).
func loopbackResumeClient(t *testing.T) (*resume.Client, *resume.Manager) {
	t.Helper()
	return loopbackResumeClientDelayed(t, 0)
}

// TestUpgradeLoopIdlesOnDirect: a session already riding a direct path must not
// send upgrade probes at all — the loop sleeps idle until a drop falls back to a
// slower tier.
func TestUpgradeLoopIdlesOnDirect(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

	var probes atomic.Int32
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: time.Second,
		UpgradeCooldown:      20 * time.Millisecond,
		UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
		DegradeCheckInterval: 20 * time.Millisecond,
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		return peer{}, nil
	}
	r.setPathTier(pathDirect)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	// Several cooldown / degrade-check cycles: a direct-riding session must stay silent.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	for range 3 {
		clock.WaitForDuration(t, 20*time.Millisecond)
		if n := probes.Load(); n != 0 {
			t.Fatalf("upgradeLoop sent %d probes while riding direct; want 0", n)
		}
		clock.Advance(20 * time.Millisecond)
	}
	clock.WaitForDuration(t, 20*time.Millisecond)
	if n := probes.Load(); n != 0 {
		t.Fatalf("upgradeLoop sent %d probes while riding direct; want 0", n)
	}
}

// TestUpgradeLoopReArmsAfterRelayFallback is the regression for the relay-fallback
// re-arm bug: a session that starts on direct and is never upgraded must still
// re-probe once the transport drops and redial falls back to the central relay.
// On direct the loop idles; the fall back (setPathTier(pathRelay) + kickUpgrade,
// exactly what redial does) must wake it at once and swap back onto direct.
func TestUpgradeLoopReArmsAfterRelayFallback(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	cl, mgr := loopbackResumeClientDelayed(t, 15*time.Millisecond)
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	routes := make(chan link.Route, 8)
	var logBuf bufWriter
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("dial debug log:\n%s", logBuf.String())
		}
	})
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		UpgradeCooldown:      20 * time.Millisecond,
		UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
		DegradeCheckInterval: 20 * time.Millisecond,
		Log:                  &logBuf,
		Debug:                true,
		OnRoute:              func(rt link.Route) { routes <- rt },
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	probed := make(chan struct{}, 1)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probed <- struct{}{}:
		default:
		}
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}

	// The session starts on direct: the loop must idle, not probe.
	r.setPathTier(pathDirect)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	for range 3 {
		clock.WaitForDuration(t, 20*time.Millisecond)
		select {
		case rt := <-routes:
			t.Fatalf("upgrade fired while the session rode direct: %+v", rt)
		default:
		}
		clock.Advance(20 * time.Millisecond)
	}
	clock.WaitForDuration(t, 20*time.Millisecond)
	select {
	case rt := <-routes:
		t.Fatalf("upgrade fired while the session rode direct: %+v", rt)
	default:
	}

	// The transport drops and redial falls back to the central relay: that is
	// what redial does — record the tier and kick the loop. It must wake at
	// once, probe, and swap the session back onto direct.
	r.setPathTier(pathRelay)
	r.kickUpgrade()

	// Wall-clock assumption: SampleRTT (up to UpgradeWindow) + probe
	// (up to UpgradeWindow) + SwapTransport run on the real clock and can
	// approach 2*UpgradeWindow+ under -race on a 2-vCPU runner.
	// Confirm kickUpgrade woke a probe before advancing the fake clock so a
	// broken kickUpgrade cannot be masked by the retry ticker below.
	deadline := time.After(3 * r.cfg.UpgradeWindow)
	select {
	case <-probed:
	case <-deadline:
		t.Fatal("upgradeLoop never re-armed after the relay fallback: kickUpgrade did not wake a probe")
	}

	// If the first probe is transiently rejected or backs off under CPU load,
	// upgradeLoop re-arms a fake timer (UpgradeCooldown / UpgradeBackoff = 20ms).
	// Advancing the fake clock periodically here unblocks retries instead of
	// deadlocking on the un-advanced FakeClock.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "direct" {
				continue
			}
			if rt.RTT <= 0 {
				t.Fatalf("upgraded route RTT = %s, want a positive measurement", rt.RTT)
			}
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier after the re-arm swap = %v, want direct", got)
			}
			return
		case <-tick.C:
			clock.Advance(20 * time.Millisecond)
		case <-deadline:
			t.Fatal("upgradeLoop never re-armed after the relay fallback: the session stayed pinned on the relay")
		}
	}
}

// TestUpgradeLoopPeerRelayToDirect: a session riding an in-room peer relay must
// upgrade to direct when a direct path appears and then idle — no further
// probes. The peer-relay stage now also runs for a peer-relay-riding session
// (the lateral-upgrade change), so the offer here is unreachable: the stage
// fires but can never win, and direct is the path that lands.
func TestUpgradeLoopPeerRelayToDirect(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	cl, mgr := loopbackResumeClientDelayed(t, 15*time.Millisecond)
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	// A peer-relay offer with no reachable candidate: the stage runs but cannot
	// win, so the direct path is what lands.
	off := link.RelayOffer{
		Name:          "r1",
		VNI:           402,
		Token:         "tok",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punch-tok",
		Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)

	routes := make(chan link.Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		UpgradeCooldown:      20 * time.Millisecond,
		UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
		DegradeCheckInterval: 20 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer

	var probes atomic.Int32
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}
	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)

	// Wall-clock assumption: SampleRTT (up to UpgradeWindow) + probe
	// (up to UpgradeWindow) + SwapTransport run on the real clock and can
	// approach 2*UpgradeWindow+ under -race on a 2-vCPU runner.
	deadline := time.After(3 * r.cfg.UpgradeWindow)
	// If the first probe fails or backs off, upgradeLoop re-arms a fake timer
	// (e.g. UpgradeCooldown / UpgradeBackoff = 20ms). Advancing the fake clock
	// periodically from this same select loop unblocks any retry without racing
	// with the post-direct WaitForDuration/Advance check below.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "direct" || rt.RTT <= 0 {
				continue
			}
			tick.Stop()
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier = %v, want direct", got)
			}
			// Now on direct: the loop must idle, sending no further probes.
			// Because tick was stopped synchronously in this goroutine before
			// entering the idle check, no background advancer can consume or
			// race with the 20ms FakeClock timers below.
			before := probes.Load()
			for range 3 {
				clock.WaitForDuration(t, 20*time.Millisecond)
				clock.Advance(20 * time.Millisecond)
			}
			clock.WaitForDuration(t, 20*time.Millisecond)
			if n := probes.Load(); n != before {
				t.Fatalf("loop kept probing after reaching direct: %d → %d", before, n)
			}
			return
		case <-tick.C:
			clock.Advance(20 * time.Millisecond)
		case <-deadline:
			t.Fatal("upgradeLoop never upgraded peer-relay → direct")
		}
	}
}

// TestUpgradeLoopPeerRelayToDirectWithWinnablePeerRelay proves that a session
// already riding a peer relay still upgrades to a reachable direct-wan path
// even when a fast, winnable in-room peer relay is offered alongside it.
// If peerRelayStage were launched eagerly at t=0 on pathPeerRelay, the faster
// peer relay would win the first-finisher race, abort the slower direct-wan
// probe, and preempt/starve the direct-wan upgrade.
func TestUpgradeLoopPeerRelayToDirectWithWinnablePeerRelay(t *testing.T) {
	t.Parallel()
	w := natlab.New(827)
	callerEP := w.Add("caller", natlab.Public)
	nodeEP := w.Add("node", natlab.Public)
	prEP := w.Add("peer-relay", natlab.Public)
	t.Cleanup(func() {
		_ = callerEP.Close()
		_ = nodeEP.Close()
		_ = prEP.Close()
	})
	// Direct-wan (20ms one-way => ~20-40ms measured RTT) has an unambiguous
	// effective-cost win over the ~90ms live peer-relay: RTT gap + 5ms
	// tier-bonus gap (TierBonusDirectWAN -45ms vs TierBonusPeerRelay -40ms)
	// >= HysteresisMinGain (25ms) and >= 20% of the live RTT, so the first
	// race accepts direct-wan. Meanwhile, the offered peer relay (17ms one-way
	// => ~34ms RTT) still finishes handshakes faster than direct-wan, so on
	// pathPeerRelay its stage must stay deferred (not eager at t=0) or it
	// would win the first-finisher race and preempt/starve the direct-wan
	// upgrade.
	nodeEP.SetImpairment(natlab.Impairment{Latency: 20 * time.Millisecond})
	prEP.SetImpairment(natlab.Impairment{Latency: 17 * time.Millisecond})

	// Live peer-relay RTT is ~90ms (slowConn 45ms), giving direct-wan
	// (~20-40ms RTT) a clear effective-cost win on the first race.
	cl, mgr := loopbackResumeClientDelayed(t, 45*time.Millisecond)
	nodeKey := testHostKey(t)
	prKey := testHostKey(t)
	_ = startSim(t, nodeKey, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(c) })
	_ = startSim(t, prKey, "tok", prEP, nil, func(c net.Conn) { _ = mgr.Serve(c) })

	prAddr := natAddr(prEP.PublicAddr())
	off := link.RelayOffer{
		Name:          "r1",
		VNI:           403,
		Token:         "bind-tok",
		TargetHostKey: authKeyLine(t, prKey),
		PunchToken:    "tok",
		Candidates:    []link.Candidate{{Type: "host", Host: prAddr.IP.String(), Port: prAddr.Port}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)

	var sockSeq atomic.Int32
	routes := make(chan link.Route, 8)
	r := &runner{
		cfg: Config{
			Target:          "x",
			HeadStart:       20 * time.Millisecond,
			WanWindow:       500 * time.Millisecond,
			PeerRelayWindow: 500 * time.Millisecond,
			UpgradeDelay:    10 * time.Millisecond,
			UpgradeWindow:   1500 * time.Millisecond,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
			Cache:           newMemCacheStore(),
			Log:             io.Discard,
			OnRoute:         func(rt link.Route) { routes <- rt },
			newSocket: func() (net.PacketConn, error) {
				ep := w.Add(fmt.Sprintf("caller-probe-%d", sockSeq.Add(1)), natlab.Public)
				t.Cleanup(func() { _ = ep.Close() })
				return ep, nil
			},
		},
		transport:   tr,
		port:        "22",
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
		udpTransport: udpTransport{
			bundle: newTransportBundle(&quic.Transport{Conn: callerEP}, nil),
		},
	}
	t.Cleanup(r.shutdownUDP)

	nodeAddr := natAddr(nodeEP.PublicAddr())
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			wan:     true,
			hostPub: nodeKey.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "srflx", Host: nodeAddr.IP.String(), Port: nodeAddr.Port}},
		}, nil
	}
	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	deadline := time.After(3 * r.cfg.UpgradeWindow)
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "direct-wan" {
				t.Fatalf("unexpected route %+v while upgrading peer-relay → direct-wan", rt)
			}
			if rt.RTT <= 0 {
				t.Fatalf("direct-wan RTT = %s, want positive", rt.RTT)
			}
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier = %v, want direct", got)
			}
			return
		case <-deadline:
			t.Fatalf("upgradeLoop stayed pinned on %v and never upgraded to direct-wan (peer-relay signaling calls=%d)", r.currentTier(), tr.calls.Load())
		}
	}
}

// TestPeerRelayLateralHysteresis pins the lateral peer-relay gate in
// shouldSwitch: a session already riding a peer relay swaps sideways only for
// a candidate that is BOTH at least PeerRelayLateralMinGain (20ms) AND at
// least PeerRelayLateralMinRatio (20%) faster than the live path, and never
// without a live RTT sample. Direct upgrades from a peer relay still pass
// without a live sample.
func TestPeerRelayLateralHysteresis(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	cases := []struct {
		name    string
		cand    time.Duration
		cur     time.Duration
		haveCur bool
		want    bool
	}{
		{"100to75 clears both gates", ms(75), ms(100), true, true},
		{"100to80 exactly at both gates", ms(80), ms(100), true, true},
		{"100to85 gain short (15ms)", ms(85), ms(100), true, false},
		{"40to25 ratio clear but gain short (15ms)", ms(25), ms(40), true, false},
		{"300to270 gain clear but ratio short (10%)", ms(270), ms(300), true, false},
		{"100to10 no live sample", ms(10), ms(100), false, false},
	}
	for _, tc := range cases {
		var curRTT time.Duration
		if tc.haveCur {
			curRTT = tc.cur
		}
		got := shouldSwitch(
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: curRTT},
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: tc.cand},
			switchOpts{IgnoreDwell: true},
		)
		if got != tc.want {
			t.Errorf("%s: shouldSwitch(peerRelay(%s, have=%v) -> peerRelay(%s)) = %v, want %v",
				tc.name, tc.cur, tc.haveCur, tc.cand, got, tc.want)
		}
	}
	// A direct candidate is still accepted from a peer relay without a live
	// sample: only the lateral peer-relay move needs the measurement.
	if !shouldSwitch(
		pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay"},
		pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: ms(5)},
		switchOpts{IgnoreDwell: true},
	) {
		t.Error("direct upgrade from a peer relay without a sample should be accepted")
	}
	// A peer-relay upgrade from the central relay requires clearing the unified
	// hysteresis band (25ms gain + 20% shifted cost).
	if !shouldSwitch(
		pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(90)},
		pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(75)},
		switchOpts{IgnoreDwell: true},
	) {
		t.Error("peer-relay upgrade from 90ms relay at 75ms should be accepted")
	}
	if shouldSwitch(
		pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(90)},
		pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(115)},
		switchOpts{IgnoreDwell: true},
	) {
		t.Error("slower 115ms peer-relay over 90ms relay should be rejected")
	}
}

// slowConn delays every read and write by d, inflating the resume PING/PONG
// round trip the client measures over it — a stand-in for a session stuck on a
// slow peer relay. Delaying the write too makes the added latency deterministic
// (the round trip always includes d for the PONG write), so the live RTT sample
// is reliably large rather than a random fraction of a read sleep.
type slowConn struct {
	net.Conn
	d time.Duration
}

func (c *slowConn) Read(b []byte) (int, error) {
	time.Sleep(c.d)
	return c.Conn.Read(b)
}

func (c *slowConn) Write(b []byte) (int, error) {
	time.Sleep(c.d)
	return c.Conn.Write(b)
}

// loopbackResumeClientDelayed is loopbackResumeClient with an injected per-read
// delay on the server side of the loopback "relay", so the resume client's RTT
// sample comes back large (a slow live path). The wiring is otherwise identical,
// so a SwapTransport REATTACH over a faster transport lands on the same session.
func loopbackResumeClientDelayed(t *testing.T, delay time.Duration) (*resume.Client, *resume.Manager) {
	t.Helper()
	return loopbackResumeClientWithConfig(t, delay, nil)
}

// loopbackResumeClientWithConfig is loopbackResumeClientDelayed with an
// optional mutator applied to resume.ClientDefaults() before creating the client.
func loopbackResumeClientWithConfig(t *testing.T, delay time.Duration, mutate func(*resume.Config)) (*resume.Client, *resume.Manager) {
	t.Helper()
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				if delay > 0 {
					c = &slowConn{Conn: c, d: delay}
				}
				_ = mgr.Serve(c)
			}(c)
		}
	}()

	cfg := resume.ClientDefaults()
	if mutate != nil {
		mutate(&cfg)
	}
	cl, err := resume.NewClient(
		func() (net.Conn, error) { return net.Dial("tcp", ln.Addr().String()) },
		cfg,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the resume client never became ready on the delayed loopback relay")
	}
	return cl, mgr
}

// TestUpgradeLoopPeerRelayLateral is the tailscale#22321 regression: a session
// pinned on a slow peer relay must be able to move sideways to a materially
// faster peer relay (via SwapTransport), but must stay put when the candidate
// fails the hysteresis margin. The live path's RTT is shaped by a per-read delay
// on the loopback relay; the candidate is a real node on loopback, so the swap
// only fires when the live path really is slower by the required margin.
func TestUpgradeLoopPeerRelayLateral(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, liveDelay time.Duration, wantSwap bool) {
		t.Helper()
		cl, mgr := loopbackResumeClientDelayed(t, liveDelay)
		// The candidate peer relay serves the SAME session manager, so the
		// swap's REATTACH lands on the live session.
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) { _ = mgr.Serve(c) })
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{peerRelayOffer("r2", "tok", prNode)}}, 0)

		routes := make(chan link.Route, 8)
		var logBuf bufWriter
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("dial debug log:\n%s", logBuf.String())
			}
		})
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
			LANDialTimeout: 3 * time.Second,
			UpgradeDelay:   10 * time.Millisecond, UpgradeWindow: 3 * time.Second,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
			Log:             &logBuf,
			Debug:           true,
			OnRoute:         func(rt link.Route) { routes <- rt },
		}, tr)
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.setPathTier(pathPeerRelay)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)

		wait := 6 * time.Second
		if !wantSwap {
			wait = 600 * time.Millisecond
		}
		deadline := time.After(wait)
		for {
			select {
			case rt := <-routes:
				if rt.Kind != "peer-relay" {
					continue
				}
				if !wantSwap {
					t.Fatalf("a lateral swap fired though the candidate failed the hysteresis margin: %+v", rt)
				}
				if rt.RTT <= 0 {
					t.Fatalf("lateral swap route RTT = %s, want a positive measurement", rt.RTT)
				}
				if got := r.currentTier(); got != pathPeerRelay {
					t.Fatalf("tier after the lateral swap = %v, want peer-relay", got)
				}
				return
			case <-deadline:
				if wantSwap {
					t.Fatalf("no lateral peer-relay swap: the session stayed pinned (signaling calls=%d)", tr.calls.Load())
				}
				// The peer-relay stage must have actually run and been
				// rejected, not skipped — otherwise the negative case proves
				// nothing.
				if tr.calls.Load() == 0 {
					t.Fatal("the peer-relay stage never ran; the negative case proved nothing")
				}
				return
			}
		}
	}

	t.Run("materially-faster-swaps", func(t *testing.T) {
		t.Parallel()
		// Use 180ms per-read/write delay (~360ms live RTT, safely below
		// DirectDegradeHardRTT=500ms) so the lateral hysteresis comparator
		// keeps ample headroom even on loaded Windows CI runners where
		// loopback QUIC RTT can briefly spike >100ms (which would otherwise
		// reject and 3-minute-ban r2 on the first probe).
		run(t, 180*time.Millisecond, true)
	})
	t.Run("within-margin-stays", func(t *testing.T) {
		t.Parallel()
		run(t, 0, false)
	})
}

// TestPeerRelayUpgradeMeasuresEndToEndRTT pins the regression where a peer
// relay R that sits near the caller (fast DirectAck on caller ↔ R) but far
// from the target (slow R ↔ target) previously reported caller ↔ R latency:
//   - when the live central relay is faster than caller ↔ R ↔ target, the
//     upgrade MUST reject the peer relay (not swap on the fast DirectAck);
//   - when the peer relay is still faster end-to-end than the live relay,
//     the swap MUST report the real end-to-end RTT (including R ↔ target),
//     not the ~1ms caller ↔ R DirectAck time.
func TestPeerRelayUpgradeMeasuresEndToEndRTT(t *testing.T) {
	t.Run("rejects-near-relay-with-slow-target-hop", func(t *testing.T) {
		t.Parallel()
		// Fast live relay (~1ms); peer relay answers DirectAck immediately on
		// loopback, but its R ↔ target leg adds 60ms per read/write (~120ms RTT).
		cl, mgr := loopbackResumeClientDelayed(t, 0)
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
			_ = mgr.Serve(&slowConn{Conn: c, d: 60 * time.Millisecond})
		})
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{peerRelayOffer("near-r-slow-b", "tok", prNode)}}, 0)
		routes := make(chan link.Route, 8)
		var logBuf bufWriter
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
			Log:             &logBuf,
			Debug:           true,
			OnRoute:         func(rt link.Route) { routes <- rt },
		}, tr)
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.setPathTier(pathRelay)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)

		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.After(6 * time.Second)
	waitReject:
		for {
			select {
			case rt := <-routes:
				t.Fatalf("upgraded to a near peer relay with a slow target hop: %+v", rt)
			case <-ticker.C:
				if logBuf.Contains("upgrade: rejected peer-relay") {
					break waitReject
				}
			case <-deadline:
				t.Fatal("upgradeLoop never logged peer-relay rejection")
			}
		}
		select {
		case rt := <-routes:
			t.Fatalf("upgraded to a near peer relay with a slow target hop: %+v", rt)
		default:
		}
		if tr.calls.Load() == 0 {
			t.Fatal("the peer-relay stage never ran; the negative case proved nothing")
		}
		if got := r.currentTier(); got != pathRelay {
			t.Fatalf("tier = %v, want relay", got)
		}
	})

	t.Run("reports-end-to-end-rtt-including-target-hop", func(t *testing.T) {
		// Slow live relay (~240ms RTT); peer relay answers DirectAck immediately
		// on loopback, and its R ↔ target leg adds 40ms per read/write (~80ms RTT).
		cl, mgr := loopbackResumeClientDelayed(t, 120*time.Millisecond)
		const targetHopDelay = 40 * time.Millisecond
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
			_ = mgr.Serve(&slowConn{Conn: c, d: targetHopDelay})
		})
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{peerRelayOffer("near-r-mid-b", "tok", prNode)}}, 0)
		routes := make(chan link.Route, 8)
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
			OnRoute:         func(rt link.Route) { routes <- rt },
		}, tr)
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.setPathTier(pathRelay)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)

		select {
		case rt := <-routes:
			if rt.Kind != "peer-relay" {
				t.Fatalf("upgraded route kind = %q, want peer-relay", rt.Kind)
			}
			// DirectAck on loopback took ~1ms; end-to-end RTT must include the
			// R ↔ target hop (at least targetHopDelay).
			if rt.RTT < targetHopDelay {
				t.Fatalf("peer-relay route RTT = %s; want >= %s (end-to-end, not caller↔R)", rt.RTT, targetHopDelay)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("upgradeLoop never upgraded to the faster peer relay")
		}
	})
}

// TestProbeUpgradeBoundsLearn verifies that probeUpgrade passes a bounded
// context to r.learn so a stalled learn cannot hold r.raceMu indefinitely and
// block redial() when the live transport drops.
func TestProbeUpgradeBoundsLearn(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 80 * time.Millisecond,
	}, tr)
	r.cfg.learnPeer = func(ctx context.Context) (peer, error) {
		<-ctx.Done()
		return peer{}, ctx.Err()
	}

	start := time.Now()
	_, err := r.probeUpgrade(context.Background(), true)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probeUpgrade err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("probeUpgrade held raceMu for %s, want ~80ms", elapsed)
	}
	if !r.raceMu.TryLock() {
		t.Fatal("raceMu still locked after probeUpgrade returned")
	}
	r.raceMu.Unlock()
}

// TestDirectHealthTracker verifies directHealth baseline/threshold tracking,
// single transient spike rejection, and QUIC ConnectionStats loss detection.
func TestDirectHealthTracker(t *testing.T) {
	t.Parallel()

	t.Run("marginal-and-transpacific-baseline-vs-2x-spike", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg:         Config{Log: io.Discard},
			degradeWake: make(chan struct{}, 1),
		}
		r.setRouteKind("direct-wan")

		// Marginal RTT (140ms) stays below 300ms threshold.
		r.observeDirectRTT(20 * time.Millisecond)
		r.observeDirectRTT(140 * time.Millisecond)
		r.health.mu.Lock()
		suspect := r.health.suspect
		r.health.mu.Unlock()
		if suspect {
			t.Fatal("140ms RTT unexpectedly marked suspect")
		}
		select {
		case <-r.degradeWake:
			t.Fatal("degradeWake fired for marginal 140ms RTT")
		default:
		}

		// High transpacific baseline (350ms) does not false-trigger, while >=500ms does.
		r.resetDirectHealth(nil, 0, false)
		r.observeDirectRTT(350 * time.Millisecond)
		r.health.mu.Lock()
		suspect = r.health.suspect
		r.health.mu.Unlock()
		if suspect {
			t.Fatal("350ms baseline RTT falsely marked suspect")
		}
		r.observeDirectRTT(DirectDegradeHardRTT)
		r.health.mu.Lock()
		suspect = r.health.suspect
		r.health.mu.Unlock()
		if !suspect {
			t.Fatal("500ms hard RTT not marked suspect")
		}
		select {
		case <-r.degradeWake:
		default:
			t.Fatal("degradeWake did not fire on 500ms hard RTT")
		}

		// 180ms baseline doubling to 360ms (>= 300ms && >= 2x) turns suspect.
		r.resetDirectHealth(nil, 180*time.Millisecond, false)
		r.observeDirectRTT(360 * time.Millisecond)
		r.health.mu.Lock()
		suspect = r.health.suspect
		r.health.mu.Unlock()
		if !suspect {
			t.Fatal("360ms (2x 180ms baseline) not marked suspect")
		}
	})

	t.Run("single-transient-spike-ignored-on-confirm", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)
		r := &runner{
			cfg: Config{
				Log:                 io.Discard,
				DegradeConfirmDelay: 20 * time.Millisecond,
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		r.resetDirectHealth(nil, 5*time.Millisecond, false)
		r.observeDirectRTT(450 * time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthOK {
			t.Fatalf("handlePathHealth(pathDirect) on clean transport after single spike = %v, want directHealthOK", res)
		}
		r.health.mu.Lock()
		suspect := r.health.suspect
		r.health.mu.Unlock()
		if suspect {
			t.Fatal("suspect remained true after clean confirmation SampleRTT")
		}
	})

	t.Run("connection-stats-loss-threshold", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(77)
		key := testHostKey(t)
		callerEP := w.Add("caller", natlab.Public)
		nodeEP := w.Add("node", natlab.Public)
		defer callerEP.Close()
		defer nodeEP.Close()

		_ = startSim(t, key, "", nodeEP, nil, echoBackend)
		tr := &quic.Transport{Conn: callerEP}
		defer tr.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		qconn, err := tr.Dial(ctx, natAddr(nodeEP.PublicAddr()), pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0), quicConfig())
		if err != nil {
			t.Fatalf("quic dial: %v", err)
		}
		defer qconn.CloseWithError(0, "")

		r := &runner{cfg: Config{Log: io.Discard}, degradeWake: make(chan struct{}, 1)}
		r.setRouteKind("direct-wan")
		r.resetDirectHealth(qconn, 5*time.Millisecond, false)

		// Inject 50% outbound loss after clean handshake and send >25 distinct
		// packets (paced slightly so QUIC does not coalesce them into a couple
		// datagrams) to reliably exceed DirectDegradeSevereLossRate (30%).
		callerEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond, LossRate: 0.50})
		st, err := qconn.OpenStreamSync(ctx)
		if err != nil {
			t.Fatalf("OpenStreamSync: %v", err)
		}
		defer st.Close()
		payload := make([]byte, 1400)
		pace := time.NewTicker(5 * time.Millisecond)
		defer pace.Stop()
		for i := range 30 {
			if _, err := st.Write(payload); err != nil {
				t.Fatalf("stream write: %v", err)
			}
			if i+1 < 30 {
				<-pace.C
			}
		}

		eventually(t, 4*time.Second, "ConnectionStats loss to trigger suspect", func() bool {
			r.health.mu.Lock()
			r.pollStatsLocked()
			ok := r.health.suspect && r.health.lossSuspect
			r.health.mu.Unlock()
			return ok
		})
	})
}

func pipeRelayFn(serve func(net.Conn), calls *atomic.Int32) func(context.Context, chan<- *winner) {
	return func(rctx context.Context, ch chan<- *winner) {
		if calls != nil {
			calls.Add(1)
		}
		c, srv := net.Pipe()
		go serve(srv)
		select {
		case ch <- &winner{kind: "relay", rw: pipeDuplex{c}}:
		case <-rctx.Done():
			_ = c.Close()
		}
	}
}

func TestUpgradeLoopDirectSoftDegradeDowngradesToRelay(t *testing.T) {
	t.Parallel()
	cl, mgr := loopbackResumeClientDelayed(t, 200*time.Millisecond)
	routes := make(chan link.Route, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		UpgradeDelay:         10 * time.Millisecond,
		UpgradeWindow:        2 * time.Second,
		UpgradeCooldown:      50 * time.Millisecond,
		PeerRelayWindow:      50 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		DegradeConfirmDelay:  30 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
	}, tr)
	r.resumeMode = true
	r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
	r.cfg.startRelayFn = pipeRelayFn(func(srv net.Conn) { _ = mgr.Serve(softClose{srv}) }, nil)
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.resetDirectHealth(nil, 10*time.Millisecond, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	r.observeDirectRTT(400 * time.Millisecond)

	deadline := time.After(6 * time.Second)
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "relay" {
				continue
			}
			if got := r.currentTier(); got != pathRelay {
				t.Fatalf("tier after downgrade = %v, want relay", got)
			}
			if n := mgr.SessionCount(); n != 1 {
				t.Fatalf("node holds %d sessions, want 1", n)
			}
			return
		case <-deadline:
			t.Fatal("upgradeLoop did not downgrade degraded direct session to relay")
		}
	}
}

func TestUpgradeLoopDirectSoftDegradeTransientSpikeIgnored(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var relayCalls atomic.Int32
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		UpgradeDelay:         10 * time.Millisecond,
		UpgradeWindow:        500 * time.Millisecond,
		UpgradeCooldown:      50 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		DegradeConfirmDelay:  40 * time.Millisecond,
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCalls.Add(1) }
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.resetDirectHealth(nil, 5*time.Millisecond, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	// Advance past initial UpgradeDelay so upgradeLoop arms degradeWake.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	clock.WaitForDuration(t, 20*time.Millisecond)

	// Inject a single RTT spike; upgradeLoop enters confirmDirectDegradation
	// and arms DegradeConfirmDelay (40ms).
	r.observeDirectRTT(450 * time.Millisecond)
	clock.WaitForDuration(t, 40*time.Millisecond)

	// Just before DegradeConfirmDelay expires, suspect must still be pending.
	clock.Advance(39 * time.Millisecond)
	r.health.mu.Lock()
	suspectBefore := r.health.suspect
	r.health.mu.Unlock()
	if !suspectBefore {
		t.Fatal("suspect cleared before DegradeConfirmDelay elapsed")
	}

	// Crossing DegradeConfirmDelay triggers the confirming SampleRTT, which
	// observes the healthy loopback link, clears suspect, and returns to
	// steady-state polling without invoking relay downgrade.
	clock.Advance(1 * time.Millisecond)
	clock.WaitForDuration(t, 20*time.Millisecond)

	r.health.mu.Lock()
	suspectAfter := r.health.suspect
	r.health.mu.Unlock()
	if suspectAfter {
		t.Fatal("suspect remained set after clean confirmation SampleRTT")
	}
	if n := relayCalls.Load(); n != 0 {
		t.Fatalf("transient spike invoked startRelayFn %d time(s), want 0", n)
	}
	if got := r.currentTier(); got != pathDirect {
		t.Fatalf("tier = %v, want direct", got)
	}
	if _, deg := r.directDegradedState(); deg {
		t.Fatal("transient spike left directDegraded set")
	}
}

func TestUpgradeLoopDirectSoftDegradePrefersPeerRelayAndFallsBackToRelayOnReject(t *testing.T) {
	t.Parallel()

	type softDegradeCase struct {
		offerName     string
		peerDelay     time.Duration
		relayDelay    time.Duration
		wantKind      string
		wantKindLabel string
		wantTier      pathTier
		wantTierLabel string
		timeoutMsg    string
		check         func(t *testing.T, tr *prTransport, relayCalls int32)
	}
	runSoftDegradePrefersPeerRelay := func(t *testing.T, tc softDegradeCase) {
		t.Helper()
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 200*time.Millisecond)
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
			if tc.peerDelay > 0 {
				c = &slowConn{Conn: c, d: tc.peerDelay}
			}
			_ = mgr.Serve(c)
		})
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{peerRelayOffer(tc.offerName, "tok", prNode)}}, 0)

		routes := make(chan link.Route, 8)
		var relayCalls atomic.Int32
		r := newPeerRelayRunner(t, Config{
			Target:               "x",
			UpgradeDelay:         10 * time.Millisecond,
			UpgradeWindow:        2 * time.Second,
			UpgradeCooldown:      50 * time.Millisecond,
			PeerRelayWindow:      time.Second,
			DegradeCheckInterval: 20 * time.Millisecond,
			DegradeConfirmDelay:  30 * time.Millisecond,
			OnRoute:              func(rt link.Route) { routes <- rt },
		}, tr)
		r.resumeMode = true
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.cfg.startRelayFn = pipeRelayFn(func(srv net.Conn) {
			if tc.relayDelay > 0 {
				srv = &slowConn{Conn: srv, d: tc.relayDelay}
			}
			_ = mgr.Serve(softClose{srv})
		}, &relayCalls)
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		r.resetDirectHealth(nil, 10*time.Millisecond, false)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)
		r.observeDirectRTT(400 * time.Millisecond)

		select {
		case rt := <-routes:
			if rt.Kind != tc.wantKind {
				t.Fatalf("downgraded to %q, want %s", rt.Kind, tc.wantKindLabel)
			}
			if got := r.currentTier(); got != tc.wantTier {
				t.Fatalf("tier = %v, want %s", got, tc.wantTierLabel)
			}
			tc.check(t, tr, relayCalls.Load())
		case <-time.After(6 * time.Second):
			t.Fatal(tc.timeoutMsg)
		}
	}

	t.Run("prefers-peer-relay", func(t *testing.T) {
		runSoftDegradePrefersPeerRelay(t, softDegradeCase{
			offerName:     "r-fast",
			relayDelay:    10 * time.Millisecond,
			wantKind:      "peer-relay",
			wantKindLabel: "peer-relay",
			wantTier:      pathPeerRelay,
			wantTierLabel: "peer-relay",
			timeoutMsg:    "upgradeLoop did not downgrade degraded direct to peer-relay",
			check: func(t *testing.T, _ *prTransport, relayCalls int32) {
				if relayCalls != 0 {
					t.Fatalf("central relay was called %d time(s) despite fast peer-relay", relayCalls)
				}
			},
		})
	})

	t.Run("falls-back-to-relay-on-peer-relay-reject", func(t *testing.T) {
		// Slow peer relay (~520ms RTT >= DirectDowngradeMaxCandRTT) is rejected by acceptDowngrade.
		runSoftDegradePrefersPeerRelay(t, softDegradeCase{
			offerName:     "r-slow",
			peerDelay:     260 * time.Millisecond,
			wantKind:      "relay",
			wantKindLabel: "relay fallback",
			wantTier:      pathRelay,
			wantTierLabel: "relay",
			timeoutMsg:    "upgradeLoop did not fall back to central relay after peer-relay rejection",
			check: func(t *testing.T, tr *prTransport, _ int32) {
				if tr.calls.Load() == 0 {
					t.Fatal("peer-relay was never probed before falling back to central relay")
				}
			},
		})
	})
}

func TestUpgradeLoopDirectRecoverHoldDownAndAntiOscillation(t *testing.T) {
	t.Parallel()
	// Relay RTT ~120ms (60ms Read + 60ms Write).
	cl, mgr := loopbackResumeClientDelayed(t, 60*time.Millisecond)

	var impaired atomic.Bool
	impaired.Store(true)
	key := testHostKey(t)
	node := startTestNode(t, key, "", func(c net.Conn) {
		if impaired.Load() {
			// Direct REATTACH RTT ~250ms: passes acceptUpgrade (250 <= 120*2+50)
			// but must be rejected by acceptDirectRecovery (>= 240ms ceiling).
			_ = mgr.Serve(&slowConn{Conn: c, d: 125 * time.Millisecond})
			return
		}
		_ = mgr.Serve(c)
	})

	routes := make(chan link.Route, 8)
	var probes atomic.Int32
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:           "x",
		DisablePeerRelay: true,
		HeadStart:        20 * time.Millisecond,
		PeerRelayWindow:  50 * time.Millisecond,
		UpgradeDelay:     10 * time.Millisecond,
		UpgradeWindow:    2 * time.Second,
		UpgradeCooldown:  200 * time.Millisecond,
		UpgradeBackoff:   []time.Duration{75 * time.Millisecond},
		OnRoute:          func(rt link.Route) { routes <- rt },
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}

	r.markDirectDegraded(directDegradeInfo{rtt: 400 * time.Millisecond})
	r.setPathTier(pathRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	// Wait for upgradeLoop to arm its initial UpgradeDelay, then advance
	// inside UpgradeCooldown (200ms): hold-down must block probing and re-arm
	// for the remaining 80ms.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(120 * time.Millisecond)
	clock.WaitForDuration(t, 80*time.Millisecond)

	// Even if kicked 1ms before UpgradeCooldown expires, no direct recovery
	// probes may run yet; upgradeLoop re-arms for the remaining 1ms.
	clock.Advance(79 * time.Millisecond)
	r.kickUpgrade()
	clock.WaitForDuration(t, 1*time.Millisecond)
	if n := probes.Load(); n != 0 {
		t.Fatalf("probed %d time(s) during degrade hold-down, want 0", n)
	}

	// Crossing UpgradeCooldown allows probes to run while direct is still ~250ms;
	// both must be rejected and schedule UpgradeBackoff (75ms).
	clock.Advance(1 * time.Millisecond)
	clock.WaitForDuration(t, 75*time.Millisecond)
	clock.Advance(75 * time.Millisecond)
	clock.WaitForDuration(t, 75*time.Millisecond)
	if n := probes.Load(); n < 2 {
		t.Fatalf("probed %d time(s) after hold-down, want >= 2", n)
	}
	select {
	case rt := <-routes:
		t.Fatalf("prematurely recovered to %+v while direct RTT remained >= 240ms", rt)
	default:
	}
	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier = %v, want relay while direct impaired", got)
	}

	// Clear impairment and advance past UpgradeBackoff; recovery to direct
	// must succeed and clear directDegraded.
	impaired.Store(false)
	clock.Advance(75 * time.Millisecond)
	select {
	case rt := <-routes:
		if rt.Kind != "direct" {
			t.Fatalf("recovered route = %q, want direct", rt.Kind)
		}
		if got := r.currentTier(); got != pathDirect {
			t.Fatalf("tier = %v, want direct", got)
		}
		if _, deg := r.directDegradedState(); deg {
			t.Fatal("directDegraded remained set after clean recovery")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("upgradeLoop did not recover to direct after impairment cleared")
	}
}

// TestUpgradeLoopSlowDirectDoesNotCancelPeerRelay verifies that when upgrading
// from pathRelay, a slow direct-wan candidate that settles before peer-relay
// and fails acceptUpgrade is discarded in-race without canceling the in-flight
// peer-relay attempt, so the session upgrades to peer-relay.
func TestUpgradeLoopSlowDirectDoesNotCancelPeerRelay(t *testing.T) {
	t.Parallel()
	// Live relay RTT ~100ms (slowConn 50ms), so the ~1ms peer-relay has ample
	// headroom to beat the live relay even under Windows timer jitter, while
	// the 250ms direct-wan probe clearly fails shouldSwitch.
	cl, mgr := loopbackResumeClientDelayed(t, 50*time.Millisecond)
	sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
	if _, ok := cl.SampleRTT(sctx); !ok {
		scancel()
		t.Fatal("failed to sample initial relay RTT")
	}
	scancel()

	directKey := testHostKey(t)
	directNode := startTestNode(t, directKey, "", func(c net.Conn) { _ = mgr.Serve(c) })
	prNode := startTestNode(t, testHostKey(t), "tok-pr", func(c net.Conn) { _ = mgr.Serve(c) })

	directSettled := make(chan struct{})
	var directOnce sync.Once
	var directDials atomic.Int32

	// Keep peer-relay signaling in flight until after the slow direct-wan probe
	// settles and is rejected by acceptDirect, without polluting dialPeerRelayWinner's
	// dialStart measurement with a channel wait inside dialFn.
	resp := link.RelayResp{
		OK:     true,
		Relays: []link.RelayOffer{peerRelayOffer("r-fast", "tok-pr", prNode)},
	}
	tr := newPRTransport(resp, 0)
	tr.RelayFn = func(ctx context.Context, _ link.RelayReq) (link.RelayResp, error) {
		tr.calls.Add(1)
		select {
		case <-directSettled:
		case <-ctx.Done():
			return link.RelayResp{}, ctx.Err()
		}
		select {
		case <-time.After(30 * time.Millisecond):
		case <-ctx.Done():
			return link.RelayResp{}, ctx.Err()
		}
		return resp, nil
	}

	routes := make(chan link.Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       10 * time.Millisecond,
		WanWindow:       time.Second,
		PeerRelayWindow: time.Second,
		UpgradeDelay:    10 * time.Millisecond,
		UpgradeWindow:   3 * time.Second,
		UpgradeCooldown: 50 * time.Millisecond,
		UpgradeBackoff:  []time.Duration{50 * time.Millisecond},
		OnRoute:         func(rt link.Route) { routes <- rt },
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathRelay)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			resume:  true,
			wan:     true,
			hostPub: directKey.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: directNode.Port}},
		}, nil
	}
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if _, isUDP := addr.(*net.UDPAddr); isUDP {
			directDials.Add(1)
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			conn, err := r.udpTransport.dialQUIC(ctx, addr, tlsx, qc, false)
			if err == nil {
				directOnce.Do(func() { close(directSettled) })
			}
			return conn, err
		}
		prAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: prNode.Port}
		return r.udpTransport.dialQUIC(ctx, prAddr, tlsx, qc, false)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	select {
	case rt := <-routes:
		if rt.Kind != "peer-relay" {
			t.Fatalf("upgraded to %q, want peer-relay", rt.Kind)
		}
		if got := r.currentTier(); got != pathPeerRelay {
			t.Fatalf("tier = %v, want peer-relay", got)
		}
		if directDials.Load() == 0 {
			t.Fatal("expected slow direct-wan candidate to be dialed and rejected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upgradeLoop did not upgrade to peer-relay after rejecting slow direct-wan")
	}
}

// TestUpgradeLoopPlainDirectRTTGate verifies that the plain direct arm of
// upgradeLoop passes a live 1-RTT accept gate to SwapTransportIf so a direct
// candidate that is handshake-fast but REATTACH-slow is rejected on both the
// ratio rule and the DirectDegradeHardRTT ceiling, while a genuinely fast
// direct candidate still upgrades and re-arms at DegradeCheckInterval.
func TestUpgradeLoopPlainDirectRTTGate(t *testing.T) {
	prev := DebugEnabled()
	SetDebug(true)
	t.Cleanup(func() { SetDebug(prev) })

	cases := []struct {
		name       string
		relayDelay time.Duration
		candDelay  time.Duration
		wantSwap   bool
	}{
		{
			// Live relay RTT ~120ms -> ratio ceiling ~290ms (< 500ms hard ceiling).
			// Candidate REATTACH RTT ~400ms (> 290ms, < 500ms) must be rejected by the ratio rule.
			name:       "reject-ratio-slower-than-live",
			relayDelay: 60 * time.Millisecond,
			candDelay:  200 * time.Millisecond,
			wantSwap:   false,
		},
		{
			// Live relay RTT ~300ms (< 500ms healthy) -> ratio ceiling ~650ms.
			// Candidate REATTACH RTT ~540ms (<= 650ms, >= 500ms) must be rejected by DirectDegradeHardRTT.
			name:       "reject-hard-ceiling-while-live-healthy",
			relayDelay: 150 * time.Millisecond,
			candDelay:  270 * time.Millisecond,
			wantSwap:   false,
		},
		{
			// Live relay RTT ~120ms, candidate REATTACH RTT ~1-5ms -> must upgrade.
			name:       "accept-faster-direct",
			relayDelay: 60 * time.Millisecond,
			candDelay:  0,
			wantSwap:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl, mgr := loopbackResumeClientDelayed(t, tc.relayDelay)

			key := testHostKey(t)
			node := startTestNode(t, key, "", func(c net.Conn) {
				if tc.candDelay > 0 {
					c = &slowConn{Conn: c, d: tc.candDelay}
				}
				_ = mgr.Serve(c)
			})

			var logBuf bufWriter
			routes := make(chan link.Route, 8)
			clock := newFakeClock(time.Unix(1_700_000_000, 0))
			tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
			const (
				upgradeDelay         = 10 * time.Millisecond
				upgradeCooldown      = 200 * time.Millisecond
				upgradeBackoff       = 50 * time.Millisecond
				degradeCheckInterval = 15 * time.Millisecond
			)
			r := newPeerRelayRunner(t, Config{
				Target:               "x",
				Log:                  &logBuf,
				HeadStart:            20 * time.Millisecond,
				PeerRelayWindow:      50 * time.Millisecond,
				UpgradeDelay:         upgradeDelay,
				UpgradeWindow:        2 * time.Second,
				UpgradeCooldown:      upgradeCooldown,
				UpgradeBackoff:       []time.Duration{upgradeBackoff},
				DegradeCheckInterval: degradeCheckInterval,
				OnRoute:              func(rt link.Route) { routes <- rt },
			}, tr)
			r.now = clock.Now
			r.newTimer = clock.NewTimer
			r.cfg.learnPeer = func(context.Context) (peer, error) {
				return peer{
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
				}, nil
			}
			// Stay on plain relay tier without directDegraded so upgradeLoop takes
			// the plain direct arm.
			r.setPathTier(pathRelay)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go r.upgradeLoop(ctx, cl)

			clock.WaitForDuration(t, upgradeDelay)
			clock.Advance(upgradeDelay)

			if !tc.wantSwap {
				// Rejection schedules UpgradeBackoff rather than swapping.
				clock.WaitForDuration(t, upgradeBackoff)
				select {
				case rt := <-routes:
					t.Fatalf("unexpected route swap to %+v; logs:\n%s", rt, logBuf.String())
				default:
				}
				if got := r.currentTier(); got != pathRelay {
					t.Fatalf("tier = %v, want relay; logs:\n%s", got, logBuf.String())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "upgrade: rejected direct (cand=") {
					t.Fatalf("expected live-gate rejection log, got:\n%s", logs)
				}
				return
			}

			select {
			case rt := <-routes:
				if rt.Kind != "direct" {
					t.Fatalf("upgraded route = %q, want direct", rt.Kind)
				}
				if got := r.currentTier(); got != pathDirect {
					t.Fatalf("tier = %v, want direct", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("upgradeLoop did not upgrade to faster direct; logs:\n%s", logBuf.String())
			}
			// After landing on direct, the loop must re-arm at DegradeCheckInterval
			// (15ms) rather than UpgradeCooldown (200ms).
			clock.WaitForDuration(t, degradeCheckInterval)
		})
	}
}

// TestQuicPipeOwnBundleLifecycle verifies that a winning quicPipe owns its
// attached *udpBundle directly: the bundle stays live while the pipe is open,
// quicPipe.Close tears down the QUIC conn + transports + socket + reader ctx
// idempotently, and attaching a bundle to an already-closed quicPipe closes
// the bundle immediately.
func TestQuicPipeOwnBundleLifecycle(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "tok-own", func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	})

	ctx := context.Background()
	var probeSock *trackingPacketConn
	var u udpTransport
	u.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		probeSock = newTrackingPacketConn(pc, false)
		return probeSock, nil
	}
	if err := u.initUDP(ctx, nil); err != nil {
		t.Fatalf("u.initUDP: %v", err)
	}
	dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}
	tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-own", 0)
	qconn, err := u.dialQUIC(dialCtx, addr, tlsx, quicConfig(), false)
	if err != nil {
		u.shutdownUDP()
		t.Fatalf("dialQUIC: %v", err)
	}
	st, err := qconn.OpenStreamSync(dialCtx)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		u.shutdownUDP()
		t.Fatalf("OpenStreamSync: %v", err)
	}

	b := u.detachBundle()
	if b == nil {
		t.Fatal("detachBundle returned nil")
	}
	qp := &quicPipe{st: st, conn: qconn}
	if !qp.ownBundle(b) {
		t.Fatal("ownBundle(b) returned false on open quicPipe")
	}
	if n := qp.bundleCount(); n != 1 {
		t.Fatalf("bundleCount = %d, want 1", n)
	}

	// Attach a second bundle to verify multi-bundle ownership and teardown.
	extraPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP(extra): %v", err)
	}
	extraSock := newTrackingPacketConn(extraPC, false)
	if !qp.ownBundle(newTransportBundle(nil, extraSock)) {
		t.Fatal("ownBundle(extra) returned false on open quicPipe")
	}
	if n := qp.bundleCount(); n != 2 {
		t.Fatalf("bundleCount = %d, want 2", n)
	}

	if probeSock.isClosed() {
		t.Fatal("probeSock closed prematurely while quicPipe is live")
	}
	if extraSock.isClosed() {
		t.Fatal("extraSock closed prematurely while quicPipe is live")
	}
	if b.ctx.Err() != nil {
		t.Fatalf("bundle ctx canceled prematurely: %v", b.ctx.Err())
	}

	// Closing qp tears down stream, qconn, and all owned bundles.
	_ = qp.Close()
	if !probeSock.isClosed() {
		t.Fatal("probeSock was not closed by quicPipe.Close")
	}
	if !extraSock.isClosed() {
		t.Fatal("extraSock was not closed by quicPipe.Close")
	}
	if n := qp.bundleCount(); n != 0 {
		t.Fatalf("bundleCount after Close = %d, want 0", n)
	}
	select {
	case <-b.closed:
	default:
		t.Fatal("bundle closed channel not closed by quicPipe.Close")
	}
	if b.ctx.Err() == nil {
		t.Fatal("bundle ctx not canceled by quicPipe.Close")
	}
	// Second Close is idempotent.
	_ = qp.Close()

	// Attaching a bundle to an already-closed quicPipe returns false and closes it immediately.
	pc2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sock2 := newTrackingPacketConn(pc2, false)
	b2 := wireUDP(ctx, sock2, nil)
	if qp.ownBundle(b2) {
		t.Fatal("ownBundle returned true on closed quicPipe")
	}
	if !sock2.isClosed() {
		t.Fatal("ownBundle on already-closed quicPipe did not close bundle immediately")
	}
	if n := qp.bundleCount(); n != 0 {
		t.Fatalf("bundleCount after late ownBundle = %d, want 0", n)
	}
}

// TestUpgradeLoopDirectOwnsProbeBundle verifies end-to-end that when
// upgradeLoop upgrades pathPeerRelay -> pathDirect after a roam, it binds a
// fresh self-contained *udpBundle attached to the winning quicPipe (without
// touching r.udpTransport or accumulating r.retired), and closing the session
// closes the probe socket cleanly.
func TestUpgradeLoopDirectOwnsProbeBundle(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	cl, mgr := loopbackResumeClientDelayed(t, 50*time.Millisecond)

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		sockMu sync.Mutex
		socks  []*trackingPacketConn
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		sockMu.Lock()
		socks = append(socks, tc)
		sockMu.Unlock()
		return tc, nil
	}

	upgraded := make(chan string, 4)
	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       500 * time.Millisecond,
		UpgradeDelay:    10 * time.Millisecond,
		UpgradeWindow:   2 * time.Second,
		UpgradeCooldown: 30 * time.Second,
		newSocket:       newSocket,
		learnPeer:       resumePeerSeam(key, node.Port, true),
		OnRoute: func(rt link.Route) {
			select {
			case upgraded <- rt.Kind:
			default:
			}
		},
	}, &stubRelayTransport{})
	r.resumeMode = true
	r.udpTransport.newSocket = newSocket

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bind initial socket, set tier to pathPeerRelay, then bump roamEpoch to 1.
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()
	initialPC := r.packetConn()
	r.pathCtrl.initFP("wifi-1")
	r.setPathTier(pathPeerRelay)
	r.pathCtrl.setActivePeerRelay("r1")
	r.pathCtrl.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     time.Now(),
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.upgradeLoop(ctx, cl)
	}()

	select {
	case kind := <-upgraded:
		if kind != "direct" {
			t.Fatalf("upgraded to %q, want direct", kind)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for direct upgrade")
	}

	// r.udpTransport must be untouched.
	if r.packetConn() != initialPC {
		t.Fatal("r.packetConn() changed during probeUpgrade direct swap")
	}

	sockMu.Lock()
	if len(socks) < 2 {
		sockMu.Unlock()
		t.Fatalf("sockets bound = %d, want >= 2 (initial + probe)", len(socks))
	}
	probeSock := socks[len(socks)-1]
	sockMu.Unlock()
	if probeSock.isClosed() {
		t.Fatal("winning probe socket closed prematurely while session is live")
	}

	cancel()
	<-done
	_ = cl.Close()
	eventually(t, 2*time.Second, "winning probe socket closed after cl.Close", probeSock.isClosed)
}

func TestUpgradeLoopDirectHoldAllowsPeerRelayUpgrade(t *testing.T) {
	t.Parallel()
	// Live central relay has 150ms one-way delay (300ms RTT), peer-relay is fast loopback.
	cl, mgr := loopbackResumeClientDelayed(t, 150*time.Millisecond)
	prNode := startTestNode(t, testHostKey(t), "tok-hold-pr", func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	tr := newPRTransport(link.RelayResp{
		OK:     true,
		Relays: []link.RelayOffer{peerRelayOffer("amp-during-hold", "tok-hold-pr", prNode)},
	}, 0)

	var directLearnCalls atomic.Int32
	routes := make(chan link.Route, 8)
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		UpgradeDelay:    10 * time.Millisecond,
		UpgradeWindow:   2 * time.Second,
		UpgradeCooldown: 30 * time.Second,
		OnRoute:         func(rt link.Route) { routes <- rt },
		learnPeer: func(context.Context) (peer, error) {
			directLearnCalls.Add(1)
			return peer{}, errors.New("must not dial direct during directHoldRemaining")
		},
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.resumeMode = true
	r.setPathTier(pathRelay)
	r.setRouteKind("relay")
	// Active 30s direct-degrade hold!
	r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.upgradeLoop(ctx, cl)
	}()

	// Advance just past UpgradeDelay (10ms) — still 29.99s left in directHoldRemaining!
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)

	select {
	case rt := <-routes:
		if rt.Kind != "peer-relay" {
			t.Fatalf("upgraded to %q, want peer-relay during directHoldRemaining", rt.Kind)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("upgradeLoop stalled on central relay during directHoldRemaining instead of upgrading to peer-relay")
	}
	if r.currentTier() != pathPeerRelay {
		t.Fatalf("tier = %v, want pathPeerRelay", r.currentTier())
	}
	if got := directLearnCalls.Load(); got != 0 {
		t.Fatalf("learnPeer called %d times during directHoldRemaining, want 0", got)
	}
	cancel()
	<-done
}

func TestUpgradeSkipsActivePeerRelay(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	t.Run("OnlyActiveOffered", func(t *testing.T) {
		t.Parallel()
		sim := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "r1",
				Token:         "bind-r1",
				VNI:           101,
				PunchToken:    "tok-r1",
				TargetHostKey: hostKeyLine,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.Port}},
			}},
		}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   200 * time.Millisecond,
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var dialCalls atomic.Int32
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			dialCalls.Add(1)
			return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.Port}, tlsCfg, qc)
		}
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")

		start := time.Now()
		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		elapsed := time.Since(start)
		if w != nil {
			_ = w.rw.Close()
			t.Fatalf("probeUpgradeOpts unexpectedly returned winner %+v", w)
		}
		if err == nil {
			t.Fatal("probeUpgradeOpts returned nil error with nil winner")
		}
		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("peer-relay dial calls = %d, want 0 (active relay r1 must be skipped)", got)
		}
		if elapsed >= 600*time.Millisecond {
			t.Fatalf("probeUpgradeOpts took %s; should return without waiting full peerRelayWindow (800ms)", elapsed)
		}
	})

	t.Run("ActiveAndAlternativeOffered", func(t *testing.T) {
		t.Parallel()
		sim1 := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		sim2 := startSimV3(t, key, "tok-r2", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r1",
					Token:         "bind-r1",
					VNI:           101,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
				{
					Name:          "r2",
					Token:         "bind-r2",
					VNI:           102,
					PunchToken:    "tok-r2",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim2.Port}},
				},
			},
		}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var (
			dialMu   sync.Mutex
			dialVNIs []uint32
		)
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga, ok := addr.(geneve.Addr)
			if !ok {
				t.Errorf("unexpected addr type %T", addr)
				return nil, context.Canceled
			}
			dialMu.Lock()
			dialVNIs = append(dialVNIs, ga.VNI)
			dialMu.Unlock()
			port := sim1.Port
			if ga.VNI == 102 {
				port = sim2.Port
			}
			return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, tlsCfg, qc)
		}
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w == nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want r2 winner", w, err)
		}
		defer func() { _ = w.rw.Close() }()

		if w.kind != "peer-relay" || w.relayName != "r2" {
			t.Fatalf("winner = {kind:%q relayName:%q}, want peer-relay/r2", w.kind, w.relayName)
		}
		dialMu.Lock()
		gotVNIs := append([]uint32(nil), dialVNIs...)
		dialMu.Unlock()
		if len(gotVNIs) != 1 || gotVNIs[0] != 102 {
			t.Fatalf("dialed VNIs = %v, want [102] (r1 VNI 101 must be skipped)", gotVNIs)
		}

		r.pathCtrl.commitSwap(w, time.Now())
		if got := r.pathCtrl.activePeerRelayName(); got != "r2" {
			t.Fatalf("activePeerRelayName after lateral swap = %q, want r2", got)
		}
	})

	t.Run("FreshBundleAllowsActiveAfterRoam", func(t *testing.T) {
		t.Parallel()
		sim1 := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)

		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r1",
					Token:         "bind-r1",
					VNI:           201,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
			},
		}, 0)
		pool := &exitSockPool{}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			newSocket:       pool.newSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var (
			dialMu   sync.Mutex
			dialVNIs []uint32
		)
		mockPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		mockTR := &quic.Transport{Conn: mockPC}
		t.Cleanup(func() {
			_ = mockTR.Close()
			_ = mockPC.Close()
		})
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga, ok := addr.(geneve.Addr)
			if !ok {
				t.Errorf("unexpected addr type %T", addr)
				return nil, context.Canceled
			}
			dialMu.Lock()
			dialVNIs = append(dialVNIs, ga.VNI)
			dialMu.Unlock()
			return mockTR.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim1.Port}, tlsCfg, qc)
		}
		initialPC := r.packetConn()
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")
		r.pathCtrl.initFP("wifi-1")
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     time.Unix(1_700_000_000, 0),
		}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w == nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want r1 winner after roam", w, err)
		}

		if w.kind != "peer-relay" || w.relayName != "r1" {
			_ = w.rw.Close()
			t.Fatalf("winner = {kind:%q relayName:%q}, want peer-relay/r1", w.kind, w.relayName)
		}
		dialMu.Lock()
		gotVNIs := append([]uint32(nil), dialVNIs...)
		dialMu.Unlock()
		if len(gotVNIs) != 1 || gotVNIs[0] != 201 {
			_ = w.rw.Close()
			t.Fatalf("dialed VNIs = %v, want [201] (active relay r1 must be allowed after roam)", gotVNIs)
		}
		// Winning probe must not touch r.udpTransport.
		if r.packetConn() != initialPC {
			_ = w.rw.Close()
			t.Fatal("r.packetConn() changed during probeUpgradeOpts")
		}

		if pool.count() != 1 {
			_ = w.rw.Close()
			t.Fatalf("probe sockets bound = %d, want 1", pool.count())
		}
		probeSock1 := pool.get(0)
		if probeSock1.isClosed() {
			_ = w.rw.Close()
			t.Fatal("winning probe socket closed while quicPipe is still open")
		}

		// Commit swap: peerRelayBoundEpoch catches up so r1 is skipped again.
		r.pathCtrl.commitSwap(w, time.Unix(1_700_000_001, 0))
		if r.pathCtrl.isPeerRelayRoamStale() {
			_ = w.rw.Close()
			t.Fatal("isPeerRelayRoamStale = true after commitSwap, want false")
		}

		// Closing w.rw must automatically tear down its owned *udpBundle.
		_ = w.rw.Close()
		if !probeSock1.isClosed() {
			t.Fatal("winning probe socket was not closed when quicPipe.Close ran")
		}

		// A subsequent non-roam probe binds a fresh bundle and dials r2.
		tr.resp = link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r2",
					Token:         "bind-r2",
					VNI:           202,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
			},
		}
		w2, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w2 == nil {
			t.Fatalf("subsequent non-roam probe = (%v, %v), want r2 winner", w2, err)
		}
		_ = w2.rw.Close()
		if pool.count() != 2 || !pool.get(1).isClosed() {
			t.Fatalf("second probe socket count=%d closed=%v, want 2/true", pool.count(), pool.count() >= 2 && pool.get(1).isClosed())
		}
	})

	t.Run("BindFailureKeepsRoamStaleWithoutTouchingRunnerUDP", func(t *testing.T) {
		t.Parallel()
		r := newPeerRelayRunner(t, Config{Target: "x"}, newPRTransport(link.RelayResp{}, 0))
		r.udpTransport.listenUDP = func(network, address string) (net.PacketConn, error) {
			return nil, errors.New("injected bind failure")
		}
		initialPC := r.packetConn()
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")
		r.pathCtrl.initFP("wifi-1")
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     time.Unix(1_700_000_000, 0),
		}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err == nil || w != nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want bind error", w, err)
		}
		if !r.pathCtrl.isPeerRelayRoamStale() {
			t.Fatal("isPeerRelayRoamStale = false after failed probe bind, want true")
		}
		if r.packetConn() != initialPC {
			t.Fatal("r.packetConn() changed on failed probe bind")
		}
	})
}
