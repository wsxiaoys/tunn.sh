package serversim

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/testing/natlab"
)

// TestServerSimRestartAndResumeRecovery establishes a CRC32-verified stream
// through the real internal/server central relay, restarts the server on the
// exact same host:port with the same host key and store (reconnecting the
// target node), and verifies the live stream resumes cleanly with zero byte
// corruption.
func TestServerSimRestartAndResumeRecovery(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(3001)
	opts.directCandidates = false
	sim := newServerSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := sim.DialClient(ctx, "client-1")
	if err != nil {
		t.Fatalf("DialClient: %v", err)
	}
	defer conn.Close()

	rt, ok := sim.WaitForRoute(5*time.Second, 0, "relay")
	if !ok {
		t.Fatalf("expected initial relay route, got routes=%v", sim.RouteHistory())
	}
	_ = rt

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(15, 256, 5*time.Second); err != nil {
		t.Fatalf("pre-restart burst: %v", err)
	}

	// Restart real internal/server on the same host:port and reconnect target.
	sim.RestartServer()

	// Send frames across the recovery boundary and verify zero corruption.
	if err := drv.SendBurst(20, 512, 10*time.Second); err != nil {
		t.Fatalf("post-restart burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error: %v", err)
	}

	// Verify a fresh client dial also succeeds against the restarted server.
	conn2, err := sim.DialClient(ctx, "client-2")
	if err != nil {
		t.Fatalf("post-restart fresh DialClient: %v", err)
	}
	defer conn2.Close()
	drv2 := newStreamDriver(conn2)
	defer func() {
		drv2.Close()
		_ = conn2.Close()
		drv2.WaitReader()
	}()
	if err := drv2.SendBurst(10, 128, 5*time.Second); err != nil {
		t.Fatalf("post-restart fresh client burst: %v", err)
	}
}

// TestServerSimNodeEvictionAndReconnect abruptly drops the target node's SSH
// connection to internal/server (forcing real server-side eviction), verifies
// a new dial fails cleanly without wedging, then reconnects the target node
// and verifies both active session recovery and a fresh client dial succeed.
func TestServerSimNodeEvictionAndReconnect(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(3002)
	opts.directCandidates = false
	sim := newServerSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := sim.DialClient(ctx, "client-1")
	if err != nil {
		t.Fatalf("DialClient: %v", err)
	}
	defer conn.Close()

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(12, 256, 5*time.Second); err != nil {
		t.Fatalf("pre-eviction burst: %v", err)
	}

	// Abruptly drop target node -> server evicts it from Mesh.Online.
	sim.DropNode("target")

	// A fresh dial while target is evicted must fail cleanly (not wedge).
	dialCtx, dialCancel := context.WithTimeout(ctx, 4*time.Second)
	badConn, dialErr := sim.DialClient(dialCtx, "client-evicted")
	dialCancel()
	if dialErr == nil {
		_ = badConn.Close()
		t.Fatalf("expected DialClient to fail while target node is evicted")
	}

	// Reconnect target node to internal/server.
	sim.ReconnectNode("target")

	// Active session must resume cleanly with zero byte corruption.
	if err := drv.SendBurst(15, 256, 10*time.Second); err != nil {
		t.Fatalf("post-reconnect active stream burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error: %v", err)
	}

	// Fresh client dial must now succeed cleanly.
	conn2, err := sim.DialClient(ctx, "client-2")
	if err != nil {
		t.Fatalf("post-reconnect fresh DialClient: %v", err)
	}
	defer conn2.Close()
	drv2 := newStreamDriver(conn2)
	defer func() {
		drv2.Close()
		_ = conn2.Close()
		drv2.WaitReader()
	}()
	if err := drv2.SendBurst(10, 256, 5*time.Second); err != nil {
		t.Fatalf("post-reconnect fresh client burst: %v", err)
	}
}

