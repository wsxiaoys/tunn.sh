package dial

import (
	"context"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

func TestUpgradeLoopSteadyHighRTTDirectWANSwitchesToPeerRelay(t *testing.T) {
	t.Parallel()

	// 120ms one-way delay -> ~240ms live RTT (>= 200ms steady probe threshold,
	// < 300ms soft-degrade threshold so only the steady high-RTT probe fires).
	cl, mgr := loopbackResumeClientDelayed(t, 120*time.Millisecond)
	prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
		_ = mgr.Serve(c)
	})
	tr := newPRTransport(link.RelayResp{
		OK:     true,
		Relays: []link.RelayOffer{peerRelayOffer("r-fast", "tok", prNode)},
	}, 0)

	routes := make(chan link.Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		UpgradeDelay:         20 * time.Millisecond,
		UpgradeBackoff:       []time.Duration{40 * time.Millisecond},
		UpgradeWindow:        2 * time.Second,
		UpgradeCooldown:      50 * time.Millisecond,
		PeerRelayWindow:      time.Second,
		DegradeCheckInterval: 20 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
	}, tr)
	r.resumeMode = true
	r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
	r.setPathTier(pathDirect)
	r.setRouteKind("direct-wan")
	r.resetDirectHealth(nil, 240*time.Millisecond, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)

	select {
	case rt := <-routes:
		if rt.Kind != "peer-relay" {
			t.Fatalf("switched to %q, want peer-relay", rt.Kind)
		}
		if got := r.currentTier(); got != pathPeerRelay {
			t.Fatalf("tier = %v, want pathPeerRelay", got)
		}
		if tr.calls.Load() == 0 {
			t.Fatal("expected peer-relay signaling call, got 0")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("upgradeLoop did not switch steady high-RTT direct-wan to peer-relay")
	}
}

func TestUpgradeLoopSteadyHighRTTSkipsLowRTTAndLAN(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		routeKind string
		oneWay    time.Duration
		initRTT   time.Duration
	}{
		{
			name:      "low-rtt-direct-wan",
			routeKind: "direct-wan",
			oneWay:    40 * time.Millisecond, // ~80ms RTT < 200ms
			initRTT:   80 * time.Millisecond,
		},
		{
			name:      "high-rtt-lan-direct",
			routeKind: "direct",
			oneWay:    120 * time.Millisecond, // ~240ms RTT, but LAN "direct" must not probe peer-relay
			initRTT:   240 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl, mgr := loopbackResumeClientDelayed(t, tc.oneWay)
			prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
				_ = mgr.Serve(c)
			})
			tr := newPRTransport(link.RelayResp{
				OK:     true,
				Relays: []link.RelayOffer{peerRelayOffer("r-fast", "tok", prNode)},
			}, 0)

			clock := newFakeClock(time.Unix(1_700_000_000, 0))
			r := newPeerRelayRunner(t, Config{
				Target:               "x",
				UpgradeDelay:         15 * time.Millisecond,
				UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
				UpgradeWindow:        time.Second,
				UpgradeCooldown:      50 * time.Millisecond,
				PeerRelayWindow:      time.Second,
				DegradeCheckInterval: 15 * time.Millisecond,
			}, tr)
			r.now = clock.Now
			r.newTimer = clock.NewTimer
			r.resumeMode = true
			r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
			r.setPathTier(pathDirect)
			r.setRouteKind(tc.routeKind)
			r.resetDirectHealth(nil, tc.initRTT, false)

			ctx, cancel := context.WithCancel(context.Background())
			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				r.upgradeLoop(ctx, cl)
			}()

			for range 6 {
				clock.WaitForDuration(t, 15*time.Millisecond)
				clock.Advance(15 * time.Millisecond)
			}
			clock.WaitForDuration(t, 15*time.Millisecond)
			cancel()
			<-loopDone

			if got := tr.calls.Load(); got != 0 {
				t.Fatalf("peer-relay signaling called %d time(s) for %s, want 0", got, tc.name)
			}
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier = %v, want pathDirect", got)
			}
		})
	}
}

