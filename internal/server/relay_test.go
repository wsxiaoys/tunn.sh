package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// relayHello is a node hello advertising the relay kind with one srflx
// candidate, as a direct-listener node reports.
func relayHello(port int) proto.Msg {
	return proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}}}
}

// relayNodeAck is what a fake relay node does after reading a RelayControl:
// answer OK, refuse, or stay silent (so the server's relayTimeout must bound
// the exchange).
type relayNodeAck int

const (
	relayAckOK relayNodeAck = iota
	relayAckRefuse
	relayAckSilent
)

// serveRelayNode answers every StreamRelay with RelayControlResp{OK:true} and
// reports each RelayControl it read on ctrls (dropped when nil).
func serveRelayNode(sess *yamux.Session, ctrls chan<- link.RelayControl) {
	serveRelayNodeHook(sess, ctrls, nil)
}

// serveRelayNodeHook answers every StreamRelay on sess. For each control it
// reports the control on ctrls (dropped when nil), calls hook (nil answers OK)
// to decide the reply, then writes it — except relayAckSilent, which leaves the
// stream unanswered so the server has to time it out. A hook may block, which
// delays that stream's ack; tests use it to prove signaling concurrency, that
// the offer does not wait on B, and that a ready relay is not stalled by a slow
// one.
func serveRelayNodeHook(sess *yamux.Session, ctrls chan<- link.RelayControl, hook func(link.RelayControl) relayNodeAck) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			h, err := proto.ReadStreamHeader(st)
			if err != nil || h.Kind != proto.StreamRelay {
				st.Close()
				continue
			}
			var c link.RelayControl
			if err := proto.ReadRelayLine(st, &c); err != nil {
				st.Close()
				continue
			}
			if ctrls != nil {
				select {
				case ctrls <- c:
				default:
				}
			}
			// Answer on its own goroutine, so a delaying hook never stalls the
			// accept loop while a test keeps one node's peer pending.
			go func(st *yamux.Stream, c link.RelayControl) {
				ack := relayAckOK
				if hook != nil {
					ack = hook(c)
				}
				switch ack {
				case relayAckRefuse:
					_ = proto.WriteRelayLine(st, link.RelayControlResp{OK: false, Error: "relay busy"})
					st.Close()
				case relayAckSilent:
					// Leave the stream open; the server's relayTimeout must close it.
				default:
					_ = proto.WriteRelayLine(st, link.RelayControlResp{OK: true})
					st.Close()
				}
			}(st, c)
		}
	}()
}

// ackAfter answers a RelayControl OK after d, so the server's setup of that peer
// stays pending for d — long enough for setupRelays to return early in a
// fast-return test, yet bounded so the setup goroutine always finishes.
func ackAfter(d time.Duration) func(link.RelayControl) relayNodeAck {
	return func(link.RelayControl) relayNodeAck {
		time.Sleep(d)
		return relayAckOK
	}
}

