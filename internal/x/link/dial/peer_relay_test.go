package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

// prTransport is a scripted RelayTransport for the peer-relay race tests: it
// answers the signaling with a fixed RelayResp (optionally after a delay),
// counts the calls, and never wins through punch or the relay itself.
type prTransport struct {
	*stubRelayTransport
	resp  link.RelayResp
	delay time.Duration
	calls atomic.Int32
}

func newPRTransport(resp link.RelayResp, delay time.Duration) *prTransport {
	t := &prTransport{resp: resp, delay: delay}
	t.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) { return prPunch{}, nil },
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		RelayFn: func(ctx context.Context, _ link.RelayReq) (link.RelayResp, error) {
			t.calls.Add(1)
			if t.delay > 0 {
				select {
				case <-time.After(t.delay):
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
			}
			return t.resp, nil
		},
	}
	return t
}

type prPunch struct{}

func (prPunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	return link.PunchResp{OK: false, Error: "no direct link"}, nil
}
func (prPunch) Close() error { return nil }

// newPeerRelayRunner builds a runner with a bound UDP socket handed to a
// quic.Transport, so the peer-relay stage has a real direct path.
func newPeerRelayRunner(t *testing.T, cfg Config, tr link.RelayTransport) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{
		cfg:         cfg,
		transport:   tr,
		port:        "22",
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	// Hermetic session-ticket cache: a peer-relay probe may attach one (0-RTT),
	// and without an override it would resolve to the user's real
	// $TUNN_CACHE/ticket.json, letting one test's ticket affect another (and
	// touching the operator's cache).
	if r.cfg.Cache == nil {
		r.cfg.Cache = newMemCacheStore()
	}
	b := wireUDP(context.Background(), pc, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		r.shutdownUDP()
	})
	return r
}

// TestRaceFallsToRelayWithoutPeerRelays: a room that offers no in-room relay
// (the signaling answers !OK) must not spend the peer-relay window — the
// central relay starts at once (the 1-RTT fast-fail).
func TestRaceFallsToRelayWithoutPeerRelays(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay available"}, 0)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Errorf("relay started after %s; a no-offer room should skip the peer-relay window", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
	if tr.calls.Load() != 1 {
		t.Errorf("peer-relay signaling calls = %d, want 1", tr.calls.Load())
	}
}

// TestRaceSkipsPeerRelayWhenDisabled: TUNN_PEER_RELAY skips the stage
// entirely — the signaling never runs.
func TestRaceSkipsPeerRelayWhenDisabled(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}}, 0)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond, DisablePeerRelay: true}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("relay started after %s; the disabled stage should not wait", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
	if tr.calls.Load() != 0 {
		t.Errorf("peer-relay signaling ran with TUNN_PEER_RELAY set (%d calls)", tr.calls.Load())
	}
}

// TestRaceHoldsWindowWhenRelayOffered: when the signaling names a relay whose
// leg never answers (an unreachable candidate), the central relay waits out the
// peer-relay window first.
func TestRaceHoldsWindowWhenRelayOffered(t *testing.T) {
	t.Parallel()
	off := link.RelayOffer{
		Name:          "r1",
		VNI:           101,
		Token:         "tok",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punch-tok",
		Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 400 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d < 350*time.Millisecond {
			t.Errorf("relay started after %s; the peer-relay window (~400ms) should elapse first", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// TestRaceDelaysSignalingAnswerStillFalls: when the signaling is slower than the
// window, the stage gives up and the central relay starts.
func TestRaceDelaysSignalingAnswerStillFalls(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}}, time.Second)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 10 * time.Millisecond, PeerRelayWindow: 200 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// TestRunPeerRelayWins: an in-room relay that answers the caller's leg wins the
// race over the central relay, and the bytes flow through it (echo end to end).
func TestRunPeerRelayWins(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	off := link.RelayOffer{
		Name:          "r1",
		VNI:           102,
		Token:         "bindA",
		TargetHostKey: relay.HostKeyLine,
		PunchToken:    "tokA",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.Port}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: "off", Log: io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	}, strings.NewReader("hi\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "hi\n" {
		t.Fatalf("peer-relay echo = %q, want %q", out.String(), "hi\n")
	}
}

// TestRunPeerRelayTop2Racing: the top relays are dialed in parallel and the
// first reachable one wins even when an earlier offer is dead.
func TestRunPeerRelayTop2Racing(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokB", echoBackend)
	dead := link.RelayOffer{
		Name:          "dead",
		VNI:           103,
		Token:         "tokDead",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punchDead",
		Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	live := link.RelayOffer{
		Name:          "live",
		VNI:           104,
		Token:         "bindB",
		TargetHostKey: relay.HostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.Port}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{dead, live}}, 0)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: "off", Log: io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	}, strings.NewReader("two\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "two\n" {
		t.Fatalf("top-2 peer-relay echo = %q, want %q", out.String(), "two\n")
	}
}

