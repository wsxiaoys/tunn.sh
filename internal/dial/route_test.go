package dial

import (
	"context"
	"crypto/ed25519"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// TestOnRouteReportsDirectWinner: the race reports the winning path through
// Config.OnRoute, with the measured RTT, so a caller can surface the live route.
func TestOnRouteReportsDirectWinner(t *testing.T) {
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	routes := make(chan Route, 4)
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		OnRoute: func(rt Route) { routes <- rt },
	}, tr)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}
	r.tlsx = pinTLS(key.Public().(ed25519.PublicKey))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.race(ctx, peer{
		hostPub: key.Public().(ed25519.PublicKey),
		cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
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
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeWindow: 2 * time.Second,
		OnRoute:       func(rt Route) { t.Errorf("OnRoute fired for a probe candidate: %+v", rt) },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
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
}

// TestOnRouteFlipsOnBackgroundUpgrade: a resumed session that starts on the
// relay and is then upgraded to a direct path reports the relay first, then the
// upgraded kind, so the UI can move the badge when the swap lands.
func TestOnRouteFlipsOnBackgroundUpgrade(t *testing.T) {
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

	routes := make(chan Route, 8)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 30 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		OnRoute: func(rt Route) { routes <- rt },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
		}, nil
	}

	go r.upgradeLoop(ctx, cl)

	deadline := time.After(6 * time.Second)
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
