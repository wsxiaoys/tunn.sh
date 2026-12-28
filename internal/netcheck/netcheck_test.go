package netcheck

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/stun"
)

// stunResponder starts a scripted STUN server on loopback that answers every
// Binding Request with mapped as the caller's observed address, so a test can
// model a NAT's rewrite (including a per-destination symmetric mapping).
func stunResponder(t *testing.T, mapped netip.AddrPort) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			_, _ = pc.WriteTo(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// blackholeUDP opens a socket that never replies, so a STUN Bind times out.
func blackholeUDP(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr)
}

// TestRunCone is the happy path: both STUN servers agree, so the socket is a
// cone and its mapped endpoint is reported, alongside the local candidates and
// a relay RTT.
func TestRunCone(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.7:40000")
	primary := stunResponder(t, mapped)
	secondary := stunResponder(t, mapped)

	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer relayLn.Close()
	go func() {
		for {
			c, err := relayLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	res := Run(context.Background(), Config{
		Relay:         relayLn.Addr().String(),
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.NAT != stun.NATCone {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATCone, res.Notes)
	}
	if res.External != mapped.String() {
		t.Errorf("external = %q, want %q", res.External, mapped)
	}
	if res.STUNServer != primary.String() {
		t.Errorf("stun_server = %q, want %q", res.STUNServer, primary)
	}
	if res.Relay.Error != "" {
		t.Errorf("relay error = %q, want none", res.Relay.Error)
	}

	// JSON round-trips and carries the stable keys.
	var b strings.Builder
	if err := res.WriteJSON(&b); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var back Result
	if err := json.Unmarshal([]byte(b.String()), &back); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b.String())
	}
	if back.NAT != stun.NATCone || back.External != mapped.String() {
		t.Errorf("round-tripped = %+v", back)
	}

	// Human output names the class and the relay.
	var h strings.Builder
	res.WriteHuman(&h)
	if !strings.Contains(h.String(), "nat          cone") {
		t.Errorf("human output missing nat line:\n%s", h.String())
	}
	if !strings.Contains(h.String(), "relay        "+relayLn.Addr().String()) {
		t.Errorf("human output missing relay line:\n%s", h.String())
	}
}

// TestRunSymmetric: the two servers see different mappings, so the NAT is
// symmetric — the case that leaves an empty srflx today with no explanation.
func TestRunSymmetric(t *testing.T) {
	t.Parallel()
	primary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40000"))
	secondary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40001"))
	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1", // closed: the relay probe is best-effort
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.NAT != stun.NATSymmetric {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATSymmetric, res.Notes)
	}
	if res.ExternalAlt != "" {
		t.Errorf("external_alt = %q, want empty for symmetric NAT", res.ExternalAlt)
	}
}

// TestRunSplitExit: the two STUN servers see different external IPs (a
// rule-based split-tunnel exit), so netcheck classifies split-exit and surfaces
// both mapped addresses in External and ExternalAlt (JSON and human output).
func TestRunSplitExit(t *testing.T) {
	t.Parallel()
	m1 := netip.MustParseAddrPort("203.0.113.7:40000")
	m2 := netip.MustParseAddrPort("198.51.100.9:41000")
	primary := stunResponder(t, m1)
	secondary := stunResponder(t, m2)
	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1",
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.NAT != stun.NATSplitExit {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATSplitExit, res.Notes)
	}
	if res.External != m1.String() {
		t.Errorf("external = %q, want %q", res.External, m1)
	}
	if res.ExternalAlt != m2.String() {
		t.Errorf("external_alt = %q, want %q", res.ExternalAlt, m2)
	}

	var jb strings.Builder
	if err := res.WriteJSON(&jb); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var back Result
	if err := json.Unmarshal([]byte(jb.String()), &back); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, jb.String())
	}
	if back.External != m1.String() || back.ExternalAlt != m2.String() {
		t.Errorf("round-tripped external=%q external_alt=%q, want %q and %q", back.External, back.ExternalAlt, m1, m2)
	}

	var hb strings.Builder
	res.WriteHuman(&hb)
	if !strings.Contains(hb.String(), "external     "+m1.String()) {
		t.Errorf("human output missing external line:\n%s", hb.String())
	}
	if !strings.Contains(hb.String(), "external alt "+m2.String()) {
		t.Errorf("human output missing external alt line:\n%s", hb.String())
	}
}

