package dial

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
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

// TestRouteWANAllowsSplitExit pins that routeWAN treats NATSplitExit on the
// node or caller as punch-usable (never skipping with "node symmetric NAT"),
// while still skipping NATSymmetric on the node.
func TestRouteWANAllowsSplitExit(t *testing.T) {
	t.Parallel()
	p := newTestPinger(t, &fakePingTransport{})
	srflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 42000}

	// Node with NATSymmetric and no caller srflx skips immediately with "node symmetric NAT".
	sym := p.routeWAN(context.Background(), nil, stun.NATSplitExit, proto.ResolveInfo{
		NAT:        stun.NATSymmetric,
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.20", Port: 43000}},
	})
	if sym.res.Status != StatusSkipped || sym.res.Detail != "node symmetric NAT" {
		t.Fatalf("symmetric node: got %+v, want skipped/node symmetric NAT", sym.res)
	}

	// Node with NATSplitExit and empty candidates skips only for "no node srflx"
	// (NOT "node symmetric NAT"), proving ipv4PunchUsable is true for split-exit.
	split := p.routeWAN(context.Background(), srflx, stun.NATSplitExit, proto.ResolveInfo{
		NAT:        stun.NATSplitExit,
		Candidates: []proto.Candidate{},
	})
	if split.res.Status != StatusSkipped || split.res.Detail != "no node srflx" {
		t.Fatalf("split-exit node (no cands): got %+v, want skipped/no node srflx", split.res)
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

	cachePath := filepath.Join(t.TempDir(), "nat.json")
	cache := &natCache{path: cachePath}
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
	r := newCacheRunner(t, cachePath, primary.addr.String(), secondary.addr.String())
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
