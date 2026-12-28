package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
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

func newAmpRelayFixture(t *testing.T, upstreams map[string]string, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	specs := make(map[string]ExecUpstreamSpec, len(upstreams))
	for user, u := range upstreams {
		specs[user] = ExecUpstreamSpec{URL: u, Ticket: false, Caps: []string{ExecCapAmp}}
	}
	return newExternalRelayFixtureSpecsWithIP(t, specs, targetUpstream, "", targetHello, withInRoomRelay)
}

func newExternalRelayFixtureSpecs(t *testing.T, upstreams map[string]ExecUpstreamSpec, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	return newExternalRelayFixtureSpecsWithIP(t, upstreams, targetUpstream, "", targetHello, withInRoomRelay)
}

func newExternalRelayFixtureSpecsWithIP(t *testing.T, upstreams map[string]ExecUpstreamSpec, targetUpstream, targetPublicIP string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	s := newSSHTestServer(t, Config{ExecUpstreams: upstreams})
	adminKey := testKey(t)
	room := mustCreateRoom(t, s, adminKey)
	targetKey := testKey(t)
	nd, err := s.Mesh.EnrollNode(room.ID, targetKey, store.EnrollNodeOptions{
		ExpectedRev: room.Rev, Name: "gpu", Upstream: targetUpstream,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sessB *yamux.Session
	if targetPublicIP != "" {
		a, b := net.Pipe()
		go func() { _ = s.Mesh.Serve(a, targetKey, targetPublicIP) }()
		sessB, _ = openNodeYamux(t, b, targetHello)
	} else {
		sessB, _ = connectNodeTunnel(t, s, targetKey, targetHello)
	}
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
		mustAddNode(t, s, room.ID, relayKey, "inroom-relay")
		sessR, _ = connectNodeTunnel(t, s, relayKey, relayHello(40002))
		rCtrls = make(chan link.RelayControl, 8)
		serveRelayNodeHook(sessR, rCtrls, func(link.RelayControl) relayNodeAck {
			rArms.Add(1)
			return relayAckOK
		})
		wantOnline = 2
	}
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == wantOnline })

	return &externalRelayFixture{
		s: s, roomID: room.ID, adminKey: adminKey, nodeName: nd.Name,
		sessB: sessB, bCtrls: bCtrls, rCtrls: rCtrls, rArms: &rArms,
	}, sessR
}

func offersByName(offers []link.RelayOffer) map[string]link.RelayOffer {
	m := make(map[string]link.RelayOffer, len(offers))
	for _, off := range offers {
		m[off.Name] = off
	}
	return m
}

