package serversim

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/server"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/x/testing/natlab"
)

// ── Multi-Edge Federation Simulator ─────────────────────────────────────────

type edgeSimConfig struct {
	simOptions
	edges     []string
	nodeEdges map[string]string
}

func defaultEdgeSimConfig(seed int64) edgeSimConfig {
	return edgeSimConfig{
		simOptions: defaultSimOptions(seed),
		edges:      []string{"edge-a", "edge-b"},
		nodeEdges: map[string]string{
			"target": "edge-a",
		},
	}
}

type edgeInstance struct {
	name        string
	hostKeyPath string
	sshAddr     string
	edgeAddr    string

	mu    sync.Mutex
	srv   *server.Server
	sshLn net.Listener
}

func (e *edgeInstance) server() *server.Server {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.srv
}

func (e *edgeInstance) interEdgeStreams() int {
	srv := e.server()
	if srv == nil || srv.InterEdge == nil {
		return 0
	}
	return srv.InterEdge.Streams()
}

type edgeSim struct {
	baseServerSim

	mr       *miniredis.Miniredis
	redisURL string

	edges     map[string]*edgeInstance
	edgeOrder []string
}

func allocLoopbackAddr(t *testing.T) string {
	t.Helper()
	return testport.FreeTCPAddr(t)
}

func newEdgeSim(t *testing.T, cfg edgeSimConfig) *edgeSim {
	t.Helper()
	if len(cfg.edges) < 2 {
		t.Fatalf("edgeSim requires at least 2 edges, got %v", cfg.edges)
	}

	mr := miniredis.RunT(t)
	s := &edgeSim{
		mr:        mr,
		redisURL:  "redis://" + mr.Addr(),
		edges:     make(map[string]*edgeInstance, len(cfg.edges)),
		edgeOrder: slices.Clone(cfg.edges),
	}
	s.initBase(t, cfg.simOptions)

	for _, name := range s.edgeOrder {
		e := &edgeInstance{
			name:        name,
			hostKeyPath: filepath.Join(s.dir, name+"_host_ed25519"),
			edgeAddr:    allocLoopbackAddr(t),
		}
		srv, ln, sshAddr := s.startEdgeLocked(e, allocLoopbackAddr(t), true)
		e.srv = srv
		e.sshLn = ln
		e.sshAddr = sshAddr
		s.edges[name] = e
	}

	// Create room once on the first edge; Redis shares it across all edges.
	firstEdge := s.edges[s.edgeOrder[0]]
	s.adminSigner, s.adminPubStr = mintSSHSigner(t)
	room, err := firstEdge.srv.Mesh.Store.CreateRoom(s.adminPubStr)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	s.roomID = room.ID

	// Provision and connect target node.
	targetEdge := cfg.nodeEdges["target"]
	if targetEdge == "" {
		targetEdge = s.edgeOrder[0]
	}
	s.addNodeOn(firstEdge.server(), "target", true, cfg.targetNAT, cfg.directLatency)
	s.ConnectNodeToEdge("target", targetEdge)

	// Provision and connect peer-relay nodes (staggered slightly for deterministic Since order).
	for i := 0; i < cfg.numPeerRelays; i++ {
		if i > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		name := fmt.Sprintf("peer-relay-%d", i+1)
		edgeName := cfg.nodeEdges[name]
		if edgeName == "" {
			edgeName = s.edgeOrder[i%len(s.edgeOrder)]
		}
		s.addNodeOn(firstEdge.server(), name, false, natlab.Public, cfg.peerRelayLatency)
		s.ConnectNodeToEdge(name, edgeName)
	}

	s.SetDirectImpairment(natlab.Impairment{Latency: cfg.directLatency})
	for _, name := range s.nodeOrder {
		if name != "target" {
			s.SetPeerRelayImpairment(name, natlab.Impairment{Latency: cfg.peerRelayLatency})
		}
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("edgesim logs:\n%s", s.logBuf.String())
		}
		s.cleanupBase()
		for _, ename := range s.edgeOrder {
			e := s.edges[ename]
			e.mu.Lock()
			ln := e.sshLn
			srv := e.srv
			e.sshLn = nil
			e.srv = nil
			e.mu.Unlock()
			if ln != nil {
				_ = ln.Close()
			}
			if srv != nil {
				_ = srv.Close()
			}
		}
	})

	return s
}

