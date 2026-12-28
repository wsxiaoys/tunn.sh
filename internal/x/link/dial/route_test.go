package dial

import (
	"context"
	"crypto/ed25519"
	"net"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

// TestOnRouteReportsDirectWinner: the race reports the winning path through
// Config.OnRoute, with the measured RTT, so a caller can surface the live route.
func TestOnRouteReportsDirectWinner(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)

	routes := make(chan link.Route, 4)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		OnRoute: func(rt link.Route) { routes <- rt },
	}, tr)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}
	r.tlsx = pinTLS(key.Public().(ed25519.PublicKey))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.race(ctx, peer{
		hostPub: key.Public().(ed25519.PublicKey),
		cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
	})
	if err != nil {
		t.Fatalf("race: %v", err)
	}
	defer w.rw.Close()

	select {
	case rt := <-routes:
		if rt.Kind != "direct" {
			t.Fatalf("OnRoute kind = %q, want direct", rt.Kind)
		}
		if rt.RTT <= 0 {
			t.Fatalf("OnRoute RTT = %s, want a positive measurement", rt.RTT)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnRoute was never called for the direct winner")
	}
}

// TestOnRouteIgnoresUpgradeProbe: the background upgrade probe races with no
// relay fallback, so its winner is only a candidate — it must not be reported as
// the live route before a swap actually lands (TestOnRouteFlipsOnBackgroundUpgrade
// covers the report after the swap).
func TestOnRouteIgnoresUpgradeProbe(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	var logBuf bufWriter
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		LANDialTimeout: 4 * time.Second,
		UpgradeWindow:  5 * time.Second,
		Debug:          true,
		Log:            &logBuf,
		OnRoute: func(rt link.Route) {
			t.Errorf("OnRoute fired for a probe candidate: %+v\ndebug log:\n%s", rt, logBuf.String())
		},
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w, err := r.probeUpgrade(ctx, true)
	if err != nil {
		t.Fatalf("probeUpgrade failed: %v\ndebug log:\n%s", err, logBuf.String())
	}
	if w == nil {
		t.Fatalf("probeUpgrade returned no winner\ndebug log:\n%s", logBuf.String())
	}
	defer w.rw.Close()
	if w.kind != "direct" {
		t.Fatalf("probeUpgrade kind = %q, want direct\ndebug log:\n%s", w.kind, logBuf.String())
	}
}

// TestOnRouteFlipsOnBackgroundUpgrade: a resumed session that starts on the
// relay and is then upgraded to a direct path reports the relay first, then the
// upgraded kind, so the UI can move the badge when the swap lands.
func TestOnRouteFlipsOnBackgroundUpgrade(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	// The caller's first transport is a loopback TCP relay served by the resume
	// manager, so the session lands on the relay before the upgrade runs.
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

	// The upgrade target: a direct QUIC node whose streams the same manager
	// serves, so the swap's REATTACH lands on the existing session.
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cl, err := resume.NewClient(
		func() (net.Conn, error) { return net.Dial("tcp", ln.Addr().String()) },
		resume.ClientDefaults(),
	)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the resume client never became ready on the relay")
	}

	routes := make(chan link.Route, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 30 * time.Millisecond, UpgradeWindow: 3 * time.Second,
		UpgradeBackoff: []time.Duration{50 * time.Millisecond},
		OnRoute:        func(rt link.Route) { routes <- rt },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		}, nil
	}

	go r.upgradeLoop(ctx, cl)

	deadline := time.After(12 * time.Second)
	for {
		select {
		case rt := <-routes:
			if rt.Kind != "direct" {
				continue
			}
			if rt.RTT <= 0 {
				t.Fatalf("upgraded OnRoute RTT = %s, want a positive measurement", rt.RTT)
			}
			return
		case <-deadline:
			t.Fatal("OnRoute never reported the upgraded direct route")
		}
	}
}

