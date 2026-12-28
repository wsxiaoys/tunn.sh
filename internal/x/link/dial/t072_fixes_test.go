package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/listener"
)

// ── AC 1: Trickle signals, stage early exits, PeerRelayOnly no-PunchReq, Track C carryover & no double wait ──

func TestDialExitQUICEagerPeerRelayDialsImmediatelyAndHoldsBrieflyForDirect(t *testing.T) {
	t.Parallel()

	t.Run("blackholed_direct_dials_amp_eagerly_without_waiting_windows", func(t *testing.T) {
		t.Parallel()
		targetKey := testHostKey(t)
		targetPub := targetKey.Public().(ed25519.PublicKey)
		const punchTok = "exit-eager-amp-tok"
		relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

		// Direct candidate is blackholed (never answers), with huge HeadStart/WanWindow.
		bhAddr, _ := startCountingUDPListener(t)
		rt := newNoRelayTransport()
		rt.RelayStreamFn = func(_ context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			if !req.Exit {
				t.Errorf("RelayReq.Exit = false, want true")
			}
			onOffer(link.RelayOffer{
				Name:          "amp-eager-1",
				VNI:           501,
				Token:         "bind-eager-1",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-eager.tunn",
			StunPrimary:    "off",
			HeadStart:      2 * time.Second,
			WanWindow:      2 * time.Second,
			RelayTransport: rt,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					hostPub: targetPub,
					token:   "unused-direct-tok",
					wan:     true,
					cands: []link.Candidate{
						{Type: "host", Host: bhAddr.IP.String(), Port: bhAddr.Port},
						{Type: "srflx", Host: bhAddr.IP.String(), Port: bhAddr.Port},
					},
				}, nil
			},
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("DialExitQUIC: %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "peer-relay" || ec.RelayName != "amp-eager-1" {
			t.Fatalf("got (%q, %q), want (peer-relay, amp-eager-1)", ec.PathKind, ec.RelayName)
		}
		if rxPackets.Load() == 0 {
			t.Fatal("expected Geneve packets on AMP relay")
		}
		if elapsed >= 1500*time.Millisecond {
			t.Fatalf("DialExitQUIC took %s; expected eager AMP dial + brief hold (<< 2s+2s windows)", elapsed)
		}
	})

	t.Run("fast_direct_still_beats_briefly_held_amp_winner", func(t *testing.T) {
		t.Parallel()
		const tok = "exit-direct-beats-amp-tok"
		pub, directAddr, stopSrv := startEchoQUICServer(t, tok)
		defer stopSrv()

		relayKey := testHostKey(t)
		relayPort, _ := startFakeExitGeneveRelay(t, relayKey, "amp-tok")

		rt := newNoRelayTransport()
		rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			onOffer(link.RelayOffer{
				Name:          "amp-fast",
				VNI:           502,
				Token:         "bind-fast",
				TargetHostKey: authKeyLine(t, relayKey),
				PunchToken:    "amp-tok",
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-direct-pref.tunn",
			StunPrimary:    "off",
			HeadStart:      150 * time.Millisecond,
			WanWindow:      700 * time.Millisecond,
			RelayTransport: rt,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					hostPub: pub,
					token:   tok,
					cands:   []link.Candidate{{Type: "host", Host: directAddr.IP.String(), Port: directAddr.Port}},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("DialExitQUIC: %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "direct" {
			t.Fatalf("PathKind = %q, want direct (brief hold should let fast direct win)", ec.PathKind)
		}
	})
}

func TestPeerRelayOnlyAndProbePeerRelayOnlySkipPunchReq(t *testing.T) {
	t.Parallel()

	t.Run("DialExitQUIC_PeerRelayOnly_skips_PunchReq", func(t *testing.T) {
		t.Parallel()
		targetKey := testHostKey(t)
		const punchTok = "pr-only-nopunch-tok"
		relayPort, _ := startFakeExitGeneveRelay(t, targetKey, punchTok)

		var punchCalls atomic.Int32
		rt := newNoRelayTransport()
		rt.StartPunchFn = func(context.Context) (link.RelayPunch, error) {
			punchCalls.Add(1)
			return nil, errors.New("StartPunch must not be called in PeerRelayOnly")
		}
		rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			onOffer(link.RelayOffer{
				Name:          "amp-nopunch",
				VNI:           511,
				Token:         "bind-nopunch",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-nopunch.tunn",
			StunPrimary:    "off",
			PeerRelayOnly:  true,
			RelayTransport: rt,
		})
		if err != nil {
			t.Fatalf("DialExitQUIC(PeerRelayOnly): %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "peer-relay" || ec.RelayName != "amp-nopunch" {
			t.Fatalf("got (%q, %q), want (peer-relay, amp-nopunch)", ec.PathKind, ec.RelayName)
		}
		if got := punchCalls.Load(); got != 0 {
			t.Fatalf("StartPunch called %d times, want 0", got)
		}
	})

	t.Run("probePeerRelayOnly_skips_PunchReq", func(t *testing.T) {
		t.Parallel()
		node := startTestNode(t, testHostKey(t), "tok-pr-only", echoBackend)
		var punchCalls atomic.Int32
		tr := &stubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				punchCalls.Add(1)
				return nil, errors.New("StartPunch must not be called in probePeerRelayOnly")
			},
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(peerRelayOffer("amp-direct-wan", "tok-pr-only", node))
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			StunPrimary:   "off",
			UpgradeWindow: 2 * time.Second,
		}, tr)
		r.setPathTier(pathDirect)
		r.setRouteKind("direct-wan")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, err := r.probePeerRelayOnly(ctx)
		if err != nil || w == nil {
			t.Fatalf("probePeerRelayOnly = (%v, %v), want winner", w, err)
		}
		defer w.close()
		if w.kind != "peer-relay" || w.relayName != "amp-direct-wan" {
			t.Fatalf("winner = (%q, %q), want (peer-relay, amp-direct-wan)", w.kind, w.relayName)
		}
		if got := punchCalls.Load(); got != 0 {
			t.Fatalf("StartPunch called %d times, want 0", got)
		}
	})
}

func TestStageWindowsExitImmediatelyWhenAllProbesFail(t *testing.T) {
	t.Parallel()

	t.Run("headStart_exits_on_all_lan_fail", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg:  Config{Target: "x", Log: io.Discard, HeadStart: 5 * time.Second, DisablePeerRelay: true},
			tlsx: &tls.Config{},
			dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
				return nil, errors.New("fast fail")
			},
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, p)
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; headStart (5s) should exit immediately when all LAN probes fail", d)
		}
	})

	t.Run("wanWindow_exits_on_all_wan_fail", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg:  Config{Target: "x", Log: io.Discard, HeadStart: 10 * time.Millisecond, WanWindow: 5 * time.Second, DisablePeerRelay: true},
			tlsx: &tls.Config{},
			dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
				return nil, errors.New("fast fail")
			},
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		p := peer{wan: true, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, p)
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; wanWindow (5s) should exit immediately when all WAN probes fail", d)
		}
	})

	t.Run("holdPeerRelay_exits_on_all_peer_relay_fail", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(link.RelayOffer{
					Name:          "r-fail",
					VNI:           520,
					Token:         "bind-fail",
					TargetHostKey: authKeyLine(t, key),
					PunchToken:    "tok-fail",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			HeadStart:       10 * time.Millisecond,
			PeerRelayWindow: 5 * time.Second,
		}, tr)
		r.dialFn = func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
			return nil, errors.New("fast peer-relay fail")
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; holdPeerRelay (5s) should exit immediately when all peer-relay probes fail", d)
		}
	})
}