func TestRelayAmpRequestContractAndOffer(t *testing.T) {
	t.Parallel()
	var (
		mu                     sync.Mutex
		gotPath, gotTS, gotSig string
		gotBody                []byte
		hits                   atomic.Int32
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotTS, gotSig, gotBody = r.URL.Path, r.Header.Get(execTimestampHdr), r.Header.Get(execSignatureHdr), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}],"cache_ttl_sec":60}`)
	}))
	t.Cleanup(upstream.Close)

	hello := relayHello(40001)
	hello.Candidates = []link.Candidate{
		{Type: "host", Host: "10.0.0.5", Port: 40001},
		{Type: "host", Host: "127.0.0.1", Port: 40001},
		{Type: "host", Host: "169.254.1.2", Port: 40001},
		{Type: "host", Host: "0.0.0.0", Port: 40001},
		{Type: "host", Host: "100.64.0.10", Port: 40001},
		{Type: "host", Host: "not-an-ip", Port: 40001},
		{Type: "host", Host: "203.0.113.20", Port: 40001},
		{Type: "srflx", Host: "198.51.100.20", Port: 40002},
	}
	f, _ := newExternalRelayFixtureSpecsWithIP(t, map[string]ExecUpstreamSpec{
		"amp": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}},
	}, "rig", "5.6.7.8", hello, false)
	hostPub := sshHostEd25519PublicKey(t, f.s)

	req := coneCallerReq()
	req.Candidates = []link.Candidate{
		{Type: "host", Host: "192.168.1.9", Port: 51000},
		{Type: "host", Host: "127.0.0.1", Port: 51000},
		{Type: "host", Host: "fe80::1", Port: 51000},
		{Type: "host", Host: "::", Port: 51000},
		{Type: "host", Host: "1.2.3.4", Port: 51000},
		{Type: "srflx", Host: "198.51.100.5", Port: 51001},
	}

	before := time.Now().UTC().Truncate(time.Second)
	resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
	mu.Lock()
	verifyExecEd25519Signature(t, hostPub, http.MethodPost, ampPath, gotTS, gotBody, gotSig)
	if gotPath != ampPath {
		t.Fatalf("path = %q, want %q", gotPath, ampPath)
	}
	var parsed ampRequest
	var raw map[string]any
	if err := json.Unmarshal(gotBody, &parsed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(gotBody, &raw); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()

	if parsed.User != ExecCapAmp || parsed.RoomID != f.roomID || parsed.Exit ||
		parsed.From.PublicIP != "198.51.100.5" || parsed.From.Region != "" ||
		parsed.To.Node != f.nodeName || parsed.To.Region != "" || parsed.To.PublicIP != "5.6.7.8" {
		t.Fatalf("ampRequest = %+v", parsed)
	}
	wantFrom := []link.Candidate{{Type: "host", Host: "1.2.3.4", Port: 51000}, {Type: "srflx", Host: "198.51.100.5", Port: 51001}}
	wantTo := []link.Candidate{{Type: "host", Host: "203.0.113.20", Port: 40001}, {Type: "srflx", Host: "198.51.100.20", Port: 40002}}
	if !reflect.DeepEqual(parsed.From.Candidates, wantFrom) || !reflect.DeepEqual(parsed.To.Candidates, wantTo) {
		t.Fatalf("candidates from=%+v to=%+v", parsed.From.Candidates, parsed.To.Candidates)
	}
	for _, oldKey := range []string{"caller", "callee"} {
		if _, present := raw[oldKey]; present {
			t.Fatalf("legacy key %q present in %s", oldKey, gotBody)
		}
	}
	if toRaw, ok := raw["to"].(map[string]any); !ok || toRaw["upstream"] != nil {
		t.Fatalf("to JSON invalid or leaked upstream: %s", gotBody)
	}

	if !resp.OK || len(resp.Relays) != 1 {
		t.Fatalf("RelayResp = %+v", resp)
	}
	offer := resp.Relays[0]
	if offer.Name != "asia-relay" || !offer.Amp || offer.VNI == 0 || offer.TargetHostKey != fakeNodeHostKey || offer.PunchToken == "" ||
		len(offer.Candidates) != 1 || offer.Candidates[0] != (link.Candidate{Type: "host", Host: "38.55.96.70", Port: 41641}) {
		t.Fatalf("offer = %+v", offer)
	}

	wantRH := roomHash(f.roomID)
	claimsA, err := parseRelayToken(hostPub, offer.Token)
	if err != nil || claimsA.VNI != offer.VNI || claimsA.Role != relayTokenRoleA || claimsA.RoomHash != wantRH ||
		claimsA.Exp.Before(before.Add(relayTokenTTL)) || claimsA.Exp.After(after.Add(relayTokenTTL)) {
		t.Fatalf("claimsA = (%+v, %v)", claimsA, err)
	}

	bCtrl := mustRecvRelayCtrl(t, f.bCtrls, "target B control")
	if bCtrl.Role != "target" || bCtrl.VNI != offer.VNI || bCtrl.PunchToken != offer.PunchToken ||
		bCtrl.BindLifetimeMs != relayBindLifetimeMs || len(bCtrl.RelayCands) != 1 || bCtrl.RelayCands[0] != offer.Candidates[0] {
		t.Fatalf("B control = %+v", bCtrl)
	}
	claimsB, err := parseRelayToken(hostPub, bCtrl.Token)
	if err != nil || claimsB.VNI != offer.VNI || claimsB.Role != relayTokenRoleB || claimsB.RoomHash != wantRH || !claimsB.Exp.Equal(claimsA.Exp) {
		t.Fatalf("claimsB = (%+v, %v)", claimsB, err)
	}
}

func TestRelayAmpFanOutAndDedupe(t *testing.T) {
	t.Parallel()
	var amp1Hits, amp2Hits, touchHits, noCapHits atomic.Int32
	makeSrv := func(counter *atomic.Int32, body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	amp1 := makeSrv(&amp1Hits, `{"relays":[{"name":"amp1-shared","host":"203.0.113.10","port":41641}]}`)
	amp2 := makeSrv(&amp2Hits, `{"relays":[{"name":"amp2-dup","host":"203.0.113.10","port":41641},{"name":"amp2-second","host":"203.0.113.11","port":41641},{"name":"amp2-third-dropped","host":"203.0.113.12","port":41641}]}`)
	touchOnly := makeSrv(&touchHits, `{"relays":[{"name":"should-not-call","host":"203.0.113.99","port":41641}]}`)
	noCap := makeSrv(&noCapHits, `{"relays":[{"name":"should-not-call-2","host":"203.0.113.98","port":41641}]}`)

	f, _ := newExternalRelayFixtureSpecs(t, map[string]ExecUpstreamSpec{
		"amp-a": {URL: amp1.URL, Ticket: false, Caps: []string{ExecCapAmp}},
		"amp-b": {URL: amp2.URL, Ticket: true, Caps: []string{ExecCapTouch, ExecCapAmp}},
		"rig":   {URL: touchOnly.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		"plain": {URL: noCap.URL, Ticket: false},
	}, "", relayHello(40001), false)

	resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
	if err != nil {
		t.Fatal(err)
	}
	if amp1Hits.Load() != 1 || amp2Hits.Load() != 1 || touchHits.Load() != 0 || noCapHits.Load() != 0 {
		t.Fatalf("hits = (amp1=%d amp2=%d touch=%d noCap=%d)", amp1Hits.Load(), amp2Hits.Load(), touchHits.Load(), noCapHits.Load())
	}
	if !resp.OK || len(resp.Relays) != 2 {
		t.Fatalf("RelayResp = %+v, want 2 deduped+capped offers", resp)
	}
	seenAddrs := map[string]string{}
	for _, off := range resp.Relays {
		if !off.Amp || off.Name == "amp2-third-dropped" {
			t.Fatalf("unexpected offer %+v", off)
		}
		seenAddrs[off.Candidates[0].Host] = off.Name
	}
	if name := seenAddrs["203.0.113.10"]; name != "amp1-shared" && name != "amp2-dup" {
		t.Fatalf("shared addr offer = %q", name)
	}
	if seenAddrs["203.0.113.11"] != "amp2-second" {
		t.Fatalf("second addr offer = %q, want amp2-second", seenAddrs["203.0.113.11"])
	}
}

func TestRelayAmpNoNegativeCache(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
	}))
	t.Cleanup(upstream.Close)

	f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
	for i := range 2 {
		if resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq()); err != nil || resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("call %d = (%+v, %v), want no_relay", i+1, resp, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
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
			{"name":"bad-hostname","host":"relay-a.example.com","port":7777},
			{"name":"bad-zoned-v6","host":"fe80::1%en0","port":7777},
			{"name":"bad-port-0","host":"203.0.113.9","port":0},
			{"name":"bad-port-high","host":"203.0.113.9","port":70000},
			{"name":"bad-empty-host","host":"","port":7777}
		]}`},
	}

	for _, tc := range cases {
		for _, withInRoom := range []bool{false, true} {
			suffix := "_no_inroom"
			if withInRoom {
				suffix = "_with_inroom"
			}
			t.Run(tc.name+suffix, func(t *testing.T) {
				t.Parallel()
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(upstream.Close)
				f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), withInRoom)
				resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
				if err != nil {
					t.Fatal(err)
				}
				if !withInRoom && (resp.OK || resp.Code != link.ErrCodeNoRelay) {
					t.Fatalf("RelayResp = %+v, want no_relay", resp)
				}
				if withInRoom && (!resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay") {
					t.Fatalf("RelayResp = %+v, want only inroom-relay", resp)
				}
			})
		}
	}

	t.Run("mixed_valid_and_invalid_entries_with_inroom", func(t *testing.T) {
		t.Parallel()
		upstream := newAmpServer(t, `{"relays":[{"name":"bad","host":"http://bad","port":7777},{"name":"relay-hostname","host":"relay-a.example.com","port":7777},{"name":"relay-v6","host":"2001:db8::9","port":7777}]}`)
		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil || !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = (%+v, %v)", resp, err)
		}
		byName := offersByName(resp.Relays)
		if off, ok := byName["inroom-relay"]; !ok || off.Amp {
			t.Fatalf("inroom-relay = (%+v, %v)", off, ok)
		}
		if off, ok := byName["relay-v6"]; !ok || !off.Amp {
			t.Fatalf("relay-v6 = (%+v, %v)", off, ok)
		}
	})
}