// TestRaceSignalsPeerRelayImmediately: the peer-relay signaling fires at once —
// before the LAN head start and the WAN window — so its round trip overlaps the
// direct stages instead of adding to the path's critical time (PRD #351 P3). A
// peer with no LAN candidate and no srflx (the symmetric-NAT case) skips both
// waits, but the signaling must already be in flight either way.
func TestRaceSignalsPeerRelayImmediately(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay available"}, 0)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 2 * time.Second, WanWindow: 2 * time.Second}, tr)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go func() { _, _ = r.race(ctx, peer{}) }()

	eventually(t, time.Second, "peer-relay signaling to fire", func() bool {
		return tr.calls.Load() > 0
	})
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("peer-relay signaling fired after %s; want it immediate, before the 2s head start/window", d)
	}
}

// TestPeerRelayTargetTimeoutFastFail pins the per-candidate dial policy: a host
// candidate gets the short LAN timeout, and a blind srflx dial is skipped when
// it cannot plausibly land (the caller has no srflx, is not on R's subnet, and R
// advertises no public IP) — so an unreachable cone-NAT relay fails fast rather
// than stalling ~4.4s.
func TestPeerRelayTargetTimeoutFastFail(t *testing.T) {
	t.Parallel()
	far := link.Candidate{Type: "srflx", Host: "198.51.100.7", Port: 9}
	coneR := []link.Candidate{far} // R advertises no host candidate
	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.1", Port: 1}
	pubR := []link.Candidate{far, {Type: "host", Host: "198.51.100.7", Port: 9}}

	if d, ok := peerRelayTargetTimeout(nil, coneR, link.Candidate{Type: "host", Host: "10.0.0.9", Port: 22}); !ok || d != lanDialTimeout {
		t.Fatalf("host target timeout = %v ok=%v; want %v, true", d, ok, lanDialTimeout)
	}
	if _, ok := peerRelayTargetTimeout(nil, coneR, far); ok {
		t.Fatal("a blind srflx dial to a non-public cone-NAT R was attempted; want it skipped")
	}
	if d, ok := peerRelayTargetTimeout(callerSrflx, coneR, far); !ok || d != candidateDialTimeout {
		t.Fatalf("srflx target with a caller srflx = %v ok=%v; want %v, true", d, ok, candidateDialTimeout)
	}
	if d, ok := peerRelayTargetTimeout(nil, pubR, far); !ok || d != candidateDialTimeout {
		t.Fatalf("srflx target to a R with a public IP = %v ok=%v; want %v, true", d, ok, candidateDialTimeout)
	}
	if !relayHasPublicIP(pubR) {
		t.Fatal("relayHasPublicIP(pubR) = false; want true (a host IP equals the srflx IP)")
	}
	if relayHasPublicIP(coneR) {
		t.Fatal("relayHasPublicIP(coneR) = true; want false (no host candidate)")
	}
}

// TestPeerRelayWarmTicketFailsOverWhenR1TargetUnbound verifies that even when
// caller A has a pre-warmed 0-RTT session ticket for target B, an offer R1
// where A ↔ R1 Geneve Bind succeeds but R1 → B is unbound/dead cannot
// false-win runRace via DialEarly: A fails over cleanly to R2 and completes
// the end-to-end session.
func TestPeerRelayWarmTicketFailsOverWhenR1TargetUnbound(t *testing.T) {
	t.Parallel()
	bKey := testHostKey(t)
	bPub := bKey.Public().(ed25519.PublicKey)

	// R2 forwards transparently to target B (echoBackend).
	r2 := startTestNode(t, bKey, "tokB", echoBackend)
	// R1 answers Geneve 3-way Bind (A ↔ R1 succeeds) but drops QUIC packets
	// (modeling R1 → B unbound/dead).
	r1Port := startFakeGeneveRelay(t, nil, false, nil)

	// Pre-warm A's session-ticket cache for target B via a real 1-RTT dial.
	cacheStore := newMemCacheStore()
	warmRunner := newPeerRelayRunner(t, Config{Target: "gpu.tunn", Cache: cacheStore}, nil)
	cache := warmRunner.ticketCacheFor(bPub)
	warmTLS := pinTLSDirectCached(bPub, "tokB", 0, cache)
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	wc, err := warmRunner.dialQUIC(wctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: r2.Port}, warmTLS, quicConfig(), false)
	if err != nil {
		t.Fatalf("warm dial B: %v", err)
	}
	eventually(t, 2*time.Second, "B session ticket to populate cache", cache.hasTicket)
	_ = wc.CloseWithError(0, "")

	off1 := link.RelayOffer{
		Name:          "r1-unbound-b",
		VNI:           801,
		Token:         "bind-r1",
		TargetHostKey: r2.HostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: r1Port}},
	}
	off2 := link.RelayOffer{
		Name:          "r2-live",
		VNI:           802,
		Token:         "bind-r2",
		TargetHostKey: r2.HostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: r2.Port}},
	}
	tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off1, off2}}, 0)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		Cache: cacheStore, StunPrimary: "off",
		Log:       io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	}, strings.NewReader("failover-ok\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "failover-ok\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "failover-ok\n")
	}
}

