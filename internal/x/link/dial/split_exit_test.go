package dial

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/stun"
)

// TestNatCandidateRetainsSplitExit pins that natCandidate drops only
// NATSymmetric and retains a split-exit mapping as a usable srflx candidate.
func TestNatCandidateRetainsSplitExit(t *testing.T) {
	t.Parallel()
	pub := netip.MustParseAddrPort("203.0.113.10:42000")
	far := netip.MustParseAddrPort("198.51.100.20:51000")

	c := natCandidate(stun.NATResult{Class: stun.NATSplitExit, Mapped: pub, Mapped2: far})
	if c == nil {
		t.Fatal("natCandidate returned nil for NATSplitExit")
	}
	if c.Type != "srflx" || c.Host != "203.0.113.10" || c.Port != 42000 {
		t.Fatalf("natCandidate = %+v, want srflx 203.0.113.10:42000", c)
	}
	if sym := natCandidate(stun.NATResult{Class: stun.NATSymmetric, Mapped: pub}); sym != nil {
		t.Fatalf("natCandidate = %+v, want nil for NATSymmetric", sym)
	}
}

// TestSRFLXPublicFilterPolicy pins the intentional srflx filtering split:
//   - cand.SRFLXCandidate (used by listener.srflxCandidate) and dial's
//     v6Candidate keep only globally routable public addresses.
//   - dial's natCandidate / natAltCandidate retain valid non-public IPv4
//     mappings (CGNAT, RFC 1918, loopback) for ephemeral punch exchanges,
//     hairpin comparison, and loopback STUN harnesses.
func TestSRFLXPublicFilterPolicy(t *testing.T) {
	t.Parallel()

	pubV4 := netip.MustParseAddrPort("203.0.113.10:42000")
	privV4 := netip.MustParseAddrPort("100.64.1.10:42000")
	privV4Alt := netip.MustParseAddrPort("100.64.1.10:42002")
	loopV4 := netip.MustParseAddrPort("127.0.0.1:42000")
	pubV6 := netip.MustParseAddrPort("[2001:db8::10]:42000")
	ulaV6 := netip.MustParseAddrPort("[fd00::10]:42000")

	// Shared listener/public helper drops non-public IPv4 and IPv6.
	if got := cand.SRFLXCandidate(privV4); got != nil {
		t.Fatalf("cand.SRFLXCandidate(CGNAT) = %+v, want nil", got)
	}
	if got := cand.SRFLXCandidate(loopV4); got != nil {
		t.Fatalf("cand.SRFLXCandidate(loopback) = %+v, want nil", got)
	}
	if got := cand.SRFLXCandidate(ulaV6); got != nil {
		t.Fatalf("cand.SRFLXCandidate(ULA) = %+v, want nil", got)
	}
	if got := cand.SRFLXCandidate(pubV4); got == nil || got.Host != "203.0.113.10" {
		t.Fatalf("cand.SRFLXCandidate(public v4) = %+v, want 203.0.113.10", got)
	}

	// Dial's v6Candidate agrees with cand.SRFLXCandidate: public IPv6 only.
	if got := v6Candidate(ulaV6); got != nil {
		t.Fatalf("v6Candidate(ULA) = %+v, want nil", got)
	}
	if got := v6Candidate(pubV4); got != nil {
		t.Fatalf("v6Candidate(public v4) = %+v, want nil", got)
	}
	if got := v6Candidate(pubV6); got == nil || got.Host != "2001:db8::10" {
		t.Fatalf("v6Candidate(public v6) = %+v, want 2001:db8::10", got)
	}

	// Dial's natCandidate / natAltCandidate intentionally keep private/loopback IPv4.
	if got := natCandidate(stun.NATResult{Class: stun.NATCone, Mapped: privV4}); got == nil || got.Host != "100.64.1.10" {
		t.Fatalf("natCandidate(CGNAT cone) = %+v, want 100.64.1.10:42000", got)
	}
	if got := natCandidate(stun.NATResult{Class: stun.NATCone, Mapped: loopV4}); got == nil || got.Host != "127.0.0.1" {
		t.Fatalf("natCandidate(loopback cone) = %+v, want 127.0.0.1:42000", got)
	}
	if got := natAltCandidate(stun.NATResult{Class: stun.NATSymmetric, Mapped: privV4, Mapped2: privV4Alt}); got == nil || got.Host != "100.64.1.10" || got.Port != 42002 {
		t.Fatalf("natAltCandidate(CGNAT symmetric) = %+v, want 100.64.1.10:42002", got)
	}
}

// TestNatCacheSplitExitRetainsMappingAndProbesBoth verifies that a NATSplitExit
// classification is cached as natCacheSplit (never degrading to symmetric) and
// that a warm cache hit still probes both STUN servers and retains the srflx.
func TestNatCacheSplitExitRetainsMappingAndProbesBoth(t *testing.T) {
	t.Parallel()
	if !validNatCacheClass(natCacheSplit) {
		t.Fatalf("validNatCacheClass(%q) = false, want true", natCacheSplit)
	}

	cacheStore := newMemCacheStore()
	cache := &natCache{store: cacheStore}
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	key := natKey(t, primary.addr.String(), secondary.addr.String())

	cacheClass(cache, key, stun.NATSplitExit, false, natCacheEntry{})
	got, ok := cache.get(key, time.Now())
	if !ok {
		t.Fatal("split-exit cache entry not found after cacheClass")
	}
	if got.Class == natCacheSymmetric {
		t.Fatalf("split-exit degraded to %q", got.Class)
	}
	if got.Class != natCacheSplit {
		t.Fatalf("cached class = %q, want %q", got.Class, natCacheSplit)
	}

	// Warm hit on natCacheSplit must keep probing BOTH primary and secondary,
	// return a usable srflx, and report symmetric == false.
	r := newCacheRunner(t, cacheStore, primary.addr.String(), secondary.addr.String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srflx, _, sym := r.gatherStunDual(ctx)
	if sym {
		t.Fatal("gatherStun on natCacheSplit hit reported symmetric=true")
	}
	if srflx == nil {
		t.Fatal("gatherStun on natCacheSplit hit returned nil srflx")
	}
	if primary.reqs.Load() == 0 || secondary.reqs.Load() == 0 {
		t.Fatalf("natCacheSplit hit must probe both servers: primary=%d secondary=%d",
			primary.reqs.Load(), secondary.reqs.Load())
	}
}