// coneCallerReq is a relay request from a cone-NAT caller: it advertises the
// srflx candidate the caller gathered, as a real client does. A caller with no
// srflx candidate of its own is symmetric and cannot punch an in-room relay's
// NAT, so the fixtures that mean to exercise relay setup must present one.
func coneCallerReq() link.RelayReq {
	return link.RelayReq{Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.5", Port: 51000}}}
}

// An authorized caller relays to a same-edge target through a same-edge relay:
// the server signals both R and B over StreamRelay and returns one offer whose
// token is the one R armed for the caller.
func TestRelaySameEdge(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := s.Mesh.AddNode(room, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room, relayKey, "relay"); err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, s, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, s, relayKey, relayHello(40002))
	bCtrls, rCtrls := make(chan link.RelayControl, 4), make(chan link.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	serveRelayNode(sessR, rCtrls)
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	payload, err := json.Marshal(coneCallerReq())
	if err != nil {
		t.Fatal(err)
	}
	resps := s.handleSignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", proto.SignalReq{
		ID: 1, Op: proto.SignalOpRelay, Target: "gpu", Payload: payload,
	})
	if len(resps) != 2 {
		t.Fatalf("signal relay emitted %d frames, want 2 (1 More:true + 1 terminal): %+v", len(resps), resps)
	}
	if !resps[0].OK || !resps[0].More {
		t.Fatalf("frame 0 = %+v, want OK=true More=true", resps[0])
	}
	if !resps[1].OK || resps[1].More {
		t.Fatalf("frame 1 = %+v, want OK=true More=false", resps[1])
	}
	var term link.RelayResp
	if err := json.Unmarshal(resps[1].Payload, &term); err != nil || !term.OK || len(term.Relays) != 0 {
		t.Fatalf("terminal payload = %q (%v), want OK=true with no duplicate relays", resps[1].Payload, err)
	}
	var resp link.RelayResp
	if err := json.Unmarshal(resps[0].Payload, &resp); err != nil {
		t.Fatalf("relay response %q: %v", resps[0].Payload, err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Token == "" {
		t.Fatalf("RelayResp = %+v", resp)
	}
	if resp.Relays[0].Amp {
		t.Fatalf("in-room offer.Amp = true, want false")
	}
	if resp.Relays[0].TargetHostKey != fakeNodeHostKey || resp.Relays[0].VNI == 0 ||
		resp.Relays[0].PunchToken == "" || len(resp.Relays[0].Candidates) != 1 {
		t.Fatalf("offer = %+v; want target host key, VNI, punch token, and relay candidates", resp.Relays[0])
	}

	rCtrl := <-rCtrls
	if rCtrl.Role != "relay" || rCtrl.VNI != resp.Relays[0].VNI || rCtrl.TokenA != resp.Relays[0].Token ||
		rCtrl.TokenB == "" || len(rCtrl.PeerACands) != 1 || len(rCtrl.PeerBCands) != 1 ||
		rCtrl.BindLifetimeMs <= 0 || rCtrl.SteadyStateLifetimeMs <= 0 {
		t.Fatalf("R control = %+v", rCtrl)
	}
	bCtrl := <-bCtrls
	if bCtrl.Role != "target" || bCtrl.VNI != rCtrl.VNI || bCtrl.Token != rCtrl.TokenB ||
		bCtrl.PunchToken != resp.Relays[0].PunchToken || len(bCtrl.RelayCands) != 1 ||
		bCtrl.BindLifetimeMs <= 0 {
		t.Fatalf("B control = %+v", bCtrl)
	}
}

// A caller on one edge relays through a relay and target another edge holds:
// both StreamRelay streams are spliced across the inter-edge path.
func TestRelayCrossEdge(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newRedisServer(t, mr, freeEdgeAddr(t)), newRedisServer(t, mr, freeEdgeAddr(t))
	_, adminKey := sessionKeyPair(t)
	room, err := a.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := a.Mesh.AddNode(room.ID, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mesh.AddNode(room.ID, relayKey, "relay"); err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, a, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, a, relayKey, relayHello(40002))
	bCtrls, rCtrls := make(chan link.RelayControl, 4), make(chan link.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	serveRelayNode(sessR, rCtrls)
	waitFor(t, "leases registered", func() bool {
		return leaseIn(t, mr, relayKey)["edge_id"] != nil && leaseIn(t, mr, targetKey)["edge_id"] != nil
	})
	// B's presence view must show both of A's nodes before a pick can see them.
	waitFor(t, "b sees the nodes", func() bool { return len(b.Mesh.Online(room.ID)) == 2 })

	resp, err := b.relaySignalCollect(t.Context(), adminKey, "198.51.100.5", "gpu", coneCallerReq())
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Token == "" {
		t.Fatalf("cross-edge RelayResp = %+v", resp)
	}
	if rCtrl := <-rCtrls; rCtrl.Role != "relay" || rCtrl.TokenA != resp.Relays[0].Token {
		t.Fatalf("R control = %+v", rCtrl)
	}
	if bCtrl := <-bCtrls; bCtrl.Role != "target" {
		t.Fatalf("B control = %+v", bCtrl)
	}
}

// relay fails cleanly — an application error for an unauthorized caller or
// empty target, and a fast OK:false RelayResp for a room with no eligible
// relay.
func TestRelayErrors(t *testing.T) {
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	// The only node serves ssh, not relay: nothing to pick.
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	adminKey := store.KeyString(adminPK)
	start := time.Now()
	sigResp := s.handleSignalOne(t.Context(), adminKey, "198.51.100.5", proto.SignalReq{
		ID: 1, Op: proto.SignalOpRelay, Target: "gpu",
	})
	if d := time.Since(start); d > time.Second {
		t.Fatalf("no in-room relay room took %v; want a fast error", d)
	}
	if !sigResp.OK {
		t.Fatalf("signal relay = %+v, want OK=true with RelayResp error", sigResp)
	}
	var resp link.RelayResp
	if err := json.Unmarshal(sigResp.Payload, &resp); err != nil {
		t.Fatalf("relay response %q: %v", sigResp.Payload, err)
	}
	if resp.OK || !strings.Contains(resp.Error, "no peer relay available") || resp.Code != link.ErrCodeNoRelay {
		t.Fatalf("no in-room relay RelayResp = %+v", resp)
	}

	_, strangerKey := sessionKeyPair(t)
	if r := s.handleSignalOne(t.Context(), strangerKey, "198.51.100.6", proto.SignalReq{
		ID: 2, Op: proto.SignalOpRelay, Target: "gpu",
	}); r.OK || !strings.Contains(r.Error, mesh.ErrDenied.Error()) || r.Code != link.ErrCodeDenied {
		t.Fatalf("stranger relay = %+v, want denied", r)
	}

	if r := s.handleSignalOne(t.Context(), adminKey, "198.51.100.5", proto.SignalReq{
		ID: 3, Op: proto.SignalOpRelay, Target: "",
	}); r.OK || r.Code != link.ErrCodeBadTarget {
		t.Fatalf("empty target relay = %+v, want bad_target", r)
	}

	if r := s.handleSignalOne(t.Context(), adminKey, "198.51.100.5", proto.SignalReq{
		ID: 4, Op: proto.SignalOpRelay, Target: "gpu", Payload: []byte("{bad"),
	}); r.OK || !strings.Contains(r.Error, "relay:") {
		t.Fatalf("malformed payload relay = %+v, want error", r)
	}
}

// A relay node that accepts the stream and never answers does not pin it: the
// exchange is bounded by relayTimeout and the node stream is torn down.
func TestRelayTimeoutCleanup(t *testing.T) {
	old := relayTimeout
	relayTimeout = 100 * time.Millisecond
	defer func() { relayTimeout = old }()

	s, room, adminPK := punchServer(t)
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := s.Mesh.AddNode(room, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room, relayKey, "relay"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, s, relayKey, relayHello(40002))

	tornDown := make(chan struct{})
	go func() {
		st, err := sessR.AcceptStream()
		if err != nil {
			close(tornDown)
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			close(tornDown)
			return
		}
		var c link.RelayControl
		_ = proto.ReadRelayLine(st, &c)
		_, _ = io.Copy(io.Discard, st) // read the control, never answer
		close(tornDown)
	}()
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	start := time.Now()
	resp, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("relaySignal blocked %v; want it bounded by relayTimeout", d)
	}
	if resp.OK {
		t.Fatalf("RelayResp = %+v; want not ok after a silent relay", resp)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("the node's relay stream was not torn down on timeout")
	}
}

// relayPairServer builds a local-mesh server with one "gpu" target node and one
// relay node per name, all connected, and waits until they are online. It
// returns the admin key, the target's yamux session, and the relay sessions by
// name.
func relayPairServer(t *testing.T, relayNames ...string) (s *Server, session *yamux.Session, adminPK ssh.PublicKey, relays map[string]*yamux.Session) {
	t.Helper()
	s, room, adminPK := punchServer(t)
	targetKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	target, _ := connectNodeTunnel(t, s, targetKey, relayHello(40001))
	relays = make(map[string]*yamux.Session, len(relayNames))
	port := 40002
	for _, name := range relayNames {
		key := testKey(t)
		if _, err := s.Mesh.AddNode(room, key, name); err != nil {
			t.Fatal(err)
		}
		sess, _ := connectNodeTunnel(t, s, key, relayHello(port))
		relays[name] = sess
		port++
	}
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room)) == 1+len(relayNames) })
	return s, target, adminPK, relays
}