// TestResolvePeerRelayGrantsFullWindowAfterSignaling verifies that
// resolvePeerRelay computes the hold deadline after signaling returns with
// offers, so holdPeerRelay grants dialPeerRelays the full peerRelayWindow
// rather than peerRelayWindow minus the signaling RTT.
func TestResolvePeerRelayGrantsFullWindowAfterSignaling(t *testing.T) {
	t.Parallel()
	const (
		window      = 200 * time.Millisecond
		signalDelay = 100 * time.Millisecond
	)
	r := &runner{cfg: Config{Target: "x", PeerRelayWindow: window, Log: io.Discard}}
	prCh := make(chan peerRelayResp, 1)
	go func() {
		time.Sleep(signalDelay)
		prCh <- peerRelayResp{
			resp: link.RelayResp{
				OK:     true,
				Relays: []link.RelayOffer{{Name: "r1", VNI: 1, Token: "t"}},
			},
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	offers, deadline, ok := r.resolvePeerRelay(ctx, prCh, nil, nil)
	if !ok || len(offers) != 1 {
		t.Fatalf("resolvePeerRelay = (%d offers, ok=%v), want (1, true)", len(offers), ok)
	}
	holdStart := time.Now()
	r.holdPeerRelay(ctx, deadline)
	held := time.Since(holdStart)
	// Without the fix, held would be ~window - signalDelay (~100ms).
	if held < 170*time.Millisecond {
		t.Fatalf("holdPeerRelay waited %s after signaling, want full peerRelayWindow (~%s)", held, window)
	}
}

func TestExtractPeerRelayOffersPreservesAmpAndFiltersSkipBeforeCap(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Target: "x", Log: io.Discard}}

	offerNames := func(offs []link.RelayOffer) []string {
		out := make([]string, len(offs))
		for i, o := range offs {
			out[i] = o.Name
		}
		return out
	}

	t.Run("non-exit-preserves-amp-alongside-two-in-room", func(t *testing.T) {
		t.Parallel()
		pr := peerRelayResp{
			resp: link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{
					{Name: "room-1"},
					{Name: "room-2"},
					{Name: "room-3"},
					{Name: "amp-1", Amp: true},
					{Name: "amp-2", Amp: true},
					{Name: "amp-3", Amp: true},
				},
			},
		}
		got, ok := r.extractPeerRelayOffers(pr, nil)
		if !ok {
			t.Fatal("extractPeerRelayOffers returned ok=false, want true")
		}
		want := []string{"room-1", "room-2", "amp-1", "amp-2"}
		names := offerNames(got)
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Fatalf("offers = %v, want %v", names, want)
		}
	})

	t.Run("skip-filtered-before-cap", func(t *testing.T) {
		t.Parallel()
		run := &raceRun{
			skipPeerRelay:  "room-1",
			skipPeerRelays: map[string]bool{"amp-1": true},
		}
		pr := peerRelayResp{
			resp: link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{
					{Name: "room-1"},
					{Name: "room-2"},
					{Name: "room-3"},
					{Name: "amp-1", Amp: true},
					{Name: "amp-2", Amp: true},
					{Name: "amp-3", Amp: true},
				},
			},
		}
		got, ok := r.extractPeerRelayOffers(pr, run)
		if !ok {
			t.Fatal("extractPeerRelayOffers returned ok=false, want true")
		}
		want := []string{"room-2", "room-3", "amp-2", "amp-3"}
		names := offerNames(got)
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Fatalf("offers = %v, want %v", names, want)
		}
	})

	t.Run("excludedPeerRelays-sorted-and-sent-in-RelayReq", func(t *testing.T) {
		t.Parallel()
		run := &raceRun{
			skipPeerRelay: "z-relay",
			skipPeerRelays: map[string]bool{
				"a-relay": true,
				"z-relay": true,
				"m-relay": true,
			},
		}
		gotEx := run.excludedPeerRelays()
		wantEx := []string{"a-relay", "m-relay", "z-relay"}
		if strings.Join(gotEx, ",") != strings.Join(wantEx, ",") {
			t.Fatalf("excludedPeerRelays = %v, want %v", gotEx, wantEx)
		}

		var gotReq link.RelayReq
		tr := &stubRelayTransport{
			RelayFn: func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
				gotReq = req
				return link.RelayResp{OK: false}, nil
			},
		}
		rr := &runner{transport: tr, cfg: Config{Log: io.Discard}}
		out := make(chan peerRelayResp, 1)
		rr.signalPeerRelay(context.Background(), out, nil, gotEx)
		<-out
		if strings.Join(gotReq.Exclude, ",") != strings.Join(wantEx, ",") {
			t.Fatalf("RelayReq.Exclude = %v, want %v", gotReq.Exclude, wantEx)
		}
	})
}