func TestRelayFirstTrackCCarryoverAndNoDoubleUpgradeWait(t *testing.T) {
	t.Parallel()

	t.Run("track_c_carries_over_after_fast_central_relay_win", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 150*time.Millisecond)
		ampNode := startTestNode(t, testHostKey(t), "tok-amp-carry", func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		var streamCalls atomic.Int32
		releaseAMP := make(chan struct{})
		tr := &stubRelayTransport{
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				streamCalls.Add(1)
				select {
				case <-releaseAMP:
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				onOffer(link.RelayOffer{
					Name:          "amp-carry",
					Amp:           true,
					VNI:           530,
					Token:         "bind-carry",
					TargetHostKey: ampNode.HostKeyLine,
					PunchToken:    "tok-amp-carry",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: ampNode.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}
		routes := make(chan link.Route, 8)
		r := newPeerRelayRunner(t, Config{
			Target:             "x",
			HeadStart:          10 * time.Millisecond,
			CarryoverTimeout:   3 * time.Second,
			CarryoverSwapDelay: -1,
			UpgradeDelay:       30 * time.Second,
			OnRoute:            func(rt link.Route) { routes <- rt },
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		}, tr)
		r.resumeMode = true

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, carry, err := r.relayFirstRace(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("relayFirstRace = (%+v, %v), want relay winner", w, err)
		}
		if carry == nil {
			t.Fatal("carry = nil, want non-nil carry for Track C peer-relay carryover")
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		// Release AMP offer AFTER Track A already won: Track C must stay alive
		// under dt.ctx and deliver onto carry without a second RelayStream.
		close(releaseAMP)
		r.carryoverSwap(ctx, cl, carry)

		if r.currentTier() != pathPeerRelay {
			t.Fatalf("tier = %v, want pathPeerRelay (Track C carryover)", r.currentTier())
		}
		if got := r.pathCtrl.activePeerRelayName(); got != "amp-carry" {
			t.Fatalf("activePeerRelayName = %q, want amp-carry", got)
		}
		if got := streamCalls.Load(); got != 1 {
			t.Fatalf("RelayStream calls = %d, want 1 (no duplicate signaling)", got)
		}
	})

	t.Run("upgrade_delay_subtracts_carryover_elapsed_no_4s_stacking", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		probed := make(chan struct{}, 2)
		r := newPeerRelayRunner(t, Config{
			Target:           "x",
			DisablePeerRelay: true,
			UpgradeDelay:     2 * time.Second,
			UpgradeWindow:    500 * time.Millisecond,
			learnPeer: func(context.Context) (peer, error) {
				select {
				case probed <- struct{}{}:
				default:
				}
				return peer{}, errors.New("no direct")
			},
		}, newPRTransport(link.RelayResp{Error: "no peer relay"}, 0))
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.setPathTier(pathRelay)

		carry := make(chan *winner)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := r.startUpgradeWithCarry(ctx, cl, carry)

		// Simulate carryover running for 2s (DefaultCarryoverTimeout) and closing empty.
		clock.Advance(2 * time.Second)
		close(carry)

		// upgradeLoop must subtract the 2s elapsed during carryover from its
		// 2s UpgradeDelay (delay == 0) and probe immediately without advancing
		// the clock another 2s (= 4s total).
		select {
		case <-probed:
		case <-time.After(3 * time.Second):
			t.Fatal("upgradeLoop did not probe immediately after 2s carryover elapsed")
		}
		cancel()
		<-done
	})
}

// ── AC 2: In-race peer-relay RTT gating & post-rejection cooldown ────────────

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

// ── AC 3: Single handshake packet loss (PacketsLost == 1) is not fatal ──────

func TestSingleHandshakeLossNotFatal(t *testing.T) {
	t.Parallel()

	t.Run("runRace_does_not_stall_on_single_packet_loss", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		node := startTestNode(t, key, "", echoBackend)

		var dropCount atomic.Int32
		r := &runner{
			cfg: Config{
				Target:           "x",
				Log:              io.Discard,
				HeadStart:        200 * time.Millisecond,
				LossyGraceWindow: 5 * time.Second, // huge; must NOT be waited on single loss
				startRelayFn: func(ctx context.Context, _ chan<- *winner) {
					<-ctx.Done()
				},
			},
			transport:   newPRTransport(link.RelayResp{Error: "no peer relay"}, 0),
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
					if err != nil {
						return nil, err
					}
					return &dropPacketConn{
						PacketConn: pc,
						dropFn: func(_ int64, _ net.Addr) bool {
							// Drop exactly 1 Initial packet -> real PacketsLost == 1.
							return dropCount.Add(1) == 1
						},
					}, nil
				},
			},
		}
		if err := r.initUDP(context.Background(), &r.waiter); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.shutdownUDP)
		r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

		p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: false})
		elapsed := time.Since(start)
		if err != nil || w == nil {
			t.Fatalf("runRace = (%v, %v), want direct winner", w, err)
		}
		defer w.close()
		if w.kind != "direct" {
			t.Fatalf("winner.kind = %q, want direct", w.kind)
		}
		if w.handshakeLost != 1 {
			t.Fatalf("handshakeLost = %d, want 1", w.handshakeLost)
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("single handshake loss took %s; must not stall for LossyGraceWindow (5s)", elapsed)
		}
	})

	t.Run("carryoverSwap_accepts_single_handshake_loss_when_reattach_is_clean", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 120*time.Millisecond)
		key := testHostKey(t)
		node := startTestNode(t, key, "", func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		qtr := &quic.Transport{Conn: rawPC}
		t.Cleanup(func() {
			_ = qtr.Close()
			_ = rawPC.Close()
		})
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		qconn, err := qtr.Dial(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0), quicConfig())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		st, err := qconn.OpenStreamSync(dctx)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		qp := &quicPipe{st: st, conn: qconn}
		t.Cleanup(func() { _ = qp.Close() })

		r := &runner{
			cfg:         Config{Log: io.Discard, CarryoverSwapDelay: -1},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		carry := make(chan *winner, 1)
		carry <- &winner{
			kind:          "direct-wan",
			rw:            qp,
			rtt:           5 * time.Millisecond,
			handshakeLost: 1, // single pre-pinhole PTO
		}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		if r.currentTier() != pathDirect {
			t.Fatalf("tier = %v, want pathDirect (single handshakeLost==1 with clean reattach must succeed)", r.currentTier())
		}
	})
}

