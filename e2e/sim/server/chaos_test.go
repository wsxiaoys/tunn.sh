package serversim

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

// TestServerSimChaos runs seeded randomized control-plane and data-plane chaos
// against a real internal/server.Server, real SSH node tunnels, real
// listener.Listener nodes, and real relayssh + dial.Dial clients over natlab.WAN.
//
// Default CI: 3 fixed seeds x 10 steps.
// Local soak: SERVERSIM_SEEDS=20 SERVERSIM_STEPS=15 go test -race -count=1 ./e2e/sim/server -run TestServerSimChaos
func TestServerSimChaos(t *testing.T) {
	seeds, steps := simutil.ParseChaosConfig(t, "SERVERSIM", []int64{4001, 4002, 4003}, 10)
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runChaosSeed(t, seed, steps)
		})
	}
}

func runChaosSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	opts := defaultSimOptions(seed)
	opts.numPeerRelays = 2
	switch seed % 3 {
	case 1:
		opts.callerNAT = natlab.Symmetric
		opts.targetNAT = natlab.Symmetric
		opts.directCandidates = false
	case 2:
		opts.directCandidates = true
		opts.callerNAT = natlab.Cone
		opts.targetNAT = natlab.Cone
	default:
		opts.directCandidates = true
	}

	sim := newServerSim(t, opts)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d routes=%v\nrepro: SERVERSIM_SEED=%d SERVERSIM_STEPS=%d go test -race -count=1 ./e2e/sim/server -run TestServerSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, sim.RouteHistory(), seed, steps, strings.Join(trace, "\n  "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	primaryConn, err := sim.DialClient(ctx, "client-primary")
	if err != nil {
		failf("initial DialClient failed: %v", err)
	}
	defer primaryConn.Close()

	primary := newStreamDriver(primaryConn)
	defer func() {
		primary.Close()
		_ = primaryConn.Close()
		primary.WaitReader()
	}()

	record("initial-burst")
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

		switch rng.Intn(7) {
		case 0:
			// Restart real internal/server + reconnect all online nodes.
			record(fmt.Sprintf("step %d: restart-server", step))
			sim.RestartServer()

		case 1:
			// Drop & reconnect target node.
			record(fmt.Sprintf("step %d: drop-reconnect-target", step))
			sim.DropNode("target")
			time.Sleep(40 * time.Millisecond)
			sim.ReconnectNode("target")

		case 2:
			// Drop & reconnect a peer-relay node.
			prName := fmt.Sprintf("peer-relay-%d", 1+rng.Intn(opts.numPeerRelays))
			record(fmt.Sprintf("step %d: drop-reconnect-%s", step, prName))
			sim.SetPeerRelayImpairment(prName, natlab.Impairment{LossRate: 1.0})
			sim.DropNode(prName)
			time.Sleep(40 * time.Millisecond)
			sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: opts.peerRelayLatency})
			sim.ReconnectNode(prName)

		case 3:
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
					sim.SetDirectImpairment(natlab.Impairment{Latency: opts.directLatency})
				}
			default:
				directBlackholed = false
				directDegraded = false
				record(fmt.Sprintf("step %d: recover-direct", step))
				sim.BlackholeDirect(false)
			}

		case 4:
			// Roam caller (Rebind + NetChange + Probe).
			record(fmt.Sprintf("step %d: roam-caller", step))
			sim.Roam()

		case 5:
			// Concurrent secondary client dial & CRC32 echo burst.
			secondarySeq++
			cname := fmt.Sprintf("client-sec-%d", secondarySeq)
			record(fmt.Sprintf("step %d: secondary-dial-%s", step, cname))
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			c2, err := sim.DialClient(dctx, cname)
			dcancel()
			if err != nil {
				failf("step %d: secondary dial %s failed: %v", step, cname, err)
			}
			drv2 := newStreamDriver(c2)
			burstErr := drv2.SendBurst(4, 128, 5*time.Second)
			drv2.Close()
			_ = c2.Close()
			drv2.WaitReader()
			if burstErr != nil {
				failf("step %d: secondary burst %s failed: %v", step, cname, burstErr)
			}

		case 6:
			// Primary client bidirectional CRC32 burst.
			record(fmt.Sprintf("step %d: primary-burst", step))
			if err := primary.SendBurst(5, 256, 8*time.Second); err != nil {
				failf("step %d: primary burst failed: %v", step, err)
			}
		}

		time.Sleep(time.Duration(25+rng.Intn(40)) * time.Millisecond)
	}

	// Restore all faults cleanly at the end.
	record("restore-all-faults")
	sim.BlackholeDirect(false)
	for i := 0; i < opts.numPeerRelays; i++ {
		prName := fmt.Sprintf("peer-relay-%d", i+1)
		sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: opts.peerRelayLatency})
		if !sim.isNodeOnline(prName) {
			sim.ReconnectNode(prName)
		}
	}
	if !sim.isNodeOnline("target") {
		sim.ReconnectNode("target")
	}

	// Verify primary client stream recovers and finishes with 0 integrity errors.
	record("final-primary-burst")
	if err := primary.SendBurst(10, 256, 10*time.Second); err != nil {
		failf("final primary burst failed: %v", err)
	}
	if err := primary.IntegrityErr(); err != nil {
		failf("final primary integrity error: %v", err)
	}

	// Verify a fresh secondary client dial also succeeds cleanly.
	record("final-fresh-dial")
	finalConn, err := sim.DialClient(ctx, "client-final")
	if err != nil {
		failf("final fresh DialClient failed: %v", err)
	}
	defer finalConn.Close()
	finalDrv := newStreamDriver(finalConn)
	defer func() {
		finalDrv.Close()
		_ = finalConn.Close()
		finalDrv.WaitReader()
	}()
	if err := finalDrv.SendBurst(8, 256, 6*time.Second); err != nil {
		failf("final fresh burst failed: %v", err)
	}
	if err := finalDrv.IntegrityErr(); err != nil {
		failf("final fresh integrity error: %v", err)
	}
}

