package mesh

import (
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// cand is a candidate shorthand.
func cand(typ, host string, port int) proto.Candidate {
	return proto.Candidate{Type: typ, Host: host, Port: port}
}

func pickKeys(ps []relayPeer) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Key
	}
	return out
}

func samePick(got []relayPeer, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].Key != want[i] {
			return false
		}
	}
	return true
}

// pickRelays filters out the caller, the target and every node without the
// relay kind, and ranks the rest: co-located (LAN or shared public IP) first,
// then a direct public IP node, then the target's region, then the rest; ties
// break by platform (linux first) and by longer uptime. It returns at most max.
// Both endpoints are cone-capable here (they each have an srflx candidate), so
// every relay with an srflx candidate is reachable by both legs.
func TestPickRelays(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2, t3 := now, now.Add(time.Minute), now.Add(2*time.Minute)

	an := relayAnchors{
		aPublic:   "198.51.100.1",
		aAddrs:    hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9",
		bAddrs:    hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
		bRegion:   "fra",
		bHasSrflx: true,
	}
	peers := []relayPeer{
		{Key: "a", Kinds: relayKind, Candidates: []proto.Candidate{cand("srflx", "192.0.2.1", 1)}},
		{Key: "b", Kinds: relayKind, Candidates: []proto.Candidate{cand("srflx", "192.0.2.2", 2)}},
		{Key: "norelay", Kinds: []string{proto.StreamSSH}, Candidates: []proto.Candidate{cand("srflx", "192.0.2.3", 3)}},

		{Key: "colocated", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t1,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.4", 4)}},
		{Key: "lan", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
			Candidates: []proto.Candidate{cand("host", "192.168.1.55", 5), cand("srflx", "192.0.2.5", 5)}},
		{Key: "direct", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
			Candidates: []proto.Candidate{cand("host", "203.0.113.77", 6), cand("srflx", "203.0.113.77", 6)}},
		{Key: "region", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: t1,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.6", 7)}},
		{Key: "farOld", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.7", 8)}},
		{Key: "farNew", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.8", 9)}},
		{Key: "farDarwin", Kinds: relayKind, Platform: "darwin/arm64", Since: now,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.9", 10)}},
	}

	got := pickRelays(peers, "a", "b", an, 10)
	want := []string{"colocated", "lan", "direct", "region", "farOld", "farNew", "farDarwin"}
	if !samePick(got, want...) {
		t.Fatalf("pick order = %v; want %v", pickKeys(got), want)
	}

	if got := pickRelays(peers, "a", "b", an, 2); !samePick(got, "colocated", "lan") {
		t.Fatalf("top-2 = %v; want [colocated lan]", pickKeys(got))
	}

	// A node with no srflx and no co-location is unpickable (it could not be
	// reached to relay through).
	lonely := relayPeer{Key: "lonely", Kinds: relayKind, Candidates: []proto.Candidate{cand("host", "10.9.9.9", 1)}}
	if got := pickRelays([]relayPeer{lonely}, "", "", an, 10); len(got) != 0 {
		t.Fatalf("an unreachable node was picked: %+v", got)
	}
}

// regionScore orders a relay's region against the caller's and the target's
// edge regions: 0 when the relay sits in both known regions, 1 when it sits in
// one of them, 2 otherwise (unknown region, no anchor, or a third region).
func TestRegionScore(t *testing.T) {
	cases := []struct {
		region, a, b string
		want         int
	}{
		{"nrt", "nrt", "nrt", 0}, // matches both
		{"nrt", "nrt", "sin", 1}, // matches the caller only
		{"sin", "nrt", "sin", 1}, // matches the target only
		{"fra", "nrt", "nrt", 2}, // neither
		{"", "nrt", "nrt", 2},    // relay has no region
		{"nrt", "", "", 2},       // neither anchor known
		{"nrt", "nrt", "", 1},    // target region unknown
		{"nrt", "", "nrt", 1},    // caller region unknown
	}
	for _, c := range cases {
		if got := regionScore(c.region, c.a, c.b); got != c.want {
			t.Errorf("regionScore(%q, %q, %q) = %d; want %d", c.region, c.a, c.b, got, c.want)
		}
	}
}

// A direct public node in the caller's and target's own region is preferred
// over an older one on a third continent: both sit in tier 2, so the pick must
// break the tie by region affinity before uptime.
func TestPickRelaysRegionAffinityBeatsUptime(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	an := relayAnchors{aRegion: "nrt", bRegion: "nrt"}
	peers := []relayPeer{
		// The distant VPS is older and platform-identical, so only the region
		// affinity can keep it from winning the tier-2 tie.
		{Key: "fraOld", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: now,
			Candidates: []proto.Candidate{cand("host", "203.0.113.10", 1), cand("srflx", "203.0.113.10", 1)}},
		{Key: "nrtNew", Kinds: relayKind, Region: "nrt", Platform: "linux/amd64", Since: now.Add(time.Hour),
			Candidates: []proto.Candidate{cand("host", "203.0.113.11", 2), cand("srflx", "203.0.113.11", 2)}},
	}
	if got := pickRelays(peers, "", "", an, 10); !samePick(got, "nrtNew", "fraOld") {
		t.Fatalf("pick order = %v; want [nrtNew fraOld]", pickKeys(got))
	}
}

// Inside one tier, a relay in either the caller's or the target's region ranks
// above one in a third region, and the two matches tie-break by uptime.
func TestPickRelaysRegionAffinityOrder(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	an := relayAnchors{aRegion: "nrt", bRegion: "sin"}
	peers := []relayPeer{
		{Key: "nrt", Kinds: relayKind, Region: "nrt", Platform: "linux/amd64", Since: now.Add(2 * time.Minute),
			Candidates: []proto.Candidate{cand("host", "203.0.113.20", 1), cand("srflx", "203.0.113.20", 1)}},
		{Key: "sin", Kinds: relayKind, Region: "sin", Platform: "linux/amd64", Since: now.Add(time.Minute),
			Candidates: []proto.Candidate{cand("host", "203.0.113.21", 2), cand("srflx", "203.0.113.21", 2)}},
		// Oldest and in neither region: uptime alone would put it first, so it
		// must come last once region affinity leads the tie-break.
		{Key: "fra", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: now,
			Candidates: []proto.Candidate{cand("host", "203.0.113.22", 3), cand("srflx", "203.0.113.22", 3)}},
	}
	if got := pickRelays(peers, "", "", an, 10); !samePick(got, "sin", "nrt", "fra") {
		t.Fatalf("pick order = %v; want [sin nrt fra]", pickKeys(got))
	}
}

// A relay that is not a direct public node but sits in the caller's region
// (tier 3) beats one in an unrelated region (tier 4), even though neither is
// co-located or directly reachable at a public IP.
func TestPickRelaysRegionAffinityTier3(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// The target's region differs from the caller's: the caller's own region
	// must still be enough to lift a relay above the rest. Both endpoints are
	// cone-capable, so a srflx-only relay is reachable by both legs.
	an := relayAnchors{aRegion: "nrt", bRegion: "sin", aHasSrflx: true, bHasSrflx: true}
	peers := []relayPeer{
		// A linux node in a third region, older: it loses on neither platform
		// rank nor uptime, only on region.
		{Key: "far", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: now,
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.31", 1)}},
		{Key: "near", Kinds: relayKind, Region: "nrt", Platform: "darwin/arm64", Since: now.Add(time.Hour),
			Candidates: []proto.Candidate{cand("srflx", "192.0.2.32", 2)}},
	}
	if got := pickRelays(peers, "", "", an, 10); !samePick(got, "near", "far") {
		t.Fatalf("pick order = %v; want [near far]", pickKeys(got))
	}
}

// relayHello is a node hello that advertises the relay kind with one srflx
// candidate, as a direct-listener node does.
func relayHello(port int) proto.Msg {
	return proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: "ssh-ed25519 AAAARelay",
		Streams:    []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}}}
}

// PickRelays reads the room's online nodes and keeps only the eligible relays,
// excluding the caller and the target even when they advertise the kind.
func TestMeshPickRelays(t *testing.T) {
	f := newFixture(t)
	// The caller and the target are nodes too, and both advertise the relay
	// kind: only the exclusion keeps them out.
	connectHelloIP(t, f.m, f.cpu, relayHello(40001), "198.51.100.1")
	connectHelloIP(t, f.m, f.gpu, relayHello(40002), "203.0.113.9")

	norelay := newKey(t)
	if _, err := f.m.AddMember(f.room, norelay, "norelay", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectHelloIP(t, f.m, norelay, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams:    []string{proto.StreamSSH},
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.8", Port: 40004}}}, "")

	relayKey := newKey(t)
	if _, err := f.m.AddMember(f.room, relayKey, "relay", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectHelloIP(t, f.m, relayKey, relayHello(40003), "203.0.113.9")

	waitOnline(t, f.m, f.room, 4)

	// The caller presents its own srflx candidate (cone NAT), so it can punch
	// the cone-NAT relay and the relay is offered.
	callerCands := []proto.Candidate{{Type: "srflx", Host: "198.51.100.1", Port: 40001}}
	got := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", callerCands, 2)
	if len(got) != 1 || got[0].Key != relayKey || got[0].Name != "relay" {
		t.Fatalf("PickRelays = %+v; want only the relay node", got)
	}
	if got[0].HostKey != "ssh-ed25519 AAAARelay" || len(got[0].Candidates) != 1 {
		t.Fatalf("offer = %+v; want the relay's host key and candidates", got[0])
	}

	// A symmetric caller (no srflx of its own) cannot punch a cone-NAT relay:
	// the pick must be empty so the caller reports "no peer relay available"
	// instead of stalling on an unreachable relay.
	if got := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", nil, 2); len(got) != 0 {
		t.Fatalf("a symmetric caller was offered a cone-NAT relay: %+v", got)
	}
}

// TestPickRelaysLegReachability pins the both-legs reachability filter: a peer
// relay R is offered only when BOTH the caller -> R and the target -> R legs
// can reach it. A leg reaches R when R is co-located with it (same observed
// public IP or private LAN subnet), R sits on a direct public IP, or both that
// leg and R have an srflx candidate (the cone-to-cone hole punch). A leg
// without srflx (symmetric NAT) therefore drops every cone-NAT R it is not
// co-located with — the case that made the server signal an unreachable relay
// and stall the caller for seconds.
func TestPickRelaysLegReachability(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2, t3 := now, now.Add(time.Minute), now.Add(2*time.Minute)

	// A cone-NAT relay: srflx only, no host candidate that matches it (so it is
	// not a direct public IP node).
	coneNat := relayPeer{Key: "coneNat", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
		Candidates: []proto.Candidate{cand("srflx", "192.0.2.10", 1)}}
	// A direct public IP relay: one of its host candidates IS its srflx IP.
	public := relayPeer{Key: "public", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
		Candidates: []proto.Candidate{cand("host", "203.0.113.77", 6), cand("srflx", "203.0.113.77", 6)}}
	// Co-located with the caller by observed public IP, and cone-capable itself
	// (srflx), so a cone target can punch it.
	coA := relayPeer{Key: "coA", Kinds: relayKind, PublicIP: "198.51.100.1", Platform: "linux/amd64", Since: t1,
		Candidates: []proto.Candidate{cand("host", "192.168.1.77", 7), cand("srflx", "198.51.100.1", 7)}}
	// Co-located with the caller by LAN subnet, host candidate only.
	lanA := relayPeer{Key: "lanA", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
		Candidates: []proto.Candidate{cand("host", "192.168.1.78", 8)}}
	// Co-located with the target by observed public IP, cone-capable itself.
	coB := relayPeer{Key: "coB", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t1,
		Candidates: []proto.Candidate{cand("host", "10.0.0.78", 9), cand("srflx", "203.0.113.9", 9)}}
	// Co-located with the target by observed public IP but NOT cone-capable: a
	// cone caller cannot punch it (its only addresses are R's private ones).
	coBNoSrflx := relayPeer{Key: "coBNoSrflx", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t2,
		Candidates: []proto.Candidate{cand("host", "10.0.0.79", 10)}}
	// Co-located with the target's LAN subnet only.
	lanB := relayPeer{Key: "lanB", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
		Candidates: []proto.Candidate{cand("host", "10.0.0.80", 11)}}

	// A symmetric caller: it has no srflx of its own. Its LAN and observed
	// public IP anchors are still known.
	anASymConeB := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		bPublic: "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
		bHasSrflx: true,
	}
	// The mirror: a cone caller, a symmetric target.
	anAConeBSym := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
	}
	// Both symmetric; the caller and the target are on different LAN subnets,
	// so only a relay on BOTH subnets is co-located with both legs.
	anBothSym := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		bPublic: "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
	}
	// Both cone-capable.
	anBothCone := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
		bHasSrflx: true,
	}

	cases := []struct {
		name  string
		an    relayAnchors
		peers []relayPeer
		want  []string
	}{
		{
			// engineer-tunn-sh -> laptop/tinybox in prod: the caller cannot
			// punch a cone-NAT relay, so only a relay it can reach survives.
			name:  "symmetric caller, cone target",
			an:    anASymConeB,
			peers: []relayPeer{coneNat, public, coA, lanB, coBNoSrflx},
			want:  []string{"coA", "public"},
		},
		{
			// laptop/tinybox -> engineer-tunn-sh in prod: the cone caller can
			// reach a cone relay, but the symmetric target cannot.
			name:  "cone caller, symmetric target",
			an:    anAConeBSym,
			peers: []relayPeer{coneNat, public, coB, lanA, coBNoSrflx},
			want:  []string{"coB", "public"},
		},
		{
			// Both symmetric: only a direct public relay or one co-located with
			// BOTH legs is reachable (lanAOnly shares just the caller's subnet,
			// lanBOnly just the target's).
			name: "both symmetric",
			an:   anBothSym,
			peers: []relayPeer{coneNat, public, lanA, lanB,
				{Key: "lanBoth", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
					Candidates: []proto.Candidate{cand("host", "192.168.1.77", 12), cand("host", "10.0.0.77", 12)}}},
			want: []string{"lanBoth", "public"},
		},
		{
			// Both cone-capable: the existing ranking and filtering stand.
			name:  "both cone",
			an:    anBothCone,
			peers: []relayPeer{coneNat, public, coA, lanB},
			want:  []string{"coA", "public", "coneNat"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pickRelays(c.peers, "", "", c.an, 10)
			if !samePick(got, c.want...) {
				t.Fatalf("pick = %v; want %v", pickKeys(got), c.want)
			}
		})
	}
}
