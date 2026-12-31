package mesh

import (
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// cand is a candidate shorthand.
func cand(typ, host string, port int) link.Candidate {
	return link.Candidate{Type: typ, Host: host, Port: port}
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
	t.Parallel()
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2, t3 := now, now.Add(time.Minute), now.Add(2*time.Minute)

	an := relayAnchors{
		aPublic:   "198.51.100.1",
		aAddrs:    hostAddrs("198.51.100.1", []link.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9",
		bAddrs:    hostAddrs("203.0.113.9", []link.Candidate{cand("host", "10.0.0.5", 1)}),
		bRegion:   "fra",
		bHasSrflx: true,
	}
	peers := []relayPeer{
		{Key: "a", Kinds: relayKind, Candidates: []link.Candidate{cand("srflx", "192.0.2.1", 1)}},
		{Key: "b", Kinds: relayKind, Candidates: []link.Candidate{cand("srflx", "192.0.2.2", 2)}},
		{Key: "norelay", Kinds: []string{proto.StreamSSH}, Candidates: []link.Candidate{cand("srflx", "192.0.2.3", 3)}},

		{Key: "colocated", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t1,
			Candidates: []link.Candidate{cand("srflx", "192.0.2.4", 4)}},
		{Key: "lan", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
			Candidates: []link.Candidate{cand("host", "192.168.1.55", 5), cand("srflx", "192.0.2.5", 5)}},
		{Key: "direct", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
			Candidates: []link.Candidate{cand("host", "203.0.113.77", 6), cand("srflx", "203.0.113.77", 6)}},
		{Key: "region", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: t1,
			Candidates: []link.Candidate{cand("srflx", "192.0.2.6", 7)}},
		{Key: "farOld", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
			Candidates: []link.Candidate{cand("srflx", "192.0.2.7", 8)}},
		{Key: "farNew", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
			Candidates: []link.Candidate{cand("srflx", "192.0.2.8", 9)}},
		{Key: "farDarwin", Kinds: relayKind, Platform: "darwin/arm64", Since: now,
			Candidates: []link.Candidate{cand("srflx", "192.0.2.9", 10)}},
	}

	got := pickRelays(peers, "a", "b", an, 10, nil)
	want := []string{"colocated", "lan", "direct", "region", "farOld", "farNew", "farDarwin"}
	if !samePick(got, want...) {
		t.Fatalf("pick order = %v; want %v", pickKeys(got), want)
	}

	if got := pickRelays(peers, "a", "b", an, 2, nil); !samePick(got, "colocated", "lan") {
		t.Fatalf("top-2 = %v; want [colocated lan]", pickKeys(got))
	}

	// A node with no srflx and no co-location is unpickable (it could not be
	// reached to relay through).
	lonely := relayPeer{Key: "lonely", Kinds: relayKind, Candidates: []link.Candidate{cand("host", "10.9.9.9", 1)}}
	if got := pickRelays([]relayPeer{lonely}, "", "", an, 10, nil); len(got) != 0 {
		t.Fatalf("an unreachable node was picked: %+v", got)
	}
}

// regionScore orders a relay's region against the caller's and the target's
// edge regions: 0 when the relay sits in both known regions, 1 when it sits in
// one of them, 2 otherwise (unknown region, no anchor, or a third region).
func TestRegionScore(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	an := relayAnchors{aRegion: "nrt", bRegion: "nrt"}
	peers := []relayPeer{
		// The distant VPS is older and platform-identical, so only the region
		// affinity can keep it from winning the tier-2 tie.
		{Key: "fraOld", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: now,
			Candidates: []link.Candidate{cand("host", "203.0.113.10", 1), cand("srflx", "203.0.113.10", 1)}},
		{Key: "nrtNew", Kinds: relayKind, Region: "nrt", Platform: "linux/amd64", Since: now.Add(time.Hour),
			Candidates: []link.Candidate{cand("host", "203.0.113.11", 2), cand("srflx", "203.0.113.11", 2)}},
	}
	if got := pickRelays(peers, "", "", an, 10, nil); !samePick(got, "nrtNew", "fraOld") {
		t.Fatalf("pick order = %v; want [nrtNew fraOld]", pickKeys(got))
	}
}

// Inside one tier, a relay in either the caller's or the target's region ranks
// above one in a third region, and the two matches tie-break by uptime.
func TestPickRelaysRegionAffinityOrder(t *testing.T) {
	t.Parallel()
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	an := relayAnchors{aRegion: "nrt", bRegion: "sin"}
	peers := []relayPeer{
		{Key: "nrt", Kinds: relayKind, Region: "nrt", Platform: "linux/amd64", Since: now.Add(2 * time.Minute),
			Candidates: []link.Candidate{cand("host", "203.0.113.20", 1), cand("srflx", "203.0.113.20", 1)}},
		{Key: "sin", Kinds: relayKind, Region: "sin", Platform: "linux/amd64", Since: now.Add(time.Minute),
			Candidates: []link.Candidate{cand("host", "203.0.113.21", 2), cand("srflx", "203.0.113.21", 2)}},
		// Oldest and in neither region: uptime alone would put it first, so it
		// must come last once region affinity leads the tie-break.
		{Key: "fra", Kinds: relayKind, Region: "fra", Platform: "linux/amd64", Since: now,
			Candidates: []link.Candidate{cand("host", "203.0.113.22", 3), cand("srflx", "203.0.113.22", 3)}},
	}
	if got := pickRelays(peers, "", "", an, 10, nil); !samePick(got, "sin", "nrt", "fra") {
		t.Fatalf("pick order = %v; want [sin nrt fra]", pickKeys(got))
	}
}

// A relay that is not a direct public node but sits in the caller's region
// (tier 3) beats one in an unrelated region (tier 4), even though neither is
// co-located or directly reachable at a public IP.
func TestPickRelaysRegionAffinityTier3(t *testing.T) {
	t.Parallel()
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
			Candidates: []link.Candidate{cand("srflx", "192.0.2.31", 1)}},
		{Key: "near", Kinds: relayKind, Region: "nrt", Platform: "darwin/arm64", Since: now.Add(time.Hour),
			Candidates: []link.Candidate{cand("srflx", "192.0.2.32", 2)}},
	}
	if got := pickRelays(peers, "", "", an, 10, nil); !samePick(got, "near", "far") {
		t.Fatalf("pick order = %v; want [near far]", pickKeys(got))
	}
}