// TestServerSimMalformedSignalFrameIsolation connects a misbehaving restricted
// node that returns non-JSON, empty, and >8192B punch payloads over StreamPunch
// against a real internal/server.Server SSH `signal` session, while a healthy
// concurrent signal request to `target` is in flight on the same stream.
func TestServerSimMalformedSignalFrameIsolation(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(4401)
	opts.directCandidates = false
	opts.numPeerRelays = 0
	sim := newServerSim(t, opts)

	// Enroll and connect a misbehaving restricted node over real SSH subsystem.
	badSigner, badPub := mintSSHSigner(t)
	if _, err := sim.srv.Mesh.AddNodeWithOptions(sim.roomID, badPub, store.AddNodeOptions{
		Name:       "faulty",
		Restricted: true,
	}); err != nil {
		t.Fatalf("AddNodeWithOptions(faulty): %v", err)
	}
	badSSH, err := gossh.Dial("tcp", sim.addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(badSigner)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("faulty ssh dial: %v", err)
	}
	t.Cleanup(func() { _ = badSSH.Close() })
	badCh, badReqs, err := badSSH.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("faulty open channel: %v", err)
	}
	go gossh.DiscardRequests(badReqs)
	if ok, err := badCh.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem})); err != nil || !ok {
		t.Fatalf("faulty subsystem: ok=%v err=%v", ok, err)
	}
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	badSess, err := yamux.Client(badCh, ycfg)
	if err != nil {
		t.Fatalf("faulty yamux.Client: %v", err)
	}
	t.Cleanup(func() { _ = badSess.Close() })
	ctrlSt, err := badSess.OpenStream()
	if err != nil {
		t.Fatalf("faulty ctrl open: %v", err)
	}
	badCtrl := proto.NewConn(ctrlSt)
	if err := badCtrl.Send(proto.Msg{
		Type: proto.TypeHello, Version: proto.Version,
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch},
	}); err != nil {
		t.Fatalf("faulty hello: %v", err)
	}
	if w, err := badCtrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("faulty welcome: (%+v, %v)", w, err)
	}

	holdPunch := make(chan struct{})
	holdStarted := make(chan struct{}, 2)
	t.Cleanup(func() { close(holdPunch) })
	go func() {
		for {
			st, err := badSess.AcceptStream()
			if err != nil {
				return
			}
			go func(st *yamux.Stream) {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				switch req.Token {
				case "hold":
					holdStarted <- struct{}{}
					<-holdPunch
					_, _ = io.WriteString(st, `{"ok":true}`+"\n")
				case "invalid-json":
					_, _ = io.WriteString(st, "<<<not-json>>>\n")
				case "oversized-json":
					_, _ = io.WriteString(st, `{"pad":"`+strings.Repeat("z", 8170)+`"}`+"\n")
				}
			}(st)
		}
	}()

	simutil.WaitUntil(t, 3*time.Second, "faulty node online", func() bool {
		return sim.srv.Mesh.HoldsNode(sim.roomID, badPub)
	})

	// Open real SSH `signal` session as admin.
	adminSSH, err := gossh.Dial("tcp", sim.addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(sim.adminSigner)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("admin ssh dial: %v", err)
	}
	t.Cleanup(func() { _ = adminSSH.Close() })
	sigSess, err := adminSSH.NewSession()
	if err != nil {
		t.Fatalf("admin NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sigSess.Close() })
	sigIn, err := sigSess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	sigOut, err := sigSess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sigSess.Start("signal"); err != nil {
		t.Fatalf("start signal: %v", err)
	}

	readResp := func() proto.SignalResp {
		t.Helper()
		ch := make(chan struct {
			resp proto.SignalResp
			err  error
		}, 1)
		go func() {
			var r proto.SignalResp
			err := proto.ReadSignalResp(sigOut, &r)
			ch <- struct {
				resp proto.SignalResp
				err  error
			}{r, err}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("ReadSignalResp failed (signal stream broken): %v", res.err)
			}
			return res.resp
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SignalResp")
			return proto.SignalResp{}
		}
	}

	// Keep ID=1 in flight so we can also test duplicate active req.ID.
	pHold, _ := json.Marshal(link.PunchReq{Token: "hold", Version: 1})
	if err := proto.WriteSignalReq(sigIn, proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "faulty", Payload: pHold}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-holdStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("hold punch did not reach faulty node")
	}

	// Trigger invalid JSON and oversized JSON punch responses from faulty node.
	for i, tok := range []string{"invalid-json", "oversized-json"} {
		id := uint64(2 + i)
		p, _ := json.Marshal(link.PunchReq{Token: tok, Version: 1})
		if err := proto.WriteSignalReq(sigIn, proto.SignalReq{ID: id, Op: proto.SignalOpPunch, Target: "faulty", Payload: p}); err != nil {
			t.Fatal(err)
		}
		r := readResp()
		if r.ID != id || r.OK || r.Error == "" {
			t.Fatalf("%s resp = %+v, want error frame", tok, r)
		}
	}

	// Duplicate active ID=1 returns error frame without killing the stream.
	if err := proto.WriteSignalReq(sigIn, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "target"}); err != nil {
		t.Fatal(err)
	}
	if rDup := readResp(); rDup.ID != 1 || rDup.OK || !strings.Contains(rDup.Error, "duplicate") {
		t.Fatalf("duplicate ID resp = %+v, want duplicate error frame", rDup)
	}

	// Healthy resolve to target over the exact same signal stream still succeeds.
	if err := proto.WriteSignalReq(sigIn, proto.SignalReq{ID: 10, Op: proto.SignalOpResolve, Target: "target"}); err != nil {
		t.Fatal(err)
	}
	r10 := readResp()
	var info proto.ResolveInfo
	if r10.ID != 10 || !r10.OK || json.Unmarshal(r10.Payload, &info) != nil || info.Name != "target" {
		t.Fatalf("healthy resolve after faulty punch = %+v", r10)
	}
}
