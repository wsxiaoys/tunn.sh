package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/testing/natlab"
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

// newSynctestPeerRelayRunner builds a runner wired to an in-memory natlab
// PacketConn so timing-sensitive race tests can run deterministically inside a
// testing/synctest bubble with zero real sockets and zero leaked goroutines.
func newSynctestPeerRelayRunner(t *testing.T, cfg Config, tr link.RelayTransport) (*runner, func()) {
	t.Helper()
	w := natlab.New(1)
	ep := w.Add("caller", natlab.Cone)
	r := &runner{
		cfg:         cfg,
		transport:   tr,
		port:        "22",
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	if r.cfg.Cache == nil {
		r.cfg.Cache = newMemCacheStore()
	}
	b := wireUDP(context.Background(), ep, nil)
	r.installLocked(b)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	}()
	cleanup := func() {
		r.shutdownUDP()
		_ = ep.Close()
		<-readDone
	}
	return r, cleanup
}

// TestRaceFallsToRelayWithoutPeerRelays: a room that offers no in-room relay
// (the signaling answers !OK) must not spend the peer-relay window — the
// central relay starts at once (the 1-RTT fast-fail).
func TestRaceFallsToRelayWithoutPeerRelays(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := newPRTransport(link.RelayResp{Error: "no peer relay available"}, 0)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond}, tr)
		defer shutdown()
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		ctx, cancel := context.WithCancel(t.Context())
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, peer{})
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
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
	})
}

// TestRaceSkipsPeerRelayWhenDisabled: TUNN_PEER_RELAY skips the stage
// entirely — the signaling never runs.
func TestRaceSkipsPeerRelayWhenDisabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}}, 0)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond, DisablePeerRelay: true}, tr)
		defer shutdown()
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		ctx, cancel := context.WithCancel(t.Context())
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, peer{})
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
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
	})
}

// TestRaceHoldsWindowWhenRelayOffered: when the signaling names a relay whose
// leg never answers (an unreachable candidate), the central relay waits out the
// peer-relay window first.
func TestRaceHoldsWindowWhenRelayOffered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		off := link.RelayOffer{
			Name:          "r1",
			VNI:           101,
			Token:         "tok",
			TargetHostKey: authKeyLine(t, testHostKey(t)),
			PunchToken:    "punch-tok",
			Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
		}
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 400 * time.Millisecond}, tr)
		defer shutdown()
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		ctx, cancel := context.WithCancel(t.Context())
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, peer{})
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
		select {
		case <-relayCh:
			if d := time.Since(start); d < 350*time.Millisecond {
				t.Errorf("relay started after %s; the peer-relay window (~400ms) should elapse first", d)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the relay was never started")
		}
	})
}

// TestRaceDelaysSignalingAnswerStillFalls: when the signaling is slower than the
// window, the stage gives up and the central relay starts.
func TestRaceDelaysSignalingAnswerStillFalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}}, time.Second)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", HeadStart: 10 * time.Millisecond, PeerRelayWindow: 200 * time.Millisecond}, tr)
		defer shutdown()
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		ctx, cancel := context.WithCancel(t.Context())
		raceDone := make(chan struct{})
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, peer{})
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
		select {
		case <-relayCh:
		case <-time.After(2 * time.Second):
			t.Fatal("the relay was never started")
		}
	})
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
	synctest.Test(t, func(t *testing.T) {
		tr := newPRTransport(link.RelayResp{Error: "no peer relay available"}, 0)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", HeadStart: 2 * time.Second, WanWindow: 2 * time.Second}, tr)
		defer shutdown()
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}

		ctx, cancel := context.WithCancel(t.Context())
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, peer{})
		}()
		defer func() {
			cancel()
			<-raceDone
		}()

		synctest.Wait()
		if tr.calls.Load() == 0 {
			t.Fatal("peer-relay signaling did not fire immediately")
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("peer-relay signaling fired after %s; want it immediate, before the 2s head start/window", d)
		}
	})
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

