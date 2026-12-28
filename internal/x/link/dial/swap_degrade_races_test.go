package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// trackedDuplex wraps a net.Conn as a duplex and records Close calls.
type trackedDuplex struct {
	net.Conn
	closed atomic.Bool
}

func (d *trackedDuplex) Close() error {
	d.closed.Store(true)
	return d.Conn.Close()
}

func (d *trackedDuplex) CloseWrite() error {
	if cw, ok := d.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// ── B10: Atomic swap commit inside SwapTransportIf beforeAttach ──────────────

func TestB10AtomicSwapCommitBeforeAttach(t *testing.T) {
	t.Parallel()

	t.Run("carryoverSwap", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClient(t)

		r := &runner{
			cfg: Config{
				Log:                io.Discard,
				CarryoverSwapDelay: -1,
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		var (
			sawTier      atomic.Int32
			sawRouteKind atomic.Value
			swapSeen     = make(chan struct{})
			initialSeen  atomic.Bool
		)
		cl.OnTransport(func(up bool) {
			if !up {
				return
			}
			if !initialSeen.Swap(true) {
				return
			}
			// Must already be committed by beforeAttach before OnTransport(true).
			sawTier.Store(int32(r.currentTier()))
			sawRouteKind.Store(r.currentRouteKind())
			select {
			case <-swapSeen:
			default:
				close(swapSeen)
			}
		})
		defer cl.OnTransport(nil)

		c1, s1 := net.Pipe()
		go func() {
			if err := mgr.Serve(s1); err != nil {
				_ = s1.Close()
			}
		}()
		carry := make(chan *winner, 1)
		carry <- &winner{kind: "direct-wan", rw: &trackedDuplex{Conn: c1}, rtt: 5 * time.Millisecond}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		select {
		case <-swapSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("OnTransport(true) did not fire for carryoverSwap")
		}
		if got := pathTier(sawTier.Load()); got != pathDirect {
			t.Fatalf("tier inside OnTransport(true) = %v, want pathDirect", got)
		}
		if got, _ := sawRouteKind.Load().(string); got != "direct-wan" {
			t.Fatalf("routeKind inside OnTransport(true) = %q, want direct-wan", got)
		}
	})

	t.Run("trySwapDowngrade", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClient(t)

		r := &runner{
			cfg:         Config{Log: io.Discard},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		// Install a dummy activeDirect pipe so we can verify clearActiveDirect
		// ran inside beforeAttach before OnTransport(true).
		dummyQP := &quicPipe{}
		r.activeDirect.Store(dummyQP)

		var (
			sawTier      atomic.Int32
			sawRouteKind atomic.Value
			sawDirectNil atomic.Bool
			swapSeen     = make(chan struct{})
			initialSeen  atomic.Bool
		)
		cl.OnTransport(func(up bool) {
			if !up {
				return
			}
			if !initialSeen.Swap(true) {
				return
			}
			sawTier.Store(int32(r.currentTier()))
			sawRouteKind.Store(r.currentRouteKind())
			sawDirectNil.Store(r.currentDirectPipe() == nil)
			select {
			case <-swapSeen:
			default:
				close(swapSeen)
			}
		})
		defer cl.OnTransport(nil)

		c1, s1 := net.Pipe()
		go func() {
			if err := mgr.Serve(s1); err != nil {
				_ = s1.Close()
			}
		}()

		info := directDegradeInfo{
			rtt:       600 * time.Millisecond,
			healthGen: r.directHealthGen(),
			roamEpoch: r.pathCtrl.currentRoamEpoch(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if !r.trySwapDowngrade(ctx, cl, &winner{kind: "relay", rw: &trackedDuplex{Conn: c1}, rtt: 5 * time.Millisecond}, info) {
			t.Fatal("trySwapDowngrade returned false, want true")
		}

		select {
		case <-swapSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("OnTransport(true) did not fire for trySwapDowngrade")
		}
		if got := pathTier(sawTier.Load()); got != pathRelay {
			t.Fatalf("tier inside OnTransport(true) = %v, want pathRelay", got)
		}
		if got, _ := sawRouteKind.Load().(string); got != "relay" {
			t.Fatalf("routeKind inside OnTransport(true) = %q, want relay", got)
		}
		if !sawDirectNil.Load() {
			t.Fatal("activeDirect was not cleared inside beforeAttach before OnTransport(true)")
		}
	})

	t.Run("upgradeLoop-does-not-clobber-subsequent-redial", func(t *testing.T) {
		t.Parallel()
		// 100ms one-way delay (~200ms relay RTT) keeps the relay slower than a
		// loopback QUIC handshake even under heavy -race scheduling jitter,
		// while UpgradeBackoff avoids a 30s sleep on any transient probe miss.
		cl, mgr := loopbackResumeClientDelayed(t, 100*time.Millisecond)
		key := testHostKey(t)
		node := startTestNode(t, key, "", func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		})
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 50 * time.Millisecond,
			UpgradeDelay:    10 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			UpgradeCooldown: 50 * time.Millisecond,
			UpgradeBackoff:  []time.Duration{20 * time.Millisecond},
		}, tr)
		r.resumeMode = true
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")
		r.cfg.learnPeer = func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
			}, nil
		}

		var (
			sawTierBeforeRedial atomic.Int32
			sawDirectNonNil     atomic.Bool
			redialCommitted     = make(chan struct{})
			initialSeen         atomic.Bool
		)
		cl.OnTransport(func(up bool) {
			if !up {
				return
			}
			if !initialSeen.Swap(true) {
				return
			}
			// Verify beforeAttach already committed pathDirect + activeDirect,
			// then immediately simulate a subsequent redial committing pathRelay.
			sawTierBeforeRedial.Store(int32(r.currentTier()))
			sawDirectNonNil.Store(r.currentDirectPipe() != nil)
			r.pathCtrl.commitRedial(&winner{kind: "relay"}, false, r.clockNow())
			r.clearActiveDirect()
			select {
			case <-redialCommitted:
			default:
				close(redialCommitted)
			}
		})
		defer cl.OnTransport(nil)

		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			r.upgradeLoop(ctx, cl)
		}()

		select {
		case <-redialCommitted:
		case <-time.After(30 * time.Second):
			t.Fatal("upgradeLoop did not complete swap")
		}
		cancel()
		<-loopDone

		if got := pathTier(sawTierBeforeRedial.Load()); got != pathDirect {
			t.Fatalf("tier inside OnTransport(true) = %v, want pathDirect", got)
		}
		if !sawDirectNonNil.Load() {
			t.Fatal("activeDirect was nil inside OnTransport(true)")
		}
		// upgradeLoop must not have clobbered the redial's pathRelay commit after SwapTransportIf returned.
		if got := r.currentTier(); got != pathRelay {
			t.Fatalf("tier after upgradeLoop exit = %v, want pathRelay (must not clobber subsequent redial)", got)
		}
		if got := r.currentRouteKind(); got != "relay" {
			t.Fatalf("routeKind after upgradeLoop exit = %q, want relay", got)
		}
	})
}

