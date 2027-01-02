package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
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
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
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
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{ExchangeFn: func(link.PunchReq) (link.PunchResp, error) { return link.PunchResp{}, errors.New("no direct") }}, nil
		},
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

// TestRacePeerRelayStageWindows verifies peer-relay fast-fail when no offer is
// available, complete skip when disabled, window hold when an unreachable offer
// is returned, and timeout fallback when signaling exceeds PeerRelayWindow.
func TestRacePeerRelayStageWindows(t *testing.T) {
	t.Parallel()
	unreachableOffer := link.RelayOffer{
		Name:          "r1",
		VNI:           101,
		Token:         "tok",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punch-tok",
		Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	cases := []struct {
		name      string
		resp      link.RelayResp
		delay     time.Duration
		cfg       Config
		minDelay  time.Duration
		maxDelay  time.Duration
		wantCalls int32 // <0 skips check
	}{
		{
			name:      "no_peer_relays_fast_fail",
			resp:      link.RelayResp{Error: "no peer relay available"},
			cfg:       Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond},
			maxDelay:  300 * time.Millisecond,
			wantCalls: 1,
		},
		{
			name:      "disabled_skips_signaling",
			resp:      link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}},
			cfg:       Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond, DisablePeerRelay: true},
			maxDelay:  200 * time.Millisecond,
			wantCalls: 0,
		},
		{
			name:      "holds_window_when_offer_unreachable",
			resp:      link.RelayResp{OK: true, Relays: []link.RelayOffer{unreachableOffer}},
			cfg:       Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 400 * time.Millisecond},
			minDelay:  350 * time.Millisecond,
			wantCalls: -1,
		},
		{
			name:      "slow_signaling_falls_back_to_relay",
			resp:      link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r", Token: "t"}}},
			delay:     time.Second,
			cfg:       Config{Target: "x", HeadStart: 10 * time.Millisecond, PeerRelayWindow: 200 * time.Millisecond},
			wantCalls: -1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tr := newPRTransport(tc.resp, tc.delay)
				r, shutdown := newSynctestPeerRelayRunner(t, tc.cfg, tr)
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
					d := time.Since(start)
					if tc.minDelay > 0 && d < tc.minDelay {
						t.Errorf("relay started after %s; want >= %s", d, tc.minDelay)
					}
					if tc.maxDelay > 0 && d > tc.maxDelay {
						t.Errorf("relay started after %s; want <= %s", d, tc.maxDelay)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("the relay was never started")
				}
				if tc.wantCalls >= 0 && tr.calls.Load() != tc.wantCalls {
					t.Errorf("peer-relay signaling calls = %d, want %d", tr.calls.Load(), tc.wantCalls)
				}
			})
		})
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

	privHost := link.Candidate{Type: "host", Host: "10.0.0.9", Port: 22}
	pubHost := link.Candidate{Type: "host", Host: "198.51.100.7", Port: 9}
	if d, ok := peerRelayTargetTimeout(nil, coneR, privHost); !ok || d != lanDialTimeout {
		t.Fatalf("host target timeout = %v ok=%v; want %v, true", d, ok, lanDialTimeout)
	}
	if d, ok := peerRelayTargetTimeoutOpts(nil, coneR, privHost, false, (&runner{cfg: Config{LANDialTimeout: 5 * time.Second}}).lanDialTimeout()); !ok || d != 5*time.Second {
		t.Fatalf("custom LAN host target timeout = %v ok=%v; want %v, true", d, ok, 5*time.Second)
	}
	if d, ok := peerRelayTargetTimeoutOpts(nil, coneR, privHost, false, 0); !ok || d != lanDialTimeout {
		t.Fatalf("zero LAN host target timeout = %v ok=%v; want %v, true", d, ok, lanDialTimeout)
	}
	if d, ok := peerRelayTargetTimeoutOpts(nil, pubR, pubHost, false, 5*time.Second); !ok || d != candidateDialTimeout {
		t.Fatalf("public host target timeout = %v ok=%v; want %v, true", d, ok, candidateDialTimeout)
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
		g.mu.Lock()
		g.recordBoundLocked(nil, net.UDPAddrFromAddrPort(ap1), ap1)
		g.recordBoundLocked(nil, net.UDPAddrFromAddrPort(ap2), ap2)
		g.mu.Unlock()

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
		g.mu.Lock()
		g.recordBoundLocked(nil, net.UDPAddrFromAddrPort(ap), ap)
		g.mu.Unlock()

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
	pc       *net.UDPConn
	port     int
	unbinds  chan string
	bound    chan struct{}
	quicSeen chan struct{}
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
		pc:       pc,
		port:     pc.LocalAddr().(*net.UDPAddr).Port,
		unbinds:  make(chan string, 16),
		bound:    make(chan struct{}),
		quicSeen: make(chan struct{}),
	}

	var (
		callerMu   sync.RWMutex
		callerAddr *net.UDPAddr
		boundOnce  sync.Once
		quicOnce   sync.Once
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
				quicOnce.Do(func() { close(m.quicSeen) })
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

		// Wait for both candidates to finish Geneve bind and enter dialRelayQUIC
		// (proving guard.recordBoundLocked has run), then cancel the race.
		for _, ch := range []chan struct{}{cand1.quicSeen, cand2.quicSeen} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("timed out waiting for losing offer candidate to bind and start QUIC")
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

// TestPeerRelayMultiCandidateSharedVNIDoesNotHijackActiveBind verifies that
// when a single RelayOffer has multiple reachable candidates targeting the same
// relay R / VNI slot, once the first candidate binds and claims active QUIC
// ownership, slower sibling candidates are canceled out of Phase-1 BindReq
// retries and held in fallback until the active candidate fails or stalls —
// preventing a late sibling BindReq/BindAnswer from overwriting R's single
// addrA forwarding slot mid-handshake or post-win.
func TestPeerRelayMultiCandidateSharedVNIDoesNotHijackActiveBind(t *testing.T) {
	t.Parallel()

	t.Run("guard_cancels_sibling_bind_and_releases_on_error", func(t *testing.T) {
		t.Parallel()
		g := newPeerRelayUnbindGuard(nil, 0x445566, "tok-excl")
		g.addAttempt()
		g.addAttempt()
		g.doneAttempt()

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(t.Context())
		defer cancel2()

		id1, ok1, _, _ := g.registerBind(cancel1)
		id2, ok2, _, _ := g.registerBind(cancel2)
		if !ok1 || !ok2 {
			t.Fatalf("initial registerBind = (%v, %v), want (true, true)", ok1, ok2)
		}

		ap1 := netip.MustParseAddrPort("127.0.0.1:42001")
		rel1, claimed, _, _ := g.claimActive(id1, nil, net.UDPAddrFromAddrPort(ap1), ap1)
		if !claimed || rel1 == nil {
			t.Fatalf("cand1 claimActive = (%v, %v), want (true, non-nil)", claimed, rel1 != nil)
		}
		if ctx2.Err() == nil {
			t.Fatal("cand2 bindCtx was not canceled when cand1 claimed active")
		}
		if ctx1.Err() != nil {
			t.Fatalf("cand1 bindCtx was unexpectedly canceled: %v", ctx1.Err())
		}

		// A third candidate arriving while cand1 is active must wait, not bind.
		_, cancel3 := context.WithCancel(t.Context())
		defer cancel3()
		_, ok3, waitCh, seq := g.registerBind(cancel3)
		if ok3 || waitCh == nil || seq == 0 {
			t.Fatalf("cand3 registerBind while active = (ok=%v, waitCh=%v, seq=%d), want (false, non-nil, >0)", ok3, waitCh != nil, seq)
		}
		g.unregisterBind(id2)

		// Releasing cand1 (QUIC failure) immediately wakes waiting siblings.
		rel1()
		select {
		case <-waitCh:
		default:
			t.Fatal("waitCh did not close immediately on active release")
		}

		// cand3 can now register and win; once acquireOwner runs, no further
		// sibling may register.
		id3, ok3, _, _ := g.registerBind(cancel3)
		if !ok3 {
			t.Fatal("cand3 registerBind after release = false, want true")
		}
		ap3 := netip.MustParseAddrPort("127.0.0.1:42003")
		rel3, claimed3, _, _ := g.claimActive(id3, nil, net.UDPAddrFromAddrPort(ap3), ap3)
		if !claimed3 || rel3 == nil {
			t.Fatal("cand3 claimActive failed")
		}
		releaseOwner := g.acquireOwner()
		rel3() // must be a no-op once won

		_, cancel4 := context.WithCancel(t.Context())
		defer cancel4()
		if _, ok4, waitCh4, _ := g.registerBind(cancel4); ok4 || waitCh4 != nil {
			t.Fatalf("registerBind after acquireOwner = (ok=%v, waitCh=%v), want (false, nil)", ok4, waitCh4 != nil)
		}
		g.doneAttempt()
		g.doneAttempt()
		releaseOwner()
	})

	t.Run("delayed_sibling_cannot_rebind_while_fast_candidate_handshakes", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x556677)
		const bindTok = "tok-no-hijack"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-no-hijack", echoBackend)

		candFast := startMockGeneveRelayCand(t, vni, node.Port)

		// candSlow simulates a second local interface/IP family of the same
		// relay R whose BindChallenge is delayed by 40ms. Without per-offer
		// bind exclusivity, candSlow completes BindAnswer after candFast has
		// already bound and started QUIC, hijacking R's single addrA slot.
		slowPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = slowPC.Close() })
		var slowAnswers atomic.Int32
		go func() {
			buf := make([]byte, 4096)
			var nonce [link.GeneveNonceLen]byte
			copy(nonce[:], []byte("fedcba9876543210"))
			for {
				n, from, err := slowPC.ReadFromUDP(buf)
				if err != nil {
					return
				}
				proto, pktVNI, ok := link.ParseGeneveHeader(buf[:n])
				if !ok || pktVNI != vni || proto != link.GeneveProtoControl || n <= link.GeneveHeaderLen {
					continue
				}
				switch buf[link.GeneveHeaderLen] {
				case link.GeneveBindReq:
					dst := *from
					time.AfterFunc(40*time.Millisecond, func() {
						if chal := link.EncodeGeneveBindChallenge(vni, nonce); chal != nil {
							_, _ = slowPC.WriteToUDP(chal, &dst)
						}
					})
				case link.GeneveBindAnswer:
					slowAnswers.Add(1)
				}
			}
		}()

		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "relay-dual",
				VNI:           vni,
				Token:         bindTok,
				TargetHostKey: node.HostKeyLine,
				PunchToken:    "punch-no-hijack",
				Candidates: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: candFast.port},
					{Type: "host", Host: "127.0.0.1", Port: slowPC.LocalAddr().(*net.UDPAddr).Port},
				},
			}},
		}, 0)
		r := newPeerRelayRunner(t, Config{Target: "x"}, tr)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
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
		defer w.rw.Close()

		// Wait past candSlow's 40ms delayed challenge and verify candSlow never
		// sent a BindAnswer that could hijack R's single addrA slot.
		time.Sleep(100 * time.Millisecond)
		if got := slowAnswers.Load(); got != 0 {
			t.Fatalf("delayed sibling candidate sent %d BindAnswer(s) after fast candidate bound, want 0", got)
		}

		if _, err := w.rw.Write([]byte("ok")); err != nil {
			t.Fatalf("write: %v", err)
		}
		reply := make([]byte, 2)
		if _, err := io.ReadFull(w.rw, reply); err != nil || string(reply) != "ok" {
			t.Fatalf("read = (%q, %v), want (ok, nil)", string(reply), err)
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

func TestProberPeerRelayTargetsPreservesAmpOffers(t *testing.T) {
	t.Parallel()

	hostKey := authKeyLine(t, testHostKey(t))

	makeOffer := func(name, ip string, vni uint32, amp bool) link.RelayOffer {
		return link.RelayOffer{
			Name:          name,
			Candidates:    []link.Candidate{{Type: "host", Host: ip, Port: 41641}},
			VNI:           vni,
			Token:         "bind-" + name,
			TargetHostKey: hostKey,
			PunchToken:    "punch-" + name,
			Amp:           amp,
		}
	}

	offers := []link.RelayOffer{
		makeOffer("inroom-1", "203.0.113.1", 101, false),
		makeOffer("inroom-2", "203.0.113.2", 102, false),
		makeOffer("inroom-3-capped", "203.0.113.3", 103, false),
		makeOffer("amp-1", "198.51.100.1", 201, true),
		makeOffer("amp-2", "198.51.100.2", 202, true),
		makeOffer("amp-3-capped", "198.51.100.3", 203, true),
	}

	p := NewProber(ProberConfig{})
	targets := p.PeerRelayTargets(context.Background(), nil, offers, link.DirectFlagDiag, nil)

	want := []struct {
		detail string
		amp    bool
	}{
		{"via inroom-1", false},
		{"via inroom-2", false},
		{"via amp-1", true},
		{"via amp-2", true},
	}
	if len(targets) != len(want) {
		t.Fatalf("PeerRelayTargets returned %d targets, want %d", len(targets), len(want))
	}
	for i := range want {
		if targets[i].Detail != want[i].detail || targets[i].Amp != want[i].amp {
			t.Fatalf("PeerRelayTargets[%d] = (detail=%q, amp=%v), want (%q, %v)", i, targets[i].Detail, targets[i].Amp, want[i].detail, want[i].amp)
		}
	}
}

// destFilterConn wraps a net.PacketConn and optionally blocks writes to a
// specific destination address (simulating an iOS/mobile pre-roam UDP socket
// whose cached route/interface cannot reach a newly joined LAN peer, returning
// EADDRNOTAVAIL or dropping packets while its pre-roam peer-relay flow remains
// live). It also tracks close state and reports every destination written.
type destFilterConn struct {
	net.PacketConn
	mu        sync.Mutex
	blocked   map[string]error
	onWriteTo func(localAddr, dstAddr string)
	closed    chan struct{}
	closeOnce sync.Once
}

func newDestFilterConn(pc net.PacketConn, onWriteTo func(localAddr, dstAddr string)) *destFilterConn {
	return &destFilterConn{
		PacketConn: pc,
		blocked:    map[string]error{},
		onWriteTo:  onWriteTo,
		closed:     make(chan struct{}),
	}
}

func (c *destFilterConn) blockDest(dst string, err error) {
	c.mu.Lock()
	c.blocked[dst] = err
	c.mu.Unlock()
}

func (c *destFilterConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	dst := addr.String()
	local := c.PacketConn.LocalAddr().String()
	c.mu.Lock()
	err, isBlocked := c.blocked[dst]
	c.mu.Unlock()
	if c.onWriteTo != nil {
		c.onWriteTo(local, dst)
	}
	if isBlocked {
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *destFilterConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.PacketConn.Close()
}

func (c *destFilterConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// peerRelayNatlabHarness encapsulates the shared natlab world, resume manager,
// tracked destFilterConn sockets, and Run() lifecycle for peer-relay roam tests.
type peerRelayNatlabHarness struct {
	w           *natlab.WAN
	mgr         *resume.Manager
	key         ed25519.PrivateKey
	hostKeyLine string
	fp          atomic.Value
	subscribed  chan struct{}
	routes      chan link.Route
	netChanges  chan link.NetChange
	pw          *io.PipeWriter
	out         *bufWriter
	logBuf      bufWriter
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan error
	expectedOut int

	sockMu  sync.Mutex
	sockets []*destFilterConn
}

func newPeerRelayNatlabHarness(t *testing.T, seed int64) *peerRelayNatlabHarness {
	t.Helper()
	w := natlab.New(seed)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, "")
	key := testHostKey(t)
	h := &peerRelayNatlabHarness{
		w:           w,
		mgr:         mgr,
		key:         key,
		hostKeyLine: authKeyLine(t, key),
		subscribed:  make(chan struct{}),
		routes:      make(chan link.Route, 16),
		netChanges:  make(chan link.NetChange),
		out:         &bufWriter{},
	}
	h.fp.Store("pre-roam")
	return h
}

func (h *peerRelayNatlabHarness) addRelayEndpoint(t *testing.T, name, tok string, latency time.Duration) *natlab.Endpoint {
	t.Helper()
	ep := h.w.Add(name, natlab.Public)
	if latency > 0 {
		ep.SetImpairment(natlab.Impairment{Latency: latency})
	}
	t.Cleanup(func() { _ = ep.Close() })
	_ = startSim(t, h.key, tok, ep, nil, func(c net.Conn) {
		_ = h.mgr.Serve(softClose{c})
	})
	return ep
}

func (h *peerRelayNatlabHarness) start(t *testing.T, upgradeWindow time.Duration, onWriteTo func(localAddr, dstAddr string), relayFn func(context.Context, link.RelayReq) (link.RelayResp, error)) {
	t.Helper()
	newSocket := func() (net.PacketConn, error) {
		h.sockMu.Lock()
		idx := len(h.sockets) + 1
		h.sockMu.Unlock()
		ep := h.w.Add(fmt.Sprintf("caller-%d", idx), natlab.Public)
		t.Cleanup(func() { _ = ep.Close() })
		fc := newDestFilterConn(ep, onWriteTo)
		h.sockMu.Lock()
		h.sockets = append(h.sockets, fc)
		h.sockMu.Unlock()
		return fc, nil
	}

	pr, pw := io.Pipe()
	h.pw = pw
	var subOnce sync.Once
	h.ctx, h.cancel = context.WithCancel(context.Background())
	t.Cleanup(h.cancel)
	h.done = make(chan error, 1)
	go func() {
		h.done <- runDialSplice(h.ctx, Config{
			Relay:           "relay",
			Target:          "gpu.tunn",
			Port:            "22",
			StunPrimary:     "off",
			Log:             &h.logBuf,
			Debug:           true,
			HeadStart:       20 * time.Millisecond,
			LANDialTimeout:  3 * time.Second,
			PeerRelayWindow: 1500 * time.Millisecond,
			UpgradeDelay:    10 * time.Second, // stay idle until roam kicks it
			UpgradeWindow:   upgradeWindow,
			UpgradeCooldown: 30 * time.Second,
			RelayTransport:  newNatlabRelayTransport(nil, relayFn, nil),
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				subOnce.Do(func() { close(h.subscribed) })
				return h.netChanges, func() {}
			},
			OnRoute:    func(rt link.Route) { h.routes <- rt },
			snapshotFn: func() string { return h.fp.Load().(string) },
			newSocket:  newSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: h.key.Public().(ed25519.PublicKey),
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		}, pr, h.out)
	}()
}

func (h *peerRelayNatlabHarness) writeAndWait(t *testing.T, msg string) {
	t.Helper()
	if _, err := h.pw.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	h.expectedOut += len(msg)
	if !h.out.waitFor(h.expectedOut, 6*time.Second) {
		t.Fatalf("no echo for %q; got %q\nlogs:\n%s", msg, h.out.String(), h.logBuf.String())
	}
}

func (h *peerRelayNatlabHarness) triggerIfaceRoam(t *testing.T, newFP string) {
	t.Helper()
	select {
	case <-h.subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	h.fp.Store(newFP)
	select {
	case h.netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface roam")
	}
}

func (h *peerRelayNatlabHarness) stop() {
	h.cancel()
	<-h.done
}

// TestPeerRelayRoamProbesOnFreshSocket verifies that when a session is already
// established on pathPeerRelay and a real interface roam (link.NetChangeIface)
// invalidates the pre-roam socket's reachability to a new same-network peer
// relay, the post-roam upgrade race probes over a freshly bound temporary UDP
// socket (without closing the live pre-roam socket) so the same-network peer
// relay is measured and wins within the race window.
func TestPeerRelayRoamProbesOnFreshSocket(t *testing.T) {
	t.Parallel()
	h := newPeerRelayNatlabHarness(t, 9471)
	// 180ms one-way (~360ms RTT, safely below DirectDegradeHardRTT=500ms)
	// leaves generous lateral-hysteresis and assertion headroom over fastRelayEP
	// even on loaded Windows CI runners where 0ms loopback QUIC RTT can spike
	// >50-100ms.
	slowRelayEP := h.addRelayEndpoint(t, "slow-relay", "tok-slow", 180*time.Millisecond)
	fastRelayEP := h.addRelayEndpoint(t, "fast-relay", "tok-fast", 0)
	fastDst := fastRelayEP.PublicAddr().String()

	var fastProbes []string
	var roamed atomic.Bool
	var relayCalls atomic.Int32
	h.start(t, 3*time.Second, func(localAddr, dstAddr string) {
		if dstAddr == fastDst {
			h.sockMu.Lock()
			fastProbes = append(fastProbes, localAddr)
			h.sockMu.Unlock()
		}
	}, func(context.Context, link.RelayReq) (link.RelayResp, error) {
		relayCalls.Add(1)
		if !roamed.Load() {
			return link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{{
					Name:          "slow-relay",
					VNI:           601,
					Token:         "bind-slow",
					TargetHostKey: h.hostKeyLine,
					PunchToken:    "tok-slow",
					Candidates:    []link.Candidate{candOf("host", slowRelayEP.PublicAddr())},
				}},
			}, nil
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "fast-relay",
				VNI:           602,
				Token:         "bind-fast",
				TargetHostKey: h.hostKeyLine,
				PunchToken:    "tok-fast",
				Candidates:    []link.Candidate{candOf("host", fastRelayEP.PublicAddr())},
			}},
		}, nil
	})

	// 1. Establish session on pathPeerRelay over slowRelayEP (socket #1).
	h.writeAndWait(t, "before-roam\n")

	h.sockMu.Lock()
	if len(h.sockets) != 1 {
		h.sockMu.Unlock()
		t.Fatalf("initial socket count = %d, want 1", len(h.sockets))
	}
	preRoamSock := h.sockets[0]
	preRoamAddr := preRoamSock.LocalAddr().String()
	h.sockMu.Unlock()

	// Wait for a live RTT sample on slow-relay so lateral hysteresis has a baseline.
	waitInitial := time.After(4 * time.Second)
	var liveRTT time.Duration
	for liveRTT < 100*time.Millisecond {
		select {
		case rt := <-h.routes:
			if rt.Kind == "peer-relay" && rt.RTT > 0 {
				liveRTT = rt.RTT
			}
		case <-waitInitial:
			t.Fatalf("timed out waiting for slow peer-relay RTT sample (last=%s)", liveRTT)
		}
	}

	// 2. Simulate a real roam where pre-roam socket cannot reach fastRelayEP.
	preRoamSock.blockDest(fastDst, errors.New("sendmsg: can't assign requested address"))
	roamed.Store(true)
	h.triggerIfaceRoam(t, "post-roam")

	// 3. Post-roam upgrade race must probe fastRelayEP on a fresh socket and swap.
	deadline := time.After(6 * time.Second)
	var seenRoutes []link.Route
	for {
		select {
		case rt := <-h.routes:
			seenRoutes = append(seenRoutes, rt)
			if rt.Kind == "peer-relay" && rt.RTT > 0 && rt.RTT < liveRTT/2 {
				goto gotUpgrade
			}
		case <-deadline:
			h.sockMu.Lock()
			numSocks := len(h.sockets)
			probesCopy := append([]string(nil), fastProbes...)
			h.sockMu.Unlock()
			t.Fatalf("post-roam upgrade to fast peer-relay did NOT land: socketsBound=%d preRoamAddr=%s liveRTT=%s seenRoutes=%+v fastRelayProbedFrom=%v relayCalls=%d\nlogs:\n%s",
				numSocks, preRoamAddr, liveRTT, seenRoutes, probesCopy, relayCalls.Load(), h.logBuf.String())
		}
	}