// TestRelaySignalsTargetConcurrently proves R and B are signaled at the same
// time: B receives its RelayControl while R is still holding its ack, so serial
// signaling (B only after R answers) could never deliver B's control here.
func TestRelaySignalsTargetConcurrently(t *testing.T) {
	t.Parallel()
	s, sessB, adminPK, relays := relayPairServer(t, "relay")

	rGot, bGot := make(chan struct{}, 1), make(chan struct{}, 1)
	rRelease := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(rRelease) }) }
	defer release()
	serveRelayNodeHook(relays["relay"], nil, func(c link.RelayControl) relayNodeAck {
		if c.Role == "relay" {
			rGot <- struct{}{}
			<-rRelease
		}
		return relayAckOK
	})
	serveRelayNodeHook(sessB, nil, func(c link.RelayControl) relayNodeAck {
		if c.Role == "target" {
			bGot <- struct{}{}
		}
		return relayAckOK
	})

	done := make(chan error, 1)
	go func() {
		_, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
		done <- err
	}()

	select {
	case <-rGot:
	case <-time.After(2 * time.Second):
		t.Fatal("relay R was never signaled")
	}
	select {
	case <-bGot:
	case <-time.After(2 * time.Second):
		t.Fatal("target B was not signaled until R answered: signaling is serial, not concurrent")
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relaySignal did not return after R answered")
	}
}