// TestRunSplitExitSilentPrimary: when leg 0 is silent and legs 1 and 2 answer
// with different IPs (split-exit), ExternalAlt must stay empty alongside
// External so external_alt is never emitted without external.
func TestRunSplitExitSilentPrimary(t *testing.T) {
	t.Parallel()
	m1 := netip.MustParseAddrPort("203.0.113.7:40000")
	m2 := netip.MustParseAddrPort("198.51.100.9:41000")
	l0 := blackholeUDP(t)
	l1 := stunResponder(t, m1)
	l2 := stunResponder(t, m2)
	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1",
		StunPrimary:   l0.String(),
		StunSecondary: l1.String() + "," + l2.String(),
	})
	if res.NAT != stun.NATSplitExit {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATSplitExit, res.Notes)
	}
	if res.External != "" {
		t.Errorf("external = %q, want empty when leg 0 is silent", res.External)
	}
	if res.ExternalAlt != "" {
		t.Errorf("external_alt = %q, want empty when leg 0 is silent", res.ExternalAlt)
	}
}

// TestRunDisabled: TUNN_STUN off short-circuits to the disabled class, and the
// check still returns a report (with local candidates) instead of failing.
func TestRunDisabled(t *testing.T) {
	t.Parallel()
	res := Run(context.Background(), Config{Relay: "127.0.0.1:1", StunPrimary: "off"})
	if res.NAT != stun.NATDisabled {
		t.Fatalf("nat = %q, want %q", res.NAT, stun.NATDisabled)
	}
}

// TestRunOffline: two silent STUN servers and an unreachable relay still
// produce a classified result and an error naming the relay — Run never fails,
// so the command exits cleanly with no network. The secondary is pinned to a
// local black hole too, so the test does not depend on reaching the default
// public secondary.
func TestRunOffline(t *testing.T) {
	t.Parallel()
	primary := blackholeUDP(t)
	secondary := blackholeUDP(t)
	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1",
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.NAT != stun.NATStunTimeout {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATStunTimeout, res.Notes)
	}
	if res.Relay.Error == "" {
		t.Errorf("relay error empty, want an unreachable note for a closed port")
	}
	if res.External != "" {
		t.Errorf("external = %q, want empty with no mapping", res.External)
	}
}

// TestRegionFromHeader pins the region extraction: the edge's own header is
// the only source, trimmed, and a response without it yields "".
func TestRegionFromHeader(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		header http.Header
		want   string
	}{
		{"edge header", http.Header{proto.RegionHeader: {"sin"}}, "sin"},
		{"trimmed", http.Header{proto.RegionHeader: {" nrt "}}, "nrt"},
		{"empty value", http.Header{proto.RegionHeader: {""}}, ""},
		{"absent", http.Header{}, ""},
		// A proxy-injected request id is no longer a region source.
		{"unrelated headers", http.Header{"X-Request-Id": {"01M8KPYPV34A9AF7M43PG2G171-lax"}, "Server": {"proxy"}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := regionFromHeader(c.header); got != c.want {
				t.Errorf("regionFromHeader(%v) = %q, want %q", c.header, got, c.want)
			}
		})
	}
}