// ── AC 4: Offline-relay survival fallbacks against real listener.Listener ───

func TestOfflineRelayRedialAgainstRealListener(t *testing.T) {
	t.Parallel()

	startRealListener := func(t *testing.T, key ed25519.PrivateKey, room string) *listener.Listener {
		t.Helper()
		dl, err := listener.New(listener.Config{
			HostKey:     key,
			Stun:        listener.StunConfig{Primary: "off"},
			DisableMDNS: true,
			Log:         io.Discard,
			OnStream: func(_ context.Context, c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			},
		})
		if err != nil {
			t.Fatalf("listener.New: %v", err)
		}
		if room != "" {
			dl.SetRoom(room, "node")
		}
		dlCtx, dlCancel := context.WithCancel(context.Background())
		go dl.Start(dlCtx)
		t.Cleanup(func() {
			dlCancel()
			_ = dl.Close()
		})
		return dl
	}

	t.Run("redialKnownDirect_uses_ticket_SNI_across_srflx_during_relay_outage", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, "")
		cacheStore := newMemCacheStore()

		// 1. Mint a real TLS 1.3 session ticket into cacheStore via a registered punch token.
		const seedTok = "seed-offline-ticket-tok"
		dl.HandlePunch(context.Background(), link.PunchReq{Token: seedTok})
		seeder := newPeerRelayRunner(t, Config{Target: "x", Cache: cacheStore}, newFailingRelayTransport())
		seeder.resumeMode = true
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
		wSeed, err := seeder.dialWinner(seedCtx, link.Candidate{Type: "host", Host: "127.0.0.1", Port: dl.Port()}, "direct", seedTok, pinTLSDirectCached(pub, seedTok, link.DirectFlagResume, seeder.ticketCacheFor(pub)), nil, false)
		seedCancel()
		if err != nil {
			t.Fatalf("seed dial: %v", err)
		}
		// Wait briefly for NewSessionTicket to land in cacheStore.
		eventually(t, 2*time.Second, "TLS session ticket cached", func() bool {
			return seeder.ticketCacheFor(pub).hasTicket()
		})
		wSeed.close()

		// 2. Now relay is completely offline (NO punch token registered on listener).
		//    lastPeer holds an srflx candidate with p.token == "".
		r := newPeerRelayRunner(t, Config{
			Target:        "offline-node.tunn",
			Cache:         cacheStore,
			UpgradeWindow: 3 * time.Second,
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.token = newToken() // unregistered random token!
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			wan:     true,
			cands:   []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, ok, err := r.redialKnownDirect(ctx, ctx)
		if err != nil || !ok || conn == nil {
			t.Fatalf("redialKnownDirect = (conn=%v, ok=%v, err=%v), want live direct conn via ticket SNI", conn, ok, err)
		}
		defer conn.Close()
		if r.currentRouteKind() != "direct-wan" {
			t.Fatalf("routeKind = %q, want direct-wan", r.currentRouteKind())
		}
	})

	t.Run("redialWithReason_uses_LANAuthToken_when_no_ticket_and_relay_offline", func(t *testing.T) {
		t.Parallel()
		const room = "offline-lan-room-test"
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, room)

		r := newPeerRelayRunner(t, Config{
			Target:        "offline-lan.tunn",
			Room:          room,
			Disable0RTT:   true, // no ticket cache
			HeadStart:     100 * time.Millisecond,
			UpgradeWindow: 3 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{}, errors.New("relay offline")
			},
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := r.redialWithReason(ctx, nil)
		if err != nil || conn == nil {
			t.Fatalf("redialWithReason = (%v, %v), want live LAN conn via LANAuthToken", conn, err)
		}
		defer conn.Close()
		if r.currentRouteKind() != "direct" {
			t.Fatalf("routeKind = %q, want direct", r.currentRouteKind())
		}
	})

	t.Run("runIsolatedProbe_uses_ticket_SNI_when_falling_back_to_lastPeer", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, "")
		cacheStore := newMemCacheStore()

		const seedTok = "seed-iso-ticket-tok"
		dl.HandlePunch(context.Background(), link.PunchReq{Token: seedTok})
		seeder := newPeerRelayRunner(t, Config{Target: "x", Cache: cacheStore}, newFailingRelayTransport())
		seeder.resumeMode = true
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
		wSeed, err := seeder.dialWinner(seedCtx, link.Candidate{Type: "host", Host: "127.0.0.1", Port: dl.Port()}, "direct", seedTok, pinTLSDirectCached(pub, seedTok, link.DirectFlagResume, seeder.ticketCacheFor(pub)), nil, false)
		seedCancel()
		if err != nil {
			t.Fatalf("seed dial: %v", err)
		}
		eventually(t, 2*time.Second, "TLS session ticket cached", func() bool {
			return seeder.ticketCacheFor(pub).hasTicket()
		})
		wSeed.close()

		r := newPeerRelayRunner(t, Config{
			Target:        "offline-probe.tunn",
			Cache:         cacheStore,
			UpgradeWindow: 3 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{}, errors.New("relay offline")
			},
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, err := r.runIsolatedProbe(ctx, isolatedProbeOpts{
			buildRaceOpts: func() raceOpts {
				return raceOpts{allowRelay: false, allowPeerRelay: false}
			},
		})
		if err != nil || w == nil {
			t.Fatalf("runIsolatedProbe = (%v, %v), want live direct winner via ticket SNI", w, err)
		}
		defer w.close()
		if w.kind != "direct" {
			t.Fatalf("winner.kind = %q, want direct", w.kind)
		}
	})
}