// TestPeerRelayStageGrantsFullWindowAfterFirstOffer verifies that in
// sequential holdWindow mode, peerRelayStage computes the hold deadline after
// the first eligible streamed offer arrives, granting a full peerRelayWindow
// rather than peerRelayWindow minus the signaling RTT.
func TestPeerRelayStageGrantsFullWindowAfterFirstOffer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			window      = 200 * time.Millisecond
			signalDelay = 100 * time.Millisecond
		)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{Target: "x", PeerRelayWindow: window, Log: io.Discard}, nil)
		defer shutdown()
		key := testHostKey(t)
		stream := &peerRelayStream{
			offers: make(chan link.RelayOffer, 2),
			done:   make(chan peerRelayResp, 1),
		}
		go func() {
			time.Sleep(signalDelay)
			stream.offers <- link.RelayOffer{
				Name:          "r1",
				VNI:           1,
				Token:         "t",
				PunchToken:    "pt",
				TargetHostKey: authKeyLine(t, key),
				Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
			}
			stream.done <- peerRelayResp{resp: link.RelayResp{OK: true}}
			close(stream.offers)
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		run := r.newRace()
		cnt := newCounter()
		ch := make(chan *winner, 1)
		start := time.Now()
		r.peerRelayStage(ctx, stream, nil, window, true, ch, cnt, run)
		elapsed := time.Since(start)
		run.abortLosers(nil)
		cancel()
		cnt.relayStarted()
		<-cnt.done
		// Total elapsed must cover signalDelay (100ms) + full window (200ms).
		if elapsed < signalDelay+window {
			t.Fatalf("peerRelayStage returned after %s, want >= %s (signalDelay + full peerRelayWindow)", elapsed, signalDelay+window)
		}
	})
}

func TestPeerRelayOfferGateAndNormalization(t *testing.T) {
	t.Parallel()

	offerNames := func(offs []link.RelayOffer) []string {
		out := make([]string, len(offs))
		for i, o := range offs {
			out[i] = o.Name
		}
		return out
	}

	t.Run("preserves-amp-alongside-two-in-room", func(t *testing.T) {
		t.Parallel()
		got := selectPeerRelayOffers([]link.RelayOffer{
			{Name: "room-1"},
			{Name: "room-2"},
			{Name: "room-3"},
			{Name: "amp-1", Amp: true},
			{Name: "amp-2", Amp: true},
			{Name: "amp-3", Amp: true},
		}, nil)
		want := []string{"room-1", "room-2", "amp-1", "amp-2"}
		names := offerNames(got)
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Fatalf("offers = %v, want %v", names, want)
		}
	})

	t.Run("skip-normalized-and-filtered-before-cap", func(t *testing.T) {
		t.Parallel()
		run := &raceRun{
			skipPeerRelays: map[string]bool{
				"  ROOM-1 ": true,
				"AMP-1":     true,
			},
		}
		var gate peerRelayOfferGate
		var kept []string
		for _, off := range []link.RelayOffer{
			{Name: "room-1"},
			{Name: "room-2"},
			{Name: "room-3"},
			{Name: "amp-1", Amp: true},
			{Name: "amp-2", Amp: true},
			{Name: "amp-3", Amp: true},
		} {
			if gate.canAccept(off, run, nil) {
				gate.accept(off)
				kept = append(kept, off.Name)
			}
		}
		want := []string{"room-2", "room-3", "amp-2", "amp-3"}
		if strings.Join(kept, ",") != strings.Join(want, ",") {
			t.Fatalf("kept = %v, want %v", kept, want)
		}
	})

	t.Run("excludedPeerRelays-normalized-sorted-and-sent-in-RelayReq", func(t *testing.T) {
		t.Parallel()
		run := &raceRun{
			skipPeerRelays: map[string]bool{
				" A-Relay ": true,
				"Z-RELAY":   true,
				"z-relay":   true,
				"m-relay":   true,
			},
		}
		gotEx := run.excludedPeerRelays()
		wantEx := []string{"a-relay", "m-relay", "z-relay"}
		if strings.Join(gotEx, ",") != strings.Join(wantEx, ",") {
			t.Fatalf("excludedPeerRelays = %v, want %v", gotEx, wantEx)
		}

		var gotReq link.RelayReq
		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, req link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
				gotReq = req
				return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay}, nil
			},
		}
		rr := &runner{transport: tr, cfg: Config{Log: io.Discard}}
		stream := rr.startPeerRelayStream(context.Background(), nil, gotEx)
		for range stream.offers {
		}
		<-stream.done
		if strings.Join(gotReq.Exclude, ",") != strings.Join(wantEx, ",") {
			t.Fatalf("RelayReq.Exclude = %v, want %v", gotReq.Exclude, wantEx)
		}
	})
}

