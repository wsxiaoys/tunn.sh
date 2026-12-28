package mesh

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

func blobsEqual(a, b *proto.AgentsBlob) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.CT == b.CT && a.Sig == b.Sig && maps.Equal(a.Keys, b.Keys)
}

func testBlob(ct, sig string) *proto.AgentsBlob {
	return &proto.AgentsBlob{
		CT:   ct,
		Sig:  sig,
		Keys: map[string]string{"SHA256:caller1": "sealed-dek-1"},
	}
}

func TestLocalDirectoryAgentsParity(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, nodeKey := f.m, f.gpu
	fn := connectNode(t, m, nodeKey)
	waitOnline(t, m, f.room, 1)

	// Watch() wakes on a TypeAgents update.
	w := m.Watch()
	want := testBlob("ct-1", "sig-1")
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 2, Blob: want}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("Mesh.Watch() did not wake on TypeAgents")
	}
	got := m.Agents([]string{nodeKey})
	if !blobsEqual(got[nodeKey], want) {
		t.Fatalf("Agents = %+v, want %+v", got[nodeKey], want)
	}

	// Stale seq (<= 2) must be rejected.
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Blob: testBlob("stale", "sig")}); err != nil {
		t.Fatal(err)
	}
	// Nil blob and oversized blob (> MaxAgentsBlobBytes) must be dropped.
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 3, Blob: nil}); err != nil {
		t.Fatal(err)
	}
	oversized := testBlob(strings.Repeat("A", proto.MaxAgentsBlobBytes+1), "sig")
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 3, Blob: oversized}); err != nil {
		t.Fatal(err)
	}
	// Valid seq=4 replaces blob.
	w = m.Watch()
	want2 := testBlob("ct-2", "sig-2")
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 4, Blob: want2}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("Mesh.Watch() did not wake on seq=4")
	}
	if got := m.Agents([]string{nodeKey})[nodeKey]; !blobsEqual(got, want2) {
		t.Fatalf("Agents after seq=4 = %+v, want %+v", got, want2)
	}

	// Clean disconnect clears agents.
	fn.sess.Close()
	waitFor(t, "offline", func() bool { return len(m.Online(f.room)) == 0 })
	if got := m.Agents([]string{nodeKey}); got[nodeKey] != nil {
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

	nodeKey := f.addNode(t, edgeA, "gpu")

	fn := connectLeased(t, edgeA, nodeKey)
	waitFor(t, "edgeB sees gpu", func() bool { return len(edgeB.Online(f.room)) == 1 })

	wB := edgeB.Watch()
	blob1 := testBlob("ct-redis-1", "sig-redis-1")
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 2, Blob: blob1}); err != nil {
		t.Fatal(err)
	}

	// Edge B receives payload-less wake, bumps Watch(), and reads blob1 via MGET.
	select {
	case <-wB:
	case <-time.After(2 * time.Second):
		t.Fatal("edgeB Mesh.Watch() did not wake on agents event")
	}

	gotB := edgeB.Agents([]string{nodeKey})
	if !blobsEqual(gotB[nodeKey], blob1) {
		t.Fatalf("edgeB.Agents = %+v, want %+v", gotB[nodeKey], blob1)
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
	if rec.Seq != 2 || rec.Epoch == "" || rec.UpdatedAt == "" || !blobsEqual(rec.Blob, blob1) {
		t.Fatalf("redis record = %+v", rec)
	}
	if ttl := f.mr.TTL(rkey); ttl <= 0 || ttl > leaseTTL {
		t.Fatalf("TTL = %v, want (0, %v]", ttl, leaseTTL)
	}

	// CAS rejects stale seq <= 2 on same epoch, and size cap rejects oversized blobs.
	dirA := edgeA.nodes.(*redisDirectory)
	heldNode := edgeA.node(f.room, nodeKey)
	if dirA.setAgents(heldNode, 2, testBlob("stale2", "sig"), nil) {
		t.Fatal("setAgents(seq=2) committed, want CAS reject")
	}
	if dirA.setAgents(heldNode, 1, testBlob("stale1", "sig"), nil) {
		t.Fatal("setAgents(seq=1) committed, want CAS reject")
	}
	if dirA.setAgents(heldNode, 3, testBlob(strings.Repeat("X", proto.MaxAgentsBlobBytes+1), "sig"), nil) {
		t.Fatal("setAgents(oversized) committed, want size cap reject")
	}
	if dirA.setAgents(heldNode, 3, nil, nil) {
		t.Fatal("setAgents(nil) committed, want reject")
	}
	if dirA.setAgents(heldNode, 3, testBlob("bad-counts", "sig"), &proto.AgentCounts{Working: proto.MaxAgentsPerNode + 1}) {
		t.Fatal("setAgents(invalid counts) committed, want reject")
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
	if err := fn2.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Blob: blob1}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "agents key recreated", func() bool { return f.mr.Exists(rkey) })
	f.mr.FastForward(31 * time.Second)
	if f.mr.Exists(rkey) {
		t.Fatal("agents key did not expire after 31s")
	}
}

