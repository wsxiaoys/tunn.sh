package netcheck

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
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

// TestResolveSTUN pins the server derivation shared with the node and dial.
func TestResolveSTUN(t *testing.T) {
	if got := resolveSTUN("", "TUNN_STUN", "tunn.sh"); got != "tunn.sh:3478" {
		t.Errorf("derived primary = %q, want tunn.sh:3478", got)
	}
	if got := resolveSTUN("", "TUNN_STUN_SECONDARY", "tunn.sh"); got != "stun.cloudflare.com:3478" {
		t.Errorf("derived secondary = %q, want stun.cloudflare.com:3478", got)
	}
	if got := resolveSTUN("", "TUNN_STUN", "localhost"); got != "off" {
		t.Errorf("loopback primary = %q, want off", got)
	}
	if got := resolveSTUN("1.2.3.4:3478", "TUNN_STUN", "tunn.sh"); got != "1.2.3.4:3478" {
		t.Errorf("explicit primary = %q, want 1.2.3.4:3478", got)
	}
	t.Setenv("TUNN_STUN", "9.9.9.9:3478")
	if got := resolveSTUN("", "TUNN_STUN", "tunn.sh"); got != "9.9.9.9:3478" {
		t.Errorf("env primary = %q, want 9.9.9.9:3478", got)
	}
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
	classify(ctx, pc, v4PC.LocalAddr().String(), v6PC.LocalAddr().String(), &r)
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