func (s *edgeSim) startEdgeLocked(e *edgeInstance, sshBindAddr string, reallocateOnCollision bool) (*server.Server, net.Listener, string) {
	s.t.Helper()

	var srv *server.Server
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv, err = server.New(server.Config{
			RedisURL:    s.redisURL,
			EdgeAddr:    e.edgeAddr,
			HostKeyPath: e.hostKeyPath,
			Public:      "tunn.sh",
		})
		if err == nil {
			break
		}
		if reallocateOnCollision && testport.IsAddrInUse(err) {
			e.edgeAddr = allocLoopbackAddr(s.t)
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("server.New(%s, edgeAddr=%s): %v", e.name, e.edgeAddr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	var ln net.Listener
	deadline = time.Now().Add(5 * time.Second)
	for {
		ln, err = net.Listen("tcp", sshBindAddr)
		if err == nil {
			break
		}
		if reallocateOnCollision && testport.IsAddrInUse(err) {
			sshBindAddr = allocLoopbackAddr(s.t)
		}
		if time.Now().After(deadline) {
			_ = srv.Close()
			s.t.Fatalf("net.Listen(%s, %s): %v", e.name, sshBindAddr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	go func() { _ = srv.SSH.Serve(ln) }()
	return srv, ln, ln.Addr().String()
}

func (s *edgeSim) edge(name string) *edgeInstance {
	s.t.Helper()
	e, ok := s.edges[name]
	if !ok {
		s.t.Fatalf("unknown edge %q", name)
	}
	return e
}

func (s *edgeSim) nodeLease(nodeName string) (edgeID, edgeAddr string, exists bool) {
	n := s.nodes[nodeName]
	if n == nil {
		return "", "", false
	}
	raw, err := s.mr.Get("tunn:node:" + n.sshPubStr)
	if err != nil || raw == "" {
		return "", "", false
	}
	var lease struct {
		EdgeID   string `json:"edge_id"`
		EdgeAddr string `json:"edge_addr"`
	}
	if err := json.Unmarshal([]byte(raw), &lease); err != nil {
		return "", "", false
	}
	return lease.EdgeID, lease.EdgeAddr, true
}

func (s *edgeSim) waitNodeLease(nodeName, wantEdgeAddr string, timeout time.Duration) {
	s.t.Helper()
	simutil.WaitUntil(s.t, timeout, fmt.Sprintf("node %q lease edge_addr=%q", nodeName, wantEdgeAddr), func() bool {
		_, addr, ok := s.nodeLease(nodeName)
		if wantEdgeAddr == "" {
			return !ok
		}
		return ok && addr == wantEdgeAddr
	})
}

func (s *edgeSim) isNodeOnlineOnEdge(nodeName, edgeName string) bool {
	e := s.edges[edgeName]
	if e == nil {
		return false
	}
	srv := e.server()
	if srv == nil {
		return false
	}
	for _, info := range srv.Mesh.Online(s.roomID) {
		if info.Name == nodeName {
			return true
		}
	}
	return false
}

func (s *edgeSim) waitNodeOnlineOnEdge(nodeName, edgeName string, timeout time.Duration) {
	s.t.Helper()
	e := s.edge(edgeName)
	s.waitNodeLease(nodeName, e.edgeAddr, timeout)
	simutil.WaitUntil(s.t, timeout, fmt.Sprintf("node %q online on %s", nodeName, edgeName), func() bool {
		return s.isNodeOnlineOnEdge(nodeName, edgeName)
	})
}

func (s *edgeSim) ConnectNodeToEdge(nodeName, edgeName string) {
	s.t.Helper()
	n, ok := s.nodes[nodeName]
	if !ok {
		s.t.Fatalf("unknown node %q", nodeName)
	}
	e := s.edge(edgeName)
	if err := n.connect(edgeName, e.sshAddr); err != nil {
		s.t.Fatalf("connect %s to %s: %v", nodeName, edgeName, err)
	}
	s.waitNodeOnlineOnEdge(nodeName, edgeName, 5*time.Second)
}

func (s *edgeSim) DropNode(nodeName string) {
	s.t.Helper()
	n, ok := s.nodes[nodeName]
	if !ok {
		s.t.Fatalf("unknown node %q", nodeName)
	}
	n.setMarkedOnline(false)
	n.drop()
	s.waitNodeLease(nodeName, "", 5*time.Second)
}

// MigrateNode drops nodeName from its current edge, waits for its Redis lease
// to clear, connects it to toEdgeName, and waits until it is online on toEdgeName.
func (s *edgeSim) MigrateNode(nodeName, toEdgeName string) {
	s.t.Helper()
	n, ok := s.nodes[nodeName]
	if !ok {
		s.t.Fatalf("unknown node %q", nodeName)
	}
	n.drop()
	s.waitNodeLease(nodeName, "", 5*time.Second)
	s.ConnectNodeToEdge(nodeName, toEdgeName)
}

// RestartEdge drops nodes attached to edgeName, closes its SSH listener and
// Server, starts a fresh Server on the exact same sshAddr and edgeAddr with
// the same Redis URL and host key, and reconnects the nodes that were attached.
func (s *edgeSim) RestartEdge(edgeName string) {
	s.t.Helper()
	e := s.edge(edgeName)

	var toReconnect []*simNode
	for _, name := range s.nodeOrder {
		n := s.nodes[name]
		if n.isMarkedOnline() && n.currentEdge() == edgeName {
			toReconnect = append(toReconnect, n)
		}
	}

	for _, n := range toReconnect {
		n.drop()
		s.waitNodeLease(n.name, "", 5*time.Second)
	}

	e.mu.Lock()
	oldLn := e.sshLn
	oldSrv := e.srv
	e.sshLn = nil
	e.srv = nil
	e.mu.Unlock()

	if oldLn != nil {
		_ = oldLn.Close()
	}
	if oldSrv != nil {
		_ = oldSrv.Close()
	}

	e.mu.Lock()
	srv, ln, sshAddr := s.startEdgeLocked(e, e.sshAddr, false)
	e.srv = srv
	e.sshLn = ln
	e.sshAddr = sshAddr
	e.mu.Unlock()

	for _, n := range toReconnect {
		s.ConnectNodeToEdge(n.name, edgeName)
	}
}

// DialClientOnEdge dials "target.tunn" via edgeName's SSH address using a real
// relayssh.RelayClient and dial.Dial over natlab.WAN.
func (s *edgeSim) DialClientOnEdge(ctx context.Context, clientName, edgeName string) (net.Conn, error) {
	e := s.edge(edgeName)
	return s.dialClientOnAddr(ctx, clientName, e.sshAddr, s.adminSigner, s.pool, nil)
}

// ── Deterministic Multi-Edge Federation Scenarios ───────────────────────────

// TestInterEdgeSimCrossEdgeRelayAndPunch verifies that a caller on edge-b can
// reach a target on edge-a both via cross-edge StreamPunch -> direct WAN AND
// (with direct UDP blackholed) via cross-edge inter-edge splice on edge-a with
// CRC32-verified bidirectional data.
func TestInterEdgeSimCrossEdgeRelayAndPunch(t *testing.T) {
	t.Parallel()
	cfg := defaultEdgeSimConfig(5001)
	cfg.directCandidates = true
	cfg.disableRelayFirst = true
	cfg.callerNAT = natlab.Cone
	cfg.targetNAT = natlab.Cone
	// Under -race + parallel CPU load, the default 8ms one-way directLatency
	// (16ms base RTT) can inflate to 27-40ms on direct-wan probes. Because
	// loopback relay (~1.3ms RTT) is much faster, pathscore.ShouldSwitch
	// (TierBonusDirectWAN=-45ms, HysteresisMinGain=25ms) rejects any
	// direct-wan upgrade probe slower than curRTT+20ms (~21.3ms). Lowering
	// directLatency to 2ms (4ms base RTT) keeps upgrade probes well below the
	// acceptance threshold, while wanWindow=3s gives the initial cross-edge
	// StreamPunch + natlab QUIC handshake headroom to win before relay starts.
	cfg.directLatency = 2 * time.Millisecond
	cfg.wanWindow = 3 * time.Second
	sim := newEdgeSim(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Phase 1: cross-edge StreamPunch -> direct WAN.
	conn, err := sim.DialClientOnEdge(ctx, "client-1", "edge-b")
	if err != nil {
		t.Fatalf("DialClientOnEdge(edge-b): %v", err)
	}
	defer conn.Close()

	// Derive the route-wait cap from the sim's WAN/upgrade windows rather than
	// a bare wall-clock constant.
	routeWait := max(5*time.Second, 4*cfg.wanWindow+3*cfg.upgradeWindow)
	if _, ok := sim.WaitForRoute(routeWait, 0, "direct-wan"); !ok {
		t.Fatalf("expected cross-edge StreamPunch to establish direct-wan route, got routes=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(12, 256, 5*time.Second); err != nil {
		t.Fatalf("direct WAN burst: %v", err)
	}
	if n := sim.edge("edge-a").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-a InterEdge.Streams() > 0 after cross-edge dial, got %d", n)
	}

	// Phase 2: blackhole direct UDP -> stream fails over to cross-edge central splice.
	routeIdx := len(sim.RouteHistory())
	streamsBefore := sim.edge("edge-a").interEdgeStreams()
	sim.BlackholeDirect(true)

	if err := drv.SendBurst(15, 384, 10*time.Second); err != nil {
		t.Fatalf("cross-edge relay failover burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if _, ok := sim.WaitForRoute(5*time.Second, routeIdx, "relay"); !ok {
		t.Fatalf("expected failover to cross-edge relay route, got routes=%v", sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error: %v", err)
	}

	// Fresh cross-edge dial with direct blackholed must also splice over inter-edge.
	conn2, err := sim.DialClientOnEdge(ctx, "client-2", "edge-b")
	if err != nil {
		t.Fatalf("fresh cross-edge DialClientOnEdge: %v", err)
	}
	defer conn2.Close()
	drv2 := newStreamDriver(conn2)
	defer func() {
		drv2.Close()
		_ = conn2.Close()
		drv2.WaitReader()
	}()
	if err := drv2.SendBurst(10, 256, 5*time.Second); err != nil {
		t.Fatalf("fresh cross-edge splice burst: %v", err)
	}
	if err := drv2.IntegrityErr(); err != nil {
		t.Fatalf("fresh cross-edge integrity error: %v", err)
	}
	if got := sim.edge("edge-a").interEdgeStreams(); got <= streamsBefore {
		t.Fatalf("expected edge-a InterEdge.Streams() > %d after cross-edge splice, got %d", streamsBefore, got)
	}
}

// TestInterEdgeSimNodeMigrationBetweenEdges migrates target edge-a -> edge-c -> edge-b
// while a caller on edge-b streams CRC32-verified frames (with direct UDP disabled
// so traffic splices cross-edge), verifying clean resume and fresh dials at each step.
func TestInterEdgeSimNodeMigrationBetweenEdges(t *testing.T) {
	t.Parallel()
	cfg := defaultEdgeSimConfig(5002)
	cfg.edges = []string{"edge-a", "edge-b", "edge-c"}
	cfg.directCandidates = false
	sim := newEdgeSim(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	conn, err := sim.DialClientOnEdge(ctx, "client-1", "edge-b")
	if err != nil {
		t.Fatalf("DialClientOnEdge(edge-b): %v", err)
	}
	defer conn.Close()

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(12, 256, 5*time.Second); err != nil {
		t.Fatalf("initial burst (target on edge-a): %v", err)
	}
	if n := sim.edge("edge-a").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-a InterEdge.Streams() > 0, got %d", n)
	}

	// Migrate target: edge-a -> edge-c.
	sim.MigrateNode("target", "edge-c")

	if err := drv.SendBurst(15, 384, 10*time.Second); err != nil {
		t.Fatalf("post-migration(edge-c) burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error after edge-c migration: %v", err)
	}
	if n := sim.edge("edge-c").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-c InterEdge.Streams() > 0 after migration, got %d", n)
	}

	// Fresh cross-edge dial on edge-b -> target on edge-c.
	conn2, err := sim.DialClientOnEdge(ctx, "client-edge-c", "edge-b")
	if err != nil {
		t.Fatalf("fresh dial after migration to edge-c: %v", err)
	}
	drv2 := newStreamDriver(conn2)
	if err := drv2.SendBurst(8, 192, 5*time.Second); err != nil {
		drv2.Close()
		_ = conn2.Close()
		drv2.WaitReader()
		t.Fatalf("fresh burst after migration to edge-c: %v", err)
	}
	drv2.Close()
	_ = conn2.Close()
	drv2.WaitReader()

	// Migrate target: edge-c -> edge-b (colocated with caller).
	sim.MigrateNode("target", "edge-b")

	if err := drv.SendBurst(15, 384, 10*time.Second); err != nil {
		t.Fatalf("post-migration(edge-b) burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error after edge-b migration: %v", err)
	}

	// Fresh cross-edge dial on edge-a -> target now on edge-b.
	conn3, err := sim.DialClientOnEdge(ctx, "client-edge-a", "edge-a")
	if err != nil {
		t.Fatalf("fresh dial on edge-a -> edge-b: %v", err)
	}
	defer conn3.Close()
	drv3 := newStreamDriver(conn3)
	defer func() {
		drv3.Close()
		_ = conn3.Close()
		drv3.WaitReader()
	}()
	if err := drv3.SendBurst(8, 192, 5*time.Second); err != nil {
		t.Fatalf("fresh burst on edge-a -> edge-b: %v", err)
	}
	if err := drv3.IntegrityErr(); err != nil {
		t.Fatalf("fresh edge-a -> edge-b integrity error: %v", err)
	}
	if n := sim.edge("edge-b").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-b InterEdge.Streams() > 0 after cross-edge dial from edge-a, got %d", n)
	}
}

// TestInterEdgeSimEdgeRestartAndPeerPoolRecovery restarts edge-a (holding target)
// on the exact same SSH + inter-edge addresses while a caller on edge-b streams
// cross-edge, verifying edge-b's Peers pool and client resume recover cleanly
// with zero byte corruption.
func TestInterEdgeSimEdgeRestartAndPeerPoolRecovery(t *testing.T) {
	t.Parallel()
	cfg := defaultEdgeSimConfig(5003)
	cfg.directCandidates = false
	sim := newEdgeSim(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := sim.DialClientOnEdge(ctx, "client-1", "edge-b")
	if err != nil {
		t.Fatalf("DialClientOnEdge(edge-b): %v", err)
	}
	defer conn.Close()

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(12, 256, 5*time.Second); err != nil {
		t.Fatalf("pre-restart burst: %v", err)
	}
	if n := sim.edge("edge-a").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-a InterEdge.Streams() > 0 before restart, got %d", n)
	}

	// Restart edge-a on the exact same SSH + inter-edge addresses and reconnect target.
	sim.RestartEdge("edge-a")

	// Primary stream must resume cleanly across the restarted inter-edge peer pool.
	if err := drv.SendBurst(20, 384, 10*time.Second); err != nil {
		t.Fatalf("post-restart burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error after edge-a restart: %v", err)
	}
	if n := sim.edge("edge-a").interEdgeStreams(); n == 0 {
		t.Fatalf("expected restarted edge-a InterEdge.Streams() > 0, got %d", n)
	}

	// Fresh cross-edge dial on edge-b must also succeed cleanly.
	conn2, err := sim.DialClientOnEdge(ctx, "client-2", "edge-b")
	if err != nil {
		t.Fatalf("post-restart fresh DialClientOnEdge: %v", err)
	}
	defer conn2.Close()
	drv2 := newStreamDriver(conn2)
	defer func() {
		drv2.Close()
		_ = conn2.Close()
		drv2.WaitReader()
	}()
	if err := drv2.SendBurst(10, 256, 5*time.Second); err != nil {
		t.Fatalf("post-restart fresh burst: %v", err)
	}
	if err := drv2.IntegrityErr(); err != nil {
		t.Fatalf("post-restart fresh integrity error: %v", err)
	}
}

// TestInterEdgeSimCrossEdgePeerRelayFailover places both caller and target behind
// Symmetric NAT across two edges (caller on edge-b, target on edge-a,
// peer-relay-1 on edge-a, peer-relay-2 on edge-b), verifies cross-edge
// StreamRelay arms peer-relays, drops peer-relay-1, and verifies failover with
// zero byte corruption.
func TestInterEdgeSimCrossEdgePeerRelayFailover(t *testing.T) {
	t.Parallel()
	cfg := defaultEdgeSimConfig(5004)
	cfg.callerNAT = natlab.Symmetric
	cfg.targetNAT = natlab.Symmetric
	cfg.directCandidates = false
	cfg.disableRelayFirst = true
	cfg.peerRelayLatency = 5 * time.Millisecond
	cfg.peerRelayWindow = 2 * time.Second
	cfg.upgradeWindow = 2 * time.Second
	cfg.numPeerRelays = 2
	cfg.nodeEdges = map[string]string{
		"target":       "edge-a",
		"peer-relay-1": "edge-a",
		"peer-relay-2": "edge-b",
	}
	sim := newEdgeSim(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := sim.DialClientOnEdge(ctx, "client-1", "edge-b")
	if err != nil {
		t.Fatalf("DialClientOnEdge(edge-b): %v", err)
	}
	defer conn.Close()

	if _, ok := sim.WaitForRoute(5*time.Second, 0, "peer-relay"); !ok {
		t.Fatalf("expected cross-edge peer-relay route under Symmetric<->Symmetric NAT, got routes=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer func() {
		drv.Close()
		_ = conn.Close()
		drv.WaitReader()
	}()

	if err := drv.SendBurst(15, 256, 5*time.Second); err != nil {
		t.Fatalf("pre-drop cross-edge peer-relay burst: %v", err)
	}
	if n := sim.edge("edge-a").interEdgeStreams(); n == 0 {
		t.Fatalf("expected edge-a InterEdge.Streams() > 0 from cross-edge StreamRelay/StreamPunch, got %d", n)
	}

	// Drop peer-relay-1 (on edge-a) and blackhole its UDP endpoint.
	sim.SetPeerRelayImpairment("peer-relay-1", natlab.Impairment{LossRate: 1.0})
	sim.DropNode("peer-relay-1")

	routeIdx := len(sim.RouteHistory())

	// Stream must fail over cleanly to peer-relay-2 (on edge-b) or cross-edge relay with 0 corruption.
	if err := drv.SendBurst(20, 384, 10*time.Second); err != nil {
		t.Fatalf("post-drop failover burst: %v (routes=%v)", err, sim.RouteHistory())
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("integrity error: %v", err)
	}
	if _, ok := sim.WaitForRoute(5*time.Second, routeIdx, "peer-relay", "relay"); !ok {
		t.Fatalf("expected failover route after dropping peer-relay-1, got routes=%v", sim.RouteHistory())
	}
}