// ── AC 5: Exit port-hop fail cooldown, peer-relay roam, directHold, srflx hygiene, concurrent degrade, wake pool retire ──

func TestExitConnFailedPortHopDoesNotImpose60sCooldown(t *testing.T) {
	t.Parallel()

	t.Run("gate_rejected_hop_retries_in_short_cooldown_not_60s", func(t *testing.T) {
		t.Parallel()
		pool := &exitSockPool{}
		ec, stopSrv := dialTrackedExitDirect(t, "exit-short-fail-cd-12", pool, 2*time.Second)
		defer stopSrv()
		defer ec.Close()

		clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
		gateCh := make(chan struct{}, 4)
		exhaustedCh := make(chan struct{}, 2)

		ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
			EnablePortHop:           true,
			PortHopInterval:         5 * time.Millisecond,
			PortHopCooldown:         60 * time.Second,
			PortHopMaxHops:          2,
			CloseOnPortHopExhausted: true,
			OnPortHopExhausted:      func(time.Duration, float64) { exhaustedCh <- struct{}{} },
			statsFn:                 stats.stats,
			nowFn:                   clk.Now,
			portHopGateFn: func(time.Duration, time.Duration, float64) bool {
				gateCh <- struct{}{}
				return false
			},
		})

		// Hop #1 gate-rejected.
		select {
		case <-gateCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hop #1")
		}
		// Wait until StartAutoMigrate finishes processing hop #1 outcome (ticks
		// resume once inFlight==false and portHopCooldownUntil is armed at t0).
		ticksAfterHop1 := stats.ticks.Load()
		eventually(t, 2*time.Second, "post-hop1 ticks", func() bool {
			return stats.ticks.Load() >= ticksAfterHop1+2
		})

		// Advance clock by only 4s (<< 60s PortHopCooldown): hop #2 MUST run and exhaust!
		clk.Advance(defaultPortHopFailCooldown + time.Second)
		select {
		case <-gateCh:
		case <-time.After(3 * time.Second):
			t.Fatal("hop #2 did not retry after short fail cooldown (stalled behind 60s cooldown)")
		}
		select {
		case <-exhaustedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("OnPortHopExhausted did not fire after hop #2 rejection")
		}
		select {
		case <-ec.Conn.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("ExitConn was not closed after exhaustion")
		}
	})

	t.Run("transport_error_hop_exhausts_immediately_without_cooldown", func(t *testing.T) {
		t.Parallel()
		pool := &exitSockPool{}
		ec, stopSrv := dialTrackedExitDirect(t, "exit-err-exhaust-1234", pool, 150*time.Millisecond)
		defer stopSrv()
		defer ec.Close()

		ec.newSocket = func() (net.PacketConn, error) {
			return nil, errors.New("simulated bind failure")
		}
		stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
		exhaustedCh := make(chan struct{}, 2)

		ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
			EnablePortHop:           true,
			PortHopInterval:         5 * time.Millisecond,
			PortHopCooldown:         60 * time.Second,
			PortHopMaxHops:          2,
			CloseOnPortHopExhausted: true,
			OnPortHopExhausted:      func(time.Duration, float64) { exhaustedCh <- struct{}{} },
			statsFn:                 stats.stats,
		})

		select {
		case <-exhaustedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("transport-error hop #1 did not exhaust immediately")
		}
		select {
		case <-ec.Conn.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("ExitConn was not closed on transport-error hop exhaustion")
		}
	})
}

