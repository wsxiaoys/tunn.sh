package netiface

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
)

func TestNAT64ExtractAndSynthesizeAllPrefixLengths(t *testing.T) {
	t.Parallel()

	// RFC 6052 §2.2 test vectors using 192.0.0.170 (0xc00000aa) and
	// 192.0.0.171 (0xc00000ab) for discovery, and 192.0.2.33 (0xc0000221)
	// for synthesis.
	cases := []struct {
		name       string
		aaaa       string
		wantPrefix string
		synthV4    string
		wantV6     string
	}{
		{
			name:       "/96 well-known .170",
			aaaa:       "64:ff9b::192.0.0.170",
			wantPrefix: "64:ff9b::/96",
			synthV4:    "192.0.2.33",
			wantV6:     "64:ff9b::c000:221",
		},
		{
			name:       "/96 well-known .171",
			aaaa:       "2001:db8:122:344::c000:ab",
			wantPrefix: "2001:db8:122:344::/96",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:122:344::c000:221",
		},
		{
			name:       "/64",
			aaaa:       "2001:db8:122:344:00c0:0000:aa00:0000",
			wantPrefix: "2001:db8:122:344::/64",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:122:344:c0:2:2100:0",
		},
		{
			name:       "/56",
			aaaa:       "2001:db8:122:3c0:0000:00aa:0000:0000",
			wantPrefix: "2001:db8:122:300::/56",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:122:3c0:0:221::",
		},
		{
			name:       "/48",
			aaaa:       "2001:db8:122:c000:0000:aa00:0000:0000",
			wantPrefix: "2001:db8:122::/48",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:122:c000:2:2100::",
		},
		{
			name:       "/40",
			aaaa:       "2001:db8:1c0:0000:00aa:0000:0000:0000",
			wantPrefix: "2001:db8:100::/40",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:1c0:2:21::",
		},
		{
			name:       "/32",
			aaaa:       "2001:db8:c000:00aa::",
			wantPrefix: "2001:db8::/32",
			synthV4:    "192.0.2.33",
			wantV6:     "2001:db8:c000:221::",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.aaaa)
			pfx, ok := extractNAT64Prefix(ip)
			if !ok {
				t.Fatalf("extractNAT64Prefix(%s) = false, want true", tc.aaaa)
			}
			if !pfx.IsValid() {
				t.Fatalf("extracted prefix is invalid")
			}
			if pfx.Prefix().String() != tc.wantPrefix {
				t.Fatalf("prefix = %s, want %s", pfx.Prefix(), tc.wantPrefix)
			}
			gotV6, ok := pfx.Synthesize(netip.MustParseAddr(tc.synthV4))
			if !ok {
				t.Fatalf("Synthesize(%s) failed", tc.synthV4)
			}
			wantV6 := netip.MustParseAddr(tc.wantV6)
			if gotV6 != wantV6 {
				t.Fatalf("Synthesize(%s) = %s, want %s", tc.synthV4, gotV6, wantV6)
			}
			ap, ok := pfx.SynthesizeAddrPort(netip.MustParseAddrPort(tc.synthV4 + ":3478"))
			if !ok || ap.Addr() != wantV6 || ap.Port() != 3478 {
				t.Fatalf("SynthesizeAddrPort = (%v, %v), want (%s:3478, true)", ap, ok, wantV6)
			}
		})
	}
}

func TestNAT64ExtractRejectsInvalid(t *testing.T) {
	t.Parallel()
	bad := []string{
		"192.0.0.170",                          // IPv4
		"::ffff:192.0.0.170",                   // 4-in-6 mapped
		"2001:db8::1",                          // does not contain well-known v4
		"2001:db8:122:344:01c0:0000:aa00:0000", // /64 non-zero u-octet (byte 8 == 0x01)
		"2001:db8:122:344:00c0:0000:aa00:0001", // /64 non-zero suffix
		"2001:db8:c000:00aa:0100::",            // /32 non-zero u-octet
		"2001:db8:c000:00aa:0000:0001::",       // /32 non-zero suffix
	}
	for _, s := range bad {
		if pfx, ok := extractNAT64Prefix(netip.MustParseAddr(s)); ok {
			t.Errorf("extractNAT64Prefix(%s) = %s, want false", s, pfx)
		}
	}
}