// TestRelayReturnsOfferBeforeTargetAck proves the offer does not wait on B: R
// answers at once, B keeps its ack, and relaySignal still returns the offer.
func TestRelayReturnsOfferBeforeTargetAck(t *testing.T) {
	t.Parallel()
	s, sessB, adminPK, relays := relayPairServer(t, "relay")
	serveRelayNode(relays["relay"], nil) // R answers at once

	bGot := make(chan struct{}, 1)
	bRelease := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(bRelease) }) }
	defer release()
	serveRelayNodeHook(sessB, nil, func(c link.RelayControl) relayNodeAck {
		if c.Role == "target" {
			bGot <- struct{}{}
			<-bRelease
		}
		return relayAckOK
	})

	start := time.Now()
	resp, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" {
		t.Fatalf("RelayResp = %+v", resp)
	}
	select {
	case <-bGot:
	case <-time.After(2 * time.Second):
		t.Fatal("target B was never signaled")
	}
	// B is still holding its ack (bRelease is not closed), so the offer came
	// back without it.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("relaySignal took %v; the offer waited on B's ack", elapsed)
	}
}

// TestRelayStreamEmitsFastOfferBeforeSlowPeer proves a ready relay is emitted
// immediately as a More:true frame while a slower sibling is still in flight,
// and the slower sibling streams in afterward followed by the terminal frame.
func TestRelayStreamEmitsFastOfferBeforeSlowPeer(t *testing.T) {
	t.Parallel()
	s, sessB, adminPK, relays := relayPairServer(t, "relay-fast", "relay-slow")
	serveRelayNode(sessB, nil)
	serveRelayNode(relays["relay-fast"], nil)

	slowRelease := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(slowRelease) }) }
	defer release()
	serveRelayNodeHook(relays["relay-slow"], nil, func(c link.RelayControl) relayNodeAck {
		if c.Role == "relay" {
			<-slowRelease
		}
		return relayAckOK
	})

	frames := make(chan proto.SignalResp, 8)
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		s.relaySignalStream(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq(), 7, func(resp proto.SignalResp) error {
			frames <- resp
			return nil
		})
	}()

	var f1 proto.SignalResp
	select {
	case f1 = <-frames:
		if d := time.Since(start); d > time.Second {
			t.Fatalf("first frame took %v with a slow second relay; want immediate emit", d)
		}
	case <-time.After(time.Second):
		t.Fatal("fast relay frame was not emitted while slow relay was still pending")
	}
	if f1.ID != 7 || !f1.OK || !f1.More {
		t.Fatalf("frame 1 = %+v, want ID=7 OK=true More=true", f1)
	}
	var rr1 link.RelayResp
	if err := json.Unmarshal(f1.Payload, &rr1); err != nil || !rr1.OK || len(rr1.Relays) != 1 || rr1.Relays[0].Name != "relay-fast" {
		t.Fatalf("frame 1 payload = %+v (%v), want relay-fast", rr1, err)
	}

	// Unblock the slow relay and verify it streams as a second More:true frame,
	// followed by the terminal More:false frame.
	release()
	var f2, f3 proto.SignalResp
	select {
	case f2 = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow relay frame")
	}
	if f2.ID != 7 || !f2.OK || !f2.More {
		t.Fatalf("frame 2 = %+v, want ID=7 OK=true More=true", f2)
	}
	var rr2 link.RelayResp
	if err := json.Unmarshal(f2.Payload, &rr2); err != nil || !rr2.OK || len(rr2.Relays) != 1 || rr2.Relays[0].Name != "relay-slow" {
		t.Fatalf("frame 2 payload = %+v (%v), want relay-slow", rr2, err)
	}

	select {
	case f3 = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for terminal frame")
	}
	if f3.ID != 7 || !f3.OK || f3.More {
		t.Fatalf("frame 3 = %+v, want ID=7 OK=true More=false", f3)
	}
	var rr3 link.RelayResp
	if err := json.Unmarshal(f3.Payload, &rr3); err != nil || !rr3.OK {
		t.Fatalf("frame 3 payload = %+v (%v), want OK=true", rr3, err)
	}
	<-done
}