// Not t.Parallel(): mutates package-level relayTimeout / externalRelayTimeout.
func TestRelayExternalTiming(t *testing.T) {
	t.Run("slow_upstream_does_not_stall_inroom_and_still_streams_amp", func(t *testing.T) {
		oldExt := externalRelayTimeout
		externalRelayTimeout = 2 * time.Second
		defer func() { externalRelayTimeout = oldExt }()

		ampRelease := make(chan struct{})
		var releaseOnce sync.Once
		releaseAmp := func() { releaseOnce.Do(func() { close(ampRelease) }) }
		defer releaseAmp()
		var ampCanceled atomic.Bool
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-ampRelease:
			case <-r.Context().Done():
				ampCanceled.Store(true)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-slow","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(func() { releaseAmp(); upstream.Close() })

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		frames := make(chan proto.SignalResp, 8)
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			f.s.relaySignalStream(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq(), 1, func(resp proto.SignalResp) error {
				frames <- resp
				return nil
			})
		}()

		var f1, f2, f3 proto.SignalResp
		select {
		case f1 = <-frames:
			if d := time.Since(start); d >= 300*time.Millisecond {
				t.Fatalf("in-room frame took %v, want immediate emit", d)
			}
		case <-time.After(time.Second):
			t.Fatal("in-room offer did not emit while /v1/amp was pending")
		}
		var rr1, rr2 link.RelayResp
		if !f1.OK || !f1.More || json.Unmarshal(f1.Payload, &rr1) != nil || len(rr1.Relays) != 1 || rr1.Relays[0].Name != "inroom-relay" {
			t.Fatalf("frame 1 = (%+v, %+v)", f1, rr1)
		}

		releaseAmp()
		select {
		case f2 = <-frames:
		case <-time.After(2 * time.Second):
			t.Fatal("AMP offer not emitted after unblocking")
		}
		if ampCanceled.Load() || !f2.OK || !f2.More || json.Unmarshal(f2.Payload, &rr2) != nil || len(rr2.Relays) != 1 || rr2.Relays[0].Name != "relay-slow" || !rr2.Relays[0].Amp {
			t.Fatalf("frame 2 = (%+v, %+v, canceled=%v)", f2, rr2, ampCanceled.Load())
		}
		select {
		case f3 = <-frames:
		case <-time.After(2 * time.Second):
			t.Fatal("missing terminal frame")
		}
		if !f3.OK || f3.More {
			t.Fatalf("frame 3 = %+v", f3)
		}
		<-done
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
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() { close(done); upstream.Close() })

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
		start := time.Now()
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if elapsed := time.Since(start); err != nil || resp.OK || resp.Code != link.ErrCodeNoRelay || elapsed >= 500*time.Millisecond {
			t.Fatalf("slow upstream = (%+v, %v, %v)", resp, err, elapsed)
		}
	})

	t.Run("silent_inroom_does_not_drop_completed_amp_offer", func(t *testing.T) {
		oldTimeout, oldExt := relayTimeout, externalRelayTimeout
		relayTimeout, externalRelayTimeout = 120*time.Millisecond, 40*time.Millisecond
		defer func() { relayTimeout, externalRelayTimeout = oldTimeout, oldExt }()

		upstream := newAmpServer(t, `{"relays":[{"name":"relay-b","host":"203.0.113.10","port":7778}]}`)
		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
		relayKey := testKey(t)
		mustAddNode(t, f.s, f.roomID, relayKey, "inroom-silent")
		sessR, _ := connectNodeTunnel(t, f.s, relayKey, relayHello(40002))
		serveRelayNodeHook(sessR, nil, func(link.RelayControl) relayNodeAck { return relayAckSilent })
		waitFor(t, "both nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 2 })

		wantCand := link.Candidate{Type: "host", Host: "203.0.113.10", Port: 7778}
		for i := range 30 {
			resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
			if err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay-b" || !resp.Relays[0].Amp ||
				len(resp.Relays[0].Candidates) != 1 || resp.Relays[0].Candidates[0] != wantCand {
				t.Fatalf("iter %d: RelayResp = (%+v, %v)", i, resp, err)
			}
		}
	})

	t.Run("slow_amp_sibling_keeps_fast_offer", func(t *testing.T) {
		oldExt := externalRelayTimeout
		externalRelayTimeout = 120 * time.Millisecond
		defer func() { externalRelayTimeout = oldExt }()

		ampFast := newAmpServer(t, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}]}`)
		done := make(chan struct{})
		ampSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-done:
			}
		}))
		t.Cleanup(func() { close(done); ampSlow.Close() })

		f, _ := newAmpRelayFixture(t, map[string]string{"amp-fast": ampFast.URL, "amp-slow": ampSlow.URL}, "", relayHello(40001), false)
		wantCand := link.Candidate{Type: "host", Host: "38.55.96.70", Port: 41641}
		for _, tc := range []struct {
			exit  bool
			iters int
		}{{false, 5}, {true, 2}} {
			req := coneCallerReq()
			req.Exit = tc.exit
			for i := range tc.iters {
				resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
				if err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" || !resp.Relays[0].Amp ||
					len(resp.Relays[0].Candidates) != 1 || resp.Relays[0].Candidates[0] != wantCand {
					t.Fatalf("exit=%v iter %d: RelayResp = (%+v, %v)", tc.exit, i, resp, err)
				}
			}
		}
	})
}

func TestRelayExitAllowsInRoomAndAmp(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		exit           bool
		withAmpCap     bool
		withUpstream   bool
		wantAmpOffer   bool
		wantTargetCtrl bool
	}{
		{"exit_true_inroom_and_amp", true, true, true, true, true},
		{"exit_false_merges_inroom_and_amp", false, true, true, true, false},
		{"exit_true_no_amp_cap_uses_inroom", true, false, true, false, false},
		{"exit_true_no_upstream_uses_inroom", true, false, false, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			var sawExit atomic.Bool
			var specs map[string]ExecUpstreamSpec
			targetUpstream := ""
			if tc.withUpstream {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					var parsed ampRequest
					_ = json.NewDecoder(r.Body).Decode(&parsed)
					sawExit.Store(parsed.Exit)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
				}))
				t.Cleanup(upstream.Close)
				if tc.withAmpCap {
					specs = map[string]ExecUpstreamSpec{"amp": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}}}
				} else {
					specs = map[string]ExecUpstreamSpec{"rig": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}}}
					targetUpstream = "rig"
				}
			}

			f, _ := newExternalRelayFixtureSpecs(t, specs, targetUpstream, relayHello(40001), true)
			req := coneCallerReq()
			req.Exit = tc.exit
			resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
			if err != nil {
				t.Fatal(err)
			}

			wantCount := 1
			if tc.wantAmpOffer {
				wantCount = 2
			}
			if !resp.OK || len(resp.Relays) != wantCount {
				t.Fatalf("RelayResp = %+v, want %d offers", resp, wantCount)
			}
			byName := offersByName(resp.Relays)
			inroom, ok := byName["inroom-relay"]
			if !ok || inroom.Amp {
				t.Fatalf("inroom-relay = (%+v, %v)", inroom, ok)
			}
			if tc.wantAmpOffer {
				ampOff, ok := byName["relay-a"]
				if !ok || !ampOff.Amp {
					t.Fatalf("relay-a = (%+v, %v)", ampOff, ok)
				}
				if tc.exit && !sawExit.Load() {
					t.Fatal("upstream did not receive exit=true")
				}
				if tc.wantTargetCtrl {
					seenVNIs := map[uint32]bool{}
					for range 2 {
						bCtrl := mustRecvRelayCtrl(t, f.bCtrls, "target B control")
						if bCtrl.Role != "target" {
							t.Fatalf("B control = %+v, want target", bCtrl)
						}
						seenVNIs[bCtrl.VNI] = true
					}
					if !seenVNIs[inroom.VNI] || !seenVNIs[ampOff.VNI] {
						t.Fatalf("target B VNIs = %+v, want both %d and %d", seenVNIs, inroom.VNI, ampOff.VNI)
					}
				}
			} else if hits.Load() != 0 {
				t.Fatalf("upstream POST hits = %d, want 0", hits.Load())
			}
			if f.rArms.Load() != 1 {
				t.Fatalf("in-room relay arms = %d, want 1", f.rArms.Load())
			}
		})
	}
}

func TestRelayExcludeAndSamePublicIP(t *testing.T) {
	t.Parallel()

	t.Run("promotes_third_inroom_and_forwards_to_amp", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			gotReqs []ampRequest
			gotRaw  []map[string]any
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var parsed ampRequest
			var raw map[string]any
			_ = json.Unmarshal(body, &parsed)
			_ = json.Unmarshal(body, &raw)
			mu.Lock()
			gotReqs = append(gotReqs, parsed)
			gotRaw = append(gotRaw, raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if len(parsed.Exclude) > 0 {
				_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
				return
			}
			_, _ = io.WriteString(w, `{"relays":[{"name":"amp-relay-1","host":"203.0.113.50","port":41641}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		for i, name := range []string{"inroom-2", "inroom-3"} {
			k := testKey(t)
			mustAddNode(t, f.s, f.roomID, k, name)
			sess, _ := connectNodeTunnel(t, f.s, k, relayHello(40010+i))
			serveRelayNode(sess, nil)
		}
		waitFor(t, "4 nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 4 })

		baseResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil || !baseResp.OK {
			t.Fatalf("baseline = (%+v, %v)", baseResp, err)
		}
		var baseInRoom []string
		for _, off := range baseResp.Relays {
			if !off.Amp {
				baseInRoom = append(baseInRoom, off.Name)
			}
		}
		if len(baseInRoom) != 2 {
			t.Fatalf("baseline in-room = %v, want 2", baseInRoom)
		}

		exReq := coneCallerReq()
		exReq.Exclude = []string{" " + baseInRoom[0] + " ", baseInRoom[1], "amp-relay-1"}
		exResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, exReq)
		if err != nil || !exResp.OK || len(exResp.Relays) != 1 || exResp.Relays[0].Amp ||
			exResp.Relays[0].Name == baseInRoom[0] || exResp.Relays[0].Name == baseInRoom[1] {
			t.Fatalf("excluded RelayResp = (%+v, %v)", exResp, err)
		}

		afterResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil || !offersByName(afterResp.Relays)["amp-relay-1"].Amp {
			t.Fatalf("after RelayResp = (%+v, %v), want amp-relay-1", afterResp, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotReqs) != 3 {
			t.Fatalf("amp requests = %d, want 3", len(gotReqs))
		}
		if _, has := gotRaw[0]["exclude"]; has {
			t.Fatalf("baseline unexpectedly had exclude key")
		}
		if wantEx := []string{baseInRoom[0], baseInRoom[1], "amp-relay-1"}; !reflect.DeepEqual(gotReqs[1].Exclude, wantEx) {
			t.Fatalf("forwarded exclude = %v, want %v", gotReqs[1].Exclude, wantEx)
		}
	})

	t.Run("cleanExclude_caps_and_server_filters_amp", func(t *testing.T) {
		t.Parallel()
		oversized := strings.Repeat("a", maxRelayExcludeNameLen+1)
		exactMax := strings.Repeat("b", maxRelayExcludeNameLen)
		in := append([]string{"", "   ", oversized, " " + exactMax + " "}, make([]string, 0, maxRelayExclude+10)...)
		for i := range maxRelayExclude + 10 {
			in = append(in, "relay-"+strings.Repeat("x", i%3)+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
		}
		got, gotSet := cleanExclude(in)
		if len(got) != maxRelayExclude || len(gotSet) != maxRelayExclude || got[0] != exactMax {
			t.Fatalf("cleanExclude len=(%d,%d) first=%d", len(got), len(gotSet), len(got[0]))
		}
		for _, name := range got {
			if len(name) > maxRelayExcludeNameLen {
				t.Fatalf("oversized entry leaked: len=%d", len(name))
			}
		}

		upstream := newAmpServer(t, `{"relays":[{"name":"amp-excluded","host":"203.0.113.61","port":41641},{"name":"amp-keep","host":"203.0.113.62","port":41641}]}`)
		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
		req := coneCallerReq()
		req.Exclude = []string{" AMP-EXCLUDED "}
		if resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req); err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "amp-keep" {
			t.Fatalf("server-filtered RelayResp = (%+v, %v), want only amp-keep", resp, err)
		}
	})

	t.Run("short_circuits_same_public_ip", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"198.51.100.70","port":41641}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newExternalRelayFixtureSpecsWithIP(t, map[string]ExecUpstreamSpec{
			"amp": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}},
		}, "", "198.51.100.55", relayHello(40001), false)

		for _, callerIP := range []string{"198.51.100.55", "::ffff:198.51.100.55"} {
			if resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, callerIP, f.nodeName, coneCallerReq()); err != nil || len(resp.Relays) != 0 {
				t.Fatalf("samePublicIP(%s) = (%+v, %v), want 0 relays", callerIP, resp, err)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("samePublicIP queried /v1/amp %d times, want 0", hits.Load())
		}
		if resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "203.0.113.99", f.nodeName, coneCallerReq()); err != nil || !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" {
			t.Fatalf("diff IP RelayResp = (%+v, %v)", resp, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("diff IP hits = %d, want 1", hits.Load())
		}
	})
}
