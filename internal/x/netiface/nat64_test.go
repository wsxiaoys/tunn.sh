package netiface

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
			gotV4, ok := pfx.ExtractIPv4(gotV6)
			if !ok || gotV4 != netip.MustParseAddr(tc.synthV4) {
				t.Fatalf("ExtractIPv4(%s) = (%s, %v), want (%s, true)", gotV6, gotV4, ok, tc.synthV4)
			}
		})
	}
}

func TestNAT64PrefixExtractIPv4RoundTripAndRejections(t *testing.T) {
	t.Parallel()

	prefixes := []struct {
		cidr      string
		zeroStart int
	}{
		{"64:ff9b::/96", 16},
		{"2001:db8:122:344:ff00::/96", 16}, // non-zero byte 8 inside /96 prefix is valid
		{"2001:db8:122:344::/64", 13},
		{"2001:db8:122:300::/56", 12},
		{"2001:db8:122::/48", 11},
		{"2001:db8:100::/40", 10},
		{"2001:db8::/32", 9},
	}
	testIPv4s := []string{
		"192.0.2.33",
		"192.0.0.170",
		"192.0.0.171",
		"0.0.0.0",
		"255.255.255.255",
		"127.0.0.1",
		"198.18.0.1",
		"10.0.0.2",
		"203.0.113.42",
	}

	// Invalid zero receiver always rejects.
	var zeroPfx NAT64Prefix
	if v4, ok := zeroPfx.ExtractIPv4(netip.MustParseAddr("64:ff9b::c000:221")); ok {
		t.Fatalf("zero NAT64Prefix.ExtractIPv4 = (%s, true), want false", v4)
	}

	for _, tc := range prefixes {
		t.Run(tc.cidr, func(t *testing.T) {
			pfx, ok := NewNAT64Prefix(netip.MustParsePrefix(tc.cidr))
			if !ok {
				t.Fatalf("NewNAT64Prefix(%s) failed", tc.cidr)
			}

			// Pure lossless bijection for every IPv4 address.
			for _, s := range testIPv4s {
				want := netip.MustParseAddr(s)
				v6, ok := pfx.Synthesize(want)
				if !ok {
					t.Fatalf("Synthesize(%s) failed", want)
				}
				got, ok := pfx.ExtractIPv4(v6)
				if !ok || got != want {
					t.Fatalf("ExtractIPv4(%s) = (%s, %v), want (%s, true)", v6, got, ok, want)
				}
			}

			baseV6, ok := pfx.Synthesize(netip.MustParseAddr("192.0.2.33"))
			if !ok {
				t.Fatalf("Synthesize base failed")
			}

			// Reject invalid, IPv4, 4-in-6, and zoned addresses.
			if got, ok := pfx.ExtractIPv4(netip.Addr{}); ok {
				t.Errorf("ExtractIPv4(invalid) = (%s, true), want false", got)
			}
			if got, ok := pfx.ExtractIPv4(netip.MustParseAddr("192.0.2.33")); ok {
				t.Errorf("ExtractIPv4(IPv4) = (%s, true), want false", got)
			}
			if got, ok := pfx.ExtractIPv4(netip.MustParseAddr("::ffff:192.0.2.33")); ok {
				t.Errorf("ExtractIPv4(4-in-6) = (%s, true), want false", got)
			}
			if got, ok := pfx.ExtractIPv4(baseV6.WithZone("eth0")); ok {
				t.Errorf("ExtractIPv4(zoned %s) = (%s, true), want false", baseV6.WithZone("eth0"), got)
			}

			// Reject out-of-prefix address (flip last bit of prefix).
			flipped := baseV6.As16()
			lastPrefixByte := pfx.Prefix().Bits()/8 - 1
			flipped[lastPrefixByte] ^= 0x01
			if got, ok := pfx.ExtractIPv4(netip.AddrFrom16(flipped)); ok {
				t.Errorf("ExtractIPv4(out-of-prefix %s) = (%s, true), want false", netip.AddrFrom16(flipped), got)
			}

			if pfx.Prefix().Bits() < 96 {
				// Reject non-zero u-octet (byte 8).
				badU := baseV6.As16()
				badU[8] = 0x01
				if got, ok := pfx.ExtractIPv4(netip.AddrFrom16(badU)); ok {
					t.Errorf("ExtractIPv4(non-zero u-octet %s) = (%s, true), want false", netip.AddrFrom16(badU), got)
				}

				// Reject any non-zero suffix byte.
				for idx := tc.zeroStart; idx < 16; idx++ {
					badSuf := baseV6.As16()
					badSuf[idx] = 0x01
					if got, ok := pfx.ExtractIPv4(netip.AddrFrom16(badSuf)); ok {
						t.Errorf("ExtractIPv4(non-zero suffix byte %d: %s) = (%s, true), want false", idx, netip.AddrFrom16(badSuf), got)
					}
				}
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

func TestNAT64NegativeCacheExponentialBackoffTTL(t *testing.T) {
	origLookup := lookupNetIP
	origRoute := udpRouteLocalIP
	origNow := nat64Now
	t.Cleanup(func() {
		lookupNetIP = origLookup
		udpRouteLocalIP = origRoute
		nat64Now = origNow
		InvalidateNAT64()
	})
	InvalidateNAT64()

	// IPv6-only host.
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "[2001:4860:4860::8888]:53" {
			return netip.MustParseAddr("2001:db8::10"), true
		}
		return netip.Addr{}, false
	}

	curTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var timeMu sync.Mutex
	advance := func(d time.Duration) {
		timeMu.Lock()
		curTime = curTime.Add(d)
		timeMu.Unlock()
	}
	nat64Now = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		if fail.Load() {
			return nil, errors.New("dns not ready after roam")
		}
		return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
	}

	// Failure #1 -> cached negative for 5s.
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected failure #1")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	advance(4 * time.Second)
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected cached negative at +4s")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls at +4s = %d, want 1 (still within 5s TTL)", calls.Load())
	}

	// At +5s -> negative TTL expired -> re-probes -> Failure #2 -> cached for 15s.
	advance(1 * time.Second)
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected failure #2")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls at +5s = %d, want 2", calls.Load())
	}
	advance(14 * time.Second)
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected cached negative at +14s")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls at +14s = %d, want 2 (within 15s TTL)", calls.Load())
	}

	// At +15s -> re-probes -> Failure #3 -> cached for 60s.
	advance(1 * time.Second)
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected failure #3")
	}
	if calls.Load() != 3 {
		t.Fatalf("calls at +15s = %d, want 3", calls.Load())
	}
	advance(59 * time.Second)
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected cached negative at +59s")
	}
	if calls.Load() != 3 {
		t.Fatalf("calls at +59s = %d, want 3 (within 60s TTL)", calls.Load())
	}

	// At +60s -> DNS has recovered -> re-probes and succeeds!
	fail.Store(false)
	advance(1 * time.Second)
	pfx, ok := NAT64(context.Background())
	if !ok || pfx.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64 after recovery = (%s, %v), want (64:ff9b::/96, true)", pfx, ok)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls after recovery = %d, want 4", calls.Load())
	}

	// InvalidateNAT64 resets backoff back to 5s.
	fail.Store(true)
	InvalidateNAT64()
	if _, ok := NAT64(context.Background()); ok {
		t.Fatal("expected failure after invalidate")
	}
	advance(5 * time.Second)
	fail.Store(false)
	pfx, ok = NAT64(context.Background())
	if !ok || pfx.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64 after reset backoff = (%s, %v), want (64:ff9b::/96, true)", pfx, ok)
	}
}