// relayHello is a node hello that advertises the relay kind with one srflx
// candidate, as a direct-listener node does.
func relayHello(port int) proto.Msg {
	return proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: "ssh-ed25519 AAAARelay",
		Streams:    []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}}}
}

// PickRelays reads the room's online nodes and keeps only the eligible relays,
// excluding the caller and the target even when they advertise the kind.
func TestMeshPickRelays(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// The caller and the target are nodes too, and both advertise the relay
	// kind: only the exclusion keeps them out.
	connectHelloIP(t, f.m, f.cpu, relayHello(40001), "198.51.100.1")
	connectHelloIP(t, f.m, f.gpu, relayHello(40002), "203.0.113.9")

	norelay := newKey(t)
	if _, err := f.m.AddNode(f.room, norelay, "norelay"); err != nil {
		t.Fatal(err)
	}
	connectHelloIP(t, f.m, norelay, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams:    []string{proto.StreamSSH},
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.8", Port: 40004}}}, "")

	relayKey := newKey(t)
	if _, err := f.m.AddNode(f.room, relayKey, "relay"); err != nil {
		t.Fatal(err)
	}
	connectHelloIP(t, f.m, relayKey, relayHello(40003), "203.0.113.9")

	waitOnline(t, f.m, f.room, 4)

	// The caller presents its own srflx candidate (cone NAT), so it can punch
	// the cone-NAT relay and the relay is offered.
	callerCands := []link.Candidate{{Type: "srflx", Host: "198.51.100.1", Port: 40001}}
	got := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", callerCands, 2, nil)
	if len(got) != 1 || got[0].Key != relayKey || got[0].Name != "relay" {
		t.Fatalf("PickRelays = %+v; want only the relay node", got)
	}
	if got[0].HostKey != "ssh-ed25519 AAAARelay" || len(got[0].Candidates) != 1 {
		t.Fatalf("offer = %+v; want the relay's host key and candidates", got[0])
	}

	// A symmetric caller (no srflx of its own) cannot punch a cone-NAT relay:
	// the pick must be empty so the caller reports "no peer relay available"
	// instead of stalling on an unreachable relay.
	if got := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", nil, 2, nil); len(got) != 0 {
		t.Fatalf("a symmetric caller was offered a cone-NAT relay: %+v", got)
	}
}