// TestPeerRelayTrickleImmediateDialAndPerGroupCap verifies that peerRelayStage:
//  1. Dials each streamed offer immediately upon arrival without waiting for
//     later slow offers / stream completion.
//  2. Enforces independent per-group caps (maxPeerRelays in-room AND
//     maxPeerRelays AMP) incrementally across streamed frames.
//  3. Reports AMP relay candidate IPs via OnPeerEndpoint as offers arrive.
//  4. Keeps cnt.done open while the trickle stream is still in flight even if
//     an earlier in-room offer fails fast.
func TestPeerRelayTrickleImmediateDialAndPerGroupCap(t *testing.T) {
	t.Parallel()

	t.Run("dials_first_offer_before_slow_stream_finishes", func(t *testing.T) {
		t.Parallel()
		fastRelay := startTestNode(t, testHostKey(t), "tokFast", echoBackend)
		fastOff := link.RelayOffer{
			Name:          "room-fast",
			VNI:           301,
			Token:         "bindFast",
			TargetHostKey: fastRelay.HostKeyLine,
			PunchToken:    "tokFast",
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: fastRelay.Port}},
		}
		ampIP := netip.MustParseAddr("198.51.100.42")
		var (
			epMu   sync.Mutex
			seenEP = make(map[netip.Addr]bool)
		)
		tr := &stubRelayTransport{
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				if !onOffer(fastOff) {
					return link.RelayResp{OK: true}, nil
				}
				// Simulate a slow AMP upstream taking 2s; fastOff must already be
				// dialed and win long before this returns.
				select {
				case <-time.After(2 * time.Second):
					onOffer(link.RelayOffer{
						Name:       "amp-slow",
						Amp:        true,
						Candidates: []link.Candidate{{Type: "host", Host: ampIP.String(), Port: 41641}},
					})
					return link.RelayResp{OK: true}, nil
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 3 * time.Second,
			OnPeerEndpoint: func(ip netip.Addr) {
				epMu.Lock()
				seenEP[ip] = true
				epMu.Unlock()
			},
		}, tr)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		w, _, err := r.runRace(ctx, peer{}, raceOpts{
			allowRelay:     false,
			allowPeerRelay: true,
			eagerPeerRelay: true,
			peerRelayOnly:  true,
		})
		elapsed := time.Since(start)
		if err != nil || w == nil {
			t.Fatalf("runRace = (%+v, %v), want room-fast winner", w, err)
		}
		defer w.rw.Close()
		if w.kind != "peer-relay" || w.relayName != "room-fast" {
			t.Fatalf("winner = %+v, want room-fast", w)
		}
		if elapsed >= time.Second {
			t.Fatalf("fast streamed offer took %s; should dial immediately without waiting 2s for stream completion", elapsed)
		}
	})

	t.Run("fast_inroom_failure_does_not_close_cnt_before_late_amp_and_enforces_caps", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		hk := authKeyLine(t, key)
		ampNode := startTestNode(t, key, "tokAmp2", echoBackend)
		ampIP := netip.MustParseAddr("203.0.113.77")

		var (
			epMu     sync.Mutex
			seenEP   = make(map[netip.Addr]bool)
			dialMu   sync.Mutex
			dialVNIs []uint32
		)
		tr := &stubRelayTransport{
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				// Frame 1: 3 in-room offers arrive immediately (cap = 2, so room-3 is dropped).
				for i, vni := range []uint32{501, 502, 503} {
					if !onOffer(link.RelayOffer{
						Name:          "room-" + string(rune('1'+i)),
						VNI:           vni,
						Token:         "bind",
						TargetHostKey: hk,
						PunchToken:    "tok",
						Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}},
					}) {
						return link.RelayResp{OK: true}, nil
					}
				}
				// Wait so room-1 and room-2 fail fast BEFORE AMP offers arrive.
				select {
				case <-time.After(180 * time.Millisecond):
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				// Frame 2: 3 AMP offers arrive late (cap = 2, amp-1 fails, amp-2 succeeds, amp-3 dropped).
				onOffer(link.RelayOffer{
					Name:          "amp-1",
					Amp:           true,
					VNI:           601,
					Token:         "bind",
					TargetHostKey: hk,
					PunchToken:    "tok",
					Candidates:    []link.Candidate{{Type: "host", Host: ampIP.String(), Port: 41641}},
				})
				onOffer(link.RelayOffer{
					Name:          "amp-2",
					Amp:           true,
					VNI:           602,
					Token:         "bind",
					TargetHostKey: ampNode.HostKeyLine,
					PunchToken:    "tokAmp2",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: ampNode.Port}},
				})
				onOffer(link.RelayOffer{
					Name:          "amp-3",
					Amp:           true,
					VNI:           603,
					Token:         "bind",
					TargetHostKey: ampNode.HostKeyLine,
					PunchToken:    "tokAmp2",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: ampNode.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 60 * time.Millisecond, // shorter than 180ms AMP delay!
			OnPeerEndpoint: func(ip netip.Addr) {
				epMu.Lock()
				seenEP[ip] = true
				epMu.Unlock()
			},
		}, tr)
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga, ok := addr.(geneve.Addr)
			if !ok {
				return nil, errors.New("unexpected non-geneve addr")
			}
			dialMu.Lock()
			dialVNIs = append(dialVNIs, ga.VNI)
			dialMu.Unlock()
			if ga.VNI != 602 {
				return nil, errors.New("fast fail")
			}
			return r.udpTransport.dialQUIC(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ampNode.Port}, tlsx, qc, false)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, _, err := r.runRace(ctx, peer{}, raceOpts{
			allowRelay:     false,
			allowPeerRelay: true,
			eagerPeerRelay: true,
			peerRelayOnly:  true,
			// peerRelaySignalTimeout: 0 -> follows ctx, not 60ms PeerRelayWindow!
		})
		if err != nil || w == nil {
			t.Fatalf("runRace failed prematurely before late AMP offer arrived: w=%+v err=%v", w, err)
		}
		defer w.rw.Close()
		if w.kind != "peer-relay" || !w.amp || w.relayName != "amp-2" {
			t.Fatalf("winner = %+v, want amp-2", w)
		}
		epMu.Lock()
		hasAmpIP := seenEP[ampIP]
		epMu.Unlock()
		if !hasAmpIP {
			t.Fatalf("OnPeerEndpoint did not receive streamed AMP offer IP %v", ampIP)
		}
		dialMu.Lock()
		defer dialMu.Unlock()
		for _, vni := range dialVNIs {
			if vni == 503 || vni == 603 {
				t.Fatalf("capped offer VNI %d was dialed (dialVNIs=%v)", vni, dialVNIs)
			}
		}
	})
}

