package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/resume"
)

// TestOnRouteReportsDirectWinner: the race reports the winning path through
// Config.OnRoute, with the measured RTT, so a caller can surface the live route.
func TestOnRouteReportsDirectWinner(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: link.RelayResp{Error: "no peer relay"}}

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
		cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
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
	tr := &prTransport{resp: link.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeWindow: 2 * time.Second,
		OnRoute:       func(rt link.Route) { t.Errorf("OnRoute fired for a probe candidate: %+v", rt) },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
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

	routes := make(chan link.Route, 8)
	tr := &prTransport{resp: link.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 50 * time.Millisecond,
		UpgradeDelay: 30 * time.Millisecond, UpgradeWindow: 2 * time.Second,
		OnRoute: func(rt link.Route) { routes <- rt },
	}, tr)
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		return peer{
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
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

// TestOnRoutePeerRelayInitialZeroAndLiveRTT proves that a peer-relay race
// winner does NOT report the caller ↔ R DirectAck time as Route.RTT (it emits
// 0 initially, like central relay), and that once pipeResume runs OPEN → OK
// against the target, OnRoute receives the true end-to-end RTT including the
// R ↔ target hop.
func TestOnRoutePeerRelayInitialZeroAndLiveRTT(t *testing.T) {
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	const targetHopDelay = 45 * time.Millisecond
	prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
		_ = mgr.Serve(&slowConn{Conn: c, d: targetHopDelay})
	})
	off := link.RelayOffer{
		Name:          "near-r",
		VNI:           301,
		Token:         "bind-tok",
		TargetHostKey: prNode.hostKeyLine,
		PunchToken:    "tok",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: prNode.port}},
	}
	tr := &prTransport{resp: link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}}

	routes := make(chan link.Route, 8)
	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
		DisableUpgrade: true,
		Stdin:          stdinR,
		Stdout:         io.Discard,
		OnRoute:        func(rt link.Route) { routes <- rt },
	}, tr)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.race(ctx, peer{})
	if err != nil {
		t.Fatalf("race: %v", err)
	}
	// Initial race report for a peer-relay winner carries no RTT sample: the
	// dial-time elapsed time is the handshake plus the relay-side pairing, not a
	// 1-RTT path sample, so the value is omitted (0) exactly like the central
	// relay and refreshed from the live end-to-end sample below.
	select {
	case rt := <-routes:
		if rt.Kind != "peer-relay" {
			t.Fatalf("initial OnRoute kind = %q, want peer-relay", rt.Kind)
		}
		if rt.RTT != 0 {
			t.Fatalf("initial peer-relay OnRoute RTT = %s, want 0 (no 1-RTT sample at dial)", rt.RTT)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnRoute never reported initial peer-relay winner")
	}

	// Running pipeResume performs OPEN → OK end-to-end and must publish the
	// real end-to-end RTT (>= targetHopDelay) via OnRoute.
	pipeDone := make(chan error, 1)
	go func() { pipeDone <- r.pipeResume(ctx, w, nil) }()

	select {
	case rt := <-routes:
		if rt.Kind != "peer-relay" {
			t.Fatalf("live OnRoute kind = %q, want peer-relay", rt.Kind)
		}
		if rt.RTT < targetHopDelay {
			t.Fatalf("live peer-relay OnRoute RTT = %s; want >= %s (end-to-end)", rt.RTT, targetHopDelay)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnRoute never reported live end-to-end RTT after OPEN")
	}
	cancel()
	<-pipeDone
}