func TestRedisAgentsRefreshEpochGuardedAndPutClearsOlder(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	edgeA := f.edge(t, "edge-a")
	edgeB := f.edge(t, "edge-b")

	nodeKey := f.addNode(t, edgeA, "gpu")
	rkey := redisNodeAgentsKey(nodeKey)
	blob := testBlob("ct-epoch", "sig-epoch")

	// Sequence (a): Edge A holds E1 and writes agents; Edge B takes over with E2
	// and never sends TypeAgents. Even if an older-epoch (E1) agents key exists
	// in Redis, neither Edge A's refresh (lost lease) nor Edge B's 10s refresh
	// (newer epoch E2) may extend E1's TTL; it must expire by t=40s.
	fnA := connectLeased(t, edgeA, nodeKey)
	if err := fnA.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Blob: blob}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "E1 agents key written", func() bool { return f.mr.Exists(rkey) })
	rawE1, err := f.mr.Get(rkey)
	if err != nil {
		t.Fatal(err)
	}

	dirA := edgeA.nodes.(*redisDirectory)
	dirB := edgeB.nodes.(*redisDirectory)

	fnB := connectLeased(t, edgeB, nodeKey)
	defer fnB.sess.Close()
	waitFor(t, "edgeB holds lease", func() bool {
		l, ok, _ := dirB.leaseOf(nodeKey)
		return ok && l.EdgeID == "edge-b"
	})

	// Re-inject E1 agents key with 30s TTL (simulating a pre-fix edge or raced
	// stale snapshot) so we specifically verify refresh() does not extend an
	// older epoch's snapshot even when put() didn't delete it.
	if err := f.mr.Set(rkey, rawE1); err != nil {
		t.Fatal(err)
	}
	f.mr.SetTTL(rkey, leaseTTL)

	for step := 1; step <= 4; step++ {
		f.mr.FastForward(10 * time.Second)
		dirA.refresh()
		dirB.refresh()
	}
	if f.mr.Exists(rkey) {
		t.Fatalf("stale E1 agents key still exists at t=40s (TTL=%v)", f.mr.TTL(rkey))
	}
	fnA.sess.Close()

	// Sequence (b): Same-edge reconnect. Old connection (E1) wrote agents; new
	// connection (E2) registers on the same edge BEFORE old connection calls
	// remove() (so remove(oldN) early-returns). New connection sends no
	// TypeAgents. put() must clear the older-epoch agents key, and refreshes out
	// to t=40s must not keep it alive.
	nodeKey2 := f.addNode(t, edgeA, "gpu2")
	rkey2 := redisNodeAgentsKey(nodeKey2)

	fn1 := connectLeased(t, edgeA, nodeKey2)
	l1, ok := leaseOf(t, edgeA, nodeKey2)
	if !ok {
		t.Fatal("missing initial lease for nodeKey2")
	}
	if err := fn1.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Blob: blob}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "same-edge E1 agents key written", func() bool { return f.mr.Exists(rkey2) })

	// Reconnect on the SAME edge while fn1 is still open; wait for fn2's
	// newer epoch lease to commit in put().
	fn2 := connectNode(t, edgeA, nodeKey2)
	defer fn2.sess.Close()
	waitFor(t, "same-edge reconnect epoch advanced", func() bool {
		l, ok := leaseOf(t, edgeA, nodeKey2)
		return ok && l.Epoch > l1.Epoch
	})
	fn1.sess.Close()

	if f.mr.Exists(rkey2) {
		t.Fatalf("put() did not clear older-epoch agents key on same-edge reconnect (TTL=%v)", f.mr.TTL(rkey2))
	}
	for step := 1; step <= 4; step++ {
		f.mr.FastForward(10 * time.Second)
		dirA.refresh()
	}
	if f.mr.Exists(rkey2) {
		t.Fatalf("stale same-edge agents key still exists at t=40s")
	}
}

