package edgehttp

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiterBasicWindowAndExpiration(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiterWithCap(3, time.Minute, 100, func() time.Time { return now })

	for i := range 3 {
		if !l.allow("198.51.100.1") {
			t.Fatalf("hit %d unexpectedly denied", i+1)
		}
		now = now.Add(10 * time.Second)
	}
	if l.allow("198.51.100.1") {
		t.Fatal("4th hit within window unexpectedly allowed")
	}

	// Advance past the first hit (t=0) while hits at t=10s and t=20s are still active.
	now = time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	if !l.allow("198.51.100.1") {
		t.Fatal("expected slot to free up once oldest hit expired")
	}
	if l.allow("198.51.100.1") {
		t.Fatal("expected limit to apply again after consuming freed slot")
	}

	// Advance past the full window: all hits expire and 3 fresh hits succeed.
	now = now.Add(2 * time.Minute)
	for i := range 3 {
		if !l.allow("198.51.100.1") {
			t.Fatalf("post-window hit %d unexpectedly denied", i+1)
		}
	}
}

func TestLimiterFloodDoesNotWipeActiveBucket(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const maxEntries = 8
	l := newLimiterWithCap(2, time.Minute, maxEntries, func() time.Time { return now })

	const victim = "198.51.100.99"
	if !l.allow(victim) || !l.allow(victim) {
		t.Fatal("initial hits for active IP should be allowed")
	}
	if l.allow(victim) {
		t.Fatal("active IP should now be rate-limited")
	}

	// Flood more than maxEntries distinct IPs while the limited IP remains active.
	for i := range maxEntries * 3 {
		ip := fmt.Sprintf("203.0.113.%d", i+1)
		if !l.allow(ip) {
			t.Fatalf("flood IP %s should be allowed on first hit", ip)
		}
		if i%(maxEntries-1) == 0 {
			if l.allow(victim) {
				t.Fatalf("active limited IP was wiped during flood at iteration %d", i)
			}
		}
	}

	if l.allow(victim) {
		t.Fatal("active limited IP should still be rate-limited after flood")
	}
	if got := len(l.hits); got > maxEntries {
		t.Fatalf("len(hits) = %d, exceeds maxEntries %d", got, maxEntries)
	}
}

func TestLimiterPrunesExpiredBeforeEvictingActive(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiterWithCap(1, time.Minute, 3, func() time.Time { return now })

	// Fill all 3 slots: A at t=0, B at t=30s, C at t=30s.
	if !l.allow("198.51.100.1") {
		t.Fatal("A should be allowed")
	}
	now = now.Add(30 * time.Second)
	if !l.allow("198.51.100.2") || !l.allow("198.51.100.3") {
		t.Fatal("B and C should be allowed")
	}

	// Touch A while it is still limited so it moves to the front of the LRU list
	// ahead of active entries B and C; this exercises the periodic sweep path too.
	now = now.Add(15 * time.Second) // t=45s
	if l.allow("198.51.100.1") {
		t.Fatal("A should still be limited at t=45s")
	}

	// At t=65s, A's hit (t=0) is expired, while B and C (t=30s) are still active.
	now = now.Add(20 * time.Second) // t=65s
	if !l.allow("198.51.100.4") {
		t.Fatal("D should be allowed")
	}

	// B and C must still be present and rate-limited (expired A was pruned instead).
	if l.allow("198.51.100.2") {
		t.Fatal("active entry B was evicted instead of pruning expired A")
	}
	if l.allow("198.51.100.3") {
		t.Fatal("active entry C was evicted instead of pruning expired A")
	}
	if got := len(l.hits); got != 3 {
		t.Fatalf("len(hits) = %d, want 3", got)
	}
}

func TestLimiterLRUEvictionAndRecencyRefresh(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiterWithCap(1, time.Minute, 3, func() time.Time { return now })

	// Insert A, B, C (order front->back: C, B, A).
	if !l.allow("198.51.100.1") || !l.allow("198.51.100.2") || !l.allow("198.51.100.3") {
		t.Fatal("initial inserts should succeed")
	}

	// Touch A (rejected, but refreshes recency -> order front->back: A, C, B).
	if l.allow("198.51.100.1") {
		t.Fatal("A should be limited")
	}

	// Insert D: B is least-recently-active and should be evicted, while A and C remain.
	if !l.allow("198.51.100.4") {
		t.Fatal("D should be allowed")
	}

	if l.allow("198.51.100.1") {
		t.Fatal("A should still be limited after recency refresh")
	}
	if l.allow("198.51.100.3") {
		t.Fatal("C should still be limited")
	}
	if !l.allow("198.51.100.2") {
		t.Fatal("B should have been evicted as LRU and now be allowed")
	}
}