// TestRunLegNotes verifies per-leg diagnostic notes on the JSON output:
// - one answering leg + one blackholed leg -> unknown with both legs named
// - three legs with one blackholed -> classifies cone with all three legs named
// - three legs with three distinct IPs -> unknown plus "no majority" note
func TestRunLegNotes(t *testing.T) {
	t.Parallel()
	m1 := netip.MustParseAddrPort("203.0.113.7:40000")
	m2 := netip.MustParseAddrPort("198.51.100.9:40000")
	m3 := netip.MustParseAddrPort("192.0.2.20:40000")

	t.Run("one answering and one blackholed", func(t *testing.T) {
		primary := stunResponder(t, m1)
		secondary := blackholeUDP(t)
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   primary.String(),
			StunSecondary: secondary.String(),
		})
		if res.NAT != stun.NATUnknown {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATUnknown, res.Notes)
		}
		var jb strings.Builder
		if err := res.WriteJSON(&jb); err != nil {
			t.Fatalf("WriteJSON: %v", err)
		}
		var back Result
		if err := json.Unmarshal([]byte(jb.String()), &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		want1 := "stun leg " + primary.String() + " → mapped " + m1.String()
		want2 := "stun leg " + secondary.String() + " → no answer"
		if len(back.Notes) != 2 || back.Notes[0] != want1 || back.Notes[1] != want2 {
			t.Errorf("notes = %q, want [%q, %q]", back.Notes, want1, want2)
		}
	})

	t.Run("three legs with one blackholed classifies cone", func(t *testing.T) {
		l0 := stunResponder(t, m1)
		l1 := blackholeUDP(t)
		l2 := stunResponder(t, m1)
		secList := l1.String() + "," + l2.String()
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   l0.String(),
			StunSecondary: secList,
		})
		if res.NAT != stun.NATCone {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATCone, res.Notes)
		}
		if res.STUNSecondary != secList {
			t.Errorf("stun_secondary = %q, want %q", res.STUNSecondary, secList)
		}
		want := []string{
			"stun leg " + l0.String() + " → mapped " + m1.String(),
			"stun leg " + l1.String() + " → no answer",
			"stun leg " + l2.String() + " → mapped " + m1.String(),
		}
		if len(res.Notes) != len(want) || res.Notes[0] != want[0] || res.Notes[1] != want[1] || res.Notes[2] != want[2] {
			t.Errorf("notes = %q, want %q", res.Notes, want)
		}
	})

	t.Run("three distinct IPs emits no majority note", func(t *testing.T) {
		l0 := stunResponder(t, m1)
		l1 := stunResponder(t, m2)
		l2 := stunResponder(t, m3)
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   l0.String(),
			StunSecondary: l1.String() + "," + l2.String(),
		})
		if res.NAT != stun.NATUnknown {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATUnknown, res.Notes)
		}
		wantLast := "stun: no majority across 3 answering legs"
		if len(res.Notes) != 4 || res.Notes[3] != wantLast {
			t.Errorf("notes = %q, want 4 entries ending with %q", res.Notes, wantLast)
		}
	})

	t.Run("unresolvable secondary emits resolve failed note", func(t *testing.T) {
		primary := stunResponder(t, m1)
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   primary.String(),
			StunSecondary: "nonexistent.invalid:3478",
		})
		if res.NAT != stun.NATUnknown {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATUnknown, res.Notes)
		}
		want := []string{
			"stun leg " + primary.String() + " → mapped " + m1.String(),
			"stun leg nonexistent.invalid:3478 → resolve failed",
		}
		if len(res.Notes) != len(want) || res.Notes[0] != want[0] || res.Notes[1] != want[1] {
			t.Errorf("notes = %q, want %q", res.Notes, want)
		}
	})
}