func TestRedisAgentsNoResurrectionAfterRemove(t *testing.T) {
	origDebounce := agentsWakeDebounce
	agentsWakeDebounce = 500 * time.Millisecond
	t.Cleanup(func() { agentsWakeDebounce = origDebounce })

	f := newRedisFleet(t)
	edgeA := f.edge(t, "edge-a")
	nodeKey := f.addNode(t, edgeA, "gpu")
	rkey := redisNodeAgentsKey(nodeKey)
	blob := testBlob("ct-resurrect", "sig-resurrect")

	fn := connectLeased(t, edgeA, nodeKey)
	defer fn.sess.Close()
	dirA := edgeA.nodes.(*redisDirectory)
	heldNode := edgeA.node(f.room, nodeKey)
	if heldNode == nil {
		t.Fatal("heldNode is nil")
	}

	// Simulate remove() having deleted tunn:node:<key> while an in-flight
	// setAgents already passed the in-memory d.held check.
	f.mr.Del(redisNodeKey(nodeKey))
	if dirA.setAgents(heldNode, 5, blob, nil) {
		t.Fatal("setAgents committed after node lease was deleted (resurrected agents key)")
	}
	if f.mr.Exists(rkey) {
		t.Fatal("agents key was resurrected for a dead epoch")
	}

	// Also verify a superseded lease epoch in Redis blocks setAgents.
	newerLease, _ := json.Marshal(nodeLease{EdgeID: "edge-other", Epoch: "9999999999999999999-ffffffffffffffff"})
	if err := f.mr.Set(redisNodeKey(nodeKey), string(newerLease)); err != nil {
		t.Fatal(err)
	}
	if dirA.setAgents(heldNode, 6, blob, nil) {
		t.Fatal("setAgents committed against a strictly newer lease epoch")
	}
	if f.mr.Exists(rkey) {
		t.Fatal("agents key was written for a superseded epoch")
	}

	// After remove(heldNode), scheduleAgentsWake must not leak a timer for the
	// already-removed node.
	dirA.remove(heldNode)
	dirA.scheduleAgentsWake(heldNode)
	dirA.mu.Lock()
	_, leaked := dirA.agentsWakeTimers[nodeKey]
	dirA.mu.Unlock()
	if leaked {
		t.Fatal("scheduleAgentsWake installed a timer for an already-removed node")
	}
}

// ── Live counts & multi-edge propagation (folded from live_test.go) ─────────

const recvCtrlTimeout = 5 * time.Second

func recvCtrl(t *testing.T, c *proto.Conn, what string) (proto.Msg, error) {
	t.Helper()
	type result struct {
		msg proto.Msg
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := c.Recv()
		ch <- result{msg, err}
	}()
	timer := time.NewTimer(recvCtrlTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.msg, r.err
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s on control stream", recvCtrlTimeout, what)
		return proto.Msg{}, nil
	}
}

func TestLiveCountsFlagOnWelcomeAndKeys(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	nodeKey := f.addNode(t, m, "gpu")
	app, err := m.Store.AddDevice(f.room, newKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}

	// No live subscriber yet: Welcome has LiveCounts == false.
	fn := connectNode(t, m, nodeKey)
	if fn.w.LiveCounts {
		t.Fatal("welcome.LiveCounts = true with no live subscriber, want false")
	}

	// Register push endpoint with LiveEnabled=false: SyncKeys keeps LiveCounts == false.
	ep := store.PushEndpoint{
		FP:        app.Fingerprint(),
		RoomID:    f.room,
		Platform:  "ios",
		Env:       "prod",
		Token:     "devtok01",
		UpdatedAt: time.Now().UTC(),
	}
	if err := reg.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	m.SyncKeys(f.room)
	msg, err := recvCtrl(t, fn.ctrl, "keys with LiveEnabled=false")
	if err != nil || msg.Type != proto.TypeKeys || msg.LiveCounts {
		t.Fatalf("keys with LiveEnabled=false = (%+v, %v), want TypeKeys LiveCounts=false", msg, err)
	}

	// Enable live: SyncKeys sends TypeKeys with LiveCounts == true.
	ep.LiveEnabled = true
	if err := reg.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	m.SyncKeys(f.room)
	msg, err = recvCtrl(t, fn.ctrl, "keys with LiveEnabled=true")
	if err != nil || msg.Type != proto.TypeKeys || !msg.LiveCounts {
		t.Fatalf("keys with LiveEnabled=true = (%+v, %v), want TypeKeys LiveCounts=true", msg, err)
	}

	// A second node connecting now receives LiveCounts == true in TypeWelcome.
	nodeKey2 := f.addNode(t, m, "cpu")
	fn2 := connectNode(t, m, nodeKey2)
	if !fn2.w.LiveCounts {
		t.Fatal("second node welcome.LiveCounts = false, want true")
	}

	// Drain the TypeKeys sent to fn when nodeKey2 was added.
	msg, err = recvCtrl(t, fn.ctrl, "keys on AddMember")
	if err != nil || msg.Type != proto.TypeKeys || !msg.LiveCounts {
		t.Fatalf("keys on AddMember = (%+v, %v), want TypeKeys LiveCounts=true", msg, err)
	}

	// Disable live: SyncKeys sends TypeKeys with LiveCounts == false to both nodes.
	ep.LiveEnabled = false
	if err := reg.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	m.SyncKeys(f.room)
	for _, n := range []*fakeNode{fn, fn2} {
		msg, err = recvCtrl(t, n.ctrl, "keys after disable")
		if err != nil || msg.Type != proto.TypeKeys || msg.LiveCounts {
			t.Fatalf("keys after disable = (%+v, %v), want TypeKeys LiveCounts=false", msg, err)
		}
	}
}