gotUpgrade:
	h.sockMu.Lock()
	numSocks := len(h.sockets)
	probesCopy := append([]string(nil), fastProbes...)
	h.sockMu.Unlock()

	if numSocks < 2 {
		t.Fatalf("expected a fresh socket to be bound after ReasonIface roam, got %d socket(s)", numSocks)
	}
	var usedFresh bool
	for _, src := range probesCopy {
		if src != preRoamAddr {
			usedFresh = true
			break
		}
	}
	if !usedFresh {
		t.Fatalf("fast peer-relay was never probed from a fresh socket (preRoamAddr=%s, probedFrom=%v)", preRoamAddr, probesCopy)
	}

	h.writeAndWait(t, "after-roam\n")
	h.stop()
}

// TestPeerRelayRoamPreservesLiveSocketWhenProbeFails verifies that when a
// ReasonIface roam triggers a temporary-socket probe while on pathPeerRelay and
// no candidate answers, the temporary socket is closed cleanly while the live
// pre-roam socket stays open and carries session traffic uninterrupted.
func TestPeerRelayRoamPreservesLiveSocketWhenProbeFails(t *testing.T) {
	t.Parallel()
	h := newPeerRelayNatlabHarness(t, 9472)
	liveRelayEP := h.addRelayEndpoint(t, "live-relay", "tok-live", 0)

	var roamed atomic.Bool
	probeFinished := make(chan struct{}, 4)
	h.start(t, 250*time.Millisecond, nil, func(context.Context, link.RelayReq) (link.RelayResp, error) {
		if !roamed.Load() {
			return link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{{
					Name:          "live-relay",
					VNI:           603,
					Token:         "bind-live",
					TargetHostKey: h.hostKeyLine,
					PunchToken:    "tok-live",
					Candidates:    []link.Candidate{candOf("host", liveRelayEP.PublicAddr())},
				}},
			}, nil
		}
		select {
		case probeFinished <- struct{}{}:
		default:
		}
		return link.RelayResp{Error: "no peer relay"}, nil
	})

	h.writeAndWait(t, "init\n")
	roamed.Store(true)
	h.triggerIfaceRoam(t, "post-roam")

	select {
	case <-probeFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("post-roam upgrade probe did not run")
	}

	// Wait for the temporary socket to be bound and then closed once the failed
	// probe returns; the original socket must remain open.
	eventually(t, 3*time.Second, "temp socket closed while live socket stays open", func() bool {
		h.sockMu.Lock()
		defer h.sockMu.Unlock()
		if len(h.sockets) >= 1 && h.sockets[0].isClosed() {
			t.Fatal("live pre-roam UDP socket was closed during failed peer-relay roam probe")
		}
		return len(h.sockets) >= 2 && h.sockets[1].isClosed()
	})

	h.writeAndWait(t, "still-alive\n")
	h.stop()
}