// delayedStunResponder is stunResponder with a fixed delay before each reply,
// so a test can tell a concurrent probe from a sequential one. The delay must
// stay under stun.defaultBindTimeout so the first attempt still succeeds.
func delayedStunResponder(t *testing.T, mapped netip.AddrPort, delay time.Duration) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			time.Sleep(delay)
			_, _ = pc.WriteTo(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// stubHealthz points the :443 fallback probe at base for the test's duration,
// so a unit test never reaches the real relay.
func stubHealthz(t *testing.T, base string) {
	t.Helper()
	prev := healthzBase
	healthzBase = func(string) string { return base }
	t.Cleanup(func() { healthzBase = prev })
}

// TestRunRelay22Blocked443OK: TCP :22 to the relay is refused, but the edge's
// /healthz over :443 answers, so the report marks the :443 fallback reachable
// and names the region instead of a bleak "unreachable".
func TestRunRelay22Blocked443OK(t *testing.T) {
	primary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40000"))
	secondary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40000"))

	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set(proto.RegionHeader, "sjc")
	}))
	t.Cleanup(edge.Close)
	stubHealthz(t, edge.URL)

	// 127.0.0.1:1 is closed, so the :22 probe fails.
	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1",
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.Relay.Error == "" {
		t.Fatalf("relay error empty, want a :22 failure")
	}
	if !res.Relay.Fallback443 {
		t.Fatalf("Fallback443 = false, want true (:443 /healthz answered)")
	}
	if res.Relay.Region != "sjc" {
		t.Errorf("region = %q, want sjc", res.Relay.Region)
	}

	var h strings.Builder
	res.WriteHuman(&h)
	if !strings.Contains(h.String(), ":22 blocked, :443 ok") {
		t.Errorf("human output missing :443 fallback:\\n%s", h.String())
	}
	if !strings.Contains(h.String(), "region sjc") {
		t.Errorf("human output missing region:\\n%s", h.String())
	}
	if strings.Contains(h.String(), "unreachable") {
		t.Errorf("human output still says unreachable:\\n%s", h.String())
	}

	// JSON carries the fallback flag under a stable key.
	var b strings.Builder
	if err := res.WriteJSON(&b); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if !strings.Contains(b.String(), `"fallback_443":true`) {
		t.Errorf("json missing fallback_443:true: %s", b.String())
	}
}

// TestRunRelayBothBlocked: :22 is refused and /healthz over :443 is
// unreachable too, so the report keeps "unreachable" and claims no fallback.
func TestRunRelayBothBlocked(t *testing.T) {
	primary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40000"))
	secondary := stunResponder(t, netip.MustParseAddrPort("203.0.113.7:40000"))
	// A closed port stands in for an unreachable :443.
	stubHealthz(t, "http://127.0.0.1:1")

	res := Run(context.Background(), Config{
		Relay:         "127.0.0.1:1",
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
	})
	if res.Relay.Error == "" {
		t.Fatalf("relay error empty, want a :22 failure")
	}
	if res.Relay.Fallback443 {
		t.Fatalf("Fallback443 = true, want false with an unreachable :443")
	}
	var h strings.Builder
	res.WriteHuman(&h)
	if !strings.Contains(h.String(), "unreachable") {
		t.Errorf("human output missing unreachable:\\n%s", h.String())
	}
	if strings.Contains(h.String(), ":443 ok") {
		t.Errorf("human output claims a :443 fallback that failed:\\n%s", h.String())
	}
}

// TestRunParallel: the relay probe runs concurrently with the dual-STUN
// classification, not after it. The STUN servers are delayed, so if /healthz
// were probed only after STUN finished it would be entered at ~delay; a
// concurrent Run enters it within a few ms. The whole run also exercises the
// parallel path under -race.
func TestRunParallel(t *testing.T) {
	delay := 400 * time.Millisecond // under stun's 500ms per-attempt timeout
	mapped := netip.MustParseAddrPort("203.0.113.7:40000")
	primary := delayedStunResponder(t, mapped, delay)
	secondary := delayedStunResponder(t, mapped, delay)

	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = relayLn.Close() })
	go func() {
		for {
			c, err := relayLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	started := time.Now()
	healthzAt := make(chan time.Duration, 1)
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case healthzAt <- time.Since(started):
		default:
		}
		w.Header().Set(proto.RegionHeader, "sjc")
	}))
	t.Cleanup(edge.Close)
	stubHealthz(t, edge.URL)

	res := Run(context.Background(), Config{
		Relay:         relayLn.Addr().String(),
		StunPrimary:   primary.String(),
		StunSecondary: secondary.String(),
		Timeout:       10 * time.Second,
	})

	if res.NAT != stun.NATCone {
		t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATCone, res.Notes)
	}
	if res.Relay.Error != "" || res.Relay.Region != "sjc" {
		t.Fatalf("relay = %+v, want region sjc and no error", res.Relay)
	}

	select {
	case d := <-healthzAt:
		if d >= delay/2 {
			t.Errorf("/healthz entered %v after start; the relay probe appears to wait for STUN (each delayed %v)", d, delay)
		}
	default:
		t.Fatal("/healthz was never probed")
	}
}

