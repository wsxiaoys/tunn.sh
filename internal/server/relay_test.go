package server

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

func relayHello(port int) proto.Msg {
	return proto.Msg{
		Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}},
	}
}

func noRelayHello(port int) proto.Msg {
	return proto.Msg{
		Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}},
	}
}

type relayNodeAck int

const (
	relayAckOK relayNodeAck = iota
	relayAckRefuse
	relayAckSilent
)

func serveRelayNode(sess *yamux.Session, ctrls chan<- link.RelayControl) {
	serveRelayNodeHook(sess, ctrls, nil)
}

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
				default:
					_ = proto.WriteRelayLine(st, link.RelayControlResp{OK: true})
					st.Close()
				}
			}(st, c)
		}
	}()
}

func ackAfter(d time.Duration) func(link.RelayControl) relayNodeAck {
	return func(link.RelayControl) relayNodeAck {
		time.Sleep(d)
		return relayAckOK
	}
}

func coneCallerReq() link.RelayReq {
	return link.RelayReq{Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.5", Port: 51000}}}
}

func mustRecvRelayCtrl(t *testing.T, ch <-chan link.RelayControl, desc string) link.RelayControl {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
		return link.RelayControl{}
	}
}

func relayPairServer(t *testing.T, relayNames ...string) (s *Server, target *yamux.Session, adminPK ssh.PublicKey, relays map[string]*yamux.Session) {
	t.Helper()
	s, room, adminPK, _ := newLocalMeshServer(t)
	targetKey := testKey(t)
	mustAddNode(t, s, room, targetKey, "gpu")
	target, _ = connectNodeTunnel(t, s, targetKey, relayHello(40001))
	relays = make(map[string]*yamux.Session, len(relayNames))
	for i, name := range relayNames {
		key := testKey(t)
		mustAddNode(t, s, room, key, name)
		sess, _ := connectNodeTunnel(t, s, key, relayHello(40002+i))
		relays[name] = sess
	}
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room)) == 1+len(relayNames) })
	return s, target, adminPK, relays
}

// ── Relay Token Golden Vectors & Validation ────────────────────────────────