func TestPeerRelayUnbindGuardRefcounting(t *testing.T) {
	t.Parallel()
	const vni = uint32(0x112233)
	const tok = "tok-guard"

	t.Run("sibling_timeout_does_not_unbind_inflight_sibling", func(t *testing.T) {
		t.Parallel()
		var unbinds atomic.Int32
		g := newPeerRelayUnbindGuard(nil, vni, tok)
		g.sendFn = func(_ peerRelayUnbindTarget, gotVNI uint32, gotTok string) {
			if gotVNI != vni || gotTok != tok {
				t.Errorf("unbind = (%x, %q), want (%x, %q)", gotVNI, gotTok, vni, tok)
			}
			unbinds.Add(1)
		}
		g.addAttempt()  // cand1
		g.addAttempt()  // cand2
		g.doneAttempt() // launchPeerRelay sentinel released

		ap1 := netip.MustParseAddrPort("127.0.0.1:41001")
		ap2 := netip.MustParseAddrPort("127.0.0.1:41002")
		g.recordBound(nil, net.UDPAddrFromAddrPort(ap1), ap1)
		g.recordBound(nil, net.UDPAddrFromAddrPort(ap2), ap2)

		// cand1 times out while cand2 is still in flight -> must NOT unbind.
		g.doneAttempt()
		if got := unbinds.Load(); got != 0 {
			t.Fatalf("unbinds after cand1 timeout = %d, want 0", got)
		}

		// cand2 succeeds and acquires ownership, then exits probePeerRelay.
		releaseCand2 := g.acquireOwner()
		g.doneAttempt()
		if got := unbinds.Load(); got != 0 {
			t.Fatalf("unbinds while cand2 winner alive = %d, want 0", got)
		}

		// Winner closes -> unbind fires once for each bound target (and double-close is idempotent).
		releaseCand2()
		releaseCand2()
		if got := unbinds.Load(); got != 2 {
			t.Fatalf("unbinds after winner close = %d, want 2 (1 per bound target)", got)
		}
	})

	t.Run("lossy_fallback_superseded_by_clean_sibling", func(t *testing.T) {
		t.Parallel()
		var unbinds atomic.Int32
		g := newPeerRelayUnbindGuard(nil, vni, tok)
		g.sendFn = func(_ peerRelayUnbindTarget, _ uint32, _ string) { unbinds.Add(1) }
		g.addAttempt()  // cand1 (lossy)
		g.addAttempt()  // cand2 (clean)
		g.doneAttempt() // sentinel

		ap := netip.MustParseAddrPort("127.0.0.1:41003")
		g.recordBound(nil, net.UDPAddrFromAddrPort(ap), ap)

		// cand1 completes as lossyFallback -> owners=1.
		releaseLossy := g.acquireOwner()
		g.doneAttempt()
		if got := unbinds.Load(); got != 0 {
			t.Fatalf("unbinds after lossy fallback = %d, want 0", got)
		}

		// cand2 completes cleanly -> owners=2; claimWinner closes lossyFallback -> owners=1.
		releaseClean := g.acquireOwner()
		releaseLossy()
		g.doneAttempt()
		if got := unbinds.Load(); got != 0 {
			t.Fatalf("unbinds after superseding lossy fallback = %d, want 0", got)
		}

		// Clean winner closes -> owners=0, inFlight=0 -> unbind fires once.
		releaseClean()
		if got := unbinds.Load(); got != 1 {
			t.Fatalf("unbinds after clean winner close = %d, want 1", got)
		}
	})
}