func TestNAT64SingleflightDeduplication(t *testing.T) {
	origLookup := lookupNetIP
	origRoute := udpRouteLocalIP
	t.Cleanup(func() {
		lookupNetIP = origLookup
		udpRouteLocalIP = origRoute
		InvalidateNAT64()
	})
	InvalidateNAT64()

	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "[2001:4860:4860::8888]:53" {
			return netip.MustParseAddr("2001:db8::10"), true
		}
		return netip.Addr{}, false
	}

	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// One caller with a short timeout aborts early without canceling the shared probe.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer shortCancel()
		if _, ok := NAT64(shortCtx); ok {
			t.Fatal("expected shortCtx NAT64 to return false on timeout")
		}

		const concurrency = 16
		var wg sync.WaitGroup
		results := make([]NAT64Prefix, concurrency)
		oks := make([]bool, concurrency)
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], oks[idx] = NAT64(context.Background())
			}(i)
		}

		<-started
		synctest.Wait()
		close(release)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("concurrent NAT64 lookups = %d, want 1 (singleflight)", got)
		}
		for i := 0; i < concurrency; i++ {
			if !oks[i] || results[i].String() != "64:ff9b::/96" {
				t.Fatalf("caller %d got (%s, %v), want (64:ff9b::/96, true)", i, results[i], oks[i])
			}
		}
	})
}

