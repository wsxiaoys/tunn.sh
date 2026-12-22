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

	hello := capRelayHello(40001)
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

	req := capCallerReq()
	req.Candidates = []link.Candidate{
		{Type: "host", Host: "192.168.1.9", Port: 51000},   // private -> stripped
		{Type: "host", Host: "127.0.0.1", Port: 51000},     // loopback -> stripped
		{Type: "host", Host: "fe80::1", Port: 51000},       // link-local -> stripped
		{Type: "host", Host: "::", Port: 51000},            // unspecified -> stripped
		{Type: "host", Host: "1.2.3.4", Port: 51000},       // public host -> kept
		{Type: "srflx", Host: "198.51.100.5", Port: 51001}, // public srflx -> kept
	}

	before := time.Now().UTC().Truncate(time.Second)
	resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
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
	}, "", capRelayHello(40001), false)

	resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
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
	if resp.Relays[0].Name != "amp1-shared" || !resp.Relays[0].Amp {
		t.Fatalf("Relays[0] = %+v, want amp1-shared (first wins) with Amp=true", resp.Relays[0])
	}
	if resp.Relays[1].Name != "amp2-second" || !resp.Relays[1].Amp {
		t.Fatalf("Relays[1] = %+v, want amp2-second with Amp=true", resp.Relays[1])
	}
}

