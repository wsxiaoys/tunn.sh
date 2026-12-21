package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// capRelayHello is a node hello advertising both StreamRelay and the raised
// RelayTokenMax capability (255), matching a modern node.
func capRelayHello(port int) proto.Msg {
	m := relayHello(port)
	m.RelayTokenMax = link.GeneveMaxTokenLen
	return m
}

// capCallerReq is a caller RelayReq advertising RelayTokenMax = 255.
func capCallerReq() link.RelayReq {
	r := coneCallerReq()
	r.RelayTokenMax = link.GeneveMaxTokenLen
	return r
}

type externalRelayFixture struct {
	s        *Server
	roomID   string
	adminKey string
	nodeName string
	sessB    *yamux.Session
	bCtrls   chan link.RelayControl
	rCtrls   chan link.RelayControl
	rArms    *atomic.Int32
}

// newExternalRelayFixture builds a Server configured with shorthand ExecUpstreams,
// a room with an enrolled target node owned by targetUpstream, and optionally one
// in-room relay node.
func newExternalRelayFixture(t *testing.T, upstreams map[string]string, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	specs := make(map[string]ExecUpstreamSpec, len(upstreams))
	for user, u := range upstreams {
		specs[user] = ExecUpstreamSpec{
			URL:    u,
			Ticket: true,
			Caps:   []string{ExecCapTouch, ExecCapRelays},
		}
	}
	return newExternalRelayFixtureSpecs(t, specs, targetUpstream, targetHello, withInRoomRelay)
}

func newExternalRelayFixtureSpecs(t *testing.T, upstreams map[string]ExecUpstreamSpec, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	s := newSSHTestServer(t, Config{
		ExecUpstreams: upstreams,
	})
	_, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	targetKey := testKey(t)
	nd, err := s.Mesh.EnrollNode(room.ID, targetKey, store.EnrollNodeOptions{
		ExpectedRev: room.Rev,
		Name:        "gpu",
		Upstream:    targetUpstream,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, s, targetKey, targetHello)
	bCtrls := make(chan link.RelayControl, 8)
	serveRelayNode(sessB, bCtrls)

	wantOnline := 1
	var (
		sessR  *yamux.Session
		rCtrls chan link.RelayControl
		rArms  atomic.Int32
	)
	if withInRoomRelay {
		relayKey := testKey(t)
		if _, err := s.Mesh.AddNode(room.ID, relayKey, "inroom-relay"); err != nil {
			t.Fatal(err)
		}
		sessR, _ = connectNodeTunnel(t, s, relayKey, capRelayHello(40002))
		rCtrls = make(chan link.RelayControl, 8)
		serveRelayNodeHook(sessR, rCtrls, func(link.RelayControl) relayNodeAck {
			rArms.Add(1)
			return relayAckOK
		})
		wantOnline = 2
	}
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == wantOnline })

	return &externalRelayFixture{
		s:        s,
		roomID:   room.ID,
		adminKey: adminKey,
		nodeName: nd.Name,
		sessB:    sessB,
		bCtrls:   bCtrls,
		rCtrls:   rCtrls,
		rArms:    &rArms,
	}, sessR
}