func TestExternalV6JSONAndHuman(t *testing.T) {
	t.Parallel()
	r := Result{
		NAT:        stun.NATSymmetric,
		External:   "198.51.100.10:41000",
		ExternalV6: "[2001:db8::10]:55000",
		Relay:      Relay{Host: "tunn.sh", RTTMs: 20, Region: "sjc"},
	}
	var jbuf strings.Builder
	if err := r.WriteJSON(&jbuf); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if !strings.Contains(jbuf.String(), `"external_v6":"[2001:db8::10]:55000"`) {
		t.Fatalf("JSON missing external_v6: %s", jbuf.String())
	}
	var hbuf strings.Builder
	r.WriteHuman(&hbuf)
	if !strings.Contains(hbuf.String(), "external v6  [2001:db8::10]:55000\n") {
		t.Fatalf("WriteHuman missing external v6 line:\n%s", hbuf.String())
	}

	// Omitted when empty.
	r2 := Result{NAT: stun.NATCone, Relay: Relay{Host: "tunn.sh"}}
	jbuf.Reset()
	if err := r2.WriteJSON(&jbuf); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if strings.Contains(jbuf.String(), "external_v6") {
		t.Fatalf("JSON should omit empty external_v6: %s", jbuf.String())
	}
	hbuf.Reset()
	r2.WriteHuman(&hbuf)
	if strings.Contains(hbuf.String(), "external v6") {
		t.Fatalf("WriteHuman should omit empty external v6:\n%s", hbuf.String())
	}
}

func TestClassifyDualStackV6(t *testing.T) {
	v6PC, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = v6PC.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = stun.Serve(ctx, v6PC) }()

	v4PC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen v4: %v", err)
	}
	t.Cleanup(func() { _ = v4PC.Close() })
	go func() { _ = stun.Serve(ctx, v4PC) }()

	orig := hasPublicIPv6
	hasPublicIPv6 = func() bool { return true }
	t.Cleanup(func() { hasPublicIPv6 = orig })

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	var r Result
	classify(ctx, pc, v4PC.LocalAddr().String(), []string{v6PC.LocalAddr().String()}, &r)
	if r.External == "" {
		t.Fatalf("External empty (notes=%v)", r.Notes)
	}
	if r.ExternalV6 == "" {
		t.Fatalf("ExternalV6 empty (notes=%v)", r.Notes)
	}
	if !strings.HasPrefix(r.ExternalV6, "[::1]:") {
		t.Fatalf("ExternalV6 = %q, want [::1]:<port>", r.ExternalV6)
	}
}

// TestClassifyBlackholedV6BoundedByGrace verifies that when IPv4 STUN succeeds
// and IPv6 UDP is blackholed (never answers), classify returns promptly after
// stunV6Grace instead of stalling for the full STUN retry timeout.
func TestClassifyBlackholedV6BoundedByGrace(t *testing.T) {
	v6Blackhole, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = v6Blackhole.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Drain packets on the IPv6 blackhole socket without ever replying.
	go func() {
		buf := make([]byte, 512)
		for {
			if _, _, err := v6Blackhole.ReadFrom(buf); err != nil {
				return
			}
		}
	}()

	v4PC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v4PC.Close() })
	go func() { _ = stun.Serve(ctx, v4PC) }()

	orig := hasPublicIPv6
	hasPublicIPv6 = func() bool { return true }
	t.Cleanup(func() { hasPublicIPv6 = orig })

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	var r Result
	start := time.Now()
	classify(ctx, pc, v4PC.LocalAddr().String(), []string{v6Blackhole.LocalAddr().String()}, &r)
	took := time.Since(start)

	if r.External == "" {
		t.Fatalf("External empty (notes=%v)", r.Notes)
	}
	if r.ExternalV6 != "" {
		t.Fatalf("ExternalV6 = %q, want empty on blackholed IPv6", r.ExternalV6)
	}
	if took >= time.Second {
		t.Fatalf("classify with blackholed IPv6 took %v, want < 1s (bounded by stunV6Grace)", took)
	}
}