type mockGeneveRelayCand struct {
	pc      *net.UDPConn
	port    int
	unbinds chan string
	bound   chan struct{}
}

// startMockGeneveRelayCand starts a loopback UDP socket speaking the Geneve
// control handshake (BindReq -> BindChallenge -> BindAnswer -> BindAck) and
// recording any GeneveUnbind packets. If targetPort > 0, it strips/adds the
// 8-byte Geneve header to forward GeneveProtoQUIC traffic to 127.0.0.1:targetPort.
func startMockGeneveRelayCand(t *testing.T, vni uint32, targetPort int) *mockGeneveRelayCand {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	var targetConn *net.UDPConn
	if targetPort > 0 {
		targetConn, err = net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: targetPort})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = targetConn.Close() })
	}

	m := &mockGeneveRelayCand{
		pc:      pc,
		port:    pc.LocalAddr().(*net.UDPAddr).Port,
		unbinds: make(chan string, 16),
		bound:   make(chan struct{}),
	}

	var (
		callerMu   sync.RWMutex
		callerAddr *net.UDPAddr
		boundOnce  sync.Once
		fixedNonce [link.GeneveNonceLen]byte
	)
	copy(fixedNonce[:], []byte("0123456789abcdef"))

	if targetConn != nil {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := targetConn.Read(buf)
				if err != nil {
					return
				}
				callerMu.RLock()
				dst := callerAddr
				callerMu.RUnlock()
				if dst == nil {
					continue
				}
				pkt := make([]byte, link.GeneveHeaderLen+n)
				link.WriteGeneveHeader(pkt[:link.GeneveHeaderLen], link.GeneveProtoQUIC, vni)
				copy(pkt[link.GeneveHeaderLen:], buf[:n])
				_, _ = pc.WriteToUDP(pkt, dst)
			}
		}()
	}

	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			proto, pktVNI, ok := link.ParseGeneveHeader(buf[:n])
			if !ok || pktVNI != vni {
				continue
			}
			payload := buf[link.GeneveHeaderLen:n]
			switch proto {
			case link.GeneveProtoControl:
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case link.GeneveBindReq:
					if chal := link.EncodeGeneveBindChallenge(vni, fixedNonce); chal != nil {
						_, _ = pc.WriteToUDP(chal, from)
					}
				case link.GeneveBindAnswer:
					if _, _, ok := link.DecodeGeneveBindAnswer(payload); ok {
						callerMu.Lock()
						callerAddr = from
						callerMu.Unlock()
						if ack := link.EncodeGeneveBindAck(vni); ack != nil {
							_, _ = pc.WriteToUDP(ack, from)
						}
						boundOnce.Do(func() { close(m.bound) })
					}
				case link.GeneveUnbind:
					if tok, ok := link.DecodeGeneveUnbind(payload); ok {
						select {
						case m.unbinds <- tok:
						default:
						}
					}
				}
			case link.GeneveProtoQUIC:
				if targetConn != nil {
					callerMu.Lock()
					callerAddr = from
					callerMu.Unlock()
					_, _ = targetConn.Write(payload)
				}
			}
		}
	}()

	return m
}