func TestExitConnPeerRelayReactsImmediatelyToRoamCh(t *testing.T) {
	t.Parallel()
	const tok = "exit-pr-roam-tok"
	targetKey := testHostKey(t)
	relayPort, _ := startFakeExitGeneveRelay(t, targetKey, tok)

	rt := newNoRelayTransport()
	rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
		onOffer(link.RelayOffer{
			Name:          "amp-roam-1",
			VNI:           650,
			Token:         "bind-roam-1",
			TargetHostKey: authKeyLine(t, targetKey),
			PunchToken:    tok,
			Amp:           true,
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
		})
		return link.RelayResp{OK: true}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ec, err := DialExitQUIC(ctx, Config{
		Target:         "exit-pr-roam.tunn",
		StunPrimary:    "off",
		PeerRelayOnly:  true,
		RelayTransport: rt,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC: %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" {
		t.Fatalf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.ClosedByRoam() {
		t.Fatal("ClosedByRoam() = true before roam")
	}

	roamCh := make(chan link.NetChange, 1)
	failedCh := make(chan error, 1)
	var portHopStatsCalled atomic.Int32
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		EnablePortHop:   true, // must be ignored on peer-relay
		PortHopInterval: 5 * time.Millisecond,
		CloseOnRoamFail: true,
		OnFailed:        func(err error) { failedCh <- err },
		statsFn: func() quic.ConnectionStats {
			portHopStatsCalled.Add(1)
			return quic.ConnectionStats{}
		},
	})

	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "wifi->5g"}
	select {
	case err := <-failedCh:
		if err == nil {
			t.Fatal("OnFailed got nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer-relay ExitConn did not trigger OnFailed on RoamCh")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("peer-relay ExitConn did not close immediately on RoamCh")
	}
	if !ec.ClosedByRoam() {
		t.Fatal("ClosedByRoam() = false after roam close, want true")
	}
	if got := portHopStatsCalled.Load(); got != 0 {
		t.Fatalf("port-hop statsFn called %d times on peer-relay ExitConn, want 0", got)
	}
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

func TestProbeDowngradePeerRelayNeverCopiesParentSRFLX(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		gotCands []link.Candidate
	)
	tr := &stubRelayTransport{
		RelayStreamFn: func(_ context.Context, req link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
			mu.Lock()
			gotCands = append([]link.Candidate(nil), req.Candidates...)
			mu.Unlock()
			return link.RelayResp{OK: true}, nil
		},
	}

	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		StunPrimary:   "off",
		UpgradeWindow: 500 * time.Millisecond,
	}, tr)
	r.srflx = &link.Candidate{Type: "srflx", Host: "198.51.100.42", Port: 54321}
	r.srflx6 = &link.Candidate{Type: "srflx", Host: "2001:db8::42", Port: 54321}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = r.probeDowngradePeerRelay(ctx)

	mu.Lock()
	cands := append([]link.Candidate(nil), gotCands...)
	mu.Unlock()
	for _, c := range cands {
		if c.Host == "198.51.100.42" || c.Host == "2001:db8::42" || c.Port == 54321 {
			t.Fatalf("probeDowngradePeerRelay advertised parent socket srflx candidate %+v on fresh ephemeral socket", c)
		}
	}
}