// ── B11: Direct degradation guards against concurrent roam/migration ─────────

func TestB11DirectDegradeAbortsOnConcurrentRoamOrMigration(t *testing.T) {
	t.Parallel()

	t.Run("portHop-contended-against-roam-migration-aborts-downgrade", func(t *testing.T) {
		t.Parallel()
		// 300ms one-way delay -> ~600ms RTT (>= DirectDegradeHardRTT) so
		// confirmDirectDegradation confirms degradation cleanly.
		cl, _ := loopbackResumeClientDelayed(t, 300*time.Millisecond)

		var relayDials atomic.Int32
		contendedCh := make(chan struct{}, 1)

		r := &runner{
			cfg: Config{
				Log:                 io.Discard,
				DegradeConfirmDelay: 10 * time.Millisecond,
				UpgradeWindow:       500 * time.Millisecond,
				startRelayFn: func(ctx context.Context, ch chan<- *winner) {
					relayDials.Add(1)
				},
				onActiveMigrate: func(ok bool) {
					if !ok {
						select {
						case contendedCh <- struct{}{}:
						default:
						}
					}
				},
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		// Give r a real direct *quicPipe whose handshake is complete so
		// tryActiveMigrateGateEpoch reaches raceMu.TryLock().
		key := testHostKey(t)
		node := startTestNode(t, key, "tok-b11", echoBackend)
		pc := mustLoopback(t)
		defer pc.Close()
		qtr := &quic.Transport{Conn: pc}
		defer qtr.Close()
		dctx, dcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer dcancel()
		qconn, err := qtr.Dial(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-b11", 0), quicConfig())
		if err != nil {
			t.Fatalf("dial direct: %v", err)
		}
		defer qconn.CloseWithError(0, "")
		st, err := qconn.OpenStreamSync(dctx)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		w := &winner{kind: "direct", rw: &quicPipe{st: st, conn: qconn}, rtt: 10 * time.Millisecond}
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		r.setActiveDirect(w)
		r.observeDirectRTT(600 * time.Millisecond)

		// Hold raceMu to simulate an in-flight roam active migration.
		r.raceMu.Lock()
		go func() {
			<-contendedCh
			// Simulate roam migration succeeding: resetDirectHealth bumps health.gen.
			r.resetDirectHealth(qconn, 15*time.Millisecond, false)
			r.raceMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res := r.handleDirectHealth(ctx, cl)
		if res != directHealthOK {
			t.Fatalf("handleDirectHealth = %v, want directHealthOK (stale degrade must abort)", res)
		}
		if got := relayDials.Load(); got != 0 {
			t.Fatalf("relayDials = %d, want 0 (stale degrade must not probe relay)", got)
		}
		if got := r.portHops.Load(); got != 0 {
			t.Fatalf("portHops = %d, want 0 (contended port hop must not consume budget)", got)
		}
		if got := r.currentTier(); got != pathDirect {
			t.Fatalf("tier = %v, want pathDirect", got)
		}
	})

	t.Run("trySwapDowngrade-rejects-stale-roamEpoch-and-closes-winner", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClient(t)

		r := &runner{
			cfg:         Config{Log: io.Discard},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		r.pathCtrl.initFP("wifi-1")

		info := directDegradeInfo{
			rtt:       600 * time.Millisecond,
			healthGen: r.directHealthGen(),
			roamEpoch: r.pathCtrl.currentRoamEpoch(),
		}

		// Roam bumps roamEpoch before trySwapDowngrade runs.
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     time.Now(),
		}, roamPolicyCfg{})

		c1, s1 := net.Pipe()
		go func() {
			if err := mgr.Serve(s1); err != nil {
				_ = s1.Close()
			}
		}()
		td := &trackedDuplex{Conn: c1}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if r.trySwapDowngrade(ctx, cl, &winner{kind: "relay", rw: td, rtt: 5 * time.Millisecond}, info) {
			t.Fatal("trySwapDowngrade succeeded despite stale roamEpoch")
		}
		if !td.closed.Load() {
			t.Fatal("stale downgrade candidate was not closed")
		}
		if got := r.currentTier(); got != pathDirect {
			t.Fatalf("tier = %v, want pathDirect", got)
		}
	})
}

// warmEarlyTicket starts an earlySim with ticket key tk and one-way delay d,
// performs a 1-RTT warm dial to populate r's ticket cache for key, and returns
// (runner, cache, sim). Callers that need to rotate keys can call sim.close().
func warmEarlyTicket(t *testing.T, key ed25519.PrivateKey, tk [32]byte, d time.Duration, tok string) (*runner, *ticketCache, *earlySim) {
	t.Helper()
	pub := key.Public().(ed25519.PublicKey)
	sim := startEarlySim(t, key, tk, true, d, echoBackend)
	r := earlyRunner(t, d, newMemCacheStore())
	cache := r.ticketCacheFor(pub)
	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
	wWarm, _, err := echoTrip(t, r, cand, tok, pinTLSDirectCached(pub, tok, 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	if sim.awaitUsed(t) {
		t.Fatal("warm dial unexpectedly used 0-RTT")
	}
	waitTicket(t, cache)
	_ = wWarm.rw.Close()
	return r, cache, sim
}

// ── B12: Unadopted / superseded 0-RTT winners never overwrite active route ───

func TestB12UnadoptedAndSuperseded0RTTNeverOverwritesRoute(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 12
	r, cache, sim := warmEarlyTicket(t, key, tk, d, "tok-b12-warm")
	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}

	routes := make(chan link.Route, 8)
	r.cfg.OnRoute = func(rt link.Route) { routes <- rt }

	// (a) Unadopted 0-RTT winner completes handshake: must NOT emit OnRoute or
	// overwrite pathCtrl.routeKind.
	r.setPathTier(pathRelay)
	r.setRouteKind("relay")
	wUnadopted, err := r.dialWinner(ctx5(t), cand, "direct", "tok-b12-unadopted", pinTLSDirectCached(pub, "tok-b12-unadopted", 0, cache), nil, true)
	if err != nil {
		t.Fatalf("unadopted 0-RTT dial: %v", err)
	}
	defer wUnadopted.rw.Close()
	if !wUnadopted.rttPending || wUnadopted.handshakeDone == nil {
		t.Fatal("expected unsettled 0-RTT winner")
	}
	// Trigger echo so server completes handshake.
	setDeadline(t, wUnadopted)
	if _, err := wUnadopted.rw.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-wUnadopted.handshakeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("unadopted 0-RTT handshake did not settle")
	}
	_ = sim.awaitUsed(t)

	select {
	case rt := <-routes:
		t.Fatalf("unadopted 0-RTT winner emitted OnRoute(%+v)", rt)
	case <-time.After(200 * time.Millisecond):
	}
	if got := r.currentRouteKind(); got != "relay" {
		t.Fatalf("routeKind = %q, want relay (unadopted 0-RTT overwrote routeKind)", got)
	}

	// (b) Adopted 0-RTT winner that is superseded by a relay fallback before
	// HandshakeComplete: must NOT emit OnRoute or overwrite routeKind.
	wSuperseded, err := r.dialWinner(ctx5(t), cand, "direct", "tok-b12-superseded", pinTLSDirectCached(pub, "tok-b12-superseded", 0, cache), nil, true)
	if err != nil {
		t.Fatalf("superseded 0-RTT dial: %v", err)
	}
	defer wSuperseded.rw.Close()
	if !wSuperseded.rttPending || wSuperseded.handshakeDone == nil {
		t.Fatal("expected unsettled 0-RTT winner")
	}
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.setActiveDirect(wSuperseded)

	// Immediately supersede with relay before handshake completes.
	r.setPathTier(pathRelay)
	r.setRouteKind("relay")
	r.clearActiveDirect()

	setDeadline(t, wSuperseded)
	if _, err := wSuperseded.rw.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-wSuperseded.handshakeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("superseded 0-RTT handshake did not settle")
	}
	_ = sim.awaitUsed(t)

	select {
	case rt := <-routes:
		t.Fatalf("superseded 0-RTT winner emitted OnRoute(%+v)", rt)
	case <-time.After(200 * time.Millisecond):
	}
	if got := r.currentRouteKind(); got != "relay" {
		t.Fatalf("routeKind = %q, want relay (superseded 0-RTT overwrote routeKind)", got)
	}
}

// ── B13: carryoverSwap roam/kick/tier/hold/gate awareness ───────────────────

func TestB13CarryoverSwapAborts(t *testing.T) {
	t.Parallel()

	newCarryRunner := func(swapDelay time.Duration) *runner {
		r := &runner{
			cfg: Config{
				Log:                io.Discard,
				CarryoverSwapDelay: swapDelay,
				UpgradeCooldown:    10 * time.Second,
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")
		r.pathCtrl.initFP("wifi-1")
		r.carryoverEpoch.Store(r.pathCtrl.currentRoamEpoch())
		r.carryoverEpochSet.Store(true)
		return r
	}

	immediateCases := []struct {
		name     string
		setup    func(r *runner)
		wantTier pathTier
		wantKind string
	}{
		{
			name: "aborts-on-roamEpoch-change",
			setup: func(r *runner) {
				r.pathCtrl.onRoamEvent(roamEvent{
					source: roamSourceNetmon,
					kind:   link.NetChangeIface,
					fp:     "cell-1",
					at:     time.Now(),
				}, roamPolicyCfg{})
			},
			wantTier: pathRelay,
		},
		{
			name: "aborts-when-already-pathDirect",
			setup: func(r *runner) {
				r.setPathTier(pathDirect)
				r.setRouteKind("direct")
			},
			wantTier: pathDirect,
			wantKind: "direct",
		},
		{
			name: "aborts-during-directHoldRemaining",
			setup: func(r *runner) {
				r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})
			},
			wantTier: pathRelay,
		},
	}

	for _, tc := range immediateCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl, _ := loopbackResumeClient(t)
			r := newCarryRunner(-1)
			tc.setup(r)

			c1, s1 := net.Pipe()
			defer s1.Close()
			td := &trackedDuplex{Conn: c1}
			carry := make(chan *winner, 1)
			carry <- &winner{kind: "direct-wan", rw: td, rtt: 5 * time.Millisecond}
			close(carry)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r.carryoverSwap(ctx, cl, carry)

			eventually(t, 2*time.Second, "carryover winner closed", td.closed.Load)
			if got := r.currentTier(); got != tc.wantTier {
				t.Fatalf("tier = %v, want %v", got, tc.wantTier)
			}
			if tc.wantKind != "" {
				if got := r.currentRouteKind(); got != tc.wantKind {
					t.Fatalf("routeKind = %q, want %q", got, tc.wantKind)
				}
			}
		})
	}

	t.Run("aborts-on-upgradeKick-and-requeues", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newCarryRunner(5 * time.Second)
		r.now = clock.Now
		r.newTimer = clock.NewTimer

		c1, s1 := net.Pipe()
		defer s1.Close()
		td := &trackedDuplex{Conn: c1}
		carry := make(chan *winner, 1)
		carry <- &winner{kind: "direct-wan", rw: td, rtt: 5 * time.Millisecond}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.carryoverSwap(ctx, cl, carry)
		}()

		// Wait deterministically until carryoverSwap passes cl.Ready() and arms
		// its swap delay timer before sending upgradeKick.
		clock.WaitForDurationRange(t, time.Millisecond, 5*time.Second)
		r.kickUpgrade()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("carryoverSwap did not abort promptly on upgradeKick")
		}
		if !td.closed.Load() {
			t.Fatal("carryover winner was not closed on upgradeKick")
		}
		// Must have re-queued the kick so upgradeLoop wakes immediately.
		select {
		case <-r.upgradeKick:
		default:
			t.Fatal("upgradeKick was not re-queued for upgradeLoop")
		}
		if got := r.currentTier(); got != pathRelay {
			t.Fatalf("tier = %v, want pathRelay", got)
		}
	})

	t.Run("rejects-slow-candidate-via-SwapTransportIf-gate", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClient(t)
		r := newCarryRunner(-1)

		// Establish a fast live RTT sample on the relay.
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = cl.SampleRTT(sctx)
		scancel()

		// Candidate reports fast dial RTT, but actual SwapTransportIf probeRTT
		// is delayed by 300ms each way (~600ms >= DirectDegradeHardRTT).
		c1, s1 := net.Pipe()
		dc := &slowConn{Conn: c1, d: 300 * time.Millisecond}
		td := &trackedDuplex{Conn: dc}
		go func() {
			if err := mgr.Serve(s1); err != nil {
				_ = s1.Close()
			}
		}()

		carry := make(chan *winner, 1)
		carry <- &winner{kind: "direct-wan", rw: td, rtt: 5 * time.Millisecond}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		if !td.closed.Load() {
			t.Fatal("slow carryover candidate rejected by SwapTransportIf was not closed")
		}
		if got := r.currentTier(); got != pathRelay {
			t.Fatalf("tier = %v, want pathRelay", got)
		}
	})
}