// TestServerSimMultiClientConcurrentContention dials 6 concurrent clients
// simultaneously through the real internal/server (with direct WAN + peer-relay
// + central relay available) and streams CRC32-verified bursts concurrently
// across a mid-flight direct blackhole and recovery.
func TestServerSimMultiClientConcurrentContention(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(3003)
	opts.numPeerRelays = 2
	sim := newServerSim(t, opts)

	const numClients = 6
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	conns := make([]*streamDriver, numClients)
	rawConns := make([]interface{ Close() error }, numClients)
	errs := make([]error, numClients)

	var dialWG sync.WaitGroup
	for i := 0; i < numClients; i++ {
		i := i
		dialWG.Add(1)
		go func() {
			defer dialWG.Done()
			c, err := sim.DialClient(ctx, fmt.Sprintf("client-%d", i+1))
			if err != nil {
				errs[i] = fmt.Errorf("client-%d dial: %w", i+1, err)
				return
			}
			rawConns[i] = c
			drv := newStreamDriver(c)
			drv.StartReader()
			conns[i] = drv
		}()
	}
	dialWG.Wait()
	defer func() {
		for i := 0; i < numClients; i++ {
			if conns[i] != nil {
				conns[i].Close()
			}
			if rawConns[i] != nil {
				_ = rawConns[i].Close()
			}
			if conns[i] != nil {
				conns[i].WaitReader()
			}
		}
	}()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	runAllBursts := func(phase string, count int) {
		t.Helper()
		var wg sync.WaitGroup
		phaseErrs := make([]error, numClients)
		for i := 0; i < numClients; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := conns[i].SendBurst(count, 256+i*32, 10*time.Second); err != nil {
					phaseErrs[i] = fmt.Errorf("%s client-%d: %w", phase, i+1, err)
				}
			}()
		}
		wg.Wait()
		for _, err := range phaseErrs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	// Phase 1: baseline concurrent bursts (direct WAN).
	runAllBursts("baseline", 10)

	// Phase 2: mid-flight direct blackhole -> clients fail over to peer-relay / central relay.
	sim.BlackholeDirect(true)
	runAllBursts("blackholed", 10)

	// Phase 3: recover direct UDP and verify all 6 streams remain clean.
	sim.BlackholeDirect(false)
	runAllBursts("recovered", 10)

	for i, drv := range conns {
		if err := drv.IntegrityErr(); err != nil {
			t.Fatalf("client-%d integrity error: %v", i+1, err)
		}
	}
}

// TestServerSimPeerRelayDropAndFailover places both caller and target behind
// Symmetric NAT with 2 real peer-relay nodes registered on internal/server,
// verifies the stream runs over peer-relay, drops the active peer-relay node,
// and verifies failover to the second peer-relay or central relay with zero
// byte corruption.
func TestServerSimPeerRelayDropAndFailover(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(3004)
	opts.callerNAT = natlab.Symmetric
	opts.targetNAT = natlab.Symmetric
	opts.directCandidates = false
	opts.disableRelayFirst = true
	// Under -race + parallel CPU load, the default 250ms peerRelayWindow can
	// expire before StreamRelay signaling + Geneve bind + QUIC 1-RTT finishes,
	// letting loopback central relay (~0.5ms RTT) win the initial race. Once on
	// loopback relay, pathscore.ShouldSwitch (TierBonusPeerRelay=-40ms,
	// HysteresisMinGain=25ms) rejects peer-relay candidates slower than
	// curRTT+15ms (~15.5ms) and puts them in rejected-relay cooldown — and a 5ms
	// per-hop peerRelayLatency yields >=20ms 4-hop RTT. Use peerRelayWindow=3s
	// so the initial peer-relay dial wins cleanly (matching other peer-relay
	// serversim tests), and peerRelayLatency=2ms (8ms 4-hop base RTT) with
	// upgradeWindow=2s so upgrades stay viable even if fallback occurs.
	opts.peerRelayLatency = 2 * time.Millisecond
	opts.peerRelayWindow = 3 * time.Second
	opts.upgradeWindow = 2 * time.Second
	opts.numPeerRelays = 2
	sim := newServerSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := sim.DialClient(ctx, "client-1")
	if err != nil {
		t.Fatalf("DialClient: %v", err)
	}
	defer conn.Close()

	_, ok := sim.WaitForRoute(5*time.Second, 0, "peer-relay")
	if !ok {
		t.Fatalf("expected peer-relay route under Symmetric<->Symmetric NAT, got routes=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(15, 256, 5*time.Second); err != nil {
		t.Fatalf("pre-drop peer-relay burst: %v", err)
	}

	activeRelay := sim.ActivePeerRelay()
	if activeRelay == "" {
		activeRelay = "peer-relay-1"
	}

	// Drop the active peer-relay node (abrupt SSH disconnect + server eviction)
	// AND blackhole its UDP endpoint to simulate a hard relay node crash.
	sim.SetPeerRelayImpairment(activeRelay, natlab.Impairment{LossRate: 1.0})
	sim.DropNode(activeRelay)

	routeIdx := len(sim.RouteHistory())

	// Stream must fail over cleanly to peer-relay-2 or central relay with 0 corruption.
	if err := drv.SendBurst(20, 384, 10*time.Second); err != nil {
		t.Fatalf("post-drop failover burst: %v (dropped=%s routes=%v)", err, activeRelay, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error: %v", err)
	}

	if _, ok := sim.WaitForRoute(5*time.Second, routeIdx, "peer-relay", "relay"); !ok {
		t.Fatalf("expected failover route after dropping %s, got routes=%v", activeRelay, sim.RouteHistory())
	}
}