func TestDirectDegradeConcurrentStagesAvoidSerialStacking(t *testing.T) {
	t.Parallel()
	// Live degraded direct path (~520ms RTT).
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)

	// Blackholed alt-direct candidate + blackholed peer-relay offer + live central relay.
	// With UpgradeWindow=3s, serial execution would stack 3s (alt-direct) + 3s (peer-relay) = 6s+;
	// concurrent head-start recovery must fall back to central relay in ~1.2-2.0s.
	bhDirect, _ := startCountingUDPListener(t)
	bhRelay, _ := startCountingUDPListener(t)
	tr := newPRTransport(link.RelayResp{
		OK: true,
		Relays: []link.RelayOffer{{
			Name:          "bh-relay",
			VNI:           701,
			Token:         "bind-bh",
			TargetHostKey: authKeyLine(t, key),
			PunchToken:    "tok-bh",
			Candidates:    []link.Candidate{{Type: "host", Host: bhRelay.IP.String(), Port: bhRelay.Port}},
		}},
	}, 0)

	var relayDials atomic.Int32
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        3 * time.Second,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: 1}, // degraded remote (skipped)
					{Type: "host", Host: bhDirect.IP.String(), Port: bhDirect.Port},
				},
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	res := r.handleDirectHealth(ctx, cl)
	elapsed := time.Since(start)
	if res != directHealthDowngraded {
		t.Fatalf("handleDirectHealth = %v, want directHealthDowngraded", res)
	}
	if r.currentTier() != pathRelay {
		t.Fatalf("tier = %v, want pathRelay", r.currentTier())
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("degrade recovery took %s; concurrent stages should not stack serially (>= 3s)", elapsed)
	}
}