func TestRelayTokenGoldenVectorsAndErrors(t *testing.T) {
	t.Parallel()
	const (
		seedHex      = "e61eeab5d89d606b26a8e99767adb37b2172e286a111262109725a32ddafcfc8"
		wantPubB64   = "ynsz6EU7P7xQ3ozKj5jdt2SmnOT6gsr9b5yhykk7Zus="
		roomID       = "room-golden-1"
		wantRoomHash = "a236f424e34dc280"
		vni          = uint32(0x0a0b0c)
		expUnix      = int64(1767225600)
		wantRoleA    = "AAoLDGlVuQBBojb0JONNwoBB1mkxciNa_4epdntZia4DRRZBg03SujKn9AwlfYuOr_FUBtoG2iR3o_Fjiqo9NqVJzTZoyQx-HfL00O1FHGME"
		wantRoleB    = "AAoLDGlVuQBCojb0JONNwoC8IPzQPHJ0lin0NKWkutze19Pmztwz3Z5huYGUe0fwXatrEZlcYiCpsdKHWPzWlEvK7p4ewE3HX9Qj6GBIWN8L"
	)

	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatal(err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	if got := base64.StdEncoding.EncodeToString(pub); got != wantPubB64 {
		t.Fatalf("pubkey = %q, want %q", got, wantPubB64)
	}
	rh := roomHash(roomID)
	if got := hex.EncodeToString(rh[:]); got != wantRoomHash {
		t.Fatalf("roomHash = %q, want %q", got, wantRoomHash)
	}

	exp := time.Unix(expUnix, 0).UTC()
	tokA, err := signRelayToken(priv, vni, roomID, relayTokenRoleA, exp)
	if err != nil || len(tokA) != relayTokenLen || tokA != wantRoleA {
		t.Fatalf("role A = (%q, %v), want %q", tokA, err, wantRoleA)
	}
	tokB, err := signRelayToken(priv, vni, roomID, relayTokenRoleB, exp)
	if err != nil || len(tokB) != relayTokenLen || tokB != wantRoleB {
		t.Fatalf("role B = (%q, %v), want %q", tokB, err, wantRoleB)
	}

	for _, tc := range []struct {
		name, tok string
		role      byte
	}{
		{"roleA", tokA, relayTokenRoleA},
		{"roleB", tokB, relayTokenRoleB},
	} {
		claims, err := parseRelayToken(pub, tc.tok)
		if err != nil || claims.VNI != vni || !claims.Exp.Equal(exp) || claims.Role != tc.role || claims.RoomHash != rh {
			t.Fatalf("parseRelayToken(%s) = (%+v, %v)", tc.name, claims, err)
		}
	}

	tamperedSig := tokA[:len(tokA)-1] + "A"
	if tamperedSig == tokA {
		tamperedSig = tokA[:len(tokA)-1] + "B"
	}
	wrongPub := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	for name, err := range map[string]error{
		"tampered_payload": func() error { _, e := parseRelayToken(pub, "B"+tokA[1:]); return e }(),
		"tampered_sig":     func() error { _, e := parseRelayToken(pub, tamperedSig); return e }(),
		"wrong_pubkey":     func() error { _, e := parseRelayToken(wrongPub, tokA); return e }(),
		"truncated":        func() error { _, e := parseRelayToken(pub, tokA[:len(tokA)-1]); return e }(),
	} {
		if err == nil {
			t.Errorf("parseRelayToken accepted %s", name)
		}
	}

	for _, key := range []ed25519.PrivateKey{
		nil, make(ed25519.PrivateKey, 0), make(ed25519.PrivateKey, ed25519.SeedSize), make(ed25519.PrivateKey, ed25519.PrivateKeySize-1),
	} {
		if _, err := signRelayToken(key, 1, "room-1", relayTokenRoleA, exp); err == nil {
			t.Fatalf("signRelayToken(len=%d) succeeded, want error", len(key))
		}
	}
	if _, err := signRelayToken(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), 1, "room-1", 'C', exp); err == nil {
		t.Fatal("signRelayToken(role=C) succeeded, want error")
	}
}

// ── In-Room & Cross-Edge Relay Signaling ───────────────────────────────────

