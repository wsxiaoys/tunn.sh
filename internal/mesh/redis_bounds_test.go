package mesh

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

func TestRedisDirectoryNoLocalOfflineDeadWrites(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	dir := m.nodes.(*redisDirectory)

	assertLocalOfflineEmpty := func(step string) {
		t.Helper()
		dir.local.mu.Lock()
		seenLen, noteLen := len(dir.local.seenAt), len(dir.local.lastNote)
		seenNil, noteNil := dir.local.seenAt == nil, dir.local.lastNote == nil
		dir.local.mu.Unlock()
		if seenLen != 0 || noteLen != 0 || !seenNil || !noteNil {
			t.Fatalf("%s: redisDirectory embedded localDirectory populated offline maps: seenAt(len=%d,nil=%v) lastNote(len=%d,nil=%v)",
				step, seenLen, seenNil, noteLen, noteNil)
		}
	}

	assertLocalOfflineEmpty("initial")

	gpu := f.addNode(t, m, "gpu")
	fn := connectHello(t, m, gpu, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Note:     "initial redis note",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return m.HoldsNode(f.room, gpu) })
	assertLocalOfflineEmpty("after put")

	// Live TypeNote update must not write into d.local.lastNote.
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: "updated redis note"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "redis note updated", func() bool {
		return m.LastNotes([]string{gpu})[gpu] == "updated redis note"
	})
	assertLocalOfflineEmpty("after TypeNote")

	waitServeDone := func(what string, n *fakeNode) {
		t.Helper()
		select {
		case <-n.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s Serve to exit", what)
		}
	}

	// Clean disconnect writes :seen in Redis, never into d.local.seenAt.
	// Wait for Serve (and its deferred unregister -> redisDirectory.remove
	// TxPipelined) to finish rather than !HoldsNode, which flips before the
	// Redis :seen write commits.
	_ = fn.sess.Close()
	waitServeDone("gpu", fn)
	if m.HoldsNode(f.room, gpu) {
		t.Fatal("gpu still held after Serve exit")
	}
	if _, ok := m.nodes.lastSeen(gpu); !ok {
		t.Fatal("redis lastSeen(gpu) = false after clean disconnect")
	}
	assertLocalOfflineEmpty("after remove")

	// RotateNodeKey migrates note and deletes old :seen in Redis without touching d.local.
	rotated := newKey(t)
	if _, err := m.RotateNodeKey(f.room, gpu, rotated); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.nodes.lastSeen(gpu); ok {
		t.Fatal("redis lastSeen(old gpu) still set after RotateNodeKey")
	}
	if got := m.LastNotes([]string{rotated})[rotated]; got != "updated redis note" {
		t.Fatalf("redis LastNotes(rotated) = %q, want %q", got, "updated redis note")
	}
	assertLocalOfflineEmpty("after RotateNodeKey")

	// RemoveNode deletes :seen and :note in Redis without touching d.local.
	fn2 := connectLeased(t, m, rotated)
	_ = fn2.sess.Close()
	waitServeDone("rotated", fn2)
	if m.HoldsNode(f.room, rotated) {
		t.Fatal("rotated still held after Serve exit")
	}
	if _, ok := m.nodes.lastSeen(rotated); !ok {
		t.Fatal("redis lastSeen(rotated) = false after clean disconnect")
	}
	if err := m.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.nodes.lastSeen(rotated); ok {
		t.Fatal("redis lastSeen(rotated) still set after RemoveNode")
	}
	if got := m.LastNotes([]string{rotated})[rotated]; got != "" {
		t.Fatalf("redis LastNotes(rotated) after RemoveNode = %q, want empty", got)
	}
	assertLocalOfflineEmpty("after RemoveNode")
}

type recordedLiveEvent struct {
	ep      push.Endpoint
	summary push.LiveSummary
}

type fakeLivePushProvider struct {
	ch      chan recordedLiveEvent
	fenceCh chan struct{}
}

func newFakeLivePushProvider() *fakeLivePushProvider {
	return &fakeLivePushProvider{
		ch:      make(chan recordedLiveEvent, 16),
		fenceCh: make(chan struct{}, 4),
	}
}

func (f *fakeLivePushProvider) Push(_ context.Context, ep push.Endpoint, _ *proto.PushEnvelope) error {
	if strings.HasPrefix(ep.Token, "fence-") {
		f.fenceCh <- struct{}{}
	}
	return nil
}

func (f *fakeLivePushProvider) Dismiss(context.Context, push.Endpoint, *proto.PushDismiss) error {
	return nil
}

func (f *fakeLivePushProvider) PushLive(_ context.Context, ep push.Endpoint, summary push.LiveSummary) error {
	f.ch <- recordedLiveEvent{ep: ep, summary: summary}
	return nil
}

type dropSpyObserver struct {
	mu      sync.Mutex
	dropped []string
}

func (s *dropSpyObserver) Schedule(string)                {}
func (s *dropSpyObserver) ClearSubscriber(string, string) {}
func (s *dropSpyObserver) Close()                         {}
func (s *dropSpyObserver) DropRoom(roomID string) {
	s.mu.Lock()
	s.dropped = append(s.dropped, roomID)
	s.mu.Unlock()
}
func (s *dropSpyObserver) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dropped)
}