// TestPickRelaysSkipsEmptyCandidates pins the regression where a peer-relay
// node with zero dialable candidates (for example after cleanCandidates strips
// unusable loopback addresses) was still offered because its observed PublicIP
// matched the caller/target on loopback, stalling the caller's peer-relay
// window on 0 dials.
func TestPickRelaysSkipsEmptyCandidates(t *testing.T) {
	t.Parallel()
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	peers := []relayPeer{
		{Key: "empty", Kinds: relayKind, PublicIP: "127.0.0.1", Since: now},
	}
	an := relayAnchors{
		aPublic: "127.0.0.1",
		bPublic: "127.0.0.1",
		aAddrs:  hostAddrs("127.0.0.1", nil),
		bAddrs:  hostAddrs("127.0.0.1", nil),
	}
	if got := pickRelays(peers, "caller", "target", an, 2, nil); len(got) != 0 {
		t.Fatalf("pickRelays offered a relay with 0 candidates: %+v", got)
	}
}

// TestPickRelaysLegReachability pins the both-legs reachability filter: a peer
// relay R is offered only when BOTH the caller -> R and the target -> R legs
// can reach it. A leg reaches R when R is on that leg's private LAN subnet (or
// the same host via loopback), R sits on a direct public IP, or both that leg
// and R have an srflx candidate (the cone-to-cone hole punch). A shared
// observed public IP is NOT reachability: hosts behind one NAT (sandboxes,
// CGNAT, cloud NAT gateways) share an egress IP without being mutually
// reachable, so a leg without srflx (symmetric NAT) drops every cone-NAT R it
// shares no LAN/loopback with — the false positive that made the server signal
// an unreachable relay and stall the caller for seconds. Shared PublicIP still
// ranks two reachable cone legs Tier 1.
func TestPickRelaysLegReachability(t *testing.T) {
	t.Parallel()
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2, t3 := now, now.Add(time.Minute), now.Add(2*time.Minute)

	// A cone-NAT relay: srflx only, no host candidate that matches it (so it is
	// not a direct public IP node).
	coneNat := relayPeer{Key: "coneNat", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
		Candidates: []link.Candidate{cand("srflx", "192.0.2.10", 1)}}
	// A direct public IP relay: one of its host candidates IS its srflx IP.
	public := relayPeer{Key: "public", Kinds: relayKind, Platform: "linux/amd64", Since: t3,
		Candidates: []link.Candidate{cand("host", "203.0.113.77", 6), cand("srflx", "203.0.113.77", 6)}}
	// Co-located with the caller by observed public IP, and cone-capable itself
	// (srflx), so a cone target can punch it.
	coA := relayPeer{Key: "coA", Kinds: relayKind, PublicIP: "198.51.100.1", Platform: "linux/amd64", Since: t1,
		Candidates: []link.Candidate{cand("host", "192.168.1.77", 7), cand("srflx", "198.51.100.1", 7)}}
	// Co-located with the caller by LAN subnet, host candidate only.
	lanA := relayPeer{Key: "lanA", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
		Candidates: []link.Candidate{cand("host", "192.168.1.78", 8)}}
	// Co-located with the target by observed public IP, cone-capable itself.
	coB := relayPeer{Key: "coB", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t1,
		Candidates: []link.Candidate{cand("host", "10.0.0.78", 9), cand("srflx", "203.0.113.9", 9)}}
	// Co-located with the target by observed public IP but NOT cone-capable: a
	// cone caller cannot punch it (its only addresses are R's private ones).
	coBNoSrflx := relayPeer{Key: "coBNoSrflx", Kinds: relayKind, PublicIP: "203.0.113.9", Platform: "linux/amd64", Since: t2,
		Candidates: []link.Candidate{cand("host", "10.0.0.79", 10)}}
	// Co-located with the target's LAN subnet only.
	lanB := relayPeer{Key: "lanB", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
		Candidates: []link.Candidate{cand("host", "10.0.0.80", 11)}}

	// A symmetric caller: it has no srflx of its own. Its LAN and observed
	// public IP anchors are still known.
	anASymConeB := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []link.Candidate{cand("host", "192.168.1.10", 1)}),
		bPublic: "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []link.Candidate{cand("host", "10.0.0.5", 1)}),
		bHasSrflx: true,
	}
	// The mirror: a cone caller, a symmetric target.
	anAConeBSym := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []link.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []link.Candidate{cand("host", "10.0.0.5", 1)}),
	}
	// Both symmetric; the caller and the target are on different LAN subnets,
	// so only a relay on BOTH subnets is co-located with both legs.
	anBothSym := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []link.Candidate{cand("host", "192.168.1.10", 1)}),
		bPublic: "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []link.Candidate{cand("host", "10.0.0.5", 1)}),
	}
	// Both cone-capable.
	anBothCone := relayAnchors{
		aPublic: "198.51.100.1", aAddrs: hostAddrs("198.51.100.1", []link.Candidate{cand("host", "192.168.1.10", 1)}),
		aHasSrflx: true,
		bPublic:   "203.0.113.9", bAddrs: hostAddrs("203.0.113.9", []link.Candidate{cand("host", "10.0.0.5", 1)}),
		bHasSrflx: true,
	}

	// The prod repro: a symmetric leg (a microsandbox VM on 172.16.0.6) and a
	// cone leg (a host on 192.168.4.24) share one egress public IP
	// (98.35.218.108) but sit on different private subnets with no NAT
	// hairpinning. Sharing the public IP must NOT make a cone-NAT relay
	// reachable by the symmetric leg; only its LAN or a direct public IP may.
	anSymEgress := relayAnchors{
		aPublic: "98.35.218.108", aAddrs: hostAddrs("98.35.218.108", []link.Candidate{cand("host", "172.16.0.6", 1)}),
		bPublic: "16.5.200.33", bAddrs: hostAddrs("16.5.200.33", []link.Candidate{cand("host", "192.168.4.24", 1)}),
		bHasSrflx: true,
	}
	// Same shared egress, but now the caller leg is cone-capable too: the
	// shared public IP is a Tier-1 ranking signal for two reachable cone legs.
	anBothConeEgress := relayAnchors{
		aPublic: "98.35.218.108", aAddrs: hostAddrs("98.35.218.108", []link.Candidate{cand("host", "172.16.0.6", 1)}),
		aHasSrflx: true,
		bPublic:   "16.5.200.33", bAddrs: hostAddrs("16.5.200.33", []link.Candidate{cand("host", "192.168.4.24", 1)}),
		bHasSrflx: true,
	}
	// Both legs share only loopback (same host) and no public IP is known.
	anLoopback := relayAnchors{
		aAddrs: hostAddrs("", []link.Candidate{cand("host", "127.0.0.1", 1)}),
		bAddrs: hostAddrs("", []link.Candidate{cand("host", "127.0.0.1", 2)}),
	}
	// A cone-NAT relay behind the shared egress IP (tinybox): a host on a
	// different private subnet plus an srflx on the shared public IP.
	egressCone := relayPeer{Key: "egressCone", Kinds: relayKind, PublicIP: "98.35.218.108", Platform: "linux/amd64", Since: t3,
		Candidates: []link.Candidate{cand("host", "192.168.4.24", 4), cand("srflx", "98.35.218.108", 4)}}
	// A relay on the symmetric leg's own private subnet, cone-capable (srflx)
	// so the other, cone leg can still punch it.
	lanSym := relayPeer{Key: "lanSym", Kinds: relayKind, Platform: "linux/amd64", Since: t2,
		Candidates: []link.Candidate{cand("host", "172.16.0.7", 5), cand("srflx", "98.35.218.108", 5)}}
	// A relay that shares only loopback with both legs (the same host).
	loopback := relayPeer{Key: "loopback", Kinds: relayKind, Platform: "linux/amd64", Since: t1,
		Candidates: []link.Candidate{cand("host", "127.0.0.1", 3)}}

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
					Candidates: []link.Candidate{cand("host", "192.168.1.77", 12), cand("host", "10.0.0.77", 12)}}},
			want: []string{"lanBoth", "public"},
		},
		{
			// Both cone-capable: the existing ranking and filtering stand.
			name:  "both cone",
			an:    anBothCone,
			peers: []relayPeer{coneNat, public, coA, lanB},
			want:  []string{"coA", "public", "coneNat"},
		},
		{
			// Prod repro: the symmetric leg shares only the egress PublicIP
			// with a cone-NAT relay on a different private subnet, so the
			// relay must be filtered out — the false positive that stalled the
			// caller. The direct public node is still offered.
			name:  "symmetric leg, cone relay sharing only the egress public IP",
			an:    anSymEgress,
			peers: []relayPeer{egressCone, public},
			want:  []string{"public"},
		},
		{
			// A relay on the symmetric leg's own private subnet is reachable
			// (with srflx so the other, cone leg can punch it).
			name:  "symmetric leg, relay on its LAN subnet",
			an:    anSymEgress,
			peers: []relayPeer{lanSym, egressCone},
			want:  []string{"lanSym"},
		},
		{
			// Both legs cone-capable: the shared egress PublicIP still ranks
			// the relay Tier 1, ahead of a direct public node.
			name:  "both cone, cone relay sharing the egress public IP ranked tier 1",
			an:    anBothConeEgress,
			peers: []relayPeer{public, egressCone},
			want:  []string{"egressCone", "public"},
		},
		{
			// Same host: loopback stays reachable even by symmetric legs.
			name:  "loopback is reachable by symmetric legs",
			an:    anLoopback,
			peers: []relayPeer{loopback, coneNat},
			want:  []string{"loopback"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pickRelays(c.peers, "", "", c.an, 10, nil)
			if !samePick(got, c.want...) {
				t.Fatalf("pick = %v; want %v", pickKeys(got), c.want)
			}
		})
	}
}