// relayLeakRounds is how many setupRelays rounds a leak test runs before it
// checks that the goroutine count fell back.
const relayLeakRounds = 30

// settleGoroutines waits (bounded) until the goroutine count holds steady for
// three samples, so a baseline is not taken mid-flight.
func settleGoroutines() {
	prev, stable := -1, 0
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		g := runtime.NumGoroutine()
		if g == prev {
			if stable++; stable >= 3 {
				return
			}
		} else {
			stable, prev = 0, g
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return
		}
	}
}

// assertNoRelayLeak runs relaySignal relayLeakRounds times and fails if the
// goroutine count does not fall back near base once the runs settle. Every
// branch setupRelays abandons is bounded by relayTimeout, so a real leak — an
// unbounded goroutine per round — shows as growth that never recedes.
func assertNoRelayLeak(t *testing.T, s *Server, adminPK ssh.PublicKey) {
	t.Helper()
	adminKey := store.KeyString(adminPK)
	call := func() {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.relaySignalStream(ctx, adminKey, "198.51.100.5", "gpu", coneCallerReq(), 1, func(resp proto.SignalResp) error {
			if resp.More {
				cancel()
			}
			return nil
		})
	}
	call()
	settleGoroutines()
	base := runtime.NumGoroutine()
	for i := 0; i < relayLeakRounds; i++ {
		call()
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if g := runtime.NumGoroutine(); g <= base+3 {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("goroutines grew from %d to %d over %d relay setups", base, runtime.NumGoroutine(), relayLeakRounds)
		}
	}
}