// stubPortal points the :80 captive-portal probe at base for the test's
// duration, mirroring stubHealthz so unit tests never hit the real relay.
func stubPortal(t *testing.T, base string) {
	t.Helper()
	prev := portalBase
	portalBase = func(string) string { return base }
	t.Cleanup(func() { portalBase = prev })
}

// TestPortalClassification verifies the captive-portal probe classification:
//   - a clean 204 echoing X-Tunn-Challenge in X-Tunn-Response is NOT a portal;
//   - a 302 redirect IS a portal and carries the Location URL;
//   - a 200 challenge-body IS a portal;
//   - a spoofed 204 with missing or wrong X-Tunn-Response IS a portal.
func TestPortalClassification(t *testing.T) {
	cases := []struct {
		name       string
		handler    http.HandlerFunc
		wantPortal bool
		wantURL    string
	}{
		{
			name: "clean 204 with echoed challenge",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/generate_204" {
					http.NotFound(w, r)
					return
				}
				ch := r.Header.Get(proto.PortalChallengeHeader)
				if ch == "" {
					t.Errorf("missing %s header", proto.PortalChallengeHeader)
				}
				w.Header().Set(proto.PortalResponseHeader, ch)
				w.WriteHeader(http.StatusNoContent)
			},
			wantPortal: false,
			wantURL:    "",
		},
		{
			name: "302 redirect to sign-in portal",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "https://wifi.hotel.example/login?next=1")
				w.WriteHeader(http.StatusFound)
			},
			wantPortal: true,
			wantURL:    "https://wifi.hotel.example/login?next=1",
		},
		{
			name: "200 challenge body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<html>Sign in to Wi-Fi</html>"))
			},
			wantPortal: true,
			wantURL:    "",
		},
		{
			name: "spoofed 204 missing response header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			},
			wantPortal: true,
			wantURL:    "",
		},
		{
			name: "spoofed 204 wrong response header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(proto.PortalResponseHeader, "stale-or-wrong-nonce")
				w.WriteHeader(http.StatusNoContent)
			},
			wantPortal: true,
			wantURL:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			stubPortal(t, srv.URL)

			gotPortal, gotURL := probePortal(context.Background(), "tunn.sh")
			if gotPortal != tc.wantPortal || gotURL != tc.wantURL {
				t.Fatalf("probePortal() = (%v, %q), want (%v, %q)", gotPortal, gotURL, tc.wantPortal, tc.wantURL)
			}
		})
	}

	// End-to-end through Run(): a 302 stub surfaces CaptivePortal + PortalURL
	// in both JSON and human output.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://portal.cafe.example/auth")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	stubPortal(t, srv.URL)
	stubHealthz(t, "http://127.0.0.1:1")

	res := Run(context.Background(), Config{Relay: "127.0.0.1:1", StunPrimary: "off"})
	if !res.CaptivePortal || res.PortalURL != "https://portal.cafe.example/auth" {
		t.Fatalf("Run() portal = (%v, %q), want (true, https://portal.cafe.example/auth)", res.CaptivePortal, res.PortalURL)
	}
	var jbuf strings.Builder
	if err := res.WriteJSON(&jbuf); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if !strings.Contains(jbuf.String(), `"captive_portal":true`) ||
		!strings.Contains(jbuf.String(), `"portal_url":"https://portal.cafe.example/auth"`) {
		t.Errorf("WriteJSON missing portal fields: %s", jbuf.String())
	}
	var hbuf strings.Builder
	res.WriteHuman(&hbuf)
	if !strings.Contains(hbuf.String(), "captive portal") ||
		!strings.Contains(hbuf.String(), "https://portal.cafe.example/auth") {
		t.Errorf("WriteHuman missing captive portal hint + URL:\n%s", hbuf.String())
	}
}