func TestPeerRelayNotBannedDuringMinDwell(t *testing.T) {
	t.Parallel()

	t.Run("probeUpgradeOpts_in_race_MinDwell_rejection_does_not_ban_faster_relay", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		fastSim := startSimV3(t, key, "tok-dwell-fast", true, 2*time.Millisecond, 5*time.Second, echoBackend, nil)

		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(link.RelayOffer{
					Name:          "r-fast-dwell",
					VNI:           611,
					Token:         "bind-fast-dwell",
					TargetHostKey: authKeyLine(t, key),
					PunchToken:    "tok-dwell-fast",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: fastSim.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 2 * time.Second,
			learnPeer:     func(context.Context) (peer, error) { return peer{hostPub: key.Public().(ed25519.PublicKey)}, nil },
		}, tr)
		r.now = clock.Now
		// Simulate carryoverSwap committing r-cur at t=0, then probing at t=1s (< MinDwell=5s).
		r.pathCtrl.commitSwap(&winner{kind: "peer-relay", relayName: "r-cur"}, clock.Now())
		clock.Advance(time.Second)

		r.dialFn = func(ctx context.Context, _ net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fastSim.Port}, tlsCfg, qc)
		}

		const curRTT = 120 * time.Millisecond
		accept := func(w *winner) bool {
			return r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    tierForKind(w.kind),
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.isHandshakeLossy(),
			}, curRTT, true, r.minDwell(), r.clockNow())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, _ := r.probeUpgradeOpts(ctx, true, accept)
		if w != nil {
			w.close()
			t.Fatalf("probeUpgradeOpts unexpectedly accepted winner %+v during MinDwell", w)
		}
		if r.pathCtrl.isPeerRelayRejected("r-fast-dwell", clock.Now()) {
			t.Fatal("r-fast-dwell was falsely banned in rejectedPeerRelays during MinDwell")
		}
	})

	t.Run("upgradeLoopFrom_after_carryover_peer_relay_waits_out_MinDwell_without_banning_faster_relay", func(t *testing.T) {
		t.Parallel()
		// Give the initial central relay (~360ms) and carryover peer relay r-init
		// (~240ms) ample separation both from each other (for carryover gain) and
		// from loopback r-fast (for lateral peer-relay gain under loaded Windows
		// CI runners where loopback QUIC RTT can briefly spike >100ms), while
		// keeping r-init comfortably below DirectDegradeHardRTT (500ms) so
		// MinDwell remains enforced.
		cl, mgr := loopbackResumeClientDelayed(t, 180*time.Millisecond)
		fastNode := startTestNode(t, testHostKey(t), "tok-pr-fast", func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		var (
			mu         sync.Mutex
			probeCalls atomic.Int32
			excludes   [][]string
			logBuf     bufWriter
		)
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("dial debug log:\n%s", logBuf.String())
			}
		})
		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				probeCalls.Add(1)
				mu.Lock()
				excludes = append(excludes, append([]string(nil), req.Exclude...))
				mu.Unlock()
				onOffer(peerRelayOffer("r-fast", "tok-pr-fast", fastNode))
				return link.RelayResp{OK: true}, nil
			},
		}

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:             "x",
			LANDialTimeout:     3 * time.Second,
			UpgradeDelay:       2 * time.Second,
			UpgradeWindow:      5 * time.Second,
			UpgradeCooldown:    30 * time.Second,
			UpgradeBackoff:     []time.Duration{30 * time.Second},
			CarryoverSwapDelay: 1500 * time.Millisecond,
			Log:                &logBuf,
			Debug:              true,
			learnPeer:          func(context.Context) (peer, error) { return peer{}, nil },
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		// Wire an initial peer-relay carryover winner (r-init, ~240ms RTT).
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		initConn, initSrv := net.Pipe()
		go func() {
			_ = mgr.Serve(&slowConn{Conn: initSrv, d: 120 * time.Millisecond})
		}()
		carry := make(chan *winner, 1)
		carry <- &winner{kind: "peer-relay", relayName: "r-init", rw: pipeDuplexResume{initConn}, rtt: 240 * time.Millisecond}

		done := r.startUpgradeWithCarry(ctx, cl, carry)

		// Carryover swaps to r-init at t=1.5s (setting tierChangedAt = 1.5s).
		clock.WaitForDuration(t, 1500*time.Millisecond)
		clock.Advance(1500 * time.Millisecond)
		eventually(t, 5*time.Second, "carryover swap to r-init", func() bool {
			return r.currentTier() == pathPeerRelay && r.pathCtrl.activePeerRelayName() == "r-init"
		})
		// Close carry at t=2.0s (matching DefaultCarryoverTimeout = 2.0s).
		clock.Advance(500 * time.Millisecond)
		close(carry)

		// upgradeLoopFrom must NOT probe immediately at t=2.0s; it waits its
		// initial UpgradeDelay (2s -> t=4.0s), then sees dwellRemaining (2.5s -> t=6.5s)
		// and waits out MinDwell without probing or banning r-fast.
		clock.WaitForDuration(t, 2*time.Second)
		clock.Advance(2 * time.Second)
		clock.WaitForDuration(t, 2500*time.Millisecond)
		if got := probeCalls.Load(); got != 0 {
			t.Fatalf("RelayStream calls during MinDwell = %d, want 0", got)
		}
		if r.pathCtrl.isPeerRelayRejected("r-fast", clock.Now()) {
			t.Fatal("r-fast was falsely marked rejected during MinDwell")
		}

		// Once MinDwell expires (t=6.5s), upgradeLoop probes and switches to r-fast.
		clock.Advance(2500 * time.Millisecond)
		eventually(t, 6*time.Second, "lateral upgrade to r-fast after MinDwell", func() bool {
			return r.pathCtrl.activePeerRelayName() == "r-fast"
		})
		cancel()
		<-done

		if r.pathCtrl.isPeerRelayRejected("r-fast", clock.Now()) {
			t.Fatal("r-fast should not be in rejectedPeerRelays")
		}
		mu.Lock()
		defer mu.Unlock()
		for i, ex := range excludes {
			for _, name := range ex {
				if name == "r-fast" {
					t.Fatalf("probe %d excluded r-fast: %v", i, ex)
				}
			}
		}
	})

	t.Run("canSwitchToDetailed_distinguishes_MinDwell_from_RTT_rejection", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_700_000_000, 0)
		pc := &pathController{}
		pc.commitSwap(&winner{kind: "peer-relay", relayName: "r-cur"}, now)

		// Faster healthy peer relay during MinDwell -> rejected with dwellBlocked=true.
		ok, dwellBlocked := pc.canSwitchToDetailed(
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 10 * time.Millisecond},
			100*time.Millisecond, true, 0, 5*time.Second, now.Add(time.Second),
		)
		if ok || !dwellBlocked {
			t.Fatalf("canSwitchToDetailed(fast during MinDwell) = (%v, %v), want (false, true)", ok, dwellBlocked)
		}

		// After MinDwell expires, slow peer relay -> rejected with dwellBlocked=false.
		ok, dwellBlocked = pc.canSwitchToDetailed(
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 150 * time.Millisecond},
			100*time.Millisecond, true, 0, 5*time.Second, now.Add(6*time.Second),
		)
		if ok || dwellBlocked {
			t.Fatalf("canSwitchToDetailed(slow after MinDwell) = (%v, %v), want (false, false)", ok, dwellBlocked)
		}
	})
}