// TestSetupRelaysNoGoroutineLeakOnEarlyReturn: a ready relay is returned while a
// second candidate is still setting up; the abandoned branch's goroutines must
// finish once that peer answers, not pile up round after round. The slow peer's
// ack is bounded (a delay, not the 5s relayTimeout), so no package var is
// mutated and the test is race-free. Not t.Parallel(): assertNoRelayLeak reads
// process-wide runtime.NumGoroutine(), so concurrent tests would skew the count.
func TestSetupRelaysNoGoroutineLeakOnEarlyReturn(t *testing.T) {
	s, sessB, adminPK, relays := relayPairServer(t, "relay-fast", "relay-slow")
	serveRelayNode(sessB, nil)
	serveRelayNode(relays["relay-fast"], nil)
	serveRelayNodeHook(relays["relay-slow"], nil, ackAfter(250*time.Millisecond))
	assertNoRelayLeak(t, s, adminPK)
}

// TestSetupRelaysNoGoroutineLeakOnRelayFailure: R refuses at once while the
// target B is still in flight, so setupRelay returns false immediately and B's
// leg finishes on its own bound; repeated failures must not accumulate. Not
// t.Parallel() for the same process-wide NumGoroutine reason as above.
func TestSetupRelaysNoGoroutineLeakOnRelayFailure(t *testing.T) {
	s, sessB, adminPK, relays := relayPairServer(t, "relay-refuse")
	serveRelayNodeHook(sessB, nil, ackAfter(250*time.Millisecond))
	serveRelayNodeHook(relays["relay-refuse"], nil, func(link.RelayControl) relayNodeAck { return relayAckRefuse })
	assertNoRelayLeak(t, s, adminPK)
}

// noRelayHello is a node hello matching --peer-relay=false: it advertises
// StreamPunch and StreamDiag without StreamRelay.
func noRelayHello(port int) proto.Msg {
	return proto.Msg{
		Type:       proto.TypeHello,
		Platform:   "linux/amd64",
		HostKey:    fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}},
	}
}

