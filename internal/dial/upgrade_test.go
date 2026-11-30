package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// TestAcceptUpgradePolicy pins the speed-selection policy: a direct path wins
// unless it is dramatically slower, a peer relay wins only when it is at least
// as fast as the live relay, and with no relay sample any answer is accepted.
func TestAcceptUpgradePolicy(t *testing.T) {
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
		{"direct-within-asymmetry", "direct-wan", 100 * time.Millisecond, true, rtt, true},
		{"direct-dramatically-slower", "direct", 200 * time.Millisecond, true, rtt, false},
		{"direct-unknown-relay", "direct", time.Second, false, 0, true},
		{"peer-relay-faster", "peer-relay", 10 * time.Millisecond, true, rtt, true},
		{"peer-relay-within-margin", "peer-relay", rtt + 20*time.Millisecond, true, rtt, true},
		{"peer-relay-slower", "peer-relay", rtt + 26*time.Millisecond, true, rtt, false},
		{"peer-relay-far-slower", "peer-relay", 500 * time.Millisecond, true, rtt, false},
		{"peer-relay-unknown-relay", "peer-relay", time.Second, false, 0, true},
	}
	for _, tc := range cases {
		if got := acceptUpgrade(tc.kind, tc.cand, tc.relay, tc.haveRelay); got != tc.want {
			t.Errorf("%s: acceptUpgrade(%q, %s, %s, %v) = %v, want %v",
				tc.name, tc.kind, tc.cand, tc.relay, tc.haveRelay, got, tc.want)
		}
	}
}

// TestProbeUpgradeFindsDirect: the background probe races the node's direct
// candidate and returns it (kind direct) with a measured RTT, without starting
// the central relay.
func TestProbeUpgradeFindsDirect(t *testing.T) {
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 100 * time.Millisecond,
		UpgradeWindow: 2 * time.Second,
	}, tr)
	r.resumeMode = true
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			resume:  true,
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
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

// TestProbeRTTRExcludesHandshakeOverhead proves probeQUIC measures the
// post-handshake preface round trip, not the QUIC + TLS handshake before it: a
// dial that stalls for far longer than the loopback preface ack must not inflate
// winner.rtt. This is what makes w.rtt comparable to the relay's 1-RTT
// SampleRTT, so a faster path is no longer misread as 2–3× its true RTT.
func TestProbeRTTRExcludesHandshakeOverhead(t *testing.T) {
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 100 * time.Millisecond,
		UpgradeWindow: 2 * time.Second,
	}, tr)
	r.resumeMode = true
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			resume:  true,
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
		}, nil
	}

	// Inject a slow handshake: dial for real, then stall before returning, the
	// way a slow QUIC/TLS path would. The preface ack that follows is a fast
	// loopback round trip, so a correctly-windowed rtt stays tiny.
	const stall = 300 * time.Millisecond
	realDial := r.tr.Dial
	r.dialFn = func(ctx context.Context, addr net.Addr, cfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		c, err := realDial(ctx, addr, cfg, qc)
		if err != nil {
			return nil, err
		}
		select {
		case <-time.After(stall):
		case <-ctx.Done():
		}
		return c, nil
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
	if w.rtt >= stall {
		t.Fatalf("winner.rtt = %s includes the %s handshake stall; it must measure only the preface round trip", w.rtt, stall)
	}
}

// TestProbeUpgradeFindsPeerRelay: with no direct candidate the probe races the
// in-room peer relay the signaling offers and returns it (kind peer-relay).
func TestProbeUpgradeFindsPeerRelay(t *testing.T) {
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	off := proto.RelayOffer{
		Name:       "r1",
		HostKey:    relay.hostKeyLine,
		Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.port}},
		Token:      "tokA",
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}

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
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeWindow: 300 * time.Millisecond,
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{cands: []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}}}, nil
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