func TestRelayAnchorsPublicFilter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.m.region = "hkg"

	connectHello(t, f.m, f.gpu, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{
			{Type: "host", Host: "10.0.0.5", Port: 40001},
			{Type: "host", Host: "192.168.1.5", Port: 40001},
			{Type: "host", Host: "127.0.0.1", Port: 40001},
			{Type: "host", Host: "169.254.1.1", Port: 40001},
			{Type: "host", Host: "198.18.0.1", Port: 40001},
			{Type: "srflx", Host: "198.19.255.254", Port: 40001},
			{Type: "host", Host: "2001:db8::99%eth0", Port: 40001},
			{Type: "host", Host: "203.0.113.5", Port: 40001},
			{Type: "srflx", Host: "198.51.100.5", Port: 40002},
		},
	})
	waitOnline(t, f.m, f.room, 1)

	callerCands := []link.Candidate{
		{Type: "host", Host: "172.16.0.9", Port: 51000},
		{Type: "host", Host: "::1", Port: 51000},
		{Type: "host", Host: "fe80::1", Port: 51000},
		{Type: "host", Host: "fc00::1", Port: 51000},
		{Type: "host", Host: "0.0.0.0", Port: 51000},
		{Type: "host", Host: "100.64.0.1", Port: 51000},
		{Type: "host", Host: "198.18.0.1", Port: 51000},
		{Type: "srflx", Host: "198.19.255.254", Port: 51000},
		{Type: "srflx", Host: "::ffff:198.18.0.1", Port: 51000},
		{Type: "host", Host: "2001:db8::2%eth0", Port: 51000},
		{Type: "srflx", Host: "2001:db8::2%eth0", Port: 51000},
		{Type: "host", Host: "::ffff:1.2.3.5%eth0", Port: 51000},
		{Type: "host", Host: "not-an-ip", Port: 51000},
		{Type: "srflx", Host: "1.2.3.4", Port: 51001},
		{Type: "host", Host: "2001:db8::1", Port: 51002},
	}

	got := f.m.RelayAnchors(f.room, f.gpu, "::ffff:1.2.3.4", callerCands)
	if got.Caller.PublicIP != "1.2.3.4" || got.Caller.Region != "hkg" {
		t.Fatalf("Caller = %+v, want PublicIP=1.2.3.4 Region=hkg", got.Caller)
	}
	wantCaller := []link.Candidate{
		{Type: "srflx", Host: "1.2.3.4", Port: 51001},
		{Type: "host", Host: "2001:db8::1", Port: 51002},
	}
	if len(got.Caller.Candidates) != len(wantCaller) ||
		got.Caller.Candidates[0] != wantCaller[0] ||
		got.Caller.Candidates[1] != wantCaller[1] {
		t.Fatalf("Caller.Candidates = %+v, want %+v", got.Caller.Candidates, wantCaller)
	}
	if got.Callee.Region != "" {
		t.Fatalf("Callee.Region = %q, want empty on local directory", got.Callee.Region)
	}
	wantCallee := []link.Candidate{
		{Type: "host", Host: "203.0.113.5", Port: 40001},
		{Type: "srflx", Host: "198.51.100.5", Port: 40002},
	}
	if len(got.Callee.Candidates) != len(wantCallee) ||
		got.Callee.Candidates[0] != wantCallee[0] ||
		got.Callee.Candidates[1] != wantCallee[1] {
		t.Fatalf("Callee.Candidates = %+v, want %+v", got.Callee.Candidates, wantCallee)
	}

	// Empty candidates must return a non-nil empty slice for JSON [].
	empty := f.m.RelayAnchors(f.room, "missing-key", "", nil)
	if empty.Caller.Candidates == nil || len(empty.Caller.Candidates) != 0 {
		t.Fatalf("empty Caller.Candidates = %#v, want non-nil empty slice", empty.Caller.Candidates)
	}
	if empty.Callee.Candidates == nil || len(empty.Callee.Candidates) != 0 {
		t.Fatalf("empty Callee.Candidates = %#v, want non-nil empty slice", empty.Callee.Candidates)
	}
}