func TestRelaySameEdgeAndCrossEdge(t *testing.T) {
	t.Parallel()

	t.Run("same_edge", func(t *testing.T) {
		t.Parallel()
		s, sessB, adminPK, relays := relayPairServer(t, "relay")
		bCtrls, rCtrls := make(chan link.RelayControl, 4), make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		serveRelayNode(relays["relay"], rCtrls)

		payload, _ := json.Marshal(coneCallerReq())
		resps := s.handleSignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", proto.SignalReq{
			ID: 1, Op: proto.SignalOpRelay, Target: "gpu", Payload: payload,
		})
		if len(resps) != 2 || !resps[0].OK || !resps[0].More || !resps[1].OK || resps[1].More {
			t.Fatalf("signal relay frames = %+v, want [OK+More, OK+terminal]", resps)
		}
		var term, resp link.RelayResp
		if err := json.Unmarshal(resps[1].Payload, &term); err != nil || !term.OK || len(term.Relays) != 0 {
			t.Fatalf("terminal payload = %q (%v)", resps[1].Payload, err)
		}
		if err := json.Unmarshal(resps[0].Payload, &resp); err != nil || !resp.OK || len(resp.Relays) != 1 {
			t.Fatalf("RelayResp = (%+v, %v)", resp, err)
		}
		off := resp.Relays[0]
		if off.Name != "relay" || off.Token == "" || off.Amp || off.TargetHostKey != fakeNodeHostKey ||
			off.VNI == 0 || off.PunchToken == "" || len(off.Candidates) != 1 {
			t.Fatalf("offer = %+v", off)
		}
		rCtrl := mustRecvRelayCtrl(t, rCtrls, "R control")
		if rCtrl.Role != "relay" || rCtrl.VNI != off.VNI || rCtrl.TokenA != off.Token || rCtrl.TokenB == "" ||
			len(rCtrl.PeerACands) != 1 || len(rCtrl.PeerBCands) != 1 || rCtrl.BindLifetimeMs <= 0 || rCtrl.SteadyStateLifetimeMs <= 0 {
			t.Fatalf("R control = %+v", rCtrl)
		}
		bCtrl := mustRecvRelayCtrl(t, bCtrls, "B control")
		if bCtrl.Role != "target" || bCtrl.VNI != rCtrl.VNI || bCtrl.Token != rCtrl.TokenB ||
			bCtrl.PunchToken != off.PunchToken || len(bCtrl.RelayCands) != 1 || bCtrl.BindLifetimeMs <= 0 {
			t.Fatalf("B control = %+v", bCtrl)
		}
	})

	t.Run("cross_edge", func(t *testing.T) {
		t.Parallel()
		mr := miniredis.RunT(t)
		a, b := newRedisServer(t, mr, freeEdgeAddr(t)), newRedisServer(t, mr, freeEdgeAddr(t))
		adminKey, targetKey, relayKey := testKey(t), testKey(t), testKey(t)
		room := mustCreateRoom(t, a, adminKey)
		mustAddNode(t, a, room.ID, targetKey, "gpu")
		mustAddNode(t, a, room.ID, relayKey, "relay")
		sessB, _ := connectNodeTunnel(t, a, targetKey, relayHello(40001))
		sessR, _ := connectNodeTunnel(t, a, relayKey, relayHello(40002))
		bCtrls, rCtrls := make(chan link.RelayControl, 4), make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		serveRelayNode(sessR, rCtrls)
		waitFor(t, "leases registered", func() bool {
			return leaseIn(t, mr, relayKey)["edge_id"] != nil && leaseIn(t, mr, targetKey)["edge_id"] != nil
		})
		waitFor(t, "b sees both nodes", func() bool { return len(b.Mesh.Online(room.ID)) == 2 })

		resp, err := b.relaySignalCollect(t.Context(), adminKey, "198.51.100.5", "gpu", coneCallerReq())
		if err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Token == "" {
			t.Fatalf("cross-edge RelayResp = (%+v, %v)", resp, err)
		}
		if rCtrl := mustRecvRelayCtrl(t, rCtrls, "R control"); rCtrl.Role != "relay" || rCtrl.TokenA != resp.Relays[0].Token {
			t.Fatalf("R control = %+v", rCtrl)
		}
		if bCtrl := mustRecvRelayCtrl(t, bCtrls, "B control"); bCtrl.Role != "target" {
			t.Fatalf("B control = %+v", bCtrl)
		}
	})
}

func TestRelayErrors(t *testing.T) {
	t.Parallel()
	s, room, _, adminKey := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	start := time.Now()
	sigResp := s.handleSignalOne(t.Context(), adminKey, "198.51.100.5", proto.SignalReq{ID: 1, Op: proto.SignalOpRelay, Target: "gpu"})
	if time.Since(start) > time.Second || !sigResp.OK {
		t.Fatalf("no-relay signal = (%+v, took %v)", sigResp, time.Since(start))
	}
	var resp link.RelayResp
	if err := json.Unmarshal(sigResp.Payload, &resp); err != nil || resp.OK || !strings.Contains(resp.Error, "no peer relay available") || resp.Code != link.ErrCodeNoRelay {
		t.Fatalf("no-relay RelayResp = (%+v, %v)", resp, err)
	}

	for _, tc := range []struct {
		name, key, target, wantCode, wantSub string
		payload                              []byte
	}{
		{"stranger", testKey(t), "gpu", link.ErrCodeDenied, mesh.ErrDenied.Error(), nil},
		{"empty_target", adminKey, "", link.ErrCodeBadTarget, "", nil},
		{"malformed_payload", adminKey, "gpu", "", "relay:", []byte("{bad")},
	} {
		r := s.handleSignalOne(t.Context(), tc.key, "198.51.100.5", proto.SignalReq{ID: 2, Op: proto.SignalOpRelay, Target: tc.target, Payload: tc.payload})
		if r.OK || (tc.wantCode != "" && r.Code != tc.wantCode) || (tc.wantSub != "" && !strings.Contains(r.Error, tc.wantSub)) {
			t.Errorf("%s: relay = %+v", tc.name, r)
		}
	}
}