func TestProbePeerRelayDegradeNoDuplicateCentralRelayProbe(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)
	var relayCalls atomic.Int32
	tr := &stubRelayTransport{
		RelayStreamFn: func(_ context.Context, _ link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
			return link.RelayResp{OK: true}, nil
		},
	}
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 400 * time.Millisecond,
		learnPeer: func(context.Context) (peer, error) {
			return peer{}, errors.New("no direct")
		},
		startRelayFn: func(_ context.Context, _ chan<- *winner) {
			relayCalls.Add(1)
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathPeerRelay)
	r.setRouteKind("peer-relay")
	r.pathCtrl.setActivePeerRelay("r-deg")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	info := directDegradeInfo{
		rtt:       650 * time.Millisecond,
		healthGen: 0,
		roamEpoch: r.pathCtrl.currentRoamEpoch(),
	}
	if r.probePeerRelayDegrade(ctx, cl, info) {
		t.Fatal("probePeerRelayDegrade = true, want false when all recovery stages fail")
	}
	if got := relayCalls.Load(); got != 1 {
		t.Fatalf("central relay probe count = %d, want 1 (must not re-probe after concurrent stage returned nil)", got)
	}
}

func TestDegradeHeadStartClampedToThirdOfBudget(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{UpgradeWindow: 900 * time.Millisecond}}
	if got := r.degradeHeadStart(degradeAltDirectHeadStart, 900*time.Millisecond); got != 300*time.Millisecond {
		t.Fatalf("degradeHeadStart(alt, 900ms) = %s, want 300ms", got)
	}
	if got := r.degradeHeadStart(degradePeerRelayHeadStart, 900*time.Millisecond); got != 300*time.Millisecond {
		t.Fatalf("degradeHeadStart(pr, 900ms) = %s, want 300ms", got)
	}
	if got := r.degradeHeadStart(degradeAltDirectHeadStart, 4*time.Second); got != degradeAltDirectHeadStart {
		t.Fatalf("degradeHeadStart(alt, 4s) = %s, want %s", got, degradeAltDirectHeadStart)
	}
}