func TestPickRelaysExcludePromotesThirdBeforeCap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	connectHelloIP(t, f.m, f.cpu, relayHello(40001), "198.51.100.1")
	connectHelloIP(t, f.m, f.gpu, relayHello(40002), "203.0.113.9")

	r1Key, r2Key, r3Key := newKey(t), newKey(t), newKey(t)
	for _, item := range []struct {
		key  string
		name string
		port int
	}{
		{r1Key, "relay-1", 40011},
		{r2Key, "relay-2", 40012},
		{r3Key, "relay-3", 40013},
	} {
		if _, err := f.m.AddNode(f.room, item.key, item.name); err != nil {
			t.Fatal(err)
		}
		connectHelloIP(t, f.m, item.key, relayHello(item.port), "203.0.113.9")
	}
	waitOnline(t, f.m, f.room, 5)

	callerCands := []link.Candidate{{Type: "srflx", Host: "198.51.100.1", Port: 40001}}

	top2 := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", callerCands, 2, nil)
	if len(top2) != 2 {
		t.Fatalf("top2 = %+v, want 2 relays", top2)
	}

	// Exclude the top 2 (with whitespace and different case) -> 3rd relay is promoted.
	_, exSet := NormalizeRelayExclude([]string{
		" " + top2[0].Name + " ",
		"RELAY-" + top2[1].Name[len("relay-"):],
	}, 32, 128)
	promoted := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", callerCands, 2, exSet)
	if len(promoted) != 1 {
		t.Fatalf("promoted = %+v, want 1 remaining relay", promoted)
	}
	if promoted[0].Name == top2[0].Name || promoted[0].Name == top2[1].Name {
		t.Fatalf("promoted relay %q was in excluded set [%q, %q]", promoted[0].Name, top2[0].Name, top2[1].Name)
	}
}

