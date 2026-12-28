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

// newAmpRelayFixture builds a Server configured with amp-capable ExecUpstreams
// (ticket: false, caps: ["amp"]), a room with an enrolled target node, and
// optionally one in-room relay node.
func newAmpRelayFixture(t *testing.T, upstreams map[string]string, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	specs := make(map[string]ExecUpstreamSpec, len(upstreams))
	for user, u := range upstreams {
		specs[user] = ExecUpstreamSpec{
			URL:    u,
			Ticket: false,
			Caps:   []string{ExecCapAmp},
		}
	}
	return newExternalRelayFixtureSpecs(t, specs, targetUpstream, targetHello, withInRoomRelay)
}

func newExternalRelayFixtureSpecs(t *testing.T, upstreams map[string]ExecUpstreamSpec, targetUpstream string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
	t.Helper()
	return newExternalRelayFixtureSpecsWithIP(t, upstreams, targetUpstream, "", targetHello, withInRoomRelay)
}

func newExternalRelayFixtureSpecsWithIP(t *testing.T, upstreams map[string]ExecUpstreamSpec, targetUpstream, targetPublicIP string, targetHello proto.Msg, withInRoomRelay bool) (*externalRelayFixture, *yamux.Session) {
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
		if _, err := s.Mesh.AddNode(room.ID, relayKey, "inroom-relay"); err != nil {
			t.Fatal(err)
		}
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

func TestRelayAmpRequestContractAndOffer(t *testing.T) {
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
		_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}],"cache_ttl_sec":60}`)
	}))
	t.Cleanup(upstream.Close)

	hello := relayHello(40001)
	hello.Candidates = []link.Candidate{
		{Type: "host", Host: "10.0.0.5", Port: 40001},       // private -> stripped
		{Type: "host", Host: "127.0.0.1", Port: 40001},      // loopback -> stripped
		{Type: "host", Host: "169.254.1.2", Port: 40001},    // link-local -> stripped
		{Type: "host", Host: "0.0.0.0", Port: 40001},        // unspecified -> stripped
		{Type: "host", Host: "100.64.0.10", Port: 40001},    // CGNAT -> stripped
		{Type: "host", Host: "not-an-ip", Port: 40001},      // invalid -> stripped
		{Type: "host", Host: "203.0.113.20", Port: 40001},   // public host -> kept
		{Type: "srflx", Host: "198.51.100.20", Port: 40002}, // public srflx -> kept
	}
	// Target has Upstream: "rig" to verify to.upstream is NEVER emitted.
	f, _ := newExternalRelayFixtureSpecsWithIP(t, map[string]ExecUpstreamSpec{
		"amp": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}},
	}, "rig", "5.6.7.8", hello, false)
	hostPub := sshHostEd25519PublicKey(t, f.s)

	req := coneCallerReq()
	req.Candidates = []link.Candidate{
		{Type: "host", Host: "192.168.1.9", Port: 51000},   // private -> stripped
		{Type: "host", Host: "127.0.0.1", Port: 51000},     // loopback -> stripped
		{Type: "host", Host: "fe80::1", Port: 51000},       // link-local -> stripped
		{Type: "host", Host: "::", Port: 51000},            // unspecified -> stripped
		{Type: "host", Host: "1.2.3.4", Port: 51000},       // public host -> kept
		{Type: "srflx", Host: "198.51.100.5", Port: 51001}, // public srflx -> kept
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
		t.Fatalf("upstream path = %q, want %q", gotPath, ampPath)
	}
	var parsed ampRequest
	if err := json.Unmarshal(gotBody, &parsed); err != nil {
		t.Fatalf("unmarshal ampRequest: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(gotBody, &raw); err != nil {
		t.Fatalf("unmarshal raw map: %v", err)
	}
	mu.Unlock()

	if parsed.User != ExecCapAmp || parsed.RoomID != f.roomID || parsed.Exit {
		t.Fatalf("ampRequest header = {user:%q room:%q exit:%v}, want {user:amp room:%q exit:false}",
			parsed.User, parsed.RoomID, parsed.Exit, f.roomID)
	}
	if parsed.From.PublicIP != "198.51.100.5" || parsed.From.Region != "" {
		t.Fatalf("from = %+v, want public_ip=198.51.100.5 region=\"\"", parsed.From)
	}
	wantFromCands := []link.Candidate{
		{Type: "host", Host: "1.2.3.4", Port: 51000},
		{Type: "srflx", Host: "198.51.100.5", Port: 51001},
	}
	if !reflect.DeepEqual(parsed.From.Candidates, wantFromCands) {
		t.Fatalf("from.candidates = %+v, want %+v", parsed.From.Candidates, wantFromCands)
	}
	if parsed.To.Node != f.nodeName || parsed.To.Region != "" {
		t.Fatalf("to = %+v, want node=%q region=\"\"", parsed.To, f.nodeName)
	}
	if parsed.To.PublicIP != "5.6.7.8" {
		t.Fatalf("to.public_ip = %q, want 5.6.7.8", parsed.To.PublicIP)
	}
	wantToCands := []link.Candidate{
		{Type: "host", Host: "203.0.113.20", Port: 40001},
		{Type: "srflx", Host: "198.51.100.20", Port: 40002},
	}
	if !reflect.DeepEqual(parsed.To.Candidates, wantToCands) {
		t.Fatalf("to.candidates = %+v, want %+v", parsed.To.Candidates, wantToCands)
	}
	for _, oldKey := range []string{"caller", "callee"} {
		if _, present := raw[oldKey]; present {
			t.Fatalf("amp request JSON still contains legacy key %q: %s", oldKey, gotBody)
		}
	}
	if _, ok := raw["from"].(map[string]any); !ok {
		t.Fatalf("amp request JSON missing \"from\" object: %s", gotBody)
	}
	toRaw, ok := raw["to"].(map[string]any)
	if !ok {
		t.Fatalf("amp request JSON missing \"to\" object: %s", gotBody)
	}
	if _, hasUpstream := toRaw["upstream"]; hasUpstream {
		t.Fatalf("to JSON unexpectedly contains upstream key: %s", gotBody)
	}

	if !resp.OK || len(resp.Relays) != 1 {
		t.Fatalf("RelayResp = %+v, want 1 amp offer", resp)
	}
	offer := resp.Relays[0]
	if offer.Name != "asia-relay" {
		t.Fatalf("offer.Name = %q, want asia-relay", offer.Name)
	}
	if !offer.Amp {
		t.Fatalf("offer.Amp = false, want true")
	}
	if len(offer.Candidates) != 1 || offer.Candidates[0] != (link.Candidate{Type: "host", Host: "38.55.96.70", Port: 41641}) {
		t.Fatalf("offer.Candidates = %+v, want [{host 38.55.96.70 41641}]", offer.Candidates)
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

func TestRelayAmpFanOutAndDedupe(t *testing.T) {
	t.Parallel()

	var amp1Hits, amp2Hits, touchOnlyHits, noCapHits atomic.Int32
	amp1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		amp1Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"amp1-shared","host":"203.0.113.10","port":41641}]}`)
	}))
	t.Cleanup(amp1.Close)

	amp2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		amp2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[
			{"name":"amp2-dup","host":"203.0.113.10","port":41641},
			{"name":"amp2-second","host":"203.0.113.11","port":41641},
			{"name":"amp2-third-dropped","host":"203.0.113.12","port":41641}
		]}`)
	}))
	t.Cleanup(amp2.Close)

	touchOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		touchOnlyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"should-not-call","host":"203.0.113.99","port":41641}]}`)
	}))
	t.Cleanup(touchOnly.Close)

	noCap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noCapHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"should-not-call-2","host":"203.0.113.98","port":41641}]}`)
	}))
	t.Cleanup(noCap.Close)

	// User-owned node (targetUpstream == "") still receives amp offers from every amp upstream.
	f, _ := newExternalRelayFixtureSpecs(t, map[string]ExecUpstreamSpec{
		"amp-a": {URL: amp1.URL, Ticket: false, Caps: []string{ExecCapAmp}},
		"amp-b": {URL: amp2.URL, Ticket: true, Caps: []string{ExecCapTouch, ExecCapAmp}},
		"rig":   {URL: touchOnly.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		"plain": {URL: noCap.URL, Ticket: false},
	}, "", relayHello(40001), false)

	resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
	if err != nil {
		t.Fatalf("relaySignal: %v", err)
	}
	if amp1Hits.Load() != 1 || amp2Hits.Load() != 1 {
		t.Fatalf("amp hits = (amp1=%d, amp2=%d), want (1, 1)", amp1Hits.Load(), amp2Hits.Load())
	}
	if touchOnlyHits.Load() != 0 || noCapHits.Load() != 0 {
		t.Fatalf("non-amp hits = (touchOnly=%d, noCap=%d), want (0, 0)", touchOnlyHits.Load(), noCapHits.Load())
	}
	if !resp.OK || len(resp.Relays) != 2 {
		t.Fatalf("RelayResp = %+v, want 2 deduped+capped amp offers", resp)
	}
	seenAddrs := map[string]string{}
	for _, off := range resp.Relays {
		if !off.Amp {
			t.Fatalf("offer = %+v, want Amp=true", off)
		}
		if off.Name == "amp2-third-dropped" {
			t.Fatalf("third amp relay leaked past maxRelays cap: %+v", resp.Relays)
		}
		seenAddrs[off.Candidates[0].Host] = off.Name
	}
	if name, ok := seenAddrs["203.0.113.10"]; !ok || (name != "amp1-shared" && name != "amp2-dup") {
		t.Fatalf("shared addr 203.0.113.10 offer = %q (ok=%v), want amp1-shared or amp2-dup: %+v", name, ok, resp.Relays)
	}
	if name, ok := seenAddrs["203.0.113.11"]; !ok || name != "amp2-second" {
		t.Fatalf("second addr 203.0.113.11 offer = %q (ok=%v), want amp2-second: %+v", name, ok, resp.Relays)
	}
}

func TestRelayAmpNoNegativeCache(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// cache_ttl_sec is ignored; subsequent calls must still query /v1/amp.
		_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
	}))
	t.Cleanup(upstream.Close)

	f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)

	for i := 0; i < 2; i++ {
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("call %d resp = %+v, want no_relay", i+1, resp)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("amp upstream hits = %d, want 2 (ampNegCache removed)", got)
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
		t.Run(tc.name+"_no_inroom", func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)

			f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
			resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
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

			f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
			resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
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
				{"name":"relay-hostname","host":"relay-a.example.com","port":7777},
				{"name":"relay-v6","host":"2001:db8::9","port":7777}
			]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = %+v, want 2 offers [inroom-relay, relay-v6]", resp)
		}
		byName := map[string]link.RelayOffer{}
		for _, off := range resp.Relays {
			byName[off.Name] = off
		}
		if off, ok := byName["inroom-relay"]; !ok || off.Amp {
			t.Fatalf("inroom-relay offer = %+v (ok=%v), want Amp=false", off, ok)
		}
		if off, ok := byName["relay-v6"]; !ok || !off.Amp {
			t.Fatalf("relay-v6 offer = %+v (ok=%v), want Amp=true", off, ok)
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
		t.Cleanup(func() {
			releaseAmp()
			upstream.Close()
		})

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

		// In-room offer must arrive immediately while /v1/amp is still blocked.
		var f1 proto.SignalResp
		select {
		case f1 = <-frames:
			if d := time.Since(start); d >= 300*time.Millisecond {
				t.Fatalf("in-room frame took %v, want immediate trickle emit", d)
			}
		case <-time.After(time.Second):
			t.Fatal("in-room offer did not emit while /v1/amp was pending")
		}
		if !f1.OK || !f1.More {
			t.Fatalf("frame 1 = %+v, want OK=true More=true", f1)
		}
		var rr1 link.RelayResp
		if err := json.Unmarshal(f1.Payload, &rr1); err != nil || len(rr1.Relays) != 1 || rr1.Relays[0].Name != "inroom-relay" {
			t.Fatalf("frame 1 payload = %+v (%v), want inroom-relay", rr1, err)
		}

		// Release /v1/amp: it must NOT have been canceled by the early in-room ack.
		releaseAmp()
		var f2, f3 proto.SignalResp
		select {
		case f2 = <-frames:
		case <-time.After(2 * time.Second):
			t.Fatal("AMP offer was not emitted after unblocking upstream")
		}
		if ampCanceled.Load() {
			t.Fatal("in-flight /v1/amp request was canceled by early in-room ack")
		}
		if !f2.OK || !f2.More {
			t.Fatalf("frame 2 = %+v, want OK=true More=true", f2)
		}
		var rr2 link.RelayResp
		if err := json.Unmarshal(f2.Payload, &rr2); err != nil || len(rr2.Relays) != 1 || rr2.Relays[0].Name != "relay-slow" || !rr2.Relays[0].Amp {
			t.Fatalf("frame 2 payload = %+v (%v), want relay-slow Amp=true", rr2, err)
		}

		select {
		case f3 = <-frames:
		case <-time.After(2 * time.Second):
			t.Fatal("missing terminal frame")
		}
		if !f3.OK || f3.More {
			t.Fatalf("frame 3 = %+v, want OK=true More=false", f3)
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
				return
			case <-r.Context().Done():
				return
			}
		}))
		t.Cleanup(func() {
			close(done)
			upstream.Close()
		})

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)

		start := time.Now()
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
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

	t.Run("silent_inroom_does_not_drop_completed_amp_offer", func(t *testing.T) {
		oldTimeout := relayTimeout
		oldExt := externalRelayTimeout
		relayTimeout = 120 * time.Millisecond
		externalRelayTimeout = 40 * time.Millisecond
		defer func() {
			relayTimeout = oldTimeout
			externalRelayTimeout = oldExt
		}()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-b","host":"203.0.113.10","port":7778}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
		relayKey := testKey(t)
		if _, err := f.s.Mesh.AddNode(f.roomID, relayKey, "inroom-silent"); err != nil {
			t.Fatal(err)
		}
		sessR, _ := connectNodeTunnel(t, f.s, relayKey, relayHello(40002))
		serveRelayNodeHook(sessR, nil, func(link.RelayControl) relayNodeAck {
			return relayAckSilent
		})
		waitFor(t, "both nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 2 })

		wantCand := link.Candidate{Type: "host", Host: "203.0.113.10", Port: 7778}
		for i := 0; i < 30; i++ {
			resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
			if err != nil {
				t.Fatalf("iter %d: relaySignal: %v", i, err)
			}
			if !resp.OK || len(resp.Relays) != 1 {
				t.Fatalf("iter %d: RelayResp = %+v, want OK=true with 1 amp offer", i, resp)
			}
			offer := resp.Relays[0]
			if offer.Name != "relay-b" || !offer.Amp {
				t.Fatalf("iter %d: offer = %+v, want Name=relay-b Amp=true", i, offer)
			}
			if len(offer.Candidates) != 1 || offer.Candidates[0] != wantCand {
				t.Fatalf("iter %d: offer.Candidates = %+v, want [%+v]", i, offer.Candidates, wantCand)
			}
		}
	})
}

// Not t.Parallel(): mutates package-level externalRelayTimeout.
func TestRelayAmpSlowSiblingKeepsFastOffer(t *testing.T) {
	oldExt := externalRelayTimeout
	externalRelayTimeout = 120 * time.Millisecond
	defer func() { externalRelayTimeout = oldExt }()

	ampFast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}]}`)
	}))
	t.Cleanup(ampFast.Close)

	done := make(chan struct{})
	ampSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(func() {
		close(done)
		ampSlow.Close()
	})

	f, _ := newAmpRelayFixture(t, map[string]string{
		"amp-fast": ampFast.URL,
		"amp-slow": ampSlow.URL,
	}, "", relayHello(40001), false)

	wantCand := link.Candidate{Type: "host", Host: "38.55.96.70", Port: 41641}
	for i := 0; i < 5; i++ {
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("iter %d: relaySignal: %v", i, err)
		}
		if !resp.OK || len(resp.Relays) != 1 {
			t.Fatalf("iter %d: RelayResp = %+v, want OK=true with 1 amp offer", i, resp)
		}
		offer := resp.Relays[0]
		if offer.Name != "asia-relay" || !offer.Amp {
			t.Fatalf("iter %d: offer = %+v, want Name=asia-relay Amp=true", i, offer)
		}
		if len(offer.Candidates) != 1 || offer.Candidates[0] != wantCand {
			t.Fatalf("iter %d: offer.Candidates = %+v, want [%+v]", i, offer.Candidates, wantCand)
		}
	}

	exitReq := coneCallerReq()
	exitReq.Exit = true
	for i := 0; i < 2; i++ {
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, exitReq)
		if err != nil {
			t.Fatalf("exit iter %d: relaySignal: %v", i, err)
		}
		if !resp.OK || len(resp.Relays) != 1 {
			t.Fatalf("exit iter %d: RelayResp = %+v, want OK=true with 1 amp offer", i, resp)
		}
		offer := resp.Relays[0]
		if offer.Name != "asia-relay" || !offer.Amp {
			t.Fatalf("exit iter %d: offer = %+v, want Name=asia-relay Amp=true", i, offer)
		}
		if len(offer.Candidates) != 1 || offer.Candidates[0] != wantCand {
			t.Fatalf("exit iter %d: offer.Candidates = %+v, want [%+v]", i, offer.Candidates, wantCand)
		}
	}
}

