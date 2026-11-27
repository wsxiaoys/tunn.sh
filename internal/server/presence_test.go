package server

import (
	"bytes"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/internal/store"
	"tunn.sh/internal/web"
)

// Cross-edge presence through two server instances: a node held by edge A is
// online in `info` and in the browser's room snapshot on edge B, host key
// included, exactly as it would be on A (M10-D8, BACKLOG "Cross-edge
// presence"). info's format is unchanged.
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
		want := "room " + room.ID + " · you are " + me.Name + "\n\ngpu   linux/amd64      ssh tunn.sh+gpu\n"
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