// ── B16: earlyLink non-blocking recovery & prompt close() ────────────────────

func TestB16EarlyLinkCloseDuringRecoveryAndConcurrentIO(t *testing.T) {
	t.Parallel()

	t.Run("close-returns-promptly-during-blocked-recovery", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk1, tk2 [32]byte
		tk1[0] = 21
		tk2[0] = 22

		// Warm ticket against simA.
		r, cache, simA := warmEarlyTicket(t, key, tk1, 0, "tok-b16-a")
		simA.close()

		// Start simB with a rotated ticket key AND MaxIncomingStreams = -1 so
		// 0-RTT is rejected and OpenStreamSync inside earlyLink recovery blocks
		// until canceled by close().
		pcB, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		cert, err := selfSignedCert(key)
		if err != nil {
			t.Fatal(err)
		}
		v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{link.DirectALPN3}, MinVersion: tls.VersionTLS13}
		v3.SetSessionTicketKeys([][32]byte{tk2})
		trB := &quic.Transport{Conn: pcB}
		lnB, err := trB.ListenEarly(&tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
			NextProtos:   []string{link.DirectALPN3},
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				return v3, nil
			},
		}, &quic.Config{Allow0RTT: true, MaxIncomingStreams: -1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = lnB.Close()
			_ = trB.Close()
			_ = pcB.Close()
		})
		go func() {
			for {
				c, err := lnB.Accept(context.Background())
				if err != nil {
					return
				}
				go func(c *quic.Conn) {
					<-c.Context().Done()
				}(c)
			}
		}()

		candB := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: pcB.LocalAddr().(*net.UDPAddr).Port}
		w, err := r.dialWinner(ctx5(t), candB, "direct", "tok-b16-b", pinTLSDirectCached(pub, "tok-b16-b", 0, cache), nil, true)
		if err != nil {
			t.Fatalf("0-RTT dial to simB: %v", err)
		}

		// Write + Read triggers Err0RTTRejected and enters earlyLink recovery,
		// where OpenStreamSync blocks because simB has MaxIncomingStreams = -1.
		_, _ = w.rw.Write([]byte("hello"))
		readDone := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, rerr := w.rw.Read(buf)
			readDone <- rerr
		}()

		// Wait deterministically until runRecovery has acquired the fallback
		// connection and entered OpenStreamSync (where it blocks on MaxIncomingStreams=-1).
		qp := w.rw.(*quicPipe)
		eventually(t, 3*time.Second, "earlyLink recovery to enter OpenStreamSync", func() bool {
			qp.early.mu.Lock()
			defer qp.early.mu.Unlock()
			return qp.early.recoveringConn != nil
		})

		start := time.Now()
		_ = w.rw.Close()
		closeElapsed := time.Since(start)
		// Generous 2s -race budget stays well below earlyRedialTimeout (5s).
		if closeElapsed > 2*time.Second {
			t.Fatalf("earlyLink.close() blocked for %v during recovery; want prompt return (< 2s)", closeElapsed)
		}
		select {
		case rerr := <-readDone:
			if rerr == nil {
				t.Fatal("blocked read succeeded after close; want error")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("blocked read did not unblock promptly after close()")
		}
	})

	t.Run("concurrent-read-write-during-recovery-is-race-clean", func(t *testing.T) {
		t.Parallel()
		const d = 40 * time.Millisecond
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk1, tk2 [32]byte
		tk1[0] = 23
		tk2[0] = 24

		r, cache, simA := warmEarlyTicket(t, key, tk1, d, "tok-b16-c")
		simA.close()

		simB := startEarlySim(t, key, tk2, true, d, echoBackend)
		candB := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: simB.port}
		w, err := r.dialWinner(ctx5(t), candB, "direct", "tok-b16-d", pinTLSDirectCached(pub, "tok-b16-d", 0, cache), nil, true)
		if err != nil {
			t.Fatalf("0-RTT dial: %v", err)
		}
		defer w.rw.Close()
		setDeadline(t, w)

		payload := [][]byte{[]byte("part1-"), []byte("part2-"), []byte("part3\n")}
		var want bytes.Buffer
		for _, p := range payload {
			want.Write(p)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		writeErrCh := make(chan error, 1)
		go func() {
			defer wg.Done()
			for _, p := range payload {
				if _, werr := w.rw.Write(p); werr != nil {
					writeErrCh <- werr
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			writeErrCh <- nil
		}()

		got := make([]byte, want.Len())
		if _, err := io.ReadFull(w.rw, got); err != nil {
			t.Fatalf("ReadFull across 0-RTT rejection recovery: %v", err)
		}
		wg.Wait()
		if werr := <-writeErrCh; werr != nil {
			t.Fatalf("concurrent write error: %v", werr)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("echoed = %q, want %q", got, want.Bytes())
		}
	})
}

// TestRoamPreemptsInFlightUpgradeSwap proves that a network roam (newEpoch)
// immediately cancels an in-flight upgradeLoop SwapTransportIf whose direct
// candidate blackholed after probeRTT succeeded (while holding the live session
// frozen), unfreezing the healthy relay transport without waiting for
// HandshakeTimeout or ProbeTimeout.
func TestRoamPreemptsInFlightUpgradeSwap(t *testing.T) {
	t.Parallel()
	// 100ms one-way relay delay (~200ms RTT) ensures the loopback direct QUIC
	// candidate easily passes the RTT gate in SwapTransportIf.
	// loopbackResumeClientDelayed already attaches an echo handler on mgr.
	cl, _ := loopbackResumeClientDelayed(t, 100*time.Millisecond)

	// Node that answers PING->PONG (so probeRTT succeeds), reads REATTACH
	// (so SwapTransportIf has frozen the live session), and then stalls until
	// the client closes the stream on roam cancellation.
	reattachRead := make(chan struct{})
	candClosed := make(chan struct{})
	var closeOnce sync.Once
	var acceptCount atomic.Int32
	key := testHostKey(t)
	node := startTestNode(t, key, "", func(c net.Conn) {
		defer c.Close()
		if acceptCount.Add(1) > 1 {
			return
		}
		var magic [9]byte
		if _, err := io.ReadFull(c, magic[:]); err != nil {
			return
		}
		var hdr [5]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		// Reply framePong (type 9, len 0).
		if _, err := c.Write([]byte{9, 0, 0, 0, 0}); err != nil {
			return
		}
		// Read frameReattach header (5) + payload (64).
		var reattach [5 + 64]byte
		if _, err := io.ReadFull(c, reattach[:]); err != nil {
			return
		}
		close(reattachRead)
		// Stall until client cancels SwapTransportIf and closes the candidate.
		var drain [1]byte
		_, _ = c.Read(drain[:])
		closeOnce.Do(func() { close(candClosed) })
	})

	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:           "x",
		HeadStart:        20 * time.Millisecond,
		UpgradeDelay:     10 * time.Millisecond,
		UpgradeWindow:    2 * time.Second,
		UpgradeCooldown:  5 * time.Second,
		UpgradeBackoff:   []time.Duration{5 * time.Second},
		DisablePeerRelay: true,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
			}, nil
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathRelay)
	r.setRouteKind("relay")
	r.pathCtrl.initFP("wifi-1")
	r.snapshotFn = func() string { return "wifi-1" }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := r.startUpgradeWithCarry(ctx, cl, nil)
	r.kickUpgrade()

	select {
	case <-reattachRead:
	case <-time.After(5 * time.Second):
		t.Fatal("upgradeLoop did not reach SwapTransportIf REATTACH")
	}

	// Roam fires while SwapTransportIf holds the live relay session frozen.
	// handleRoamEvent must cancel the in-flight swap immediately so the relay
	// unfreezes and continues echoing bytes well before ProbeTimeout/HandshakeTimeout.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-2",
		at:     time.Now(),
	})

	select {
	case <-candClosed:
	case <-time.After(time.Second):
		t.Fatal("stalled pre-roam swap candidate was not closed promptly on roam")
	}

	// Verify live relay session is unfrozen and echoes bytes immediately.
	msg := []byte("post-roam-relay-alive")
	if _, err := cl.Conn().Write(msg); err != nil {
		t.Fatalf("write over relay after roam: %v", err)
	}
	_ = cl.Conn().SetReadDeadline(time.Now().Add(time.Second))
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(cl.Conn(), got); err != nil {
		t.Fatalf("read over relay after roam (session remained frozen?): %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echoed = %q, want %q", got, msg)
	}

	cancel()
	<-done
}