func TestNAT64WarmAndCached(t *testing.T) {
	origLookup := lookupNetIP
	origRoute := udpRouteLocalIP
	t.Cleanup(func() {
		lookupNetIP = origLookup
		udpRouteLocalIP = origRoute
		InvalidateNAT64()
	})
	InvalidateNAT64()

	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "[2001:4860:4860::8888]:53" {
			return netip.MustParseAddr("2001:db8::10"), true
		}
		return netip.Addr{}, false
	}

	var calls atomic.Int32
	done := make(chan struct{})
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		calls.Add(1)
		defer close(done)
		return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
	}

	if pfx, ok := NAT64Cached(); ok {
		t.Fatalf("NAT64Cached before warm = (%s, true), want false", pfx)
	}
	if calls.Load() != 0 {
		t.Fatalf("NAT64Cached issued %d lookups, want 0", calls.Load())
	}

	WarmNAT64()
	<-done

	// Poll briefly for the cache write immediately after lookup returns.
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if pfx, ok := NAT64Cached(); ok {
			if pfx.String() != "64:ff9b::/96" {
				t.Fatalf("NAT64Cached = %s, want 64:ff9b::/96", pfx)
			}
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("NAT64Cached did not observe warmed prefix")
		}
	}
}

func TestNAT64PlatformPrefixPrecedenceAndSnapshotInvalidation(t *testing.T) {
	origLookup := lookupNetIP
	t.Cleanup(func() {
		lookupNetIP = origLookup
		ClearPlatformNAT64Prefix()
		SetPlatformInterfaces(nil)
		InvalidateNAT64()
	})
	ClearPlatformNAT64Prefix()
	InvalidateNAT64()

	var dnsCalls atomic.Int32
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		dnsCalls.Add(1)
		return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
	}

	cellSnap := []PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	}
	SetPlatformInterfaces(cellSnap)

	// Install Apple Review custom NAT64 prefix via platform hook.
	customPfx := netip.MustParsePrefix("2001:2:0:aab1::/96")
	SetPlatformNAT64Prefix(customPfx)

	// NAT64Cached, NAT64, and WarmNAT64 use the platform prefix with 0 DNS calls.
	WarmNAT64()
	if pfx, ok := NAT64Cached(); !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64Cached() = (%s, %v), want (2001:2:0:aab1::/96, true)", pfx, ok)
	}
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64() = (%s, %v), want (2001:2:0:aab1::/96, true)", pfx, ok)
	}
	if dnsCalls.Load() != 0 {
		t.Fatalf("platform prefix should not issue DNS lookups, got %d", dnsCalls.Load())
	}

	// Identical interface snapshot refresh preserves platform prefix.
	SetPlatformInterfaces(cellSnap)
	if pfx, ok := NAT64Cached(); !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64Cached after identical snapshot = (%s, %v), want (2001:2:0:aab1::/96, true)", pfx, ok)
	}

	// InvalidateNAT64 clears DNS cache but preserves explicit platform prefix.
	InvalidateNAT64()
	if pfx, ok := NAT64Cached(); !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64Cached after InvalidateNAT64 = (%s, %v), want (2001:2:0:aab1::/96, true)", pfx, ok)
	}

	// Switching to a different IPv6-only snapshot clears the stale platform prefix
	// and falls back to RFC 7050 ipv4only.arpa lookup.
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c002::9/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	})
	if pfx, ok := NAT64Cached(); ok {
		t.Fatalf("NAT64Cached after changed snapshot = (%s, true), want false", pfx)
	}
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64 after changed snapshot = (%s, %v), want (64:ff9b::/96, true)", pfx, ok)
	}
	if dnsCalls.Load() != 1 {
		t.Fatalf("expected 1 DNS lookup after snapshot change, got %d", dnsCalls.Load())
	}

	// Re-install platform prefix, then switch to dual-stack Wi-Fi: HasIPv4Route()
	// becomes true and NAT64()/NAT64Cached() must return false.
	SetPlatformNAT64Prefix(customPfx)
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "en0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("192.168.1.42/24"), netip.MustParsePrefix("2001:db8:f1f1::42/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	if !HasIPv4Route() {
		t.Fatal("HasIPv4Route() = false on dual-stack Wi-Fi, want true")
	}
	if pfx, ok := NAT64(context.Background()); ok {
		t.Fatalf("dual-stack NAT64() = %s, want false", pfx)
	}
	if pfx, ok := NAT64Cached(); ok {
		t.Fatalf("dual-stack NAT64Cached() = %s, want false", pfx)
	}
}

