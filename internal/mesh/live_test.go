package mesh

import (
	"fmt"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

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

	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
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
	nodeKey2 := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey2, "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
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

	node1Key, node2Key := newKey(t), newKey(t)
	if _, err := m.AddMember(f.room, node1Key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddMember(f.room, node2Key, "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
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

	nodeKey := newKey(t)
	if _, err := edgeA.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	app, err := edgeA.AddDevice(f.room, newKey(t), "iphone-multi")
	if err != nil {
		t.Fatal(err)
	}
	// Wait until edgeB's cache sees both members before connecting the node on edgeB.
	waitFor(t, "edgeB sees room members", func() bool {
		r, ok, _ := edgeB.Store.Room(f.room)
		if !ok {
			return false
		}
		_, hasNode := r.MemberByKey(nodeKey)
		_, hasApp := r.MemberByKey(app.Key)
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
		if _, err := m.AddMember(f.room, k, fmt.Sprintf("node-%d", i), store.Access{Node: true}); err != nil {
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
