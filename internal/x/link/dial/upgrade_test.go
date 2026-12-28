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
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/testing/natlab"
)

// TestAcceptUpgradePolicy pins the unified speed-selection comparator when
// upgrading from pathRelay: direct and peer-relay paths carry fixed additive
// tier bonuses (-75ms and -15ms) and must clear HysteresisMinGain (25ms) +
// 20% relative gain (never admitting paths >= DirectDegradeHardRTT over a
// healthy relay). With no live sample, strict tier upgrades below the hard
// RTT ceiling are accepted.
func TestAcceptUpgradePolicy(t *testing.T) {
	t.Parallel()
	const rtt = 40 * time.Millisecond
	cases := []struct {
		name      string
		kind      string
		cand      time.Duration
		haveRelay bool
		relay     time.Duration
		want      bool
	}{
		{"direct faster", "direct", 5 * time.Millisecond, true, rtt, true},
		{"direct similar", "direct", 30 * time.Millisecond, true, rtt, true},
		{"direct lan within net bonus gain", "direct", 50 * time.Millisecond, true, rtt, true},
		{"direct-wan within net bonus gain", "direct-wan", 45 * time.Millisecond, true, rtt, true},
		{"direct too slow for 40ms relay", "direct-wan", 100 * time.Millisecond, true, rtt, false},
		{"direct-dramatically-slower", "direct", 200 * time.Millisecond, true, rtt, false},
		{"direct-unknown-relay", "direct", 100 * time.Millisecond, false, 0, true},
		{"direct-unknown-relay-above-hard-rtt", "direct", time.Second, false, 0, false},
		{"direct-wan-at-hard-rtt-from-healthy-relay", "direct-wan", DirectDegradeHardRTT, true, 283 * time.Millisecond, false},
		{"direct-wan-above-hard-rtt-from-healthy-relay", "direct-wan", 550 * time.Millisecond, true, 283 * time.Millisecond, false},
		{"direct-wan-too-slow-against-283ms-relay", "direct-wan", 320 * time.Millisecond, true, 283 * time.Millisecond, false},
		{"direct-wan-faster-than-283ms-relay", "direct-wan", 250 * time.Millisecond, true, 283 * time.Millisecond, true},
		{"direct-wan-materially-faster-from-degraded-relay", "direct-wan", 500 * time.Millisecond, true, 600 * time.Millisecond, true},
		{"direct-wan-insufficient-gain-from-degraded-relay", "direct-wan", 560 * time.Millisecond, true, 600 * time.Millisecond, false},
		{"direct-wan-too-slow-from-degraded-relay", "direct-wan", 1300 * time.Millisecond, true, 600 * time.Millisecond, false},
		{"peer-relay-faster", "peer-relay", 10 * time.Millisecond, true, rtt, true},
		{"peer-relay-within-hysteresis", "peer-relay", 55 * time.Millisecond, true, rtt, true},
		{"peer-relay-slower", "peer-relay", 65 * time.Millisecond, true, rtt, false},
		{"peer-relay-far-slower", "peer-relay", 500 * time.Millisecond, true, rtt, false},
		{"peer-relay-unknown-relay", "peer-relay", 100 * time.Millisecond, false, 0, true},
	}
	for _, tc := range cases {
		var curRTT time.Duration
		if tc.haveRelay {
			curRTT = tc.relay
		}
		got := shouldSwitch(
			pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: curRTT},
			pathSnapshot{Tier: tierForKind(tc.kind), Kind: tc.kind, RTT: tc.cand},
			switchOpts{IgnoreDwell: true},
		)
		if got != tc.want {
			t.Errorf("%s: shouldSwitch(relay(%s, have=%v) -> %s(%s)) = %v, want %v",
				tc.name, tc.relay, tc.haveRelay, tc.kind, tc.cand, got, tc.want)
		}
	}
}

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
func TestUpgradeLoopNoWinnerDebugLog(t *testing.T) {
	t.Run("no_winner", func(t *testing.T) {
		SetDebug(true)
		t.Cleanup(func() { SetDebug(false) })

		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

		var buf bytes.Buffer
		r := newPeerRelayRunner(t, Config{
			Target: "x", Log: &buf,
			HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 50 * time.Millisecond,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{25 * time.Millisecond},
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			return peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.upgradeLoop(ctx, cl); close(done) }()

		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		// Wait until the loop arms the post-failure backoff timer.
		clock.WaitForDuration(t, 25*time.Millisecond)
		cancel()
		<-done

		got := buf.String()
		if !strings.Contains(got, "upgrade: no faster path") {
			t.Fatalf("expected debug log to contain %q, got:\n%s", "upgrade: no faster path", got)
		}
		if !strings.Contains(got, "backoff 25ms") {
			t.Fatalf("expected debug log to include backoff delay, got:\n%s", got)
		}
		if strings.Contains(got, "relay failed") {
			t.Fatalf("debug log falsely claimed central relay failed on allowRelay=false race:\n%s", got)
		}
	})

	t.Run("no_path_error_neutral", func(t *testing.T) {
		got := upgradeNoWinnerReason(&noPathError{target: "gpu.tunn"})
		if strings.Contains(got, "relay failed") {
			t.Fatalf("upgradeNoWinnerReason echoed relay clause: %q", got)
		}
		if got != "no candidate answered" {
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
		SetDebug(true)
		t.Cleanup(func() { SetDebug(false) })

		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

		var buf bytes.Buffer
		r := newPeerRelayRunner(t, Config{
			Target: "x", Log: &buf,
			HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 200 * time.Millisecond,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{25 * time.Millisecond},
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.detachAt.Store(1)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.upgradeLoop(ctx, cl); close(done) }()

		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		clock.WaitForDuration(t, 25*time.Millisecond)
		cancel()
		<-done

		if got := buf.String(); strings.Contains(got, "upgrade: no faster path") {
			t.Fatalf("detached control-flow exit must not log no-winner line, got:\n%s", got)
		}
	})

	t.Run("canceled_silent", func(t *testing.T) {
		SetDebug(true)
		t.Cleanup(func() { SetDebug(false) })

		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

		var buf bytes.Buffer
		inProbe := make(chan struct{}, 1)
		r := newPeerRelayRunner(t, Config{
			Target: "x", Log: &buf,
			HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 200 * time.Millisecond,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{25 * time.Millisecond},
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.cfg.learnPeer = func(ctx context.Context) (peer, error) {
			select {
			case inProbe <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return peer{}, ctx.Err()
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.upgradeLoop(ctx, cl); close(done) }()

		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		<-inProbe
		cancel()
		<-done

		if got := buf.String(); strings.Contains(got, "upgrade: no faster path") {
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

// TestTierForKind pins the path-kind → tier mapping the loop uses to decide what
// to probe: a direct/WAN path is the top tier, a peer relay the middle one, and
// everything else (the central relay) the fallback.
func TestTierForKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kind string
		want pathTier
	}{
		{"direct", pathDirect},
		{"direct-wan", pathDirect},
		{"peer-relay", pathPeerRelay},
		{"relay", pathRelay},
		{"", pathRelay},
	}
	for _, tc := range cases {
		if got := tierForKind(tc.kind); got != tc.want {
			t.Errorf("tierForKind(%q) = %v, want %v", tc.kind, got, tc.want)
		}
	}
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
	key := testHostKey(t)
	cl, mgr := loopbackResumeClient(t)
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	routes := make(chan link.Route, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		UpgradeCooldown:      20 * time.Millisecond,
		UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
		DegradeCheckInterval: 20 * time.Millisecond,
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

	deadline := time.After(6 * time.Second)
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
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
			UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
			UpgradeCooldown: 20 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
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
		run(t, 50*time.Millisecond, true)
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

// TestAcceptDowngradePolicy pins the RTT and loss hysteresis gates governing
// active downgrades from a soft-degraded direct path via shouldSwitch.
func TestAcceptDowngradePolicy(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	cases := []struct {
		name string
		info directDegradeInfo
		cand time.Duration
		want bool
	}{
		{"zero cand rejected", directDegradeInfo{rtt: ms(500), lossDegraded: true}, 0, false},
		{"negative cand rejected", directDegradeInfo{rtt: ms(500)}, -ms(5), false},
		{"cand at max ceiling rejected while direct <500ms", directDegradeInfo{rtt: ms(400), lossDegraded: true}, DirectDegradeHardRTT, false},
		{"cand above max ceiling rejected while direct <500ms", directDegradeInfo{rtt: ms(400), lossDegraded: true}, ms(600), false},
		{"rtt-only 400 to 200 accepted", directDegradeInfo{rtt: ms(400)}, ms(200), true},
		{"rtt-only 414 to 233 accepted", directDegradeInfo{rtt: ms(414)}, ms(233), true},
		{"rtt-only trans-oceanic 533 to 306 accepted", directDegradeInfo{rtt: ms(533)}, ms(306), true},
		{"rtt-only trans-oceanic 545 to 340 accepted", directDegradeInfo{rtt: ms(545)}, ms(340), true},
		{"rtt-only trans-oceanic 760 to 311 accepted", directDegradeInfo{rtt: ms(760)}, ms(311), true},
		{"rtt-only trans-oceanic 1380 to 353 accepted", directDegradeInfo{rtt: ms(1380)}, ms(353), true},
		{"rtt-only 360 to 260 rejected by hysteresis", directDegradeInfo{rtt: ms(360)}, ms(260), false},
		{"rtt-only 450 to 350 rejected by hysteresis", directDegradeInfo{rtt: ms(450)}, ms(350), false},
		{"rtt-only 280 to 200 rejected by hysteresis", directDegradeInfo{rtt: ms(280)}, ms(200), false},
		{"rtt-only 250 to 170 rejected by hysteresis", directDegradeInfo{rtt: ms(250)}, ms(170), false},
		{"rtt-only 320 to 150 accepted", directDegradeInfo{rtt: ms(320)}, ms(150), true},
		{"loss-degraded 150 to 20 accepted", directDegradeInfo{rtt: ms(150), lossDegraded: true}, ms(20), true},
		{"loss-degraded 120 to 140 accepted", directDegradeInfo{rtt: ms(120), lossDegraded: true}, ms(140), true},
		{"loss-degraded 120 to 180 accepted due to loss penalty", directDegradeInfo{rtt: ms(120), lossDegraded: true}, ms(180), true},
		{"loss-degraded 100 to 350 rejected", directDegradeInfo{rtt: ms(100), lossDegraded: true}, ms(350), false},
		{"loss-degraded 350 to 260 accepted", directDegradeInfo{rtt: ms(350), lossDegraded: true}, ms(260), true},
		{"loss-degraded trans-oceanic 2000 to 337 accepted", directDegradeInfo{rtt: ms(2000), lossDegraded: true}, ms(337), true},
	}
	for _, tc := range cases {
		got := shouldSwitch(
			pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: tc.info.rtt, LossDeg: tc.info.lossDegraded},
			pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: tc.cand},
			switchOpts{IgnoreDwell: true},
		)
		if got != tc.want {
			t.Errorf("%s: shouldSwitch(direct(%+v) -> relay(%s)) = %v, want %v", tc.name, tc.info, tc.cand, got, tc.want)
		}
	}
}

// TestAcceptDirectRecoveryPolicy pins the post-downgrade recovery hysteresis
// gates preventing direct <-> relay oscillation via shouldSwitch.
func TestAcceptDirectRecoveryPolicy(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	cases := []struct {
		name     string
		reattach time.Duration
		curRTT   time.Duration
		haveCur  bool
		hasLoss  bool
		want     bool
	}{
		{"clean recovery from rtt degrade", ms(25), ms(20), true, false, true},
		{"no hysteresis gain rejected", ms(240), ms(200), true, false, false},
		{"slower effective cost rejected", ms(260), ms(200), true, false, false},
		{"post-handshake packet loss rejected", ms(20), ms(20), true, true, false},
		{"slower direct vs 120ms relay rejected", ms(230), ms(120), true, false, false},
		{"faster direct recovery from loss degrade accepted", ms(50), ms(60), true, false, true},
		{"slower than live 10ms relay rejected", ms(100), ms(10), true, false, false},
	}
	for _, tc := range cases {
		var curRTT time.Duration
		if tc.haveCur {
			curRTT = tc.curRTT
		}
		got := shouldSwitch(
			pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: curRTT},
			pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: tc.reattach, LossDeg: tc.hasLoss},
			switchOpts{IgnoreDwell: true},
		)
		if got != tc.want {
			t.Errorf("%s: shouldSwitch(relay(%s) -> direct-wan(%s, loss=%v)) = %v, want %v",
				tc.name, tc.curRTT, tc.reattach, tc.hasLoss, got, tc.want)
		}
	}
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
		if res := r.handleDirectHealth(ctx, cl); res != directHealthOK {
			t.Fatalf("handleDirectHealth on clean transport after single spike = %v, want directHealthOK", res)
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
		case ch <- &winner{kind: "relay", rw: relayDuplex{c}}:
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

// TestProbeDowngradePeerRelayUsesUpgradeWindowAfterSignaling verifies that
// probeDowngradePeerRelay does not cap dialing to the cold-start
// peerRelayWindow once signaling returns: when signaling + dial exceeds
// peerRelayWindow (but fits within upgradeWindow), dialing still succeeds.
func TestProbeDowngradePeerRelayUsesUpgradeWindowAfterSignaling(t *testing.T) {
	t.Parallel()
	prNode := startTestNode(t, testHostKey(t), "tok-dg", echoBackend)
	tr := newPRTransport(link.RelayResp{
		OK:     true,
		Relays: []link.RelayOffer{peerRelayOffer("r-dg", "tok-dg", prNode)},
	}, 80*time.Millisecond)
	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		PeerRelayWindow: 120 * time.Millisecond,
		UpgradeWindow:   1500 * time.Millisecond,
	}, tr)
	r.dialFn = func(ctx context.Context, _ net.Addr, tlsx *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		// Dial alone (200ms) exceeds PeerRelayWindow (120ms), so this test
		// proves probeDowngradePeerRelay waits on upgradeWindow (1500ms)
		// rather than capping dialing to peerRelayWindow after signaling.
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		prAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: prNode.Port}
		return r.udpTransport.dialQUIC(ctx, prAddr, tlsx, qc, false)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w := r.probeDowngradePeerRelay(ctx)
	if w == nil {
		t.Fatal("probeDowngradePeerRelay returned nil; expected peer-relay winner within upgradeWindow")
	}
	defer w.rw.Close()
	if w.kind != "peer-relay" {
		t.Fatalf("probeDowngradePeerRelay kind = %q, want peer-relay", w.kind)
	}
}

// TestProbeDowngradePeerRelayCanceledByCancelUpgradeProbe verifies that
// probeDowngradePeerRelayGuarded registers with beginUpgradeProbe so
// cancelUpgradeProbe (triggered on redial/roam) cancels it promptly instead of
// letting it run to the full UpgradeWindow.
func TestProbeDowngradePeerRelayCanceledByCancelUpgradeProbe(t *testing.T) {
	t.Parallel()
	prNode := startTestNode(t, testHostKey(t), "tok-dg-cancel", echoBackend)
	tr := newPRTransport(link.RelayResp{
		OK:     true,
		Relays: []link.RelayOffer{peerRelayOffer("r-dg-cancel", "tok-dg-cancel", prNode)},
	}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 5 * time.Second,
	}, tr)
	dialStarted := make(chan struct{}, 1)
	r.dialFn = func(ctx context.Context, _ net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
		select {
		case dialStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan *winner, 1)
	go func() {
		done <- r.probeDowngradePeerRelayGuarded(ctx, 0, 0, false)
	}()

	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("probeDowngradePeerRelayGuarded did not reach dialFn")
	}

	start := time.Now()
	r.cancelUpgradeProbe()

	select {
	case w := <-done:
		if w != nil {
			w.close()
			t.Fatalf("probeDowngradePeerRelayGuarded returned winner %+v after cancelUpgradeProbe, want nil", w)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("probeDowngradePeerRelayGuarded took %s to cancel after cancelUpgradeProbe", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probeDowngradePeerRelayGuarded did not exit promptly after cancelUpgradeProbe")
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
	qp.ownBundle(b)

	if probeSock.isClosed() {
		t.Fatal("probeSock closed prematurely while quicPipe is live")
	}
	if b.ctx.Err() != nil {
		t.Fatalf("bundle ctx canceled prematurely: %v", b.ctx.Err())
	}

	// Closing qp tears down stream, qconn, and owned bundle.
	_ = qp.Close()
	if !probeSock.isClosed() {
		t.Fatal("probeSock was not closed by quicPipe.Close")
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

	// Attaching a bundle to an already-closed quicPipe closes it immediately.
	pc2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sock2 := newTrackingPacketConn(pc2, false)
	b2 := wireUDP(ctx, sock2, nil)
	qp.ownBundle(b2)
	if !sock2.isClosed() {
		t.Fatal("ownBundle on already-closed quicPipe did not close bundle immediately")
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

func TestProbeDowngradePeerRelayDecoupledFromAllowRelayAndPeerRelayWindow(t *testing.T) {
	t.Parallel()

	t.Run("no_using_the_relay_log_on_failure", func(t *testing.T) {
		t.Parallel()
		var buf bufWriter
		tr := newPRTransport(link.RelayResp{OK: false, Code: link.ErrCodeNoRelay, Error: "no peer relay"}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			Debug:           true,
			Log:             &buf,
			PeerRelayWindow: 100 * time.Millisecond,
			UpgradeWindow:   500 * time.Millisecond,
		}, tr)
		w := r.probeDowngradePeerRelay(context.Background())
		if w != nil {
			_ = w.rw.Close()
			t.Fatalf("probeDowngradePeerRelay = %+v, want nil", w)
		}
		if got := buf.String(); strings.Contains(got, "(using the relay)") {
			t.Fatalf("probeDowngradePeerRelay falsely logged (using the relay):\n%s", got)
		}
	})

	t.Run("slow_amp_signaling_exceeding_peerRelayWindow_succeeds", func(t *testing.T) {
		t.Parallel()
		prNode := startTestNode(t, testHostKey(t), "tok-slow-amp", echoBackend)
		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "amp-slow",
				Amp:           true,
				VNI:           711,
				Token:         "bind-slow-amp",
				TargetHostKey: prNode.HostKeyLine,
				PunchToken:    "tok-slow-amp",
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: prNode.Port}},
			}},
		}, 220*time.Millisecond) // > PeerRelayWindow (80ms)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 80 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
		}, tr)
		w := r.probeDowngradePeerRelay(context.Background())
		if w == nil {
			t.Fatal("probeDowngradePeerRelay returned nil; slow AMP signaling within UpgradeWindow must not be clipped by PeerRelayWindow")
		}
		defer w.rw.Close()
		if w.kind != "peer-relay" || !w.amp || w.relayName != "amp-slow" {
			t.Fatalf("winner = %+v, want amp-slow peer-relay", w)
		}
	})
}