// Not t.Parallel(): mutates package-level ampNow.
func TestRelayAmpNegativeCache(t *testing.T) {
	base := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	var curMu sync.Mutex
	cur := base
	oldNow := ampNow
	ampNow = func() time.Time {
		curMu.Lock()
		defer curMu.Unlock()
		return cur
	}
	defer func() { ampNow = oldNow }()
	advance := func(d time.Duration) {
		curMu.Lock()
		cur = cur.Add(d)
		curMu.Unlock()
	}

	t.Run("empty_with_ttl_cached_until_expiry", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("call 1: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("call 1 resp = %+v, want no_relay", resp)
		}
		if hits.Load() != 1 {
			t.Fatalf("after call 1 hits = %d, want 1", hits.Load())
		}

		advance(30 * time.Second)
		resp, err = f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("call 2: %v", err)
		}
		if resp.OK || resp.Code != link.ErrCodeNoRelay {
			t.Fatalf("call 2 resp = %+v, want no_relay", resp)
		}
		if hits.Load() != 1 {
			t.Fatalf("after call 2 within TTL hits = %d, want 1 (cached)", hits.Load())
		}

		advance(31 * time.Second) // total 61s > 60s
		_, err = f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("call 3: %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("after expiry hits = %d, want 2", hits.Load())
		}
	})

	t.Run("ttl_clamped_to_300s", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":9999}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)

		if _, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq()); err != nil {
			t.Fatal(err)
		}
		advance(299 * time.Second)
		if _, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq()); err != nil {
			t.Fatal(err)
		}
		if hits.Load() != 1 {
			t.Fatalf("at 299s hits = %d, want 1 (still cached)", hits.Load())
		}

		advance(2 * time.Second) // 301s > clamped 300s
		if _, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq()); err != nil {
			t.Fatal(err)
		}
		if hits.Load() != 2 {
			t.Fatalf("at 301s hits = %d, want 2 (clamped to 300s)", hits.Load())
		}
	})

	t.Run("non_empty_result_never_cached", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}],"cache_ttl_sec":60}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)

		for i := 0; i < 2; i++ {
			resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
			if err != nil {
				t.Fatalf("call %d: %v", i+1, err)
			}
			if !resp.OK || len(resp.Relays) != 1 {
				t.Fatalf("call %d resp = %+v, want 1 offer", i+1, resp)
			}
		}
		if hits.Load() != 2 {
			t.Fatalf("hits = %d, want 2 (non-empty never cached)", hits.Load())
		}
	})

	t.Run("500_and_network_error_never_cached", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)

		for i := 0; i < 2; i++ {
			resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
			if err != nil {
				t.Fatalf("call %d: %v", i+1, err)
			}
			if resp.OK || resp.Code != link.ErrCodeNoRelay {
				t.Fatalf("call %d resp = %+v, want no_relay", i+1, resp)
			}
		}
		if hits.Load() != 2 {
			t.Fatalf("hits = %d, want 2 (500 never cached)", hits.Load())
		}

		// Close upstream to simulate network error; also never cached.
		upstream.Close()
		if _, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq()); err != nil {
			t.Fatal(err)
		}
		f.s.ampNegCacheMu.Lock()
		n := len(f.s.ampNegCache)
		f.s.ampNegCacheMu.Unlock()
		if n != 0 {
			t.Fatalf("ampNegCache len = %d after 500 and network error, want 0", n)
		}
	})

	t.Run("key_isolated_per_upstream_and_room", func(t *testing.T) {
		var ampAHits, ampBHits atomic.Int32
		ampA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ampAHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
		}))
		t.Cleanup(ampA.Close)

		ampB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ampBHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"asia-relay","host":"38.55.96.70","port":41641}]}`)
		}))
		t.Cleanup(ampB.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{
			"amp-a": ampA.URL,
			"amp-b": ampB.URL,
		}, "", capRelayHello(40001), false)

		// Call 1 in room1 populates negative cache for (amp-a, room1).
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("room1 call 1: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" {
			t.Fatalf("room1 call 1 resp = %+v, want asia-relay", resp)
		}
		if ampAHits.Load() != 1 || ampBHits.Load() != 1 {
			t.Fatalf("after room1 call 1 hits = (amp-a=%d, amp-b=%d), want (1, 1)", ampAHits.Load(), ampBHits.Load())
		}

		// Call 2 in room1 within TTL: amp-a is suppressed, amp-b is still called.
		advance(10 * time.Second)
		resp, err = f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("room1 call 2: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" {
			t.Fatalf("room1 call 2 resp = %+v, want asia-relay", resp)
		}
		if ampAHits.Load() != 1 {
			t.Fatalf("room1 call 2 amp-a hits = %d, want 1 (cached for room1)", ampAHits.Load())
		}
		if ampBHits.Load() != 2 {
			t.Fatalf("room1 call 2 amp-b hits = %d, want 2 (not suppressed by amp-a cache)", ampBHits.Load())
		}

		// Second room on the same server: (amp-a, room1) cache must not suppress amp-a for room2.
		_, adminKey2 := mintSigner(t)
		room2, err := f.s.Mesh.Store.CreateRoom(adminKey2)
		if err != nil {
			t.Fatal(err)
		}
		targetKey2 := testKey(t)
		nd2, err := f.s.Mesh.EnrollNode(room2.ID, targetKey2, store.EnrollNodeOptions{
			ExpectedRev: room2.Rev,
			Name:        "gpu2",
		})
		if err != nil {
			t.Fatal(err)
		}
		sessB2, _ := connectNodeTunnel(t, f.s, targetKey2, capRelayHello(40002))
		serveRelayNode(sessB2, nil)
		waitFor(t, "room2 node online", func() bool { return len(f.s.Mesh.Online(room2.ID)) == 1 })

		resp, err = f.s.relaySignal(t.Context(), adminKey2, "198.51.100.5", nd2.Name, capCallerReq())
		if err != nil {
			t.Fatalf("room2 call 1: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "asia-relay" {
			t.Fatalf("room2 call 1 resp = %+v, want asia-relay", resp)
		}
		if ampAHits.Load() != 2 {
			t.Fatalf("room2 call 1 amp-a hits = %d, want 2 (not suppressed by room1 cache)", ampAHits.Load())
		}
		if ampBHits.Load() != 3 {
			t.Fatalf("room2 call 1 amp-b hits = %d, want 3", ampBHits.Load())
		}
	})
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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)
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
		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", relayHello(40001), true)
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

			f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)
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

			f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)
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
				{"name":"relay-hostname","host":"relay-a.example.com","port":7777},
				{"name":"relay-v6","host":"2001:db8::9","port":7777}
			]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 || resp.Relays[0].Name != "inroom-relay" || resp.Relays[1].Name != "relay-v6" {
			t.Fatalf("RelayResp = %+v, want [inroom-relay, relay-v6]", resp)
		}
		if resp.Relays[0].Amp {
			t.Fatalf("inroom-relay offer.Amp = true, want false")
		}
		if !resp.Relays[1].Amp {
			t.Fatalf("relay-v6 offer.Amp = false, want true")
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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)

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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)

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

	t.Run("silent_inroom_does_not_drop_completed_amp_offer", func(t *testing.T) {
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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)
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
	}, "", capRelayHello(40001), false)

	wantCand := link.Candidate{Type: "host", Host: "38.55.96.70", Port: 41641}
	for i := 0; i < 5; i++ {
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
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

	exitReq := capCallerReq()
	exitReq.Exit = true
	for i := 0; i < 2; i++ {
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, exitReq)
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

func TestRelayExitAmpOnly(t *testing.T) {
	t.Parallel()

	t.Run("exit_true_skips_inroom_and_returns_amp_only", func(t *testing.T) {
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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)
		req := capCallerReq()
		req.Exit = true

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !sawExit.Load() {
			t.Fatalf("upstream did not receive exit=true")
		}
		if !resp.OK || len(resp.Relays) != 1 {
			t.Fatalf("RelayResp = %+v, want OK=true with 1 amp offer", resp)
		}
		if resp.Relays[0].Name != "relay-a" || !resp.Relays[0].Amp {
			t.Fatalf("offer = %+v, want Name=relay-a Amp=true", resp.Relays[0])
		}

		// Target B still receives the amp relay control.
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

	t.Run("exit_false_merges_inroom_and_amp", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"relays":[{"name":"relay-a","host":"203.0.113.9","port":7777}]}`)
		}))
		t.Cleanup(upstream.Close)

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)
		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 2 {
			t.Fatalf("RelayResp = %+v, want OK=true with 2 offers", resp)
		}
		if resp.Relays[0].Name != "inroom-relay" || resp.Relays[0].Amp {
			t.Fatalf("Relays[0] = %+v, want Name=inroom-relay Amp=false", resp.Relays[0])
		}
		if resp.Relays[1].Name != "relay-a" || !resp.Relays[1].Amp {
			t.Fatalf("Relays[1] = %+v, want Name=relay-a Amp=true", resp.Relays[1])
		}
	})

	t.Run("exit_true_no_amp_cap_returns_no_relay_without_inroom_fallback", func(t *testing.T) {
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
			// Return empty with cache_ttl_sec to verify excluded calls do not poison ampNegCache.
			_, _ = io.WriteString(w, `{"relays":[],"cache_ttl_sec":60}`)
			return
		}
		_, _ = io.WriteString(w, `{"relays":[{"name":"amp-relay-1","host":"203.0.113.50","port":41641}]}`)
	}))
	t.Cleanup(upstream.Close)

	f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), true)

	// Add two more in-room relays (total 3 in-room relays: inroom-relay, inroom-2, inroom-3).
	for i, name := range []string{"inroom-2", "inroom-3"} {
		k := testKey(t)
		if _, err := f.s.Mesh.AddNode(f.roomID, k, name); err != nil {
			t.Fatal(err)
		}
		sess, _ := connectNodeTunnel(t, f.s, k, capRelayHello(40010+i))
		serveRelayNode(sess, nil)
	}
	waitFor(t, "4 nodes online", func() bool { return len(f.s.Mesh.Online(f.roomID)) == 4 })

	// 1. Baseline call with no Exclude returns 2 in-room + 1 amp, and omits "exclude" in JSON.
	baseResp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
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
	exReq := capCallerReq()
	exReq.Exclude = []string{" " + baseInRoom[0] + " ", baseInRoom[1], "amp-relay-1"}
	exResp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, exReq)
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
	afterResp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, capCallerReq())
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
		t.Fatalf("after RelayResp = %+v, want amp-relay-1 (negative cache must not be poisoned by Exclude)", afterResp)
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
		got := cleanExclude(in)
		if len(got) != maxRelayExclude {
			t.Fatalf("len(cleanExclude) = %d, want %d", len(got), maxRelayExclude)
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

		f, _ := newAmpRelayFixture(t, map[string]string{"amp": upstream.URL}, "", capRelayHello(40001), false)
		req := capCallerReq()
		req.Exclude = []string{" AMP-EXCLUDED "}

		resp, err := f.s.relaySignal(t.Context(), f.adminKey, "198.51.100.5", f.nodeName, req)
		if err != nil {
			t.Fatalf("relaySignal: %v", err)
		}
		if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "amp-keep" {
			t.Fatalf("RelayResp = %+v, want only amp-keep", resp)
		}
	})
}