type spyLiveObserver struct {
	scheduled chan string
	cleared   chan [2]string
}

func (s *spyLiveObserver) Schedule(roomID string) {
	if s.scheduled == nil {
		return
	}
	select {
	case s.scheduled <- roomID:
	default:
	}
}

func (s *spyLiveObserver) ClearSubscriber(roomID, fp string) {
	if s.cleared == nil {
		return
	}
	select {
	case s.cleared <- [2]string{roomID, fp}:
	default:
	}
}

func (s *spyLiveObserver) DropRoom(string) {}
func (s *spyLiveObserver) Close()          {}

func TestRoomAgentCountsAggregationReportedAndScheduleOnDisconnect(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")

	spy := &spyLiveObserver{scheduled: make(chan string, 16)}
	m.SetLiveObserver(spy)

	node1Key, node2Key := f.addNode(t, m, "gpu"), f.addNode(t, m, "cpu")
	fn1 := connectNode(t, m, node1Key)
	fn2 := connectNode(t, m, node2Key)
	waitFor(t, "both nodes online", func() bool { return len(m.Online(f.room)) == 2 })

	// Before any node sends non-nil Counts, reported is false.
	if got, rep := m.RoomAgentCounts(f.room); rep || got != (push.LiveSummary{}) {
		t.Fatalf("initial RoomAgentCounts = (%+v, %v), want (zero, false)", got, rep)
	}

	waitSchedule := func(desc string) {
		t.Helper()
		select {
		case r := <-spy.scheduled:
			if r != f.room {
				t.Fatalf("Schedule(%s) room = %q, want %q", desc, r, f.room)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for Schedule(%s)", desc)
		}
	}

	// Both nodes report Counts -> Mesh aggregates across nodes, marks reported=true, and calls Schedule.
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   testBlob("ct1", "sig1"),
		Counts: &proto.AgentCounts{Working: 1, Blocked: 2, Error: 1},
	}); err != nil {
		t.Fatal(err)
	}
	waitSchedule("node1 TypeAgents")
	if err := fn2.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   testBlob("ct2", "sig2"),
		Counts: &proto.AgentCounts{Working: 3, Done: 1},
	}); err != nil {
		t.Fatal(err)
	}
	waitSchedule("node2 TypeAgents")

	wantBoth := push.LiveSummary{Working: 4, Blocked: 2, Error: 1, Done: 1}
	waitFor(t, "multi-node counts aggregated", func() bool {
		got, rep := m.RoomAgentCounts(f.room)
		return rep && got == wantBoth
	})

	// Explicit 0-active Counts on node1 drops node1's active counts while keeping reported=true.
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    2,
		Blob:   testBlob("ct1b", "sig1b"),
		Counts: &proto.AgentCounts{},
	}); err != nil {
		t.Fatal(err)
	}
	waitSchedule("node1 idle TypeAgents")
	wantNode2Only := push.LiveSummary{Working: 3, Done: 1}
	waitFor(t, "node1 zeroed", func() bool {
		got, rep := m.RoomAgentCounts(f.room)
		return rep && got == wantNode2Only
	})

	// Disconnecting node2 drops its counts and triggers Schedule while node1 keeps reported=true.
	fn2.sess.Close()
	waitSchedule("node2 disconnect")
	waitFor(t, "node2 removed from counts", func() bool {
		got, rep := m.RoomAgentCounts(f.room)
		return rep && got == (push.LiveSummary{})
	})
}