// TestPeerRelaySameNetworkProbeDoesNotBindFreshSocket verifies that a
// same-network Probe or link.NetChangeWake trigger while on pathPeerRelay does
// NOT bind a fresh temporary socket; only link.NetChangeIface triggers one.
func TestPeerRelaySameNetworkProbeDoesNotBindFreshSocket(t *testing.T) {
	t.Parallel()
	probed := make(chan struct{}, 8)
	cl, _ := loopbackResumeClientWithConfig(t, 0, func(cfg *resume.Config) {
		cfg.OnProbe = func() { probed <- struct{}{} }
	})
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	var sockCount atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	probeRan := make(chan struct{}, 8)
	handled := make(chan struct{}, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       10 * time.Millisecond,
		PeerRelayWindow: 30 * time.Millisecond,
		UpgradeDelay:    10 * time.Second,
		UpgradeWindow:   150 * time.Millisecond,
		UpgradeCooldown: 30 * time.Second,
		Probe:           netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			return netChanges, func() {}
		},
		newSocket:     newSocket,
		onRoamHandled: func() { handled <- struct{}{} },
	}, tr)
	r.udpTransport.newSocket = newSocket
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeRan <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}
	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)
	go r.probeOnNetworkChange(ctx, cl)

	clock.WaitForDuration(t, 10*time.Second)

	// Trigger same-network Probe (reason=="").
	select {
	case netProbe <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending Probe")
	}
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("ProbeNow did not run on Probe")
	}
	select {
	case <-probeRan:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not run on Probe")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Probe onRoamHandled")
	}
	if got := sockCount.Load(); got != 1 {
		t.Fatalf("same-network Probe bound %d probe socket(s), want 1 (for the single probeUpgradeOpts run)", got)
	}

	// Advance past probeDebounceWindow so ReasonWake from netmon is not
	// debounced: liveness ProbeNow must run without binding another socket and
	// without repeating kickUpgrade in the same epoch.
	clock.Advance(probeDebounceWindow + 50*time.Millisecond)

	// Trigger ReasonWake (not a real interface change).
	select {
	case netChanges <- link.NetChange{Reason: link.NetChangeWake}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonWake")
	}
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("ProbeNow did not run on ReasonWake")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonWake onRoamHandled")
	}
	select {
	case <-probeRan:
		t.Fatal("ReasonWake unexpectedly repeated upgradeLoop probe in the same epoch")
	default:
	}
	if got := sockCount.Load(); got != 1 {
		t.Fatalf("ReasonWake bound %d total socket(s), want 1 (no extra socket on same-epoch wake)", got)
	}
}

