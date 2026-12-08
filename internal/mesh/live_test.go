package mesh

import (
	"fmt"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

func recvLive(t *testing.T, ch <-chan recordedLive) recordedLive {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live summary push")
		return recordedLive{}
	}
}

func expectNoLive(t *testing.T, ch <-chan recordedLive, wait time.Duration) {
	t.Helper()
	select {
	case extra := <-ch:
		t.Fatalf("unexpected live summary push: %+v", extra)
	case <-time.After(wait):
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
	msg, err := fn.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || msg.LiveCounts {
		t.Fatalf("keys with LiveEnabled=false = (%+v, %v), want TypeKeys LiveCounts=false", msg, err)
	}

	// Enable live: SyncKeys sends TypeKeys with LiveCounts == true.
	ep.LiveEnabled = true
	if err := reg.PutPushEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	m.SyncKeys(f.room)
	msg, err = fn.ctrl.Recv()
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
	msg, err = fn.ctrl.Recv()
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
		msg, err = n.ctrl.Recv()
		if err != nil || msg.Type != proto.TypeKeys || msg.LiveCounts {
			t.Fatalf("keys after disable = (%+v, %v), want TypeKeys LiveCounts=false", msg, err)
		}
	}
}

func TestLiveSummaryTransitionsDebounceAndDisconnect(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	iosProv := newFakePushProvider()
	androidProv := newFakePushProvider()
	router := push.NewRouter(map[string]push.Provider{
		"ios":     iosProv,
		"android": androidProv,
	})
	m.Push = push.NewSender(router, reg, push.SenderOptions{
		Workers:   2,
		QueueSize: 32,
		LiveBurst: 50,
	})
	t.Cleanup(m.Push.Close)
	coord := push.NewLiveCoordinator(m.Store, m.Push, m.RoomAgentCounts, push.LiveOptions{
		Debounce:  25 * time.Millisecond,
		EndLinger: 40 * time.Millisecond,
	})
	m.SetLiveObserver(coord)
	t.Cleanup(coord.Close)

	node1Key := newKey(t)
	node2Key := newKey(t)
	if _, err := m.AddMember(f.room, node1Key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddMember(f.room, node2Key, "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}

	iosOptIn, err := m.Store.AddDevice(f.room, newKey(t), "iphone-live")
	if err != nil {
		t.Fatal(err)
	}
	iosOptOut, err := m.Store.AddDevice(f.room, newKey(t), "iphone-off")
	if err != nil {
		t.Fatal(err)
	}
	androidOptIn, err := m.Store.AddDevice(f.room, newKey(t), "pixel-live")
	if err != nil {
		t.Fatal(err)
	}

	iosEP := store.PushEndpoint{
		FP:             iosOptIn.Fingerprint(),
		RoomID:         f.room,
		Platform:       "ios",
		Env:            "prod",
		Token:          "iosdev01",
		LiveEnabled:    true,
		LiveStartToken: "iosstart01",
		UpdatedAt:      time.Now().UTC(),
	}
	if err := reg.PutPushEndpoint(iosEP); err != nil {
		t.Fatal(err)
	}
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:             iosOptOut.Fingerprint(),
		RoomID:         f.room,
		Platform:       "ios",
		Env:            "prod",
		Token:          "iosoff01",
		LiveEnabled:    false,
		LiveStartToken: "iosoffstart",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:          androidOptIn.Fingerprint(),
		RoomID:      f.room,
		Platform:    "android",
		Env:         "prod",
		Token:       "fcm-live-01",
		LiveEnabled: true,
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	fn1 := connectNode(t, m, node1Key)
	fn2 := connectNode(t, m, node2Key)
	waitFor(t, "both nodes online", func() bool { return len(m.Online(f.room)) == 2 })

	// 1. Rapid updates across both nodes coalesce over LiveDebounce into one
	// dispatch per opted-in device: iOS gets `start`, Android gets `update`.
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   testBlob("ct1", "sig1"),
		Counts: &proto.AgentCounts{Working: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := fn2.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   testBlob("ct2", "sig2"),
		Counts: &proto.AgentCounts{Working: 2},
	}); err != nil {
		t.Fatal(err)
	}

	iosRec := recvLive(t, iosProv.liveCh)
	if iosRec.ep.FP != iosOptIn.Fingerprint() || iosRec.ep.Token != "iosstart01" ||
		iosRec.ep.TokenKind != push.TokenKindLiveStart ||
		iosRec.summary.Event != push.LiveEventStart ||
		iosRec.summary.Working != 3 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS start: %+v", iosRec)
	}
	andRec := recvLive(t, androidProv.liveCh)
	if andRec.ep.FP != androidOptIn.Fingerprint() || andRec.ep.Token != "fcm-live-01" ||
		andRec.ep.TokenKind != push.TokenKindDevice ||
		andRec.summary.Event != push.LiveEventUpdate ||
		andRec.summary.Working != 3 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android initial update: %+v", andRec)
	}
	// Opt-out device must receive nothing.
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)

	// 2. Another update before iOS uploads update_token: iOS must NOT spam
	// `start`, while Android receives normal-priority update (working 3 -> 4).
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    2,
		Blob:   testBlob("ct1b", "sig1b"),
		Counts: &proto.AgentCounts{Working: 2},
	}); err != nil {
		t.Fatal(err)
	}
	andRec = recvLive(t, androidProv.liveCh)
	if andRec.summary.Event != push.LiveEventUpdate || andRec.summary.Working != 4 || andRec.summary.HighPriority {
		t.Fatalf("unexpected Android normal update: %+v", andRec)
	}
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)

	// 3. iOS uploads update_token and SyncLive/ScheduleLive runs: iOS gets
	// immediate `update` on the new update token even without new node traffic,
	// while Android is deduped.
	iosEP.LiveUpdateToken = "iosupd01"
	if err := reg.PutPushEndpoint(iosEP); err != nil {
		t.Fatal(err)
	}
	coord.Schedule(f.room)
	iosRec = recvLive(t, iosProv.liveCh)
	if iosRec.ep.Token != "iosupd01" || iosRec.ep.TokenKind != push.TokenKindLiveUpdate ||
		iosRec.summary.Event != push.LiveEventUpdate || iosRec.summary.Working != 4 {
		t.Fatalf("unexpected iOS update after update_token upload: %+v", iosRec)
	}
	expectNoLive(t, androidProv.liveCh, 80*time.Millisecond)

	// 4. Transition to blocked (HighPriority=true on both platforms).
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    3,
		Blob:   testBlob("ct1c", "sig1c"),
		Counts: &proto.AgentCounts{Working: 1, Blocked: 1},
	}); err != nil {
		t.Fatal(err)
	}
	iosRec = recvLive(t, iosProv.liveCh)
	if iosRec.summary.Event != push.LiveEventUpdate || iosRec.summary.Working != 3 || iosRec.summary.Blocked != 1 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS blocked update: %+v", iosRec)
	}
	andRec = recvLive(t, androidProv.liveCh)
	if andRec.summary.Event != push.LiveEventUpdate || andRec.summary.Working != 3 || andRec.summary.Blocked != 1 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android blocked update: %+v", andRec)
	}

	// 5. Transition to error (HighPriority=true).
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    4,
		Blob:   testBlob("ct1d", "sig1d"),
		Counts: &proto.AgentCounts{Working: 1, Blocked: 1, Error: 1},
	}); err != nil {
		t.Fatal(err)
	}
	iosRec = recvLive(t, iosProv.liveCh)
	if iosRec.summary.Error != 1 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS error update: %+v", iosRec)
	}
	andRec = recvLive(t, androidProv.liveCh)
	if andRec.summary.Error != 1 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android error update: %+v", andRec)
	}

	// 6. Unchanged counts (only blob changed): deduped on both platforms.
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    5,
		Blob:   testBlob("ct1e", "sig1e"),
		Counts: &proto.AgentCounts{Working: 1, Blocked: 1, Error: 1},
	}); err != nil {
		t.Fatal(err)
	}
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)
	expectNoLive(t, androidProv.liveCh, 80*time.Millisecond)

	// 7. Node1 reports 0 active, then Node2 disconnects (unregister): room drops
	// to 0 active -> both platforms receive `end` with Done=1!
	if err := fn1.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    6,
		Blob:   testBlob("ct1f", "sig1f"),
		Counts: &proto.AgentCounts{Done: 2},
	}); err != nil {
		t.Fatal(err)
	}
	// Wait for intermediate update (still 2 working on node2).
	iosRec = recvLive(t, iosProv.liveCh)
	andRec = recvLive(t, androidProv.liveCh)
	if iosRec.summary.Working != 2 || iosRec.summary.Blocked != 0 || iosRec.summary.Error != 0 || iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS drop-to-node2 update: %+v", iosRec)
	}
	if andRec.summary.Working != 2 || andRec.summary.HighPriority {
		t.Fatalf("unexpected Android drop-to-node2 update: %+v", andRec)
	}

	// Disconnect node2 -> room sum drops to 0 active -> iOS lingers active with
	// Done=1 then receives `end` after EndLinger; Android receives `end` immediately.
	fn2.sess.Close()
	iosRec = recvLive(t, iosProv.liveCh)
	if iosRec.ep.Token != "iosupd01" || iosRec.ep.TokenKind != push.TokenKindLiveUpdate ||
		iosRec.summary.Event != push.LiveEventUpdate || iosRec.summary.Done != 1 ||
		iosRec.summary.StaleAfter != 40*time.Millisecond {
		t.Fatalf("unexpected iOS linger update on disconnect: %+v", iosRec)
	}
	andRec = recvLive(t, androidProv.liveCh)
	if andRec.ep.Token != "fcm-live-01" || andRec.summary.Event != push.LiveEventEnd || andRec.summary.Done != 1 {
		t.Fatalf("unexpected Android end on disconnect: %+v", andRec)
	}
	iosRec = recvLive(t, iosProv.liveCh)
	if iosRec.ep.Token != "iosupd01" || iosRec.ep.TokenKind != push.TokenKindLiveUpdate ||
		iosRec.summary.Event != push.LiveEventEnd || iosRec.summary.Done != 1 {
		t.Fatalf("unexpected iOS end after linger on disconnect: %+v", iosRec)
	}

	// Subsequent flush while still 0 active must NOT spam `end`.
	coord.Sync(f.room)
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)
	expectNoLive(t, androidProv.liveCh, 80*time.Millisecond)
}

