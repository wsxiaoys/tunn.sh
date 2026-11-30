package netcheck

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"tunn.sh/internal/stun"
	"tunn.sh/internal/webproto"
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
}

// TestRunDisabled: TUNN_STUN off short-circuits to the disabled class, and the
// check still returns a report (with local candidates) instead of failing.
func TestRunDisabled(t *testing.T) {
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
	cases := []struct {
		name   string
		header http.Header
		want   string
	}{
		{"edge header", http.Header{webproto.RegionHeader: {"sin"}}, "sin"},
		{"trimmed", http.Header{webproto.RegionHeader: {" nrt "}}, "nrt"},
		{"empty value", http.Header{webproto.RegionHeader: {""}}, ""},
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
	if got := resolveSTUN("", "TUNN_STUN", "tunn.sh", false); got != "tunn.sh:3478" {
		t.Errorf("derived primary = %q, want tunn.sh:3478", got)
	}
	if got := resolveSTUN("", "TUNN_STUN_SECONDARY", "tunn.sh", true); got != "stun.cloudflare.com:3478" {
		t.Errorf("derived secondary = %q, want stun.cloudflare.com:3478", got)
	}
	if got := resolveSTUN("", "TUNN_STUN", "localhost", false); got != "off" {
		t.Errorf("loopback primary = %q, want off", got)
	}
	if got := resolveSTUN("1.2.3.4:3478", "TUNN_STUN", "tunn.sh", false); got != "1.2.3.4:3478" {
		t.Errorf("explicit primary = %q, want 1.2.3.4:3478", got)
	}
	t.Setenv("TUNN_STUN", "9.9.9.9:3478")
	if got := resolveSTUN("", "TUNN_STUN", "tunn.sh", false); got != "9.9.9.9:3478" {
		t.Errorf("env primary = %q, want 9.9.9.9:3478", got)
	}
}
