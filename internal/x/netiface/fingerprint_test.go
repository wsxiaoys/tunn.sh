package netiface

import (
	"net/netip"
	"strings"
	"testing"
)

func TestFingerprintForCanonicalAndOrderIndependent(t *testing.T) {
	t.Parallel()
	route := DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
		Iface6:   "en0",
		Gateway6: netip.MustParseAddr("fe80::1").WithZone("en0"),
	}
	a := Addr{Iface: "en0", IP: netip.MustParseAddr("192.168.1.5"), Prefix: netip.MustParsePrefix("192.168.1.0/24")}
	b := Addr{Iface: "en0", IP: netip.MustParseAddr("2001:db8:1::aaaa"), Prefix: netip.MustParsePrefix("2001:db8:1::/64")}
	c := Addr{Iface: "utun3", IP: netip.MustParseAddr("100.64.0.5"), Prefix: netip.MustParsePrefix("100.64.0.0/10")}

	fp1 := FingerprintFor([]Addr{a, b, c}, route)
	fp2 := FingerprintFor([]Addr{c, a, b}, route)
	fp3 := FingerprintFor([]Addr{b, c, a}, route)
	want := "en0:192.168.1.5/24;en0:2001:db8:1::/64;utun3:100.64.0.5/10;def4=en0/192.168.1.1;def6=en0/fe80::1;"
	if fp1 != want {
		t.Fatalf("FingerprintFor = %q, want %q", fp1, want)
	}
	if fp1 != fp2 || fp1 != fp3 {
		t.Fatalf("FingerprintFor depended on order: %q vs %q vs %q", fp1, fp2, fp3)
	}

	// Empty addrs must return "" even when a non-zero route is supplied.
	if got := FingerprintFor(nil, route); got != "" {
		t.Fatalf("FingerprintFor(nil, route) = %q, want empty", got)
	}

	// Empty Iface entries omit leading ':' and deduplicate IPv6 prefixes.
	emptyIface := []Addr{
		{IP: netip.MustParseAddr("::ffff:10.0.0.5"), Prefix: netip.MustParsePrefix("10.0.0.0/24")},
		{IP: netip.MustParseAddr("2001:db8:5::1"), Prefix: netip.MustParsePrefix("2001:db8:5::/64")},
		{IP: netip.MustParseAddr("2001:db8:5::2"), Prefix: netip.MustParsePrefix("2001:db8:5::/64")},
	}
	if got, wantEmpty := FingerprintFor(emptyIface, DefaultRoute{}), "10.0.0.5/24;2001:db8:5::/64;"; got != wantEmpty {
		t.Fatalf("empty-Iface FingerprintFor = %q, want %q", got, wantEmpty)
	}
}

func TestFingerprintForDefaultRouteAndNoisyExemption(t *testing.T) {
	t.Parallel()
	dual := []Addr{
		{Iface: "en0", IP: netip.MustParseAddr("192.168.1.5"), Prefix: netip.MustParsePrefix("192.168.1.0/24")},
		{Iface: "en1", IP: netip.MustParseAddr("10.0.0.5"), Prefix: netip.MustParsePrefix("10.0.0.0/24")},
	}
	fp0 := FingerprintFor(dual, DefaultRoute{Iface4: "en0", Gateway4: netip.MustParseAddr("192.168.1.1")})
	fp1 := FingerprintFor(dual, DefaultRoute{Iface4: "en1", Gateway4: netip.MustParseAddr("10.0.0.1")})
	if fp0 == fp1 {
		t.Fatalf("default route switch kept identical fingerprint %q", fp0)
	}

	// Noisy non-default interface is ignored, while noisy default-route interface is kept.
	bridgeOnly := []Addr{
		{Iface: "bridge0", IP: netip.MustParseAddr("192.168.64.10"), Prefix: netip.MustParsePrefix("192.168.64.0/24")},
	}
	if got := FingerprintFor(bridgeOnly, DefaultRoute{Iface4: "en0"}); got != "" {
		t.Fatalf("non-default bridge0 fingerprint = %q, want empty", got)
	}
	if got := FingerprintFor(bridgeOnly, DefaultRoute{Iface4: "bridge0", Gateway4: netip.MustParseAddr("192.168.64.1")}); got == "" {
		t.Fatal("default-route bridge0 was filtered out")
	}
}

func TestFingerprintUsesPlatformSnapshotAndDefaultRoute(t *testing.T) {
	t.Cleanup(func() { SetPlatformInterfaces(nil) })

	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("100.64.1.2/10")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	fp := Fingerprint()
	if !strings.Contains(fp, "pdp_ip0:100.64.1.2/10;") || !strings.Contains(fp, "def4=pdp_ip0;") {
		t.Fatalf("Fingerprint() = %q, want CGNAT addr and def4=pdp_ip0", fp)
	}
}