// TestOnRoutePeerRelayRTTAndAmpFlag verifies that peer-relay race winners emit
// initial QUIC RTT and live end-to-end RTT (including the R <-> target hop)
// through OnRoute, preserve Amp=true for amp offers across subsequent
// reportLiveRTT calls, and reset Amp to false on switching back to direct.
func TestOnRoutePeerRelayRTTAndAmpFlag(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		relayName      string
		vni            uint32
		tok            string
		amp            bool
		targetHopDelay time.Duration
	}{
		{"non-amp", "near-r", 301, "tok", false, 45 * time.Millisecond},
		{"amp", "amp-fra-1", 302, "tok-amp", true, 25 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := resume.NewManager(resume.ServerDefaults())
			defer mgr.Close()
			echoAndOwn(mgr, "")

			prNode := startTestNode(t, testHostKey(t), tc.tok, func(c net.Conn) {
				_ = mgr.Serve(&slowConn{Conn: c, d: tc.targetHopDelay})
			})
			off := link.RelayOffer{
				Name:          tc.relayName,
				VNI:           tc.vni,
				Token:         "bind-" + tc.tok,
				TargetHostKey: prNode.HostKeyLine,
				PunchToken:    tc.tok,
				Amp:           tc.amp,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: prNode.Port}},
			}
			tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)
			routes := make(chan link.Route, 8)
			r := newPeerRelayRunner(t, Config{
				Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
				DisableUpgrade: true,
				OnRoute:        func(rt link.Route) { routes <- rt },
			}, tr)
			r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			w, err := r.race(ctx, peer{})
			if err != nil {
				t.Fatalf("race: %v", err)
			}
			if w.amp != tc.amp {
				t.Fatalf("winner.amp = %v, want %v", w.amp, tc.amp)
			}

			select {
			case rt := <-routes:
				if rt.Kind != "peer-relay" || rt.Amp != tc.amp || rt.RTT <= 0 {
					t.Fatalf("initial OnRoute = %+v, want Kind=peer-relay Amp=%v RTT>0", rt, tc.amp)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("OnRoute never reported initial peer-relay winner")
			}

			conn, err := r.openResume(ctx, w, nil)
			if err != nil {
				t.Fatalf("openResume: %v", err)
			}
			defer conn.Close()

			select {
			case rt := <-routes:
				if rt.Kind != "peer-relay" || rt.Amp != tc.amp || rt.RTT < tc.targetHopDelay {
					t.Fatalf("live OnRoute = %+v, want Kind=peer-relay Amp=%v RTT>=%s", rt, tc.amp, tc.targetHopDelay)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("OnRoute never reported live end-to-end RTT after OPEN")
			}

			if tc.amp {
				r.reportLiveRTT(33 * time.Millisecond)
				select {
				case rt := <-routes:
					if rt.Kind != "peer-relay" || !rt.Amp || rt.RTT != 33*time.Millisecond {
						t.Fatalf("subsequent reportLiveRTT = %+v, want peer-relay Amp=true RTT=33ms", rt)
					}
				case <-time.After(time.Second):
					t.Fatal("OnRoute never fired for subsequent reportLiveRTT")
				}

				r.reportRoute(&winner{kind: "direct", rtt: 5 * time.Millisecond})
				select {
				case rt := <-routes:
					if rt.Kind != "direct" || rt.Amp {
						t.Fatalf("switched OnRoute = %+v, want direct Amp=false", rt)
					}
				case <-time.After(time.Second):
					t.Fatal("OnRoute never fired for direct switch")
				}

				r.reportLiveRTT(6 * time.Millisecond)
				select {
				case rt := <-routes:
					if rt.Kind != "direct" || rt.Amp || rt.RTT != 6*time.Millisecond {
						t.Fatalf("post-switch reportLiveRTT = %+v, want direct Amp=false RTT=6ms", rt)
					}
				case <-time.After(time.Second):
					t.Fatal("OnRoute never fired for post-switch reportLiveRTT")
				}
			}
			_ = conn.Close()
		})
	}
}