func TestCancelUpgradeProbeInterruptsDowngradeProbes(t *testing.T) {
	t.Parallel()

	t.Run("peer_relay_downgrade_probe", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		r := &runner{
			cfg: Config{
				UpgradeWindow: 10 * time.Second,
			},
			transport: &stubRelayTransport{
				RelayFn: func(ctx context.Context, _ link.RelayReq) (link.RelayResp, error) {
					close(started)
					<-ctx.Done()
					return link.RelayResp{}, ctx.Err()
				},
			},
			now: time.Now,
		}
		r.pathCtrl.setPathTier(pathDirect)

		done := make(chan *winner, 1)
		go func() {
			done <- r.probeDowngradePeerRelayGuarded(context.Background(), 0, 0, false)
		}()

		<-started
		// cancelUpgradeProbe must interrupt the in-flight probe without needing r.raceMu.
		r.cancelUpgradeProbe()

		select {
		case w := <-done:
			if w != nil {
				t.Fatalf("probeDowngradePeerRelayGuarded returned winner %+v after cancel, want nil", w)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("probeDowngradePeerRelayGuarded did not abort promptly on cancelUpgradeProbe")
		}
	})

	t.Run("relay_downgrade_probe", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		r := &runner{
			cfg: Config{
				UpgradeWindow: 10 * time.Second,
				startRelayFn: func(ctx context.Context, _ chan<- *winner) {
					close(started)
					<-ctx.Done()
				},
			},
			now: time.Now,
		}
		r.pathCtrl.setPathTier(pathDirect)

		done := make(chan *winner, 1)
		go func() {
			done <- r.probeDowngradeRelayForTierGuarded(context.Background(), pathDirect, 0, 0, false)
		}()

		<-started
		r.cancelUpgradeProbe()

		select {
		case w := <-done:
			if w != nil {
				t.Fatalf("probeDowngradeRelayForTierGuarded returned winner %+v after cancel, want nil", w)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("probeDowngradeRelayForTierGuarded did not abort promptly on cancelUpgradeProbe")
		}
	})
}