// TestB1PeerRelayRoamStaleRetriesAfterTransientFailure verifies that on
// pathPeerRelay after a roam (roamEpoch > peerRelayBoundEpoch), a transient
// probe failure keeps the active peer relay eligible for re-dialing and closes
// each losing probe's fresh UDP bundle immediately.
func TestB1PeerRelayRoamStaleRetriesAfterTransientFailure(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)

	// Unit check on pathController.
	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathPeerRelay)
	pc.setActivePeerRelay("r1")
	if pc.isPeerRelayRoamStale() {
		t.Fatal("isPeerRelayRoamStale = true before roam, want false")
	}
	if skip := pc.skippedPeerRelays(DefaultUpgradeCooldown, t0); !skip["r1"] {
		t.Fatalf("skippedPeerRelays before roam = %v, want r1 skipped", skip)
	}

	dec := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     t0,
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})
	if !dec.newEpoch || dec.epoch != 1 {
		t.Fatalf("dec = %+v, want newEpoch=true epoch=1", dec)
	}
	for i := 0; i < 3; i++ {
		if !pc.isPeerRelayRoamStale() {
			t.Fatalf("call %d: isPeerRelayRoamStale = false after roam, want true", i+1)
		}
		if skip := pc.skippedPeerRelays(DefaultUpgradeCooldown, t0); skip["r1"] {
			t.Fatalf("call %d: skippedPeerRelays after roam = %v, want r1 NOT skipped", i+1, skip)
		}
	}
	pc.commitSwap(&winner{kind: "peer-relay", relayName: "r1"}, t0.Add(time.Second))
	if pc.isPeerRelayRoamStale() {
		t.Fatal("isPeerRelayRoamStale = true after commitSwap, want false")
	}
	if skip := pc.skippedPeerRelays(DefaultUpgradeCooldown, t0.Add(time.Second)); !skip["r1"] {
		t.Fatalf("skippedPeerRelays after commitSwap = %v, want r1 skipped", skip)
	}

	// Runner-level check: two consecutive failed probeUpgradeOpts after roam
	// each bind a fresh self-contained UDP bundle and close it immediately.
	pool := &exitSockPool{}
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 100 * time.Millisecond,
		newSocket:     pool.newSocket,
		learnPeer: func(context.Context) (peer, error) {
			return peer{}, errors.New("transient punch failure")
		},
	}, &stubRelayTransport{})
	r.setPathTier(pathPeerRelay)
	r.pathCtrl.setActivePeerRelay("r1")
	r.pathCtrl.initFP("wifi-1")
	r.pathCtrl.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     t0,
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

	ctx := context.Background()
	if _, err := r.probeUpgradeOpts(ctx, true, nil); err == nil {
		t.Fatal("first probeUpgradeOpts unexpectedly succeeded")
	}
	if _, err := r.probeUpgradeOpts(ctx, true, nil); err == nil {
		t.Fatal("second probeUpgradeOpts unexpectedly succeeded")
	}
	if pool.count() != 2 {
		t.Fatalf("fresh probe sockets = %d, want 2", pool.count())
	}
	pool.assertAllClosed(t)
	if !r.pathCtrl.isPeerRelayRoamStale() {
		t.Fatal("isPeerRelayRoamStale = false after failed probes, want true")
	}
}

func TestQUICHandshakeRTTClampsZeroElapsed(t *testing.T) {
	t.Parallel()
	if got := quicHandshakeRTT(nil, 0); got != time.Nanosecond {
		t.Fatalf("quicHandshakeRTT(nil, 0) = %v, want %v", got, time.Nanosecond)
	}
	if got := quicHandshakeRTT(nil, -5*time.Millisecond); got != time.Nanosecond {
		t.Fatalf("quicHandshakeRTT(nil, -5ms) = %v, want %v", got, time.Nanosecond)
	}
	if got := quicHandshakeRTT(nil, 15*time.Millisecond); got != 15*time.Millisecond {
		t.Fatalf("quicHandshakeRTT(nil, 15ms) = %v, want 15ms", got)
	}
}