func TestPeerRelayMultiCandidateSharedVNIDoesNotSelfUnbind(t *testing.T) {
	t.Parallel()

	t.Run("winning_candidate_cancels_sibling_without_unbinding_until_close", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x223344)
		const bindTok = "tok-shared-win"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-shared", echoBackend)

		// Both candidates belong to the SAME RelayOffer (same VNI & Token).
		// candWin binds and forwards QUIC to node; candLose binds and stalls QUIC,
		// so candLose is canceled when candWin wins the race.
		candWin := startMockGeneveRelayCand(t, vni, node.Port)
		candLose := startMockGeneveRelayCand(t, vni, 0)

		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "relay-multi",
				VNI:           vni,
				Token:         bindTok,
				TargetHostKey: node.HostKeyLine,
				PunchToken:    "punch-shared",
				Candidates: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: candWin.port},
					{Type: "host", Host: "127.0.0.1", Port: candLose.port},
				},
			}},
		}, 0)
		r := newPeerRelayRunner(t, Config{Target: "x"}, tr)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, _, err := r.runRace(ctx, peer{}, raceOpts{
			allowRelay:     false,
			allowPeerRelay: true,
			eagerPeerRelay: true,
			peerRelayOnly:  true,
		})
		if err != nil || w == nil {
			t.Fatalf("runRace: w=%+v err=%v", w, err)
		}

		// Wait briefly for canceled sibling goroutine to fully unwind, and confirm
		// neither candidate received GeneveUnbind while the winning connection is alive.
		select {
		case tok := <-candWin.unbinds:
			_ = w.rw.Close()
			t.Fatalf("candWin received premature GeneveUnbind(%q) while winner alive", tok)
		case tok := <-candLose.unbinds:
			_ = w.rw.Close()
			t.Fatalf("candLose received premature GeneveUnbind(%q) while sibling winner alive", tok)
		case <-time.After(150 * time.Millisecond):
		}

		// Confirm traffic still works on the winning connection.
		if _, err := w.rw.Write([]byte("ping")); err != nil {
			_ = w.rw.Close()
			t.Fatalf("write on winner: %v", err)
		}
		reply := make([]byte, 4)
		if _, err := io.ReadFull(w.rw, reply); err != nil || string(reply) != "ping" {
			_ = w.rw.Close()
			t.Fatalf("read on winner = (%q, %v), want (ping, nil)", string(reply), err)
		}

		// Closing the winning connection must now emit GeneveUnbind.
		_ = w.rw.Close()
		select {
		case tok := <-candWin.unbinds:
			if tok != bindTok {
				t.Fatalf("candWin GeneveUnbind token = %q, want %q", tok, bindTok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GeneveUnbind on candWin after winner close")
		}
	})

	t.Run("losing_offer_unbinds_once_all_candidates_exit", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x334455)
		const bindTok = "tok-shared-lose"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-lose", echoBackend)

		// Both candidates of the losing offer bind, then stall QUIC.
		cand1 := startMockGeneveRelayCand(t, vni, 0)
		cand2 := startMockGeneveRelayCand(t, vni, 0)

		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "relay-lose",
				VNI:           vni,
				Token:         bindTok,
				TargetHostKey: node.HostKeyLine,
				PunchToken:    "punch-lose",
				Candidates: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: cand1.port},
					{Type: "host", Host: "127.0.0.1", Port: cand2.port},
				},
			}},
		}, 0)
		r := newPeerRelayRunner(t, Config{Target: "x"}, tr)

		ctx, cancel := context.WithCancel(context.Background())
		raceDone := make(chan struct{})
		go func() {
			defer close(raceDone)
			_, _, _ = r.runRace(ctx, peer{}, raceOpts{
				allowRelay:     false,
				allowPeerRelay: true,
				eagerPeerRelay: true,
				peerRelayOnly:  true,
			})
		}()

		// Wait for both candidates to finish Geneve bind, then cancel the race.
		for _, ch := range []chan struct{}{cand1.bound, cand2.bound} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("timed out waiting for losing offer candidate to bind")
			}
		}
		cancel()
		<-raceDone

		for i, ch := range []chan string{cand1.unbinds, cand2.unbinds} {
			select {
			case tok := <-ch:
				if tok != bindTok {
					t.Fatalf("cand%d GeneveUnbind token = %q, want %q", i+1, tok, bindTok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for GeneveUnbind on losing cand%d after all candidates exited", i+1)
			}
		}
	})
}