func TestRedisReconcileRoomDropsLiveOnPeerCloseRoom(t *testing.T) {
	t.Parallel()

	t.Run("cross_edge_close_cancels_linger_timer", func(t *testing.T) {
		t.Parallel()
		f := newRedisFleet(t)
		edgeA := f.edge(t, "edge-a")
		edgeB := f.edge(t, "edge-b")

		nodeKey := f.addNode(t, edgeA, "gpu")
		app, err := edgeA.AddDevice(f.room, newKey(t), "iphone-live")
		if err != nil {
			t.Fatal(err)
		}
		regA := edgeA.Store.(store.PushRegistry)
		if err := regA.PutPushEndpoint(store.PushEndpoint{
			FP:              app.Fingerprint(),
			RoomID:          f.room,
			Platform:        "ios",
			Env:             "prod",
			Token:           "devtok-close",
			LiveEnabled:     true,
			LiveUpdateToken: "upd-tok-close",
			UpdatedAt:       time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		waitFor(t, "edgeB sees node and device", func() bool {
			r, ok, _ := edgeB.Store.Room(f.room)
			if !ok {
				return false
			}
			_, hasN := r.NodeByKey(nodeKey)
			_, hasD := r.DeviceByKey(app.Key)
			return hasN && hasD
		})

		prov := newFakeLivePushProvider()
		router := push.NewRouter(map[string]push.Provider{"ios": prov})
		sender := push.NewSender(router, edgeB.Store.(store.PushRegistry), push.SenderOptions{
			Workers:   1,
			QueueSize: 16,
		})
		t.Cleanup(sender.Close)

		const linger = 120 * time.Millisecond
		coord := push.NewLiveCoordinator(edgeB.Store, sender, edgeB.RoomPresenceCounters, push.LiveOptions{
			Debounce:  15 * time.Millisecond,
			EndLinger: linger,
		})
		edgeB.SetLiveObserver(coord)

		fnB := connectLeased(t, edgeB, nodeKey)
		// 1. Report active agents -> LiveEventUpdate (active).
		if err := fnB.ctrl.Send(proto.Msg{
			Type:     proto.TypePresence,
			Key:      "agents",
			Seq:      1,
			Blob:     testBlob("ct-1", "sig-1"),
			Counters: &proto.PresenceCounters{"working": 1},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-prov.ch:
			if ev.summary.Event != push.LiveEventUpdate || ev.summary.Working != 1 {
				t.Fatalf("first live push = %+v, want update(working=1)", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for active live push")
		}

		// 2. Report idle agents -> LiveEventUpdate (all done) + arms linger timer.
		if err := fnB.ctrl.Send(proto.Msg{
			Type:     proto.TypePresence,
			Key:      "agents",
			Seq:      2,
			Blob:     testBlob("ct-2", "sig-2"),
			Counters: &proto.PresenceCounters{"done": 1},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-prov.ch:
			if ev.summary.Event != push.LiveEventUpdate || ev.summary.Done != 1 {
				t.Fatalf("second live push = %+v, want update(done=1)", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for all-done live push")
		}

		// 3. Peer edgeA closes the room before linger elapses.
		// edgeB's reconcileRoom must call obs.DropRoom(f.room), canceling the linger timer.
		if err := edgeA.CloseRoom(f.room); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "edgeB observes closed room and disconnects node", func() bool {
			_, ok, err := edgeB.Store.Room(f.room)
			return err == nil && !ok && !edgeB.HoldsNode(f.room, nodeKey)
		})

		// Wait past linger and fence the sender: no stray LiveEventEnd may fire.
		time.Sleep(linger + 80*time.Millisecond)
		if !sender.Enqueue(push.Endpoint{Platform: "ios", Token: "fence-close"}, nil) {
			t.Fatal("failed to enqueue sender fence")
		}
		select {
		case <-prov.fenceCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for sender fence")
		}
		select {
		case stray := <-prov.ch:
			t.Fatalf("stray live push after cross-edge CloseRoom: %+v", stray)
		default:
		}
	})

	t.Run("transient_store_error_does_not_drop_live", func(t *testing.T) {
		t.Parallel()
		f := newRedisFleet(t)

		var (
			mu      sync.Mutex
			roomErr error
			exists  = true
		)
		st := &staleRoomStore{
			Store: f.st,
			roomFn: func(id string) (store.Room, bool, error) {
				mu.Lock()
				e, ok := roomErr, exists
				mu.Unlock()
				if e != nil {
					return store.Room{}, false, e
				}
				if !ok {
					return store.Room{}, false, nil
				}
				return f.st.Room(id)
			},
		}
		m := New(st)
		t.Cleanup(m.Close)
		spy := &dropSpyObserver{}
		m.SetLiveObserver(spy)

		// Transient store error: DropRoom must NOT be called.
		mu.Lock()
		roomErr = errors.New("redis temporary outage")
		mu.Unlock()
		m.reconcileRoom(f.room)
		if got := spy.count(); got != 0 {
			t.Fatalf("DropRoom called %d times on transient store error, want 0", got)
		}

		// Authoritative room deleted (ok == false, err == nil): DropRoom MUST be called.
		mu.Lock()
		roomErr = nil
		exists = false
		mu.Unlock()
		m.reconcileRoom(f.room)
		if got := spy.count(); got != 1 {
			t.Fatalf("DropRoom called %d times on room deletion, want 1", got)
		}
		spy.mu.Lock()
		gotRoom := spy.dropped[0]
		spy.mu.Unlock()
		if gotRoom != f.room {
			t.Fatalf("DropRoom(%q), want %q", gotRoom, f.room)
		}
	})
}