func TestNAT64SetLookupAndOutOfOrderRestore(t *testing.T) {
	origLookup := lookupNetIP
	t.Cleanup(func() {
		lookupNetIP = origLookup
		ClearPlatformNAT64Prefix()
		SetPlatformInterfaces(nil)
		InvalidateNAT64()
	})
	ClearPlatformNAT64Prefix()
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8::1/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
	}

	restore1 := SetNAT64Lookup(func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8:1::192.0.0.170")}, nil
	})
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "2001:db8:1::/96" {
		t.Fatalf("NAT64 with lookup1 = (%s, %v), want 2001:db8:1::/96", pfx, ok)
	}

	restore2 := SetNAT64Lookup(func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8:2::192.0.0.170")}, nil
	})
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "2001:db8:2::/96" {
		t.Fatalf("NAT64 with lookup2 = (%s, %v), want 2001:db8:2::/96", pfx, ok)
	}

	// Out-of-order restore of lookup1 must keep lookup2 active.
	restore1()
	restore1() // idempotent
	InvalidateNAT64()
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "2001:db8:2::/96" {
		t.Fatalf("NAT64 after out-of-order restore1 = (%s, %v), want 2001:db8:2::/96", pfx, ok)
	}

	// Restoring lookup2 reverts cleanly to base lookupNetIP.
	restore2()
	if pfx, ok := NAT64(context.Background()); !ok || pfx.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64 after restore2 = (%s, %v), want 64:ff9b::/96", pfx, ok)
	}
}

func TestNAT64PlatformPrefixWakesInFlightProbe(t *testing.T) {
	t.Cleanup(func() {
		ClearPlatformNAT64Prefix()
		SetPlatformInterfaces(nil)
		InvalidateNAT64()
	})
	ClearPlatformNAT64Prefix()
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8::2/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})

	probeStarted := make(chan struct{}, 1)
	restore := SetNAT64Lookup(func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	defer restore()

	resultCh := make(chan NAT64Prefix, 1)
	go func() {
		pfx, _ := NAT64(context.Background())
		resultCh <- pfx
	}()

	<-probeStarted
	SetPlatformNAT64Prefix(netip.MustParsePrefix("2001:2:0:aab1::/96"))

	select {
	case got := <-resultCh:
		if got.String() != "2001:2:0:aab1::/96" {
			t.Fatalf("NAT64() after platform prefix wakeup = %s, want 2001:2:0:aab1::/96", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("NAT64() did not wake up promptly when SetPlatformNAT64Prefix arrived")
	}
}