func TestPeerRelayInRaceRTTGatingAndRejectionCooldown(t *testing.T) {
	t.Parallel()

	t.Run("slow_peer_relay_rejected_in_race_lets_faster_offer_win_and_enters_cooldown", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		hostKeyLine := authKeyLine(t, key)
		slowSim := startSimV3(t, key, "tok-slow", true, 120*time.Millisecond, 5*time.Second, echoBackend, nil)
		fastSim := startSimV3(t, key, "tok-fast", true, 2*time.Millisecond, 5*time.Second, echoBackend, nil)

		tr := &stubRelayTransport{
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(link.RelayOffer{
					Name:          "r-slow",
					VNI:           601,
					Token:         "bind-slow",
					TargetHostKey: hostKeyLine,
					PunchToken:    "tok-slow",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: slowSim.Port}},
				})
				// Delay fast offer slightly so slow finishes or races concurrently;
				// in-race RTT gating must reject r-slow (~240ms) vs 50ms relay and
				// let r-fast (~4ms) win.
				select {
				case <-time.After(350 * time.Millisecond):
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				onOffer(link.RelayOffer{
					Name:          "r-fast",
					VNI:           602,
					Token:         "bind-fast",
					TargetHostKey: hostKeyLine,
					PunchToken:    "tok-fast",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: fastSim.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 3 * time.Second,
			learnPeer:     func(context.Context) (peer, error) { return peer{hostPub: key.Public().(ed25519.PublicKey)}, nil },
		}, tr)
		r.now = clock.Now
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga := addr.(geneve.Addr)
			port := slowSim.Port
			if ga.VNI == 602 {
				port = fastSim.Port
			}
			return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, tlsCfg, qc)
		}

		const curRelayRTT = 50 * time.Millisecond
		accept := func(w *winner) bool {
			return r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    tierForKind(w.kind),
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.isHandshakeLossy(),
			}, curRelayRTT, true, r.minDwell(), r.clockNow())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, err := r.probeUpgradeOpts(ctx, true, accept)
		if err != nil || w == nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want r-fast winner", w, err)
		}
		defer w.close()
		if w.relayName != "r-fast" {
			t.Fatalf("winner relayName = %q (rtt=%s), want r-fast", w.relayName, w.rtt)
		}
		if w.rtt <= 0 {
			t.Fatalf("winner rtt = %s, want > 0", w.rtt)
		}
		if !r.pathCtrl.isPeerRelayRejected("r-slow", clock.Now()) {
			t.Fatal("r-slow should be recorded in rejected peer-relay cooldown")
		}
		skip := r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), clock.Now())
		if !skip["r-slow"] {
			t.Fatalf("skippedPeerRelays = %v, want r-slow included", skip)
		}
	})

	t.Run("ErrSwapRejected_records_cooldown_excluded_on_next_probe_and_clears_on_roam", func(t *testing.T) {
		t.Parallel()
		// Live central relay is fast (loopback ~1ms); peer-relay r-slow2 has
		// fast QUIC handshake (passes in-race) but slow inner hop (~120ms) so
		// SwapTransportIf returns resume.ErrSwapRejected.
		cl, mgr := loopbackResumeClient(t)
		prNode := startTestNode(t, testHostKey(t), "tok-swap-rej", func(c net.Conn) {
			_ = mgr.Serve(&slowConn{Conn: c, d: 120 * time.Millisecond})
		})

		var (
			mu          sync.Mutex
			seenExclude [][]string
			callCount   atomic.Int32
		)
		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				mu.Lock()
				seenExclude = append(seenExclude, append([]string(nil), req.Exclude...))
				mu.Unlock()
				if callCount.Add(1) == 1 {
					onOffer(peerRelayOffer("r-swap-rej", "tok-swap-rej", prNode))
				}
				return link.RelayResp{OK: true}, nil
			},
		}

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			UpgradeDelay:    10 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			UpgradeCooldown: 30 * time.Second,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
			learnPeer:       func(context.Context) (peer, error) { return peer{}, nil },
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")
		r.pathCtrl.initFP("wifi-1")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			r.upgradeLoop(ctx, cl)
		}()

		// 1st probe: r-swap-rej rejected by SwapTransportIf -> marked rejected.
		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		clock.WaitForDuration(t, 20*time.Millisecond)
		if !r.pathCtrl.isPeerRelayRejected("r-swap-rej", clock.Now()) {
			t.Fatal("r-swap-rej was not recorded in rejection cooldown after ErrSwapRejected")
		}

		// 2nd probe: must send Exclude: ["r-swap-rej"] in RelayReq.
		clock.Advance(20 * time.Millisecond)
		eventually(t, 3*time.Second, "second RelayStream call", func() bool {
			return callCount.Load() >= 2
		})
		cancel()
		<-loopDone

		mu.Lock()
		secondExcl := seenExclude[1]
		mu.Unlock()
		if strings.Join(secondExcl, ",") != "r-swap-rej" {
			t.Fatalf("2nd RelayReq.Exclude = %v, want [r-swap-rej]", secondExcl)
		}

		// Roam clears rejection cooldown immediately.
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     clock.Now(),
		}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})
		if r.pathCtrl.isPeerRelayRejected("r-swap-rej", clock.Now()) {
			t.Fatal("rejection cooldown should clear on roam epoch change")
		}
	})
}