// TestPortalBlackholeTimeout proves the :80 captive-portal probe carries its
// own <=3s timeout independent of a longer outer context (defaultTimeout=10s)
// and does not stall ~60s on a blackholed TCP :80 listener.
func TestPortalBlackholeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				<-done
				return
			}
			// Accept TCP and never write or close — a silent blackhole.
			held = append(held, c)
		}
	}()

	stubPortal(t, "http://"+ln.Addr().String())
	outerCtx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	start := time.Now()
	detected, portalURL := probePortal(outerCtx, "tunn.sh")
	elapsed := time.Since(start)

	if detected || portalURL != "" {
		t.Fatalf("blackholed :80 reported (%v, %q), want (false, \"\")", detected, portalURL)
	}
	if elapsed < 2*time.Second {
		t.Fatalf("probePortal returned too early (%v); expected it to wait for its 3s timeout", elapsed)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("probePortal took %v; expected <=3s independent of outer %v budget", elapsed, defaultTimeout)
	}
}

// TestPortalNotOnDialPath pins the HARD constraint: neither internal/x/link/dial nor
// cmd/tunn's connect/dial entrypoints may import internal/netcheck or reference
// the :80 captive-portal probe.
func TestPortalNotOnDialPath(t *testing.T) {
	t.Parallel()
	var files []string
	dialEntries, err := os.ReadDir("../../internal/x/link/dial")
	if err != nil {
		t.Fatalf("readdir internal/x/link/dial: %v", err)
	}
	for _, e := range dialEntries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			files = append(files, filepath.Join("../../internal/x/link/dial", e.Name()))
		}
	}
	files = append(files, "../../cmd/tunn/connect.go", "../../cmd/tunn/dial.go")

	fset := token.NewFileSet()
	forbiddenIdents := map[string]bool{
		"probePortal":           true,
		"PortalChallengeHeader": true,
		"PortalResponseHeader":  true,
	}
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == "tunn.sh/internal/netcheck" {
				t.Errorf("%s imports tunn.sh/internal/netcheck (dial/startup path must never run :80 portal probe)", path)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if forbiddenIdents[x.Name] {
					t.Errorf("%s references forbidden portal-probe symbol %q", path, x.Name)
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && strings.Contains(x.Value, "generate_204") {
					t.Errorf("%s references generate_204 (%s)", path, x.Value)
				}
			}
			return true
		})
	}
}

// TestProbeHairpin verifies the netcheck UDP hairpinning self-probe: a nonce
// sent from pc to its own address that loops back reports true; silence reports
// false.
func TestProbeHairpin(t *testing.T) {
	t.Parallel()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	mapped := netip.MustParseAddrPort(pc.LocalAddr().String())

	// Hairpin supported: loopback delivers the packet from pc to itself.
	got := probeHairpin(context.Background(), pc, mapped)
	if got == nil || !*got {
		t.Fatalf("probeHairpin(loopback) = %v, want *true", got)
	}

	// Hairpin unsupported: pc sends to a silent blackhole instead of itself.
	blackhole := blackholeUDP(t)
	gotNo := probeHairpin(context.Background(), pc, netip.MustParseAddrPort(blackhole.String()))
	if gotNo == nil || *gotNo {
		t.Fatalf("probeHairpin(blackhole) = %v, want *false", gotNo)
	}

	// JSON and human rendering for hairpin yes/no.
	tr, fa := true, false
	var jbuf, hbuf strings.Builder
	rYes := Result{NAT: stun.NATCone, Hairpin: &tr, Relay: Relay{Host: "tunn.sh"}}
	_ = rYes.WriteJSON(&jbuf)
	rYes.WriteHuman(&hbuf)
	if !strings.Contains(jbuf.String(), `"hairpin":true`) || !strings.Contains(hbuf.String(), "hairpin      yes\n") {
		t.Errorf("hairpin=true output mismatch:\njson=%s\nhuman=%s", jbuf.String(), hbuf.String())
	}
	jbuf.Reset()
	hbuf.Reset()
	rNo := Result{NAT: stun.NATCone, Hairpin: &fa, Relay: Relay{Host: "tunn.sh"}}
	_ = rNo.WriteJSON(&jbuf)
	rNo.WriteHuman(&hbuf)
	if !strings.Contains(jbuf.String(), `"hairpin":false`) || !strings.Contains(hbuf.String(), "hairpin      no\n") {
		t.Errorf("hairpin=false output mismatch:\njson=%s\nhuman=%s", jbuf.String(), hbuf.String())
	}
}