func TestRelayExternalOfferAndTargetSignal(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		gotPath string
		gotTS   string
		gotSig  string
		gotBody []byte
		hits    atomic.Int32
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotTS = r.Header.Get(execTimestampHdr)
		gotSig = r.Header.Get(execSignatureHdr)
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
	}))
	t.Cleanup(upstream.Close)

	f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), false)
	hostPub := sshHostEd25519PublicKey(t, f.s)

	before := time.Now().UTC().Truncate(time.Second)
	resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
	mu.Lock()
	verifyExecEd25519Signature(t, hostPub, http.MethodPost, execPath, gotTS, gotBody, gotSig)
	if gotPath != execPath {
		t.Fatalf("upstream path = %q, want %q", gotPath, execPath)
	}
	var execReq execRequest
	if err := json.Unmarshal(gotBody, &execReq); err != nil {
		t.Fatalf("unmarshal execRequest: %v", err)
	}
	mu.Unlock()
	if execReq.User != "rig" || execReq.RoomID != f.roomID ||
		len(execReq.Args) != 2 || execReq.Args[0] != "relays" || execReq.Args[1] != f.nodeName {
		t.Fatalf("execRequest = %+v, want user=rig room=%s args=[relays %s]", execReq, f.roomID, f.nodeName)
	}

	if !resp.OK || len(resp.Relays) != 1 {
		t.Fatalf("RelayResp = %+v, want 1 external offer", resp)
	}
	offer := resp.Relays[0]
	if offer.Name != "relay-a" {
		t.Fatalf("offer.Name = %q, want relay-a", offer.Name)
	}
	if !offer.External {
		t.Fatalf("offer.External = false, want true")
	}
	if len(offer.Candidates) != 1 || offer.Candidates[0] != (link.Candidate{Type: "host", Host: "203.0.113.9", Port: 7777}) {
		t.Fatalf("offer.Candidates = %+v, want [{host 203.0.113.9 7777}]", offer.Candidates)
	}
	if offer.VNI == 0 || offer.TargetHostKey != fakeNodeHostKey || offer.PunchToken == "" {
		t.Fatalf("offer = %+v, want nonzero VNI, fakeNodeHostKey, non-empty PunchToken", offer)
	}

	claimsA, err := parseRelayToken(hostPub, offer.Token)
	if err != nil {
		t.Fatalf("parseRelayToken(tokA): %v", err)
	}
	wantRH := roomHash(f.roomID)
	if claimsA.VNI != offer.VNI || claimsA.Role != relayTokenRoleA || claimsA.RoomHash != wantRH {
		t.Fatalf("claimsA = %+v, want vni=%d role='A' roomHash=%x", claimsA, offer.VNI, wantRH)
	}
	if claimsA.Exp.Before(before.Add(relayTokenTTL)) || claimsA.Exp.After(after.Add(relayTokenTTL)) {
		t.Fatalf("claimsA.Exp = %v, want within [%v, %v]", claimsA.Exp, before.Add(relayTokenTTL), after.Add(relayTokenTTL))
	}

	var bCtrl link.RelayControl
	select {
	case bCtrl = <-f.bCtrls:
	case <-time.After(2 * time.Second):
		t.Fatal("target B did not receive RelayControl")
	}
	if bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken ||
		bCtrl.BindLifetimeMs != relayBindLifetimeMs ||
		len(bCtrl.RelayCands) != 1 || bCtrl.RelayCands[0] != offer.Candidates[0] {
		t.Fatalf("B control = %+v, want role=target matching offer %+v", bCtrl, offer)
	}
	claimsB, err := parseRelayToken(hostPub, bCtrl.Token)
	if err != nil {
		t.Fatalf("parseRelayToken(tokB): %v", err)
	}
	if claimsB.VNI != offer.VNI || claimsB.Role != relayTokenRoleB || claimsB.RoomHash != wantRH || !claimsB.Exp.Equal(claimsA.Exp) {
		t.Fatalf("claimsB = %+v, want vni=%d role='B' roomHash=%x exp=%v", claimsB, offer.VNI, wantRH, claimsA.Exp)
	}
}

func TestRelayExternalCapabilityGate(t *testing.T) {
	t.Parallel()

	t.Run("old_caller_skips_upstream", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), false)
		// Caller omits RelayTokenMax (old caller).
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, link.RelayReq{})
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("RelayResp = %+v, want no_relay", resp)
		}
		if hits.Load() != 0 {
			t.Fatalf("upstream hits = %d, want 0 when caller omits RelayTokenMax", hits.Load())
		}
	})

	t.Run("old_node_skips_upstream_keeps_inroom", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		// Node omits RelayTokenMax (relayHello has RelayTokenMax == 0), caller advertises 255.
		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", relayHello(40001), true)
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay" {
			t.Fatalf("RelayResp = %+v, want only inroom-relay", resp)
		}
		if hits.Load() != 0 {
			t.Fatalf("upstream hits = %d, want 0 when node omits RelayTokenMax", hits.Load())
		}
	})
}

func TestRelayExternalOwningUpstreamOnly(t *testing.T) {
	t.Parallel()

	var rigHits, otherHits atomic.Int32
	rigUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rigHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"relay-b","host":"203.0.113.10","port":7778}]}`)
	}))
	t.Cleanup(rigUpstream.Close)

	otherUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"relay-other","host":"203.0.113.11","port":7779}]}`)
	}))
	t.Cleanup(otherUpstream.Close)

	f, _ := newExternalRelayFixture(t, map[string]string{
		"rig":   rigUpstream.URL,
		"other": otherUpstream.URL,
	}, "rig", capRelayHello(40001), false)

	resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay-b" {
		t.Fatalf("RelayResp = %+v, want relay-b from rig", resp)
	}
	if rigHits.Load() != 1 || otherHits.Load() != 0 {
		t.Fatalf("hits = (rig=%d, other=%d), want (1, 0)", rigHits.Load(), otherHits.Load())
	}
}

func TestRelayExternalErrorsAndValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"status_400", http.StatusBadRequest, `bad request`},
		{"status_404", http.StatusNotFound, `not found`},
		{"status_501", http.StatusNotImplemented, `not implemented`},
		{"malformed_json", http.StatusOK, `{not-json`},
		{"body_over_limit", http.StatusOK, `{"relays":[{"name":"relay-big","host":"203.0.113.9","port":7777}],"pad":"` + strings.Repeat("a", externalRelayMaxBody+1024) + `"}`},
		{"invalid_entries", http.StatusOK, `{"relays":[
			{"name":"","host":"203.0.113.9","port":7777},
			{"name":"bad-space","host":"203.0.113.9 bad","port":7777},
			{"name":"bad-slash","host":"203.0.113.9/24","port":7777},
			{"name":"bad-port-0","host":"203.0.113.9","port":0},
			{"name":"bad-port-high","host":"203.0.113.9","port":70000},
			{"name":"bad-empty-host","host":"","port":7777}
		]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_no_inroom", func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)

			f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), false)
			resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
			if err != nil {
				t.Fatalf("relaySignal: %v", err)
			}
			if resp.OK || resp.Code != link.ErrCodeNoRelay {
				t.Fatalf("RelayResp = %+v, want OK=false Code=no_relay", resp)
			}
		})

		t.Run(tc.name+"_with_inroom", func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)

			f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), true)
			resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
			if err != nil {
				t.Fatalf("relaySignal: %v", err)
			}
			if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay" {
				t.Fatalf("RelayResp = %+v, want only inroom-relay", resp)
			}
		})
	}

	t.Run("mixed_valid_and_invalid_entries_with_inroom", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[
				{"name":"bad","host":"http://bad","port":7777},
				{"name":"relay-hostname","host":"relay-a.example.com","port":7777}
			]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), true)
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 || resp.Relays[0].Name != "inroom-relay" || resp.Relays[1].Name != "relay-hostname" {
			t.Fatalf("RelayResp = %+v, want [inroom-relay, relay-hostname]", resp)
		}
		if resp.Relays[0].External {
			t.Fatalf("inroom-relay offer.External = true, want false")
		}
		if !resp.Relays[1].External {
			t.Fatalf("relay-hostname offer.External = false, want true")
		}
	})
}

// Not t.Parallel(): mutates package-level relayMergeWindow / externalRelayTimeout.
func TestRelayExternalTiming(t *testing.T) {
	t.Run("slow_upstream_does_not_stall_inroom_offer", func(t *testing.T) {
		oldMerge := relayMergeWindow
		oldExt := externalRelayTimeout
		relayMergeWindow = 40 * time.Millisecond
		externalRelayTimeout = 2 * time.Second
		defer func() {
			relayMergeWindow = oldMerge
			externalRelayTimeout = oldExt
		}()

		done := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(600 * time.Millisecond):
			case <-done:
				return
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-slow","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(func() {
			close(done)
			upstream.Close()
		})

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), true)

		start := time.Now()
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay" {
			t.Fatalf("RelayResp = %+v, want only inroom-relay", resp)
		}
		if elapsed >= 300*time.Millisecond {
			t.Fatalf("relaySignal took %v, want return near merge window (40ms) well below 600ms upstream sleep", elapsed)
		}
	})

	t.Run("slow_upstream_no_inroom_bounded_by_externalRelayTimeout", func(t *testing.T) {
		oldExt := externalRelayTimeout
		externalRelayTimeout = 80 * time.Millisecond
		defer func() { externalRelayTimeout = oldExt }()

		done := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
			case <-done:
				return
			case <-r.Context().Done():
				return
			}
		}))
		t.Cleanup(func() {
			close(done)
			upstream.Close()
		})

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), false)

		start := time.Now()
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("RelayResp = %+v, want OK=false Code=no_relay", resp)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("relaySignal took %v, want bounded by externalRelayTimeout (80ms)", elapsed)
		}
	})

	t.Run("silent_inroom_does_not_drop_completed_external_offer", func(t *testing.T) {
		oldTimeout := relayTimeout
		oldExt := externalRelayTimeout
		oldMerge := relayMergeWindow
		relayTimeout = 120 * time.Millisecond
		externalRelayTimeout = 40 * time.Millisecond
		relayMergeWindow = 20 * time.Millisecond
		defer func() {
			relayTimeout = oldTimeout
			externalRelayTimeout = oldExt
			relayMergeWindow = oldMerge
		}()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-b","host":"203.0.113.10","port":7778}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), false)
		relayKey := testKey(t)
		if _, err := f.s.Mesh.AddNode(f.roomID, relayKey, "inroom-silent"); err != nil {
			t.Fatal(err)
		}
		sessR, _ := connectNodeTunnel(t, f.s, relayKey, capRelayHello(40002))
		serveRelayNodeHook(sessR, nil, func(link.RelayControl) relayNodeAck {
			return relayAckSilent
		})
		waitFor(t, "both nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 2 })

		wantCand := link.Candidate{Type: "host", Host: "203.0.113.10", Port: 7778}
		for i := 0; i < 30; i++ {
			resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
			if err != nil {
				t.Fatalf("iter %d: relaySignal: %v", i, err)
			}
			if !resp.OK || len(resp.Relays) != 1 {
				t.Fatalf("iter %d: RelayResp = %+v, want OK=true with 1 external offer", i, resp)
			}
			offer := resp.Relays[0]
			if offer.Name != "relay-b" {
				t.Fatalf("iter %d: offer.Name = %q, want relay-b", i, offer.Name)
			}
			if len(offer.Candidates) != 1 || offer.Candidates[0] != wantCand {
				t.Fatalf("iter %d: offer.Candidates = %+v, want [%+v]", i, offer.Candidates, wantCand)
			}
		}
	})
}

func TestRelayExternalCapGating(t *testing.T) {
	t.Parallel()

	t.Run("no_relays_cap_skips_post", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixtureSpecs(t, map[string]ExecUpstreamSpec{
			"rig": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		}, "rig", capRelayHello(40001), false)

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("RelayResp = %+v, want OK=false Code=%s", resp, link.ErrCodeNoRelay)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream POST hits = %d, want 0", got)
		}
	})

	t.Run("with_relays_cap_queries_upstream", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixtureSpecs(t, map[string]ExecUpstreamSpec{
			"rig": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapRelays}},
		}, "rig", capRelayHello(40001), false)

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay-a" {
			t.Fatalf("RelayResp = %+v, want OK=true with relay-a", resp)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("upstream POST hits = %d, want 1", got)
		}
	})
}

func TestRelayExitExternalOnly(t *testing.T) {
	t.Parallel()

	t.Run("exit_true_skips_inroom_and_returns_external_only", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), true)
		req := capCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 {
			t.Fatalf("RelayResp = %+v, want OK=true with 1 external offer", resp)
		}
		if resp.Relays[0].Name != "relay-a" || !resp.Relays[0].External {
			t.Fatalf("offer = %+v, want Name=relay-a External=true", resp.Relays[0])
		}

		// Target B still receives the external relay control.
		select {
		case bCtrl := <-f.bCtrls:
			if bCtrl.Role != "target" || bCtrl.VNI != resp.Relays[0].VNI {
				t.Fatalf("B control = %+v, want role=target vni=%d", bCtrl, resp.Relays[0].VNI)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("target B did not receive RelayControl")
		}

		// In-room relay must never be picked or armed.
		select {
		case ctrl := <-f.rCtrls:
			t.Fatalf("in-room relay received unexpected RelayControl: %+v", ctrl)
		default:
		}
		if arms := f.rArms.Load(); arms != 0 {
			t.Fatalf("in-room relay arm count = %d, want 0", arms)
		}
	})

	t.Run("exit_false_merges_inroom_and_external", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixture(t, map[string]string{"rig": upstream.URL}, "rig", capRelayHello(40001), true)
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = %+v, want OK=true with 2 offers", resp)
		}
		if resp.Relays[0].Name != "inroom-relay" || resp.Relays[0].External {
			t.Fatalf("Relays[0] = %+v, want Name=inroom-relay External=false", resp.Relays[0])
		}
		if resp.Relays[1].Name != "relay-a" || !resp.Relays[1].External {
			t.Fatalf("Relays[1] = %+v, want Name=relay-a External=true", resp.Relays[1])
		}
	})

	t.Run("exit_true_no_external_cap_returns_no_relay_without_inroom_fallback", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixtureSpecs(t, map[string]ExecUpstreamSpec{
			"rig": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		}, "rig", capRelayHello(40001), true)
		req := capCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay || resp.Error != "no peer relay available" {
			t.Fatalf("RelayResp = %+v, want OK=false Code=%q Error=%q", resp, link.ErrCodeNoRelay, "no peer relay available")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream POST hits = %d, want 0", got)
		}
		select {
		case ctrl := <-f.rCtrls:
			t.Fatalf("in-room relay received unexpected RelayControl: %+v", ctrl)
		default:
		}
		if arms := f.rArms.Load(); arms != 0 {
			t.Fatalf("in-room relay arm count = %d, want 0", arms)
		}
	})

	t.Run("exit_true_no_upstream_returns_no_relay_without_inroom_fallback", func(t *testing.T) {
		t.Parallel()
		f, _ := newExternalRelayFixtureSpecs(t, nil, "", capRelayHello(40001), true)
		req := capCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay || resp.Error != "no peer relay available" {
			t.Fatalf("RelayResp = %+v, want OK=false Code=%q Error=%q", resp, link.ErrCodeNoRelay, "no peer relay available")
		}
		select {
		case ctrl := <-f.rCtrls:
			t.Fatalf("in-room relay received unexpected RelayControl: %+v", ctrl)
		default:
		}
		if arms := f.rArms.Load(); arms != 0 {
			t.Fatalf("in-room relay arm count = %d, want 0", arms)
		}
	})
}