func TestLimiterIPv6BucketingAndNormalization(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiterWithCap(2, time.Minute, 100, func() time.Time { return now })

	// Same /64 (including zone and bracketed port forms) share one bucket.
	if !l.allow("2001:db8:abcd:1234::1") {
		t.Fatal("first IPv6 hit should be allowed")
	}
	if !l.allow("[2001:db8:abcd:1234::2%eth0]:54321") {
		t.Fatal("second IPv6 hit in same /64 should be allowed")
	}
	if l.allow("2001:db8:abcd:1234:ffff:ffff:ffff:ffff") {
		t.Fatal("third IPv6 hit in same /64 should be denied")
	}
	if l.allow("2001:db8:abcd:1234::3%en0") {
		t.Fatal("IPv6 with zone in same /64 should share bucket and be denied")
	}

	// Different /64 has its own bucket.
	if !l.allow("2001:db8:abcd:1235::1") {
		t.Fatal("different /64 should be allowed")
	}

	// IPv4-mapped IPv6 maps to IPv4 (does NOT collapse into a shared ::ffff:0:0/64 bucket).
	if !l.allow("::ffff:192.0.2.1") {
		t.Fatal("IPv4-mapped IPv6 hit 1 should be allowed")
	}
	if !l.allow("192.0.2.1:12345") {
		t.Fatal("IPv4 hit 2 for same address should be allowed")
	}
	if l.allow("192.0.2.1") {
		t.Fatal("IPv4 hit 3 should share bucket with ::ffff:192.0.2.1 and be denied")
	}
	// A different IPv4-mapped IPv6 address must have its own IPv4 bucket.
	if !l.allow("::ffff:192.0.2.2") {
		t.Fatal("distinct IPv4-mapped IPv6 address should have its own bucket")
	}

	// Non-IP keys fall back to trimmed raw string.
	if got := normalizeRateLimitKey("  unknown-client  "); got != "unknown-client" {
		t.Fatalf("normalizeRateLimitKey(non-IP) = %q, want %q", got, "unknown-client")
	}
}

func TestNormalizeRateLimitKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"ipv4 bare", "198.51.100.7", "198.51.100.7"},
		{"ipv4 port", "198.51.100.7:54321", "198.51.100.7"},
		{"ipv4 mapped ipv6", "::ffff:192.0.2.1", "192.0.2.1"},
		{"ipv4 mapped ipv6 bracketed", "[::ffff:192.0.2.1]", "192.0.2.1"},
		{"ipv4 mapped ipv6 bracketed port", "[::ffff:192.0.2.1]:443", "192.0.2.1"},
		{"ipv4 mapped ipv6 zoned", "::ffff:192.0.2.1%eth0", "192.0.2.1"},
		{"ipv6 bare", "2001:db8::1", "2001:db8::/64"},
		{"ipv6 bracketed", "[2001:db8::1]", "2001:db8::/64"},
		{"ipv6 bracketed whitespace", "  [2001:db8::1]  ", "2001:db8::/64"},
		{"ipv6 bracketed zone", "[2001:db8::1%eth0]", "2001:db8::/64"},
		{"ipv6 bracketed port", "[2001:db8::1]:8443", "2001:db8::/64"},
		{"ipv6 bracketed zone port", "[2001:db8::1%eth0]:8443", "2001:db8::/64"},
		{"ipv6 zone bare", "2001:db8::ffff%en0", "2001:db8::/64"},
		{"non-ip bracketed preserved", "[not-an-ip]", "[not-an-ip]"},
		{"non-ip trimmed", "  unknown-client  ", "unknown-client"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeRateLimitKey(tc.raw)
			if got != tc.want {
				t.Errorf("normalizeRateLimitKey(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if again := normalizeRateLimitKey(got); again != got {
				t.Errorf("normalizeRateLimitKey(%q) not idempotent: got %q", got, again)
			}
		})
	}
}