// TestRunConeSilentPrimary verifies that when leg 0 is silent while >=2
// secondary legs agree on a NATCone mapping, netcheck still reports External
// (picking the consensus mapping even if an earlier secondary disagreed) and
// runs probeHairpin.
func TestRunConeSilentPrimary(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.7:40000")
	other := netip.MustParseAddrPort("198.51.100.9:41000")

	t.Run("two agreeing secondaries", func(t *testing.T) {
		l0 := blackholeUDP(t)
		l1 := stunResponder(t, mapped)
		l2 := stunResponder(t, mapped)
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   l0.String(),
			StunSecondary: l1.String() + "," + l2.String(),
		})
		if res.NAT != stun.NATCone {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATCone, res.Notes)
		}
		if res.External != mapped.String() {
			t.Errorf("external = %q, want %q", res.External, mapped)
		}
		if res.ExternalAlt != "" {
			t.Errorf("external_alt = %q, want empty", res.ExternalAlt)
		}
		if res.Hairpin == nil {
			t.Errorf("hairpin = nil, want non-nil (probeHairpin must run on consensus cone mapping)")
		}
	})

	t.Run("four legs skips disagreeing leg 1", func(t *testing.T) {
		l0 := blackholeUDP(t)
		l1 := stunResponder(t, other)
		l2 := stunResponder(t, mapped)
		l3 := stunResponder(t, mapped)
		res := Run(context.Background(), Config{
			Relay:         "127.0.0.1:1",
			StunPrimary:   l0.String(),
			StunSecondary: l1.String() + "," + l2.String() + "," + l3.String(),
		})
		if res.NAT != stun.NATCone {
			t.Fatalf("nat = %q, want %q (notes %v)", res.NAT, stun.NATCone, res.Notes)
		}
		if res.External != mapped.String() {
			t.Errorf("external = %q, want %q (must pick consensus, not leg 1)", res.External, mapped)
		}
		if res.Hairpin == nil {
			t.Errorf("hairpin = nil, want non-nil")
		}
	})
}

// TestProbePortalIgnoresProxyEnv verifies that the plaintext :80 captive-portal
// probe always dials directly (Proxy: nil) and never routes through HTTP_PROXY
// or ALL_PROXY.
func TestProbePortalIgnoresProxyEnv(t *testing.T) {
	var proxyHit bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		http.Error(w, "proxy should not be used", http.StatusBadGateway)
	}))
	t.Cleanup(proxySrv.Close)

	portalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch := r.Header.Get(proto.PortalChallengeHeader)
		w.Header().Set(proto.PortalResponseHeader, ch)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(portalSrv.Close)
	stubPortal(t, portalSrv.URL)

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("ALL_PROXY", proxySrv.URL)
	t.Setenv("all_proxy", proxySrv.URL)

	detected, portalURL := probePortal(context.Background(), "tunn.sh")
	if proxyHit {
		t.Fatal("probePortal routed through HTTP_PROXY/ALL_PROXY instead of dialing directly")
	}
	if detected || portalURL != "" {
		t.Fatalf("probePortal() = (%v, %q), want (false, \"\")", detected, portalURL)
	}
}