// Not t.Parallel(): mutates package-level relayTimeout.
func TestRelayTimeoutCleanup(t *testing.T) {
	old := relayTimeout
	relayTimeout = 100 * time.Millisecond
	defer func() { relayTimeout = old }()

	s, _, adminPK, relays := relayPairServer(t, "relay")
	sessR := relays["relay"]
	tornDown := make(chan struct{})
	go func() {
		defer close(tornDown)
		st, err := sessR.AcceptStream()
		if err != nil {
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			return
		}
		var c link.RelayControl
		_ = proto.ReadRelayLine(st, &c)
		_, _ = io.Copy(io.Discard, st)
	}()

	start := time.Now()
	resp, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
	if err != nil || resp.OK || time.Since(start) > 2*time.Second {
		t.Fatalf("silent relay = (%+v, %v, %v), want !OK bounded by relayTimeout", resp, err, time.Since(start))
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("node relay stream not torn down on timeout")
	}
}

func TestRelayConcurrencyAndStreaming(t *testing.T) {
	t.Parallel()

	t.Run("signals_target_concurrently", func(t *testing.T) {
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
			t.Fatal("relay R never signaled")
		}
		select {
		case <-bGot:
		case <-time.After(2 * time.Second):
			t.Fatal("target B not signaled while R held ack (serial instead of concurrent)")
		}
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("relaySignal: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("relaySignal did not return")
		}
	})

	t.Run("returns_offer_before_target_ack", func(t *testing.T) {
		t.Parallel()
		s, sessB, adminPK, relays := relayPairServer(t, "relay")
		serveRelayNode(relays["relay"], nil)
		bGot := make(chan struct{}, 1)
		bRelease := make(chan struct{})
		defer close(bRelease)
		serveRelayNodeHook(sessB, nil, func(c link.RelayControl) relayNodeAck {
			if c.Role == "target" {
				bGot <- struct{}{}
				<-bRelease
			}
			return relayAckOK
		})

		start := time.Now()
		resp, err := s.relaySignalCollect(t.Context(), store.KeyString(adminPK), "198.51.100.5", "gpu", coneCallerReq())
		if elapsed := time.Since(start); err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || elapsed > 500*time.Millisecond {
			t.Fatalf("relaySignal = (%+v, %v, %v)", resp, err, elapsed)
		}
		select {
		case <-bGot:
		case <-time.After(2 * time.Second):
			t.Fatal("target B never signaled")
		}
	})

	t.Run("emits_fast_offer_before_slow_peer", func(t *testing.T) {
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

		nextFrame := func(desc string) proto.SignalResp {
			t.Helper()
			select {
			case f := <-frames:
				return f
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s", desc)
				return proto.SignalResp{}
			}
		}

		f1 := nextFrame("fast relay frame")
		if time.Since(start) > time.Second || f1.ID != 7 || !f1.OK || !f1.More {
			t.Fatalf("frame 1 = (%+v, %v)", f1, time.Since(start))
		}
		var rr1, rr2, rr3 link.RelayResp
		if err := json.Unmarshal(f1.Payload, &rr1); err != nil || !rr1.OK || len(rr1.Relays) != 1 || rr1.Relays[0].Name != "relay-fast" {
			t.Fatalf("frame 1 payload = (%+v, %v)", rr1, err)
		}

		release()
		f2 := nextFrame("slow relay frame")
		if f2.ID != 7 || !f2.OK || !f2.More || json.Unmarshal(f2.Payload, &rr2) != nil || !rr2.OK || len(rr2.Relays) != 1 || rr2.Relays[0].Name != "relay-slow" {
			t.Fatalf("frame 2 = (%+v, %+v)", f2, rr2)
		}
		f3 := nextFrame("terminal frame")
		if f3.ID != 7 || !f3.OK || f3.More || json.Unmarshal(f3.Payload, &rr3) != nil || !rr3.OK {
			t.Fatalf("frame 3 = (%+v, %+v)", f3, rr3)
		}
		<-done
	})
}