func TestLiveSummaryEndsOrphanedIOSUpdateTokenOnFreshEdge(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	iosProv := newFakePushProvider()
	m.Push = push.NewSender(iosProv, reg, push.SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(m.Push.Close)
	coord := push.NewLiveCoordinator(m.Store, m.Push, m.RoomAgentCounts, push.LiveOptions{
		Debounce: 20 * time.Millisecond,
	})
	m.SetLiveObserver(coord)
	t.Cleanup(coord.Close)

	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iosApp, err := m.Store.AddDevice(f.room, newKey(t), "iphone-orphan")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:              iosApp.Fingerprint(),
		RoomID:          f.room,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev01",
		LiveEnabled:     true,
		LiveStartToken:  "start01",
		LiveUpdateToken: "orphanupd01",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	fn := connectNode(t, m, nodeKey)
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	// Before any online node has reported a non-nil Counts snapshot (e.g.
	// right after first enable while waiting for nodes to reply to
	// TypeKeys{LiveCounts: true}), Sync must NOT prematurely fire
	// LiveEventEnd to a freshly uploaded LiveUpdateToken.
	coord.Sync(f.room)
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)

	// Once an online node explicitly reports a non-nil 0-active Counts
	// snapshot, the fresh edge knows the room is genuinely idle and sends one
	// LiveEventEnd (Done=1), then stops.
	if err := fn.ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   testBlob("ct-idle", "sig-idle"),
		Counts: &proto.AgentCounts{},
	}); err != nil {
		t.Fatal(err)
	}
	rec := recvLive(t, iosProv.liveCh)
	if rec.ep.Token != "orphanupd01" || rec.ep.TokenKind != push.TokenKindLiveUpdate ||
		rec.summary.Event != push.LiveEventEnd || rec.summary.Done != 1 {
		t.Fatalf("unexpected orphan end: %+v", rec)
	}

	coord.Sync(f.room)
	expectNoLive(t, iosProv.liveCh, 80*time.Millisecond)
}

type spyLiveObserver struct {
	cleared chan [2]string
}

func (s *spyLiveObserver) Schedule(string) {}
func (s *spyLiveObserver) ClearSubscriber(roomID, fp string) {
	select {
	case s.cleared <- [2]string{roomID, fp}:
	default:
	}
}
func (s *spyLiveObserver) DropRoom(string) {}
func (s *spyLiveObserver) Close()          {}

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

	deadline := time.Now().Add(2 * time.Second)
	for {
		got, reported := m.RoomAgentCounts(f.room)
		if reported && got.Working == numNodes*perNodeWorking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("RoomAgentCounts = (%+v, reported=%v), want Working=%d", got, reported, numNodes*perNodeWorking)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
