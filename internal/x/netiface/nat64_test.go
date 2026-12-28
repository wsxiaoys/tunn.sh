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