const relayLeakRounds = 30

func settleGoroutines() {
	prev, stable := -1, 0
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if g := runtime.NumGoroutine(); g == prev {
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
	for range relayLeakRounds {
		call()
	}
	waitForTimeout(t, "goroutine count to settle near baseline", 5*time.Second, func() bool {
		return runtime.NumGoroutine() <= base+3
	})
}

// Not t.Parallel(): assertNoRelayLeak reads process-wide runtime.NumGoroutine().
func TestSetupRelaysNoGoroutineLeak(t *testing.T) {
	t.Run("early_return", func(t *testing.T) {
		s, sessB, adminPK, relays := relayPairServer(t, "relay-fast", "relay-slow")
		serveRelayNode(sessB, nil)
		serveRelayNode(relays["relay-fast"], nil)
		serveRelayNodeHook(relays["relay-slow"], nil, ackAfter(250*time.Millisecond))
		assertNoRelayLeak(t, s, adminPK)
	})
	t.Run("relay_failure", func(t *testing.T) {
		s, sessB, adminPK, relays := relayPairServer(t, "relay-refuse")
		serveRelayNodeHook(sessB, nil, ackAfter(250*time.Millisecond))
		serveRelayNodeHook(relays["relay-refuse"], nil, func(link.RelayControl) relayNodeAck { return relayAckRefuse })
		assertNoRelayLeak(t, s, adminPK)
	})
}

// ── --peer-relay=false Target & Defense-in-Depth Guard ─────────────────────

func TestRelayPeerRelayDisabledTargetAndGuard(t *testing.T) {
	t.Parallel()

	t.Run("amp_target_same_edge", func(t *testing.T) {
		t.Parallel()
		upstream := newAmpServer(t, `{"relays":[{"name":"amp-relay-1","host":"203.0.113.50","port":41641}]}`)
		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", noRelayHello(40001), false)

		res, ok, err := f.s.Mesh.Store.Lookup(f.adminKey)
		if err != nil || !ok {
			t.Fatalf("Lookup admin: (%v, %v)", ok, err)
		}
		infoRaw, err := f.s.marshalInfoJSON(res.Room, res, f.s.Mesh.Online(f.roomID))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := decodeInfoByName(t, infoRaw)
		if len(info.Nodes) != 1 || info.Nodes[0].Relay {
			t.Fatalf("info nodes = %+v, want Relay=false", info.Nodes)
		}

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil || !resp.OK || len(resp.Relays) != 1 || !resp.Relays[0].Amp || resp.Relays[0].Name != "amp-relay-1" {
			t.Fatalf("RelayResp = (%+v, %v)", resp, err)
		}
		offer := resp.Relays[0]
		bCtrl := mustRecvRelayCtrl(t, f.bCtrls, "target B AMP control")
		if bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken ||
			len(bCtrl.RelayCands) != 1 || bCtrl.RelayCands[0] != offer.Candidates[0] {
			t.Fatalf("B control = %+v", bCtrl)
		}
		claimsB, err := parseRelayToken(sshHostEd25519PublicKey(t, f.s), bCtrl.Token)
		if err != nil || claimsB.VNI != offer.VNI || claimsB.Role != relayTokenRoleB {
			t.Fatalf("claimsB = (%+v, %v)", claimsB, err)
		}
	})

	t.Run("amp_target_cross_edge", func(t *testing.T) {
		t.Parallel()
		upstream := newAmpServer(t, `{"relays":[{"name":"amp-relay-xedge","host":"203.0.113.51","port":41641}]}`)
		mr := miniredis.RunT(t)
		edgeA := newRedisServer(t, mr, freeEdgeAddr(t))
		edgeB := newSSHTestServer(t, Config{
			RedisURL: "redis://" + mr.Addr(), EdgeAddr: freeEdgeAddr(t),
			ExecUpstreams: map[string]ExecUpstreamSpec{"amp": {URL: upstream.URL, Caps: []string{ExecCapAmp}}},
		})
		adminKey, targetKey := testKey(t), testKey(t)
		room := mustCreateRoom(t, edgeA, adminKey)
		mustAddNode(t, edgeA, room.ID, targetKey, "gpu")
		sessB, _ := connectNodeTunnel(t, edgeA, targetKey, noRelayHello(40001))
		bCtrls := make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		waitFor(t, "lease registered", func() bool { return leaseIn(t, mr, targetKey)["edge_id"] != nil })
		waitFor(t, "edgeB sees gpu", func() bool { return len(edgeB.Mesh.Online(room.ID)) == 1 })

		resp, err := edgeB.relaySignalCollect(t.Context(), adminKey, "198.51.100.5", "gpu", coneCallerReq())
		if err != nil || !resp.OK || len(resp.Relays) != 1 || !resp.Relays[0].Amp || resp.Relays[0].Name != "amp-relay-xedge" {
			t.Fatalf("cross-edge RelayResp = (%+v, %v)", resp, err)
		}
		offer := resp.Relays[0]
		if bCtrl := mustRecvRelayCtrl(t, bCtrls, "cross-edge target B control"); bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken {
			t.Fatalf("cross-edge B control = %+v", bCtrl)
		}
	})

	t.Run("inroom_peer_relay_to_no_relay_target", func(t *testing.T) {
		t.Parallel()
		s, room, _, adminKey := newLocalMeshServer(t)
		targetKey, relayKey, bystanderKey := testKey(t), testKey(t), testKey(t)
		mustAddNode(t, s, room, targetKey, "gpu")
		mustAddNode(t, s, room, relayKey, "relay")
		mustAddNode(t, s, room, bystanderKey, "no-relay-peer")

		sessB, _ := connectNodeTunnel(t, s, targetKey, noRelayHello(40001))
		rHello := relayHello(40002)
		rHello.Streams = []string{proto.StreamSSH, proto.StreamPunch, proto.StreamRelay}
		sessR, _ := connectNodeTunnel(t, s, relayKey, rHello)
		bystanderHello := noRelayHello(40003)
		bystanderHello.Candidates = []link.Candidate{
			{Type: "host", Host: "203.0.113.80", Port: 40003},
			{Type: "srflx", Host: "203.0.113.80", Port: 40003},
		}
		sessC, _ := connectNodeTunnel(t, s, bystanderKey, bystanderHello)

		bCtrls, rCtrls, cCtrls := make(chan link.RelayControl, 4), make(chan link.RelayControl, 4), make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		serveRelayNode(sessR, rCtrls)
		serveRelayNode(sessC, cCtrls)
		waitFor(t, "all three nodes online", func() bool { return len(s.Mesh.Online(room)) == 3 })

		resp, err := s.relaySignalCollect(t.Context(), adminKey, "198.51.100.5", "gpu", coneCallerReq())
		if err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Amp {
			t.Fatalf("RelayResp = (%+v, %v)", resp, err)
		}
		rCtrl := mustRecvRelayCtrl(t, rCtrls, "R control")
		if rCtrl.Role != "relay" || rCtrl.VNI != resp.Relays[0].VNI || rCtrl.TokenA != resp.Relays[0].Token {
			t.Fatalf("R control = %+v", rCtrl)
		}
		bCtrl := mustRecvRelayCtrl(t, bCtrls, "B control")
		if bCtrl.Role != "target" || bCtrl.VNI != rCtrl.VNI || bCtrl.Token != rCtrl.TokenB || bCtrl.PunchToken != resp.Relays[0].PunchToken {
			t.Fatalf("B control = %+v", bCtrl)
		}
		select {
		case cCtrl := <-cCtrls:
			t.Fatalf("--peer-relay=false bystander received RelayControl: %+v", cCtrl)
		default:
		}
	})

	t.Run("openRelay_rejects_role_relay_without_StreamRelay", func(t *testing.T) {
		t.Parallel()
		s, room, _, adminKey := newLocalMeshServer(t)
		targetKey := testKey(t)
		mustAddNode(t, s, room, targetKey, "gpu")
		sessB, _ := connectNodeTunnel(t, s, targetKey, noRelayHello(40001))
		bCtrls := make(chan link.RelayControl, 4)
		serveRelayNode(sessB, bCtrls)
		waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

		tg, err := s.Mesh.Resolve(adminKey, "gpu.tunn")
		if err != nil || tg.Serves(proto.StreamRelay) {
			t.Fatalf("Resolve = (%+v, %v)", tg, err)
		}
		if st, err := s.openRelay(t.Context(), adminKey, "gpu.tunn", tg, link.RelayControl{
			Role: "relay", VNI: 42, TokenA: "tokA", TokenB: "tokB",
		}, time.Second); !errors.Is(err, mesh.ErrUnsupported) {
			if st != nil {
				st.Close()
			}
			t.Fatalf("openRelay(Role=relay) err = %v, want mesh.ErrUnsupported", err)
		}
		select {
		case c := <-bCtrls:
			t.Fatalf("node received control despite Role=relay guard: %+v", c)
		default:
		}

		st, err := s.openRelay(t.Context(), adminKey, "gpu.tunn", tg, link.RelayControl{
			Role: "target", VNI: 42, Token: "tokB", PunchToken: "punch42",
		}, time.Second)
		if err != nil {
			t.Fatalf("openRelay(Role=target): %v", err)
		}
		st.Close()
		if c := mustRecvRelayCtrl(t, bCtrls, "Role=target control"); c.Role != "target" || c.VNI != 42 || c.Token != "tokB" || c.PunchToken != "punch42" {
			t.Fatalf("B control = %+v", c)
		}
	})
}

func newAmpServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSignalOpRelayTargetArmSurvivesReqCancel is a regression test for the
// ServeSignalStream per-request defer reqCancel() race: when relay R (or an
// external AMP upstream) confirms and relaySignalStream returns its terminal
// frame before target B finishes reading RelayControl and writing
// RelayControlResp, ServeSignalStream's defer reqCancel() must NOT close B's
// background StreamRelay (which caused target B's serveRelay to fail
// WriteRelayLine and cancel bindRelayCtx).
func TestSignalOpRelayTargetArmSurvivesReqCancel(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, s *Server, sessB *yamux.Session, adminKey string) {
		t.Helper()
		targetGotCtrl := make(chan link.RelayControl, 1)
		releaseTarget := make(chan struct{})
		targetWriteErr := make(chan error, 1)
		targetClosedEarly := make(chan error, 1)
		go func() {
			st, err := sessB.AcceptStream()
			if err != nil {
				return
			}
			defer st.Close()
			h, err := proto.ReadStreamHeader(st)
			if err != nil || h.Kind != proto.StreamRelay {
				return
			}
			var ctrl link.RelayControl
			if err := proto.ReadRelayLine(st, &ctrl); err != nil {
				return
			}
			targetGotCtrl <- ctrl
			go func() {
				var b [1]byte
				_, rerr := st.Read(b[:])
				select {
				case targetClosedEarly <- rerr:
				default:
				}
			}()
			<-releaseTarget
			targetWriteErr <- proto.WriteRelayLine(st, link.RelayControlResp{OK: true})
		}()

		clientConn, srvConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = srvConn.Close()
		})
		sigDone := make(chan struct{})
		go func() {
			defer close(sigDone)
			s.ServeSignalStream(t.Context(), adminKey, "198.51.100.5", srvConn)
		}()

		payload, err := json.Marshal(coneCallerReq())
		if err != nil {
			t.Fatal(err)
		}
		if err := proto.WriteSignalReq(clientConn, proto.SignalReq{
			ID:      1,
			Op:      proto.SignalOpRelay,
			Target:  "gpu",
			Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}

		br := bufio.NewReader(clientConn)
		var gotOffer, gotTerm bool
		for !gotTerm {
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(br, &resp); err != nil {
				t.Fatalf("ReadSignalResp: %v", err)
			}
			if !resp.OK {
				t.Fatalf("SignalOpRelay failed: %+v", resp)
			}
			if resp.More {
				gotOffer = true
			} else {
				gotTerm = true
			}
		}
		if !gotOffer {
			t.Fatal("expected streamed RelayOffer before terminal frame")
		}

		// Issue a follow-up ping on the same signal stream to ensure the
		// SignalOpRelay handler goroutine has returned and run defer reqCancel().
		if err := proto.WriteSignalReq(clientConn, proto.SignalReq{ID: 2, Op: proto.SignalOpPing}); err != nil {
			t.Fatal(err)
		}
		var pong proto.SignalResp
		if err := proto.ReadSignalResp(br, &pong); err != nil || !pong.OK || pong.ID != 2 {
			t.Fatalf("ping after SignalOpRelay = (%+v, %v)", pong, err)
		}

		// Wait for target B to receive Role:"target", and confirm the server
		// did not close B's StreamRelay when SignalOpRelay's reqCtx finished.
		select {
		case ctrl := <-targetGotCtrl:
			if ctrl.Role != "target" || ctrl.VNI == 0 || ctrl.Token == "" || ctrl.PunchToken == "" {
				t.Fatalf("unexpected target RelayControl: %+v", ctrl)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for target B to receive Role:target")
		}

		select {
		case rerr := <-targetClosedEarly:
			close(releaseTarget)
			t.Fatalf("server closed target B's StreamRelay before B wrote RelayControlResp (reqCancel aborted target arming): %v", rerr)
		case <-time.After(80 * time.Millisecond):
		}

		close(releaseTarget)
		select {
		case werr := <-targetWriteErr:
			if werr != nil {
				t.Fatalf("target B WriteRelayLine(OK) failed: %v", werr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for target B WriteRelayLine")
		}

		_ = clientConn.Close()
		<-sigDone
	}

	t.Run("inroom_peer_relay", func(t *testing.T) {
		t.Parallel()
		s, room, _, adminKey := newLocalMeshServer(t)
		targetKey, relayKey := testKey(t), testKey(t)
		mustAddNode(t, s, room, targetKey, "gpu")
		mustAddNode(t, s, room, relayKey, "relay-fast")
		sessB, _ := connectNodeTunnel(t, s, targetKey, relayHello(40001))
		sessR, _ := connectNodeTunnel(t, s, relayKey, relayHello(40002))
		serveRelayNode(sessR, nil)
		waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })
		runCase(t, s, sessB, adminKey)
	})

	t.Run("amp_external_relay", func(t *testing.T) {
		t.Parallel()
		upstream := newAmpServer(t, `{"relays":[{"name":"amp-relay-fast","host":"203.0.113.50","port":41641}]}`)
		s := newSSHTestServer(t, Config{
			ExecUpstreams: map[string]ExecUpstreamSpec{"amp": {URL: upstream.URL, Caps: []string{ExecCapAmp}}},
		})
		adminKey, targetKey := testKey(t), testKey(t)
		room := mustCreateRoom(t, s, adminKey)
		mustAddNode(t, s, room.ID, targetKey, "gpu")
		sessB, _ := connectNodeTunnel(t, s, targetKey, noRelayHello(40001))
		waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })
		runCase(t, s, sessB, adminKey)
	})
}