func TestRelayExitAllowsInRoomAndAmp(t *testing.T) {
	t.Parallel()

	t.Run("exit_true_allows_both_inroom_and_amp_and_forwards_exit_flag", func(t *testing.T) {
		t.Parallel()
		var sawExit atomic.Bool
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var parsed ampRequest
			_ = json.NewDecoder(r.Body).Decode(&parsed)
			sawExit.Store(parsed.Exit)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		req := coneCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignalCollect: %v", err)
		}
		if !sawExit.Load() {
			t.Fatalf("upstream did not receive exit=true")
		}
		if !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = %+v, want OK=true with 1 in-room + 1 amp offer", resp)
		}
		byName := map[string]link.RelayOffer{}
		for _, off := range resp.Relays {
			byName[off.Name] = off
		}
		inroom, ok := byName["inroom-relay"]
		if !ok || inroom.Amp {
			t.Fatalf("inroom-relay offer = %+v (ok=%v), want Amp=false", inroom, ok)
		}
		ampOff, ok := byName["relay-a"]
		if !ok || !ampOff.Amp {
			t.Fatalf("relay-a offer = %+v (ok=%v), want Amp=true", ampOff, ok)
		}

		// Target B receives target RelayControl for both offers.
		seenVNIs := map[uint32]bool{}
		for i := 0; i < 2; i++ {
			select {
			case bCtrl := <-f.bCtrls:
				if bCtrl.Role != "target" {
					t.Fatalf("B control = %+v, want role=target", bCtrl)
				}
				seenVNIs[bCtrl.VNI] = true
			case <-time.After(2 * time.Second):
				t.Fatalf("target B received only %d/2 RelayControls", i)
			}
		}
		if !seenVNIs[inroom.VNI] || !seenVNIs[ampOff.VNI] {
			t.Fatalf("target B VNIs = %+v, want both inroom (%d) and amp (%d)", seenVNIs, inroom.VNI, ampOff.VNI)
		}
		if arms := f.rArms.Load(); arms != 1 {
			t.Fatalf("in-room relay arm count = %d, want 1", arms)
		}
	})

	t.Run("exit_false_merges_inroom_and_amp", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("relaySignalCollect: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = %+v, want OK=true with 2 offers", resp)
		}
		byName := map[string]link.RelayOffer{}
		for _, off := range resp.Relays {
			byName[off.Name] = off
		}
		if off, ok := byName["inroom-relay"]; !ok || off.Amp {
			t.Fatalf("inroom-relay = %+v (ok=%v), want Amp=false", off, ok)
		}
		if off, ok := byName["relay-a"]; !ok || !off.Amp {
			t.Fatalf("relay-a = %+v (ok=%v), want Amp=true", off, ok)
		}
	})

	t.Run("exit_true_no_amp_cap_uses_inroom_relay", func(t *testing.T) {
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
		}, "rig", relayHello(40001), true)
		req := coneCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignalCollect: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay" || resp.Relays[0].Amp {
			t.Fatalf("RelayResp = %+v, want OK=true with inroom-relay (Amp=false)", resp)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream POST hits = %d, want 0", got)
		}
		if arms := f.rArms.Load(); arms != 1 {
			t.Fatalf("in-room relay arm count = %d, want 1", arms)
		}
	})

	t.Run("exit_true_no_upstream_uses_inroom_relay", func(t *testing.T) {
		t.Parallel()
		f, _ := newExternalRelayFixtureSpecs(t, nil, "", relayHello(40001), true)
		req := coneCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignalCollect: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "inroom-relay" || resp.Relays[0].Amp {
			t.Fatalf("RelayResp = %+v, want OK=true with inroom-relay (Amp=false)", resp)
		}
		if arms := f.rArms.Load(); arms != 1 {
			t.Fatalf("in-room relay arm count = %d, want 1", arms)
		}
	})
}