// TestDialPeerRelayWinnerReportsQUICRTTNotSlowHandshake proves that a
// peer-relay winner populates winner.rtt from QUIC 1-RTT stats (excluding
// pre-handshake Geneve bind / relay-side pairing latency) so in-race RTT
// gating evaluates the path latency rather than slow setup overhead.
func TestDialPeerRelayWinnerReportsQUICRTTNotSlowHandshake(t *testing.T) {
	t.Parallel()
	const d = 15 * time.Millisecond

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	sim := startSimV3(t, key, "tok-pr", true, d, 5*time.Second, echoBackend, nil)
	r := newProbeRunner(t, d)
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.Port}

	// Measure the harness's steady 1-RTT path latency before injecting the
	// slow handshake so both durations are verified distinct even under
	// parallel -race CPU contention.
	dw, _ := probeOnce(t, r, cand, "direct", "tok-pr", pinTLSDirect(pub, "tok-pr", 0))
	steady := dw.rtt
	_ = dw.rw.Close()
	if steady <= 0 {
		t.Fatalf("steady RTT = %v, want > 0", steady)
	}
	slowHandshake := max(300*time.Millisecond, 5*steady)

	simAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.Port}
	r.dialFn = func(ctx context.Context, _ net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		timer := time.NewTimer(slowHandshake)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return r.quicTransport().Dial(ctx, simAddr, tlsCfg, qc)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.dialPeerRelayWinner(ctx, "relay-1", false, cand, 100, "", pinTLSDirect(pub, "tok-pr", 0), nil, false, nil)
	if err != nil {
		t.Fatalf("dialPeerRelayWinner: %v", err)
	}
	if w == nil {
		t.Fatal("dialPeerRelayWinner returned nil winner with nil error")
	}
	defer func() { _ = w.rw.Close() }()

	if w.rtt <= 0 || w.rtt >= slowHandshake {
		t.Fatalf("peer-relay winner rtt = %v; want > 0 and < slowHandshake (%v) (steady path RTT = %v)", w.rtt, slowHandshake, steady)
	}
}
