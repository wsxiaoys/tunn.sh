package serversim

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/expose"
	"tunn.sh/internal/server"
	"tunn.sh/internal/x/testing/natlab"
)

// TestInterEdgeSimChaos runs seeded randomized multi-edge federation chaos
// across 3 real internal/server.Server edges sharing miniredis, migrating
// nodes across edges, restarting random edges, injecting UDP faults, roaming
// callers, and verifying zero byte corruption.
//
// Default CI: 3 fixed seeds x 10 steps.
// Local soak: INTEREDGESIM_SEEDS=20 INTEREDGESIM_STEPS=15 go test -race -count=1 ./e2e/sim/server -run TestInterEdgeSimChaos
func TestInterEdgeSimChaos(t *testing.T) {
	seeds, steps := simutil.ParseChaosConfig(t, "INTEREDGESIM", []int64{5101, 5102, 5103}, 10)
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runInterEdgeChaosSeed(t, seed, steps)
		})
	}
}

func runInterEdgeChaosSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	cfg := defaultEdgeSimConfig(seed)
	cfg.edges = []string{"edge-a", "edge-b", "edge-c"}
	cfg.numPeerRelays = 2
	cfg.nodeEdges = map[string]string{
		"target":       "edge-a",
		"peer-relay-1": "edge-a",
		"peer-relay-2": "edge-b",
	}
	switch seed % 3 {
	case 1:
		cfg.callerNAT = natlab.Symmetric
		cfg.targetNAT = natlab.Symmetric
		cfg.directCandidates = false
	case 2:
		cfg.directCandidates = true
		cfg.callerNAT = natlab.Cone
		cfg.targetNAT = natlab.Cone
	default:
		cfg.directCandidates = true
	}

	sim := newEdgeSim(t, cfg)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d routes=%v\nrepro: INTEREDGESIM_SEED=%d INTEREDGESIM_STEPS=%d go test -race -count=1 ./e2e/sim/server -run TestInterEdgeSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, sim.RouteHistory(), seed, steps, strings.Join(trace, "\n  "))
	}

	pickOtherEdge := func(current string) string {
		var others []string
		for _, e := range cfg.edges {
			if e != current {
				others = append(others, e)
			}
		}
		return others[rng.Intn(len(others))]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	primaryConn, err := sim.DialClientOnEdge(ctx, "client-primary", "edge-b")
	if err != nil {
		failf("initial DialClientOnEdge(edge-b) failed: %v", err)
	}
	defer primaryConn.Close()

	primary := newStreamDriver(primaryConn)
	defer func() {
		primary.Close()
		_ = primaryConn.Close()
		primary.WaitReader()
	}()

	record("initial-burst(caller=edge-b,target=edge-a)")
	if err := primary.SendBurst(6, 192, 5*time.Second); err != nil {
		failf("initial burst failed: %v", err)
	}

	directBlackholed := false
	directDegraded := false
	secondarySeq := 0

	for step := 1; step <= steps; step++ {
		if err := primary.IntegrityErr(); err != nil {
			failf("step %d: primary integrity error: %v", step, err)
		}

		switch rng.Intn(8) {
		case 0:
			// Migrate target to another edge.
			from := sim.nodes["target"].currentEdge()
			to := pickOtherEdge(from)
			record(fmt.Sprintf("step %d: migrate-target %s -> %s", step, from, to))
			sim.MigrateNode("target", to)

		case 1:
			// Migrate a peer-relay to another edge.
			prName := fmt.Sprintf("peer-relay-%d", 1+rng.Intn(cfg.numPeerRelays))
			from := sim.nodes[prName].currentEdge()
			to := pickOtherEdge(from)
			record(fmt.Sprintf("step %d: migrate-%s %s -> %s", step, prName, from, to))
			sim.MigrateNode(prName, to)

		case 2:
			// Restart a random edge (same SSH + inter-edge addresses).
			ename := cfg.edges[rng.Intn(len(cfg.edges))]
			record(fmt.Sprintf("step %d: restart-%s", step, ename))
			sim.RestartEdge(ename)

		case 3:
			// Drop & reconnect target on its current edge.
			curEdge := sim.nodes["target"].currentEdge()
			record(fmt.Sprintf("step %d: drop-reconnect-target(edge=%s)", step, curEdge))
			sim.DropNode("target")
			time.Sleep(40 * time.Millisecond)
			sim.ConnectNodeToEdge("target", curEdge)

		case 4:
			// Toggle direct UDP blackhole / degrade / recover.
			switch rng.Intn(3) {
			case 0:
				directBlackholed = !directBlackholed
				directDegraded = false
				record(fmt.Sprintf("step %d: blackhole-direct=%v", step, directBlackholed))
				sim.BlackholeDirect(directBlackholed)
			case 1:
				directDegraded = !directDegraded
				directBlackholed = false
				record(fmt.Sprintf("step %d: degrade-direct=%v", step, directDegraded))
				if directDegraded {
					sim.SetDirectImpairment(natlab.Impairment{Latency: 120 * time.Millisecond, LossRate: 0.25})
				} else {
					sim.SetDirectImpairment(natlab.Impairment{Latency: cfg.directLatency})
				}
			default:
				directBlackholed = false
				directDegraded = false
				record(fmt.Sprintf("step %d: recover-direct", step))
				sim.BlackholeDirect(false)
			}

		case 5:
			// Roam caller.
			record(fmt.Sprintf("step %d: roam-caller", step))
			sim.Roam()

		case 6:
			// Concurrent secondary client dial on a random edge + CRC32 echo burst.
			secondarySeq++
			cname := fmt.Sprintf("client-sec-%d", secondarySeq)
			ename := cfg.edges[rng.Intn(len(cfg.edges))]
			record(fmt.Sprintf("step %d: secondary-dial-%s(edge=%s,targetEdge=%s)", step, cname, ename, sim.nodes["target"].currentEdge()))
			dctx, dcancel := context.WithTimeout(ctx, 6*time.Second)
			c2, err := sim.DialClientOnEdge(dctx, cname, ename)
			dcancel()
			if err != nil {
				failf("step %d: secondary dial %s on %s failed: %v", step, cname, ename, err)
			}
			drv2 := newStreamDriver(c2)
			burstErr := drv2.SendBurst(4, 128, 5*time.Second)
			drv2.Close()
			_ = c2.Close()
			drv2.WaitReader()
			if burstErr != nil {
				failf("step %d: secondary burst %s on %s failed: %v", step, cname, ename, burstErr)
			}

		case 7:
			// Primary CRC32 burst.
			record(fmt.Sprintf("step %d: primary-burst(targetEdge=%s)", step, sim.nodes["target"].currentEdge()))
			if err := primary.SendBurst(5, 256, 8*time.Second); err != nil {
				failf("step %d: primary burst failed: %v", step, err)
			}
		}

		time.Sleep(time.Duration(25+rng.Intn(40)) * time.Millisecond)
	}

	// Restore all faults cleanly at the end.
	record("restore-all-faults")
	sim.BlackholeDirect(false)
	for i := 0; i < cfg.numPeerRelays; i++ {
		prName := fmt.Sprintf("peer-relay-%d", i+1)
		sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: cfg.peerRelayLatency})
		if !sim.nodes[prName].isMarkedOnline() {
			sim.ConnectNodeToEdge(prName, sim.nodes[prName].currentEdge())
		}
	}
	if !sim.nodes["target"].isMarkedOnline() {
		sim.ConnectNodeToEdge("target", sim.nodes["target"].currentEdge())
	}

	// Verify primary stream recovers with 0 byte corruption.
	record("final-primary-burst")
	if err := primary.SendBurst(10, 256, 10*time.Second); err != nil {
		failf("final primary burst failed: %v", err)
	}
	if err := primary.IntegrityErr(); err != nil {
		failf("final primary integrity error: %v", err)
	}

	// Verify fresh cross-edge secondary dial (explicitly from a different edge than target).
	targetEdge := sim.nodes["target"].currentEdge()
	crossEdge := pickOtherEdge(targetEdge)
	record(fmt.Sprintf("final-cross-edge-dial(caller=%s,target=%s)", crossEdge, targetEdge))
	finalConn, err := sim.DialClientOnEdge(ctx, "client-final", crossEdge)
	if err != nil {
		failf("final cross-edge DialClientOnEdge(%s -> %s) failed: %v", crossEdge, targetEdge, err)
	}
	defer finalConn.Close()
	finalDrv := newStreamDriver(finalConn)
	defer func() {
		finalDrv.Close()
		_ = finalConn.Close()
		finalDrv.WaitReader()
	}()
	if err := finalDrv.SendBurst(8, 256, 6*time.Second); err != nil {
		failf("final cross-edge burst failed: %v", err)
	}
	if err := finalDrv.IntegrityErr(); err != nil {
		failf("final cross-edge integrity error: %v", err)
	}
}