func TestUpgradeLoopSoftLossDirectWANSwitchesToPeerRelayAndSkipsLAN(t *testing.T) {
	t.Parallel()

	t.Run("direct-wan-soft-loss-switches-to-clean-peer-relay", func(t *testing.T) {
		t.Parallel()
		// 30ms one-way delay -> ~60ms live RTT (< 100ms DirectHighRTTProbeThreshold),
		// so only soft-loss (>= 3%) triggers the peer-relay probe and swap.
		cl, mgr := loopbackResumeClientDelayed(t, 30*time.Millisecond)
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
			_ = mgr.Serve(c)
		})
		tr := newPRTransport(link.RelayResp{
			OK:     true,
			Relays: []link.RelayOffer{peerRelayOffer("r-clean", "tok", prNode)},
		}, 0)

		routes := make(chan link.Route, 8)
		var logBuf bufWriter
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("dial debug log:\n%s", logBuf.String())
			}
		})
		r := newPeerRelayRunner(t, Config{
			Target:               "x",
			LANDialTimeout:       3 * time.Second,
			UpgradeDelay:         20 * time.Millisecond,
			UpgradeBackoff:       []time.Duration{40 * time.Millisecond},
			UpgradeWindow:        3 * time.Second,
			UpgradeCooldown:      50 * time.Millisecond,
			PeerRelayWindow:      2 * time.Second,
			DegradeCheckInterval: 20 * time.Millisecond,
			Log:                  &logBuf,
			Debug:                true,
			OnRoute:              func(rt link.Route) { routes <- rt },
		}, tr)
		r.resumeMode = true
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.setPathTier(pathDirect)
		r.setRouteKind("direct-wan")
		r.resetDirectHealth(nil, 60*time.Millisecond, false)
		r.health.mu.Lock()
		// 22% soft loss (< 25% DegradeLossRate, so IsLossDegraded stays false)
		// adds a +220ms soft-loss penalty, leaving ~250ms of candidate RTT
		// headroom so loaded Windows CI loopback QUIC spikes do not reject and
		// 3-minute-ban r-clean on the first probe.
		r.health.lastLossRate = 0.22
		r.health.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.upgradeLoop(ctx, cl)

		select {
		case rt := <-routes:
			if rt.Kind != "peer-relay" {
				t.Fatalf("switched to %q, want peer-relay", rt.Kind)
			}
			if got := r.currentTier(); got != pathPeerRelay {
				t.Fatalf("tier = %v, want pathPeerRelay", got)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("upgradeLoop did not switch soft-loss direct-wan to peer-relay")
		}
	})

	t.Run("lan-direct-soft-loss-does-not-probe-peer-relay", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 30*time.Millisecond)
		prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
			_ = mgr.Serve(c)
		})
		tr := newPRTransport(link.RelayResp{
			OK:     true,
			Relays: []link.RelayOffer{peerRelayOffer("r-clean", "tok", prNode)},
		}, 0)

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:               "x",
			UpgradeDelay:         15 * time.Millisecond,
			UpgradeBackoff:       []time.Duration{20 * time.Millisecond},
			UpgradeWindow:        time.Second,
			UpgradeCooldown:      50 * time.Millisecond,
			PeerRelayWindow:      time.Second,
			DegradeCheckInterval: 15 * time.Millisecond,
		}, tr)
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.resumeMode = true
		r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
		r.setPathTier(pathDirect)
		r.setRouteKind("direct")
		r.resetDirectHealth(nil, 60*time.Millisecond, false)
		r.health.mu.Lock()
		r.health.lastLossRate = 0.05
		r.health.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			r.upgradeLoop(ctx, cl)
		}()

		for range 6 {
			clock.WaitForDuration(t, 15*time.Millisecond)
			clock.Advance(15 * time.Millisecond)
		}
		clock.WaitForDuration(t, 15*time.Millisecond)
		cancel()
		<-loopDone

		if got := tr.calls.Load(); got != 0 {
			t.Fatalf("peer-relay signaling called %d time(s) for LAN direct soft-loss, want 0", got)
		}
		if got := r.currentTier(); got != pathDirect {
			t.Fatalf("tier = %v, want pathDirect", got)
		}
	})
}
