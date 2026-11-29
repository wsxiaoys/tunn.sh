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
func TestPickRelays(t *testing.T) {
	relayKind := []string{proto.StreamSSH, proto.StreamRelay}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2, t3 := now, now.Add(time.Minute), now.Add(2*time.Minute)

	an := relayAnchors{
		aPublic: "198.51.100.1",
		aAddrs:  hostAddrs("198.51.100.1", []proto.Candidate{cand("host", "192.168.1.10", 1)}),
		bPublic: "203.0.113.9",
		bAddrs:  hostAddrs("203.0.113.9", []proto.Candidate{cand("host", "10.0.0.5", 1)}),
		bRegion: "fra",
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

	got := f.m.PickRelays(f.room, f.cpu, f.gpu, "", nil, 2)
	if len(got) != 1 || got[0].Key != relayKey || got[0].Name != "relay" {
		t.Fatalf("PickRelays = %+v; want only the relay node", got)
	}
	if got[0].HostKey != "ssh-ed25519 AAAARelay" || len(got[0].Candidates) != 1 {
		t.Fatalf("offer = %+v; want the relay's host key and candidates", got[0])
	}
}