type simRewriteTransport struct {
	base string
	rt   http.RoundTripper
}

func (t *simRewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(t.base, "http://")
	return t.rt.RoundTrip(clone)
}

// TestInterEdgeSimExposeWebSocketBackendCloseNoLeak stands up two real
// internal/server.Server edges sharing miniredis with ExposeDomain enabled,
// registers a WebSocket backend on edge-b that closes first immediately after
// sending a frame, proxies cross-edge WebSocket upgrades through edge-a's
// public HTTP handler -> inter-edge yamux -> edge-b's ServeInterEdgeExpose,
// and asserts zero leaked reverse-proxy copier goroutines and zero lingering
// inter-edge streams.
func TestInterEdgeSimExposeWebSocketBackendCloseNoLeak(t *testing.T) {
	mr := miniredis.RunT(t)
	redisURL := "redis://" + mr.Addr()
	dir := t.TempDir()

	startExposeEdge := func(name string) *server.Server {
		t.Helper()
		var srv *server.Server
		var err error
		simutil.WaitUntil(t, 5*time.Second, "server.New("+name+")", func() bool {
			srv, err = server.New(server.Config{
				RedisURL:     redisURL,
				EdgeAddr:     allocLoopbackAddr(t),
				HostKeyPath:  filepath.Join(dir, name+"_host_ed25519"),
				Public:       "tunn.sh",
				WebAddr:      "127.0.0.1:0",
				ExposeDomain: "expose.example.com",
			})
			return err == nil
		})
		t.Cleanup(func() { _ = srv.Close() })
		return srv
	}

	edgeA := startExposeEdge("edge-a")
	edgeB := startExposeEdge("edge-b")

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nws-ok\n")
		_ = rw.Flush()
	}))
	t.Cleanup(backend.Close)

	_, adminPub := mintSSHSigner(t)
	room, err := edgeB.Mesh.Store.CreateRoom(adminPub)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	rt, err := edgeB.Expose.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "demo",
		MemberKey: adminPub,
		Transport: &simRewriteTransport{base: backend.URL, rt: backend.Client().Transport},
	})
	if err != nil {
		t.Fatalf("edgeB.Expose.Register: %v", err)
	}
	t.Cleanup(func() { edgeB.Expose.UnregisterRoute(rt) })

	// Serve edge-a's public HTTP front door.
	frontA := httptest.NewServer(edgeA.Web.Handler)
	t.Cleanup(frontA.Close)
	frontAddr := strings.TrimPrefix(frontA.URL, "http://")
	publicHost := rt.HostLabel + ".expose.example.com"

	doUpgrade := func(keepOpen bool) net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", frontAddr, 3*time.Second)
		if err != nil {
			t.Fatalf("dial edge-a front door: %v", err)
		}
		req := "GET /ws HTTP/1.1\r\nHost: " + publicHost + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
		if _, err := io.WriteString(conn, req); err != nil {
			_ = conn.Close()
			t.Fatalf("write upgrade: %v", err)
		}
		br := bufio.NewReader(conn)
		status, err := br.ReadString('\n')
		if err != nil || !strings.Contains(status, "101") {
			_ = conn.Close()
			t.Fatalf("upgrade status = (%q, %v)", status, err)
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				_ = conn.Close()
				t.Fatalf("upgrade header: %v", err)
			}
			if line == "\r\n" {
				break
			}
		}
		msg, err := br.ReadString('\n')
		if err != nil || msg != "ws-ok\n" {
			_ = conn.Close()
			t.Fatalf("ws payload = (%q, %v)", msg, err)
		}
		if _, err := br.Read(make([]byte, 1)); err != io.EOF {
			_ = conn.Close()
			t.Fatalf("expected EOF on backend close, got %v", err)
		}
		if !keepOpen {
			_ = conn.Close()
			return nil
		}
		return conn
	}

	// Warm up inter-edge data stripes first so baseline goroutines include pool sessions.
	for range 6 {
		doUpgrade(false)
	}
	if got := edgeB.InterEdge.Streams(); got < 6 {
		t.Fatalf("warmup inter-edge streams = %d, want >= 6", got)
	}
	beforeStreams := edgeB.InterEdge.Streams()
	time.Sleep(80 * time.Millisecond)
	runtime.GC()
	baseG := runtime.NumGoroutine()

	// Run 10 cross-edge WebSockets where backend closes first while client holds
	// its TCP socket open (simulating a half-open/slow client).
	var held []net.Conn
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	for range 10 {
		held = append(held, doUpgrade(true))
	}

	if got := edgeB.InterEdge.Streams(); got != beforeStreams+10 {
		t.Fatalf("inter-edge streams = %d, want %d", got, beforeStreams+10)
	}

	deadline := time.Now().Add(2 * time.Second)
	var afterG int
	for time.Now().Before(deadline) {
		runtime.GC()
		afterG = runtime.NumGoroutine()
		if afterG <= baseG+4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	buf := make([]byte, 1<<20)
	stacks := string(buf[:runtime.Stack(buf, true)])
	if strings.Contains(stacks, "copyToBackend") || strings.Contains(stacks, "copyFromBackend") || strings.Contains(stacks, "ServeInterEdgeExpose") {
		t.Fatalf("leaked cross-edge WebSocket goroutine (before=%d after=%d)", baseG, afterG)
	}
	if afterG > baseG+4 {
		t.Fatalf("goroutine leak after 10 cross-edge expose WebSockets: before=%d after=%d (+%d)", baseG, afterG, afterG-baseG)
	}
}