// TestRelayAmpTargetWithPeerRelayDisabled verifies that a target node started
// with --peer-relay=false (advertising StreamPunch without StreamRelay) still
// receives Role "target" signaling over StreamRelay for AMP relays on both
// same-edge and cross-edge inter-edge paths, while info --json continues to
// report relay=false.
func TestRelayAmpTargetWithPeerRelayDisabled(t *testing.T) {
	t.Parallel()

	t.Run("same_edge", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"amp-relay-1","host":"203.0.113.50","port":41641}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", noRelayHello(40001), false)

		// Verify info --json still reports relay: false (omitted).
		res, ok, err := f.s.Mesh.Store.Lookup(f.adminKey)
		if err != nil || !ok {
			t.Fatalf("Lookup admin: ok=%v err=%v", ok, err)
		}
		infoRaw, err := f.s.marshalInfoJSON(res.Room, res, f.s.Mesh.Online(f.roomID))
		if err != nil {
			t.Fatalf("marshalInfoJSON: %v", err)
		}
		var info infoOutput
		if err := json.Unmarshal(infoRaw, &info); err != nil {
			t.Fatalf("unmarshal info: %v", err)
		}
		if len(info.Nodes) != 1 || info.Nodes[0].Relay {
			t.Fatalf("info nodes = %+v; want single node with Relay=false", info.Nodes)
		}

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("relaySignalCollect: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || !resp.Relays[0].Amp || resp.Relays[0].Name != "amp-relay-1" {
			t.Fatalf("RelayResp = %+v; want 1 AMP offer", resp)
		}
		offer := resp.Relays[0]

		var bCtrl link.RelayControl
		select {
		case bCtrl = <-f.bCtrls:
		case <-time.After(2 * time.Second):
			t.Fatal("target B (--peer-relay=false) did not receive AMP Role=target RelayControl")
		}
		if bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken ||
			len(bCtrl.RelayCands) != 1 || bCtrl.RelayCands[0] != offer.Candidates[0] {
			t.Fatalf("B control = %+v, want Role=target matching offer %+v", bCtrl, offer)
		}
		claimsB, err := parseRelayToken(sshHostEd25519PublicKey(t, f.s), bCtrl.Token)
		if err != nil {
			t.Fatalf("parseRelayToken(tokB): %v", err)
		}
		if claimsB.VNI != offer.VNI || claimsB.Role != relayTokenRoleB {
			t.Fatalf("claimsB = %+v, want vni=%d role='B'", claimsB, offer.VNI)
		}
	})

	t.Run("cross_edge", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"amp-relay-xedge","host":"203.0.113.51","port":41641}]}`)
		}))
		t.Cleanup(upstream.Close)

		mr := miniredis.RunT(t)
		edgeA := newRedisServer(t, mr, freeEdgeAddr(t))
		edgeB, err := New(Config{
			RedisURL:    "redis://" + mr.Addr(),
			EdgeAddr:    freeEdgeAddr(t),
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"amp": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if edgeB.InterEdge != nil {
				edgeB.InterEdge.Close()
				edgeB.Peers.Close()
			}
		})

		_, adminKey := sessionKeyPair(t)
		room, err := edgeA.Mesh.Store.CreateRoom(adminKey)
		if err != nil {
			t.Fatal(err)
		}
		targetKey := testKey(t)
		if _, err := edgeA.Mesh.AddNode(room.ID, targetKey, "gpu"); err != nil {
			t.Fatal(err)
		}
		sessB, _ := connectNodeTunnel(t, edgeA, targetKey, noRelayHello(40001))
		bCtrls := make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		waitFor(t, "lease registered", func() bool { return leaseIn(t, mr, targetKey)["edge_id"] != nil })
		waitFor(t, "edgeB sees gpu", func() bool { return len(edgeB.Mesh.Online(room.ID)) == 1 })

		resp, err := edgeB.relaySignalCollect(t.Context(), adminKey, "198.51.100.5", "gpu", coneCallerReq())
		if err != nil {
			t.Fatalf("cross-edge relaySignalCollect: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || !resp.Relays[0].Amp || resp.Relays[0].Name != "amp-relay-xedge" {
			t.Fatalf("cross-edge RelayResp = %+v; want 1 AMP offer", resp)
		}
		offer := resp.Relays[0]

		var bCtrl link.RelayControl
		select {
		case bCtrl = <-bCtrls:
		case <-time.After(2 * time.Second):
			t.Fatal("cross-edge target B (--peer-relay=false) did not receive AMP Role=target RelayControl")
		}
		if bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken {
			t.Fatalf("cross-edge B control = %+v, want Role=target matching offer %+v", bCtrl, offer)
		}
	})
}

// TestRelayInRoomPeerRelayToNoRelayTarget verifies that when target B (and
// another peer C) advertise StreamPunch without StreamRelay (--peer-relay=false),
// the server picks only eligible relay R, arms R with Role "relay", and
// successfully arms B with Role "target" (never picking B or C as R).
func TestRelayInRoomPeerRelayToNoRelayTarget(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	targetKey, relayKey, bystanderKey := testKey(t), testKey(t), testKey(t)
	if _, err := s.Mesh.AddNode(room, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room, relayKey, "relay"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room, bystanderKey, "no-relay-peer"); err != nil {
		t.Fatal(err)
	}

	sessB, _ := connectNodeTunnel(t, s, targetKey, noRelayHello(40001))
	sessR, _ := connectNodeTunnel(t, s, relayKey, proto.Msg{
		Type:       proto.TypeHello,
		Platform:   "linux/amd64",
		HostKey:    fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamRelay},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40002}},
	})
	bystanderHello := noRelayHello(40003)
	bystanderHello.Candidates = []link.Candidate{
		{Type: "host", Host: "203.0.113.80", Port: 40003},
		{Type: "srflx", Host: "203.0.113.80", Port: 40003},
	}
	sessC, _ := connectNodeTunnel(t, s, bystanderKey, bystanderHello)

	bCtrls := make(chan link.RelayControl, 4)
	rCtrls := make(chan link.RelayControl, 4)
	cCtrls := make(chan link.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	serveRelayNode(sessR, rCtrls)
	serveRelayNode(sessC, cCtrls)
	waitFor(t, "all three nodes online", func() bool { return len(s.Mesh.Online(room)) == 3 })

	resp, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
	if err != nil {
		t.Fatalf("relaySignalCollect: %v", err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Amp {
		t.Fatalf("RelayResp = %+v; want single in-room offer from relay", resp)
	}

	var rCtrl, bCtrl link.RelayControl
	select {
	case rCtrl = <-rCtrls:
	case <-time.After(2 * time.Second):
		t.Fatal("relay R did not receive Role=relay RelayControl")
	}
	if rCtrl.Role != "relay" || rCtrl.VNI != resp.Relays[0].VNI || rCtrl.TokenA != resp.Relays[0].Token {
		t.Fatalf("R control = %+v", rCtrl)
	}

	select {
	case bCtrl = <-bCtrls:
	case <-time.After(2 * time.Second):
		t.Fatal("target B (--peer-relay=false) did not receive Role=target RelayControl")
	}
	if bCtrl.Role != "target" || bCtrl.VNI != rCtrl.VNI || bCtrl.Token != rCtrl.TokenB || bCtrl.PunchToken != resp.Relays[0].PunchToken {
		t.Fatalf("B control = %+v", bCtrl)
	}

	select {
	case cCtrl := <-cCtrls:
		t.Fatalf("--peer-relay=false bystander unexpectedly received RelayControl: %+v", cCtrl)
	default:
	}
}

// TestOpenRelayRejectsRoleRelayWithoutStreamRelay verifies the defense-in-depth
// guard in openRelay: a node advertising StreamPunch without StreamRelay
// (--peer-relay=false) is refused Role "relay" with mesh.ErrUnsupported without
// opening a stream to the node, while Role "target" succeeds on the same node.
func TestOpenRelayRejectsRoleRelayWithoutStreamRelay(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	targetKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, targetKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, s, targetKey, noRelayHello(40001))
	bCtrls := make(chan link.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	adminKey := store.KeyString(adminPK)
	tg, err := s.Mesh.Resolve(adminKey, "gpu.tunn")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if tg.Serves(proto.StreamRelay) {
		t.Fatal("Target.Serves(StreamRelay) = true for --peer-relay=false node")
	}

	// Defense-in-depth: Role "relay" is refused even when called directly.
	if st, err := s.openRelay(t.Context(), adminKey, "gpu.tunn", tg, link.RelayControl{
		Role:   "relay",
		VNI:    42,
		TokenA: "tokA",
		TokenB: "tokB",
	}, time.Second); !errors.Is(err, mesh.ErrUnsupported) {
		if st != nil {
			st.Close()
		}
		t.Fatalf("openRelay(Role=relay) err = %v; want mesh.ErrUnsupported", err)
	}
	select {
	case c := <-bCtrls:
		t.Fatalf("node received control despite Role=relay guard: %+v", c)
	default:
	}

	// Role "target" succeeds on the same target.
	st, err := s.openRelay(t.Context(), adminKey, "gpu.tunn", tg, link.RelayControl{
		Role:       "target",
		VNI:        42,
		Token:      "tokB",
		PunchToken: "punch42",
	}, time.Second)
	if err != nil {
		t.Fatalf("openRelay(Role=target) failed: %v", err)
	}
	st.Close()
	select {
	case c := <-bCtrls:
		if c.Role != "target" || c.VNI != 42 || c.Token != "tokB" || c.PunchToken != "punch42" {
			t.Fatalf("B control = %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("target B did not receive Role=target control")
	}
}