func TestNAT64CacheAndInvalidation(t *testing.T) {
	origLookup := lookupNetIP
	origRoute := udpRouteLocalIP
	t.Cleanup(func() {
		lookupNetIP = origLookup
		udpRouteLocalIP = origRoute
		InvalidateNAT64()
	})
	InvalidateNAT64()

	// 1. Dual-stack host (has IPv4 route): must NOT call DNS lookup.
	var calls atomic.Int32
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "8.8.8.8:53" {
			return netip.MustParseAddr("192.168.1.20"), true
		}
		return netip.Addr{}, false
	}
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
	}
	if pfx, ok := NAT64(context.Background()); ok {
		t.Fatalf("dual-stack NAT64() = %s, want false", pfx)
	}
	if calls.Load() != 0 {
		t.Fatalf("dual-stack host issued %d DNS lookups, want 0", calls.Load())
	}

	// 2. IPv6-only host (no IPv4 route): probes once and caches.
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "[2001:4860:4860::8888]:53" {
			return netip.MustParseAddr("2001:db8::10"), true
		}
		return netip.Addr{}, false
	}
	pfx, ok := NAT64(context.Background())
	if !ok || pfx.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64() = (%s, %v), want (64:ff9b::/96, true)", pfx, ok)
	}
	if calls.Load() != 1 {
		t.Fatalf("DNS lookups = %d, want 1", calls.Load())
	}

	// Second call hits cache without another DNS lookup.
	pfx2, ok := NAT64(context.Background())
	if !ok || pfx2.String() != "64:ff9b::/96" {
		t.Fatalf("cached NAT64() = (%s, %v), want (64:ff9b::/96, true)", pfx2, ok)
	}
	if calls.Load() != 1 {
		t.Fatalf("cached call issued DNS lookup (total=%d, want 1)", calls.Load())
	}

	// 3. InvalidateNAT64 forces re-discovery on next call.
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{netip.MustParseAddr("2001:db8:64::192.0.0.171")}, nil
	}
	InvalidateNAT64()
	pfx3, ok := NAT64(context.Background())
	if !ok || pfx3.String() != "2001:db8:64::/96" {
		t.Fatalf("post-invalidate NAT64() = (%s, %v), want (2001:db8:64::/96, true)", pfx3, ok)
	}
	if calls.Load() != 2 {
		t.Fatalf("post-invalidate DNS lookups = %d, want 2", calls.Load())
	}

	// 4. Negative lookup is also cached until invalidated.
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		return nil, errors.New("nxdomain")
	}
	InvalidateNAT64()
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected false on nxdomain")
	}
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected cached false on second call")
	}
	if calls.Load() != 3 {
		t.Fatalf("negative cache should have issued 1 lookup (total=%d, want 3)", calls.Load())
	}
}

func TestHasIPv4RouteRespectsPlatformSnapshot(t *testing.T) {
	t.Cleanup(func() { SetPlatformInterfaces(nil) })

	// IPv6-only platform snapshot.
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "rmnet_data0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8::5/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	if HasIPv4Route() {
		t.Fatal("HasIPv4Route() = true on IPv6-only platform snapshot, want false")
	}

	// CGNAT IPv4 on cellular counts as a local IPv4 route.
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "rmnet_data0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("100.64.5.6/10"), netip.MustParsePrefix("2001:db8::5/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	if !HasIPv4Route() {
		t.Fatal("HasIPv4Route() = false with cellular CGNAT IPv4, want true")
	}
}

func TestSetNAT64ForTest(t *testing.T) {
	pfx, ok := NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	restore := SetNAT64ForTest(pfx)
	defer restore()

	got, ok := NAT64(context.Background())
	if !ok || got.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64() with test override = (%s, %v), want (64:ff9b::/96, true)", got, ok)
	}
}
