package mesh

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func TestLocalDirectoryAgentsParity(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	admin := newKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)
	nodeKey := newKey(t)
	if _, err := m.AddMember(room.ID, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	var roomNotified atomic.Int64
	m.OnRoomChanged(func(roomID string) {
		if roomID == room.ID {
			roomNotified.Add(1)
		}
	})

	fn := connectNode(t, m, nodeKey)
	waitFor(t, "online", func() bool { return len(m.Online(room.ID)) == 1 })

	w := m.Watch()
	beforeNotify := roomNotified.Load()
	want := []proto.Agent{{Tab: "t1", Title: "build", Harness: "claude", State: "working", Since: "2026-12-04T12:00:00Z"}}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 2, Agents: want}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("Mesh.Watch() did not wake on TypeAgents")
	}
	if roomNotified.Load() <= beforeNotify {
		t.Fatal("OnRoomChanged was not called on TypeAgents")
	}
	got := m.Agents([]string{nodeKey})
	if !slices.Equal(got[nodeKey], want) {
		t.Fatalf("Agents = %+v, want %+v", got[nodeKey], want)
	}

	// Stale seq (<= 2) must be rejected.
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Agents: []proto.Agent{}}); err != nil {
		t.Fatal(err)
	}
	// Invalid state must be dropped.
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 3, Agents: []proto.Agent{{Tab: "t1", State: "bogus"}}}); err != nil {
		t.Fatal(err)
	}
	// Valid seq=4 replaces snapshot.
	w = m.Watch()
	want2 := []proto.Agent{{Tab: "t1", Title: "build", Harness: "claude", State: "done", Since: "2026-12-04T12:05:00Z"}}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 4, Agents: want2}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("Mesh.Watch() did not wake on seq=4")
	}
	if got := m.Agents([]string{nodeKey})[nodeKey]; !slices.Equal(got, want2) {
		t.Fatalf("Agents after seq=4 = %+v, want %+v", got, want2)
	}

	// Clean disconnect clears agents.
	fn.sess.Close()
	waitFor(t, "offline", func() bool { return len(m.Online(room.ID)) == 0 })
	if got := m.Agents([]string{nodeKey}); len(got[nodeKey]) != 0 {
		t.Fatalf("Agents after disconnect = %+v, want empty", got)
	}
}

func TestRedisAgentsCASTTLRefreshCleanupAndWake(t *testing.T) {
	origDebounce := agentsWakeDebounce
	agentsWakeDebounce = 30 * time.Millisecond
	t.Cleanup(func() { agentsWakeDebounce = origDebounce })

	f := newRedisFleet(t)
	edgeA := f.edge(t, "edge-a")
	edgeB := f.edge(t, "edge-b")

	nodeKey := newKey(t)
	if _, err := edgeA.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}

	var edgeBNotified atomic.Int64
	edgeB.OnRoomChanged(func(roomID string) {
		if roomID == f.room {
			edgeBNotified.Add(1)
		}
	})

	fn := connectLeased(t, edgeA, nodeKey)
	waitFor(t, "edgeB sees gpu", func() bool { return len(edgeB.Online(f.room)) == 1 })

	wB := edgeB.Watch()
	beforeB := edgeBNotified.Load()
	snap1 := []proto.Agent{{
		Tab: "t1", Title: "api", Harness: "claude", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z",
	}}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 2, Agents: snap1}); err != nil {
		t.Fatal(err)
	}

	// Edge B receives payload-less wake, calls OnRoomChanged, bumps Watch(),
	// and reads snap1 via MGET.
	select {
	case <-wB:
	case <-time.After(2 * time.Second):
		t.Fatal("edgeB Mesh.Watch() did not wake on agents event")
	}
	waitFor(t, "edgeB OnRoomChanged", func() bool { return edgeBNotified.Load() > beforeB })

	gotB := edgeB.Agents([]string{nodeKey})
	if !slices.Equal(gotB[nodeKey], snap1) {
		t.Fatalf("edgeB.Agents = %+v, want %+v", gotB[nodeKey], snap1)
	}

	// Verify Redis key shape and TTL (EX 30).
	rkey := redisNodeAgentsKey(nodeKey)
	raw, err := f.mr.Get(rkey)
	if err != nil {
		t.Fatalf("redis key %s missing: %v", rkey, err)
	}
	var rec nodeAgentsRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatalf("bad record JSON: %v", err)
	}
	if rec.Seq != 2 || rec.Epoch == "" || rec.UpdatedAt == "" || !slices.Equal(rec.Agents, snap1) {
		t.Fatalf("redis record = %+v", rec)
	}
	if ttl := f.mr.TTL(rkey); ttl <= 0 || ttl > leaseTTL {
		t.Fatalf("TTL = %v, want (0, %v]", ttl, leaseTTL)
	}

	// CAS rejects stale seq <= 2 on same epoch.
	dirA := edgeA.nodes.(*redisDirectory)
	heldNode := edgeA.node(f.room, nodeKey)
	if dirA.setAgents(heldNode, 2, []proto.Agent{}) {
		t.Fatal("setAgents(seq=2) committed, want CAS reject")
	}
	if dirA.setAgents(heldNode, 1, []proto.Agent{}) {
		t.Fatal("setAgents(seq=1) committed, want CAS reject")
	}

	// Refresh extends TTL (EXPIRE only, value untouched).
	f.mr.FastForward(20 * time.Second)
	if ttl := f.mr.TTL(rkey); ttl > 15*time.Second {
		t.Fatalf("TTL after fast-forward = %v, expected <= 15s", ttl)
	}
	if !dirA.refresh() {
		t.Fatal("refresh failed")
	}
	if ttl := f.mr.TTL(rkey); ttl <= 20*time.Second {
		t.Fatalf("TTL after refresh = %v, want > 20s", ttl)
	}
	rawAfterRefresh, _ := f.mr.Get(rkey)
	if rawAfterRefresh != raw {
		t.Fatalf("refresh rewrote agents value: %s != %s", rawAfterRefresh, raw)
	}

	// Clean disconnect deletes tunn:node:<key>:agents (epoch-guarded DEL).
	fn.sess.Close()
	waitFor(t, "agents key deleted", func() bool { return !f.mr.Exists(rkey) })

	// Reconnect + crash expiry: key expires within 30s without refresh.
	fn2 := connectLeased(t, edgeA, nodeKey)
	defer fn2.sess.Close()
	if err := fn2.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Agents: snap1}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "agents key recreated", func() bool { return f.mr.Exists(rkey) })
	f.mr.FastForward(31 * time.Second)
	if f.mr.Exists(rkey) {
		t.Fatal("agents key did not expire after 31s")
	}
}