func waitForKeysLiveCounts(t *testing.T, msgCh <-chan proto.Msg, want bool) proto.Msg {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-msgCh:
			if msg.Type != proto.TypeKeys {
				t.Fatalf("unexpected non-TypeKeys msg on control stream: %+v, want TypeKeys{LiveCounts: %v}", msg, want)
			}
			if msg.LiveCounts == want {
				return msg
			}
			// Stale TypeKeys from before the live change landed; keep waiting.
		case <-deadline:
			t.Fatalf("timed out waiting for edgeB node to receive TypeKeys{LiveCounts: %v}", want)
		}
	}
}

func TestLiveChangedMultiEdgeRedisPropagation(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	edgeA := f.edge(t, "edge-a")
	edgeB := f.edge(t, "edge-b")
	regA := edgeA.Store.(store.PushRegistry)

	nodeKey := f.addNode(t, edgeA, "gpu")
	app, err := edgeA.AddDevice(f.room, newKey(t), "iphone-multi")
	if err != nil {
		t.Fatal(err)
	}
	// Wait until edgeB's cache sees both entries before connecting the node on edgeB.
	waitFor(t, "edgeB sees room entries", func() bool {
		r, ok, _ := edgeB.Store.Room(f.room)
		if !ok {
			return false
		}
		_, hasNode := r.NodeByKey(nodeKey)
		_, hasApp := r.DeviceByKey(app.Key)
		return hasNode && hasApp
	})

	fnB := connectLeased(t, edgeB, nodeKey)
	if fnB.w.LiveCounts {
		t.Fatal("initial welcome.LiveCounts on edgeB = true, want false")
	}

	// App runs `push live --enabled=true` on edgeA: edgeB's node must receive
	// TypeKeys{LiveCounts: true}.
	ep := store.PushEndpoint{
		FP:          app.Fingerprint(),
		RoomID:      f.room,
		Platform:    "ios",
		Env:         "prod",
		Token:       "devtok-multi",
		LiveEnabled: true,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := regA.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	edgeA.SyncKeys(f.room)

	msgCh := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := fnB.ctrl.Recv()
			if err != nil {
				return
			}
			msgCh <- m
		}
	}()

	msg := waitForKeysLiveCounts(t, msgCh, true)
	if msg.Type != proto.TypeKeys || !msg.LiveCounts {
		t.Fatalf("edgeB node msg after edgeA enable = %+v, want TypeKeys LiveCounts=true", msg)
	}

	// Attach a spy LiveObserver on edgeB, then disable & notify on edgeA:
	// edgeB must notify its LiveObserver to clear app AND send TypeKeys{LiveCounts: false}.
	spy := &spyLiveObserver{cleared: make(chan [2]string, 4)}
	edgeB.SetLiveObserver(spy)
	ep.LiveEnabled = false
	if err := regA.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	edgeA.NotifyLiveChanged(f.room, app.Fingerprint())
	edgeA.SyncKeys(f.room)

	select {
	case got := <-spy.cleared:
		if got[0] != f.room || got[1] != app.Fingerprint() {
			t.Fatalf("edgeB ClearSubscriber = %v, want [%s %s]", got, f.room, app.Fingerprint())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for edgeB LiveObserver.ClearSubscriber")
	}

	msg = waitForKeysLiveCounts(t, msgCh, false)
	if msg.Type != proto.TypeKeys || msg.LiveCounts {
		t.Fatalf("edgeB node msg after edgeA disable = %+v, want TypeKeys LiveCounts=false", msg)
	}
}

func TestRoomAgentCountsNoUint8Wraparound(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")

	const numNodes = 9
	const perNodeWorking = proto.MaxAgentsPerNode // 32; 9 * 32 = 288 > 255
	for i := 0; i < numNodes; i++ {
		k := newKey(t)
		if _, err := m.AddNode(f.room, k, fmt.Sprintf("node-%d", i)); err != nil {
			t.Fatal(err)
		}
		fn := connectNode(t, m, k)
		counts := proto.AgentCounts{Working: perNodeWorking}
		if err := fn.ctrl.Send(proto.Msg{
			Type:   proto.TypeAgents,
			Seq:    1,
			Blob:   testBlob(fmt.Sprintf("ct-%d", i), fmt.Sprintf("sig-%d", i)),
			Counts: &counts,
		}); err != nil {
			t.Fatal(err)
		}
	}

	waitFor(t, fmt.Sprintf("RoomAgentCounts Working=%d", numNodes*perNodeWorking), func() bool {
		got, reported := m.RoomAgentCounts(f.room)
		return reported && got.Working == numNodes*perNodeWorking
	})
}