func TestNormalizeRelayExclude(t *testing.T) {
	t.Parallel()

	names, set := NormalizeRelayExclude([]string{
		"", "   ", " Relay-A ", "relay-a", "RELAY-A", "Relay-B", "too-long-name", "Relay-C",
	}, 2, 8)
	if len(names) != 2 || names[0] != "Relay-A" || names[1] != "Relay-B" {
		t.Fatalf("names = %v, want [Relay-A Relay-B]", names)
	}
	if len(set) != 2 {
		t.Fatalf("set = %v, want 2 keys", set)
	}
	if _, ok := set["relay-a"]; !ok {
		t.Fatalf("set missing lowercase relay-a: %v", set)
	}
	if _, ok := set["relay-b"]; !ok {
		t.Fatalf("set missing lowercase relay-b: %v", set)
	}
	if n, s := NormalizeRelayExclude([]string{"", "  "}, 32, 128); n != nil || s != nil {
		t.Fatalf("all-blank NormalizeRelayExclude = (%v, %v), want (nil, nil)", n, s)
	}
}

// TestPickRelaysExcludesPunchOnlyNodes verifies that a node advertising
// StreamPunch without StreamRelay (matching --peer-relay=false) is never
// selected as an in-room peer relay R, even when it has a direct public IP.
func TestPickRelaysExcludesPunchOnlyNodes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	an := relayAnchors{
		aPublic:   "198.51.100.1",
		aAddrs:    hostAddrs("198.51.100.1", nil),
		aHasSrflx: true,
		bPublic:   "203.0.113.9",
		bAddrs:    hostAddrs("203.0.113.9", nil),
		bHasSrflx: true,
	}
	peers := []relayPeer{
		{
			Key:      "no-relay-public",
			Name:     "no-relay-public",
			Kinds:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
			Platform: "linux/amd64",
			Since:    now,
			Candidates: []link.Candidate{
				cand("host", "203.0.113.50", 40001),
				cand("srflx", "203.0.113.50", 40001),
			},
		},
		{
			Key:      "eligible-relay",
			Name:     "eligible-relay",
			Kinds:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamRelay, proto.StreamDiag},
			Platform: "linux/amd64",
			Since:    now.Add(time.Minute),
			Candidates: []link.Candidate{
				cand("srflx", "192.0.2.10", 40002),
			},
		},
	}
	if got := pickRelays(peers, "caller", "target", an, 10, nil); !samePick(got, "eligible-relay") {
		t.Fatalf("pickRelays = %v; want only [eligible-relay]", pickKeys(got))
	}

	// Also exercise Mesh.PickRelays end-to-end with only a punch-only peer.
	f := newFixture(t)
	connectHelloIP(t, f.m, f.cpu, relayHello(40001), "198.51.100.1")
	connectHelloIP(t, f.m, f.gpu, proto.Msg{
		Type:       proto.TypeHello,
		Platform:   "linux/amd64",
		HostKey:    "ssh-ed25519 AAAATarget",
		Streams:    []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
		Candidates: []link.Candidate{cand("srflx", "203.0.113.9", 40002)},
	}, "203.0.113.9")

	noRelayKey := newKey(t)
	if _, err := f.m.AddNode(f.room, noRelayKey, "no-relay-peer"); err != nil {
		t.Fatal(err)
	}
	connectHelloIP(t, f.m, noRelayKey, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		HostKey:  "ssh-ed25519 AAAANoRelay",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
		Candidates: []link.Candidate{
			cand("host", "203.0.113.50", 40003),
			cand("srflx", "203.0.113.50", 40003),
		},
	}, "203.0.113.50")
	waitOnline(t, f.m, f.room, 3)

	callerCands := []link.Candidate{cand("srflx", "198.51.100.1", 40001)}
	if got := f.m.PickRelays(f.room, f.cpu, f.gpu, "198.51.100.1", callerCands, 2, nil); len(got) != 0 {
		t.Fatalf("Mesh.PickRelays selected --peer-relay=false node: %+v", got)
	}
}