// TestUpgradeLoopStopsOnContext proves the upgrade goroutine shuts down cleanly
// when the session ends, before it has found anything to swap to.
func TestUpgradeLoopStopsOnContext(t *testing.T) {
	cl, err := resume.NewClient(func() (net.Conn, error) {
		return nil, errors.New("no transport")
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{cfg: Config{UpgradeDelay: time.Millisecond, Log: io.Discard, UpgradeCooldown: time.Millisecond}, count: newCounter()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.upgradeLoop(ctx, cl); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not stop on context cancellation")
	}
}

// TestStartUpgradeDisabledByEnv proves TUNN_UPGRADE suppresses the loop.
func TestStartUpgradeDisabledByEnv(t *testing.T) {
	t.Setenv("TUNN_UPGRADE", "0")
	cl, err := resume.NewClient(func() (net.Conn, error) { return nil, errors.New("no transport") }, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{cfg: Config{UpgradeDelay: time.Millisecond, Log: io.Discard}, count: newCounter()}
	// A canceled context makes the loop exit at once if it were (wrongly) started.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.startUpgrade(ctx, cl)
}

// TestTierForKind pins the path-kind → tier mapping the loop uses to decide what
// to probe: a direct/WAN path is the top tier, a peer relay the middle one, and
// everything else (the central relay) the fallback.
func TestTierForKind(t *testing.T) {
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
			go func() { _ = mgr.Serve(c) }()
		}
	}()

	cl, err := resume.NewClient(
		func() (net.Conn, error) { return net.Dial("tcp", ln.Addr().String()) },
		resume.ClientDefaults(),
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
		t.Fatal("the resume client never became ready on the loopback relay")
	}
	return cl, mgr
}

// TestUpgradeLoopIdlesOnDirect: a session already riding a direct path must not
// send upgrade probes at all — the loop sleeps idle until a drop falls back to a
// slower tier.
func TestUpgradeLoopIdlesOnDirect(t *testing.T) {
	cl, _ := loopbackResumeClient(t)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	var probes atomic.Int32
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: time.Second,
		UpgradeCooldown: 20 * time.Millisecond,
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		return peer{}, nil
	}
	r.setPathTier(pathDirect)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	// Several cooldown cycles: a direct-riding session must stay silent.
	time.Sleep(200 * time.Millisecond)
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

	routes := make(chan Route, 8)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		UpgradeCooldown: 20 * time.Millisecond,
		OnRoute:         func(rt Route) { routes <- rt },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
		}, nil
	}

	// The session starts on direct: the loop must idle, not probe.
	r.setPathTier(pathDirect)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	select {
	case rt := <-routes:
		t.Fatalf("upgrade fired while the session rode direct: %+v", rt)
	case <-time.After(150 * time.Millisecond):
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
// upgrade to direct when a direct path appears, racing only direct (never
// sideways to another peer relay), and then idle — no further probes.
func TestUpgradeLoopPeerRelayToDirect(t *testing.T) {
	key := testHostKey(t)
	cl, mgr := loopbackResumeClient(t)
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })

	// A live peer-relay offer the loop must NOT touch on a peer-relay-riding
	// session: the signaling call count pins that the stage is skipped.
	relay := startTestNode(t, testHostKey(t), "tok", echoBackend)
	off := proto.RelayOffer{
		Name:       "r1",
		HostKey:    relay.hostKeyLine,
		Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.port}},
		Token:      "tok",
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}

	routes := make(chan Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
		UpgradeDelay: 10 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		UpgradeCooldown: 20 * time.Millisecond,
		OnRoute:         func(rt Route) { routes <- rt },
	}, tr)

	var probes atomic.Int32
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		probes.Add(1)
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
		}, nil
	}
	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	deadline := time.After(6 * time.Second)
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "direct" || rt.RTT <= 0 {
				continue
			}
			if n := tr.calls.Load(); n != 0 {
				t.Fatalf("peer-relay stage ran on a peer-relay-riding session (%d signaling calls)", n)
			}
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier = %v, want direct", got)
			}
			// Now on direct: the loop must idle, sending no further probes.
			before := probes.Load()
			time.Sleep(200 * time.Millisecond)
			if n := probes.Load(); n != before {
				t.Fatalf("loop kept probing after reaching direct: %d → %d", before, n)
			}
			return
		case <-deadline:
			t.Fatal("upgradeLoop never upgraded peer-relay → direct")
		}
	}
}