func TestRelayExcludePromotesThirdInRoomAndForwardsToAmp(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		gotReqs []ampRequest
		gotRaw  []map[string]any
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed ampRequest
		_ = json.Unmarshal(body, &parsed)
		var raw map[string]any
		_ = json.Unmarshal(body, &raw)
		mu.Lock()
		gotReqs = append(gotReqs, parsed)
		gotRaw = append(gotRaw, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if len(parsed.Exclude) > 0 {
			// Return empty with cache_ttl_sec to verify cache_ttl_sec is ignored.
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
			return
		}
		_, _ = io.WriteString(w, `{"relays":[{"name":"amp-relay-1","host":"203.0.113.50","port":41641}]}`)
	}))
	t.Cleanup(upstream.Close)

	f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)

	// Add two more in-room relays (total 3 in-room relays: inroom-relay, inroom-2, inroom-3).
	for i, name := range []string{"inroom-2", "inroom-3"} {
		k := testKey(t)
		if _, err := f.s.Mesh.AddNode(f.roomID, k, name); err != nil {
			t.Fatal(err)
		}
		sess, _ := connectNodeTunnel(t, f.s, k, relayHello(40010+i))
		serveRelayNode(sess, nil)
	}
	waitFor(t, "4 nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 4 })

	// 1. Baseline call with no Exclude returns 2 in-room + 1 amp, and omits "exclude" in JSON.
	baseResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
	if err != nil {
		t.Fatalf("baseline relaySignal: %v", err)
	}
	if !baseResp.OK {
		t.Fatalf("baseline RelayResp = %+v, want OK", baseResp)
	}
	var baseInRoom []string
	for _, off := range baseResp.Relays {
		if !off.Amp {
			baseInRoom = append(baseInRoom, off.Name)
		}
	}
	if len(baseInRoom) != 2 {
		t.Fatalf("baseline in-room relays = %v, want 2", baseInRoom)
	}

	// 2. Call excluding both baseline in-room relays + amp-relay-1 promotes the 3rd in-room relay
	// and forwards Exclude to POST /v1/amp.
	exReq := coneCallerReq()
	exReq.Exclude = []string{" " + baseInRoom[0] + " ", baseInRoom[1], "amp-relay-1"}
	exResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, exReq)
	if err != nil {
		t.Fatalf("excluded relaySignal: %v", err)
	}
	if !exResp.OK || len(exResp.Relays) != 1 || exResp.Relays[0].Amp {
		t.Fatalf("excluded RelayResp = %+v, want 1 promoted in-room relay", exResp)
	}
	promoted := exResp.Relays[0].Name
	if promoted == baseInRoom[0] || promoted == baseInRoom[1] {
		t.Fatalf("promoted relay %q was in excluded set %v", promoted, baseInRoom)
	}

	// 3. Follow-up call with empty Exclude still queries amp upstream (not poisoned by step 2's empty+ttl).
	afterResp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, coneCallerReq())
	if err != nil {
		t.Fatalf("after relaySignal: %v", err)
	}
	hasAmp := false
	for _, off := range afterResp.Relays {
		if off.Amp && off.Name == "amp-relay-1" {
			hasAmp = true
		}
	}
	if !hasAmp {
		t.Fatalf("after RelayResp = %+v, want amp-relay-1 (upstream must still be queried)", afterResp)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 3 {
		t.Fatalf("amp upstream requests = %d, want 3", len(gotReqs))
	}
	if _, hasExclude := gotRaw[0]["exclude"]; hasExclude {
		t.Fatalf("baseline amp request unexpectedly included exclude key: %+v", gotRaw[0])
	}
	wantEx := []string{baseInRoom[0], baseInRoom[1], "amp-relay-1"}
	if !reflect.DeepEqual(gotReqs[1].Exclude, wantEx) {
		t.Fatalf("forwarded ampRequest.Exclude = %v, want %v", gotReqs[1].Exclude, wantEx)
	}
}

