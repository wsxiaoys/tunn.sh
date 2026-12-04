package server

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/internal/store"
	"tunn.sh/internal/web"
)

// Cross-edge presence through two server instances: a node held by edge A is
// online in `info` and in the browser's room snapshot on edge B, host key
// included, exactly as it would be on A. The header's online count and the
// node's uptime cell render identically on both edges.
func TestCrossEdgePresenceInInfoAndSnapshot(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newRedisServer(t, mr, freeEdgeAddr(t)), newRedisServer(t, mr, freeEdgeAddr(t))
	waitFor(t, "both edges subscribed", func() bool { return mr.PubSubNumSub("tunn:events")["tunn:events"] == 2 })

	admin, gpu := testKey(t), testKey(t)
	room, err := a.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mesh.AddMember(room.ID, gpu, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, a, gpu)
	waitFor(t, "B shows A's node", func() bool { return len(b.Mesh.Online(room.ID)) == 1 })

	room, _, _ = b.Mesh.Store.Room(room.ID)
	me, _ := room.MemberByKey(admin)
	for name, s := range map[string]*Server{"A": a, "B": b} {
		var out bytes.Buffer
		s.writeInfo(&out, room, me, s.Mesh.Online(room.ID))
		want := "room " + room.ID + " · you are " + me.Name + " (1/1 online)\n\ngpu   linux/amd64   up <1m      ssh tunn.sh+gpu\n"
		if out.String() != want {
			t.Errorf("info on %s:\n%s\nwant:\n%s", name, out.String(), want)
		}
		snap := web.RoomView(room, me, s.Mesh.Online(room.ID), "tunn.sh")
		if len(snap.Nodes) != 1 || !snap.Nodes[0].Online || snap.Nodes[0].HostKey != fakeNodeHostKey ||
			snap.Nodes[0].Platform != "linux/amd64" || len(snap.Nodes[0].Streams) != 1 {
			t.Errorf("browser snapshot on %s = %+v", name, snap.Nodes)
		}
	}
}

// `info` surfaces the lease region for a node held on another edge, exactly
// as it does for one on the caller's own edge; a node whose edge reports no
// region renders without one. The browser snapshot still carries no relay
// identity — no region, no edge id — so the web view cannot be used to count
// nodes per relay.
func TestCrossEdgeInfoShowsRegionAndSnapshotHidesRelayIdentity(t *testing.T) {
	mr := miniredis.RunT(t)
	a := newRedisServerIn(t, mr, freeEdgeAddr(t), "sjc")
	b := newRedisServerIn(t, mr, freeEdgeAddr(t), "")
	waitFor(t, "both edges subscribed", func() bool { return mr.PubSubNumSub("tunn:events")["tunn:events"] == 2 })

	admin, gpu, mac := testKey(t), testKey(t), testKey(t)
	room, err := a.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"gpu": gpu, "mac": mac} {
		if _, err := a.Mesh.AddMember(room.ID, key, name, store.Access{Node: true}); err != nil {
			t.Fatal(err)
		}
	}
	connectFakeNode(t, a, gpu) // held by a, in sjc
	connectFakeNode(t, b, mac) // held by b, no region
	for _, s := range []*Server{a, b} {
		waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })
	}
	room, _, _ = b.Mesh.Store.Room(room.ID)
	me, _ := room.MemberByKey(admin)
	for name, s := range map[string]*Server{"A": a, "B": b} {
		var out bytes.Buffer
		s.writeInfo(&out, room, me, s.Mesh.Online(room.ID))
		want := "room " + room.ID + " · you are " + me.Name + " (2/2 online)\n\n" +
			"gpu   linux/amd64   sjc · up <1m      ssh tunn.sh+gpu\n\n" +
			"mac   linux/amd64   up <1m            ssh tunn.sh+mac\n"
		if out.String() != want {
			t.Errorf("info on %s:\n%s\nwant:\n%s", name, out.String(), want)
		}
		// The snapshot lists both nodes online but carries no relay identity:
		// telling edges apart would let a member count how many relay in a
		// region.
		snap := web.RoomView(room, me, s.Mesh.Online(room.ID), "tunn.sh")
		online := map[string]bool{}
		for _, n := range snap.Nodes {
			online[n.Name] = n.Online
		}
		if len(online) != 2 || !online["gpu"] || !online["mac"] {
			t.Fatalf("browser snapshot on %s = %+v; want gpu and mac online", name, snap.Nodes)
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(`"region"`)) || bytes.Contains(raw, []byte(`"edge_id"`)) {
			t.Errorf("browser snapshot on %s carries relay identity: %s", name, raw)
		}
	}
}