func TestCleanExcludeCapsAndFiltersServerSideAmp(t *testing.T) {
	t.Parallel()

	t.Run("cleanExclude_caps_count_and_name_len", func(t *testing.T) {
		t.Parallel()
		oversizedName := strings.Repeat("a", maxRelayExcludeNameLen+1)
		exactMaxName := strings.Repeat("b", maxRelayExcludeNameLen)

		in := make([]string, 0, maxRelayExclude+15)
		in = append(in, "", "   ", oversizedName, " "+exactMaxName+" ")
		for i := 0; i < maxRelayExclude+10; i++ {
			in = append(in, "relay-"+strings.Repeat("x", i%3)+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
		}
		got, gotSet := cleanExclude(in)
		if len(got) != maxRelayExclude || len(gotSet) != maxRelayExclude {
			t.Fatalf("len(cleanExclude) = (%d, %d), want %d", len(got), len(gotSet), maxRelayExclude)
		}
		if got[0] != exactMaxName {
			t.Fatalf("cleanExclude[0] len = %d, want exact max %d", len(got[0]), maxRelayExcludeNameLen)
		}
		for _, name := range got {
			if name == oversizedName || len(name) > maxRelayExcludeNameLen {
				t.Fatalf("oversized entry leaked into cleanExclude: len=%d", len(name))
			}
		}
	})

	t.Run("server_filters_excluded_amp_relays_when_upstream_ignores_exclude", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// Upstream ignores exclude and returns both excluded and non-excluded relays.
			_, _ = io.WriteString(w, `{"relays":[
				{"name":"amp-excluded","host":"203.0.113.61","port":41641},
				{"name":"amp-keep","host":"203.0.113.62","port":41641}
			]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), false)
		req := coneCallerReq()
		req.Exclude = []string{" AMP-EXCLUDED "}

		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "amp-keep" {
			t.Fatalf("RelayResp = %+v, want only amp-keep", resp)
		}
	})
}

func TestRelayAmpShortCircuitsSamePublicIP(t *testing.T) {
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

	// Same public IP (direct string match and IPv4-mapped IPv6 form) skips /v1/amp completely.
	for _, callerIP := range []string{"198.51.100.55", "::ffff:198.51.100.55"} {
		resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, callerIP, f.nodeName, coneCallerReq())
		if err != nil {
			t.Fatalf("relaySignalCollect(%s): %v", callerIP, err)
		}
		if len(resp.Relays) != 0 {
			t.Fatalf("samePublicIP(%s) returned %d relays, want 0", callerIP, len(resp.Relays))
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("samePublicIP queried /v1/amp %d times, want 0", got)
	}

	// Different public IP queries /v1/amp normally.
	resp, err := f.s.relaySignalCollect(t.Context(), f.adminKey, "203.0.113.99", f.nodeName, coneCallerReq())
	if err != nil {
		t.Fatalf("relaySignalCollect(diff IP): %v", err)
	}
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" {
		t.Fatalf("different IP RelayResp = %+v, want [asia-relay]", resp)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("different IP queried /v1/amp %d times, want 1", got)
	}
}
