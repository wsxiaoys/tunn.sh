package mesh

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func assertNotWoken(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s unexpectedly woke", label)
	case <-time.After(30 * time.Millisecond):
	}
}

func assertWoken(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not wake", label)
	}
}

// Proves sharded localBus isolation across rooms, nodes, and WatchMasks, plus
// zero-leak map cleanup on Watcher.Close().
func TestLocalBusShardedIsolationAndCloseCleanup(t *testing.T) {
	t.Parallel()
	var b localBus

	wRoomAAll := b.watchRoom("room-a", WatchAll)
	wRoomAChanged := b.watchRoom("room-a", WatchRoomChanged)
	wRoomBAll := b.watchRoom("room-b", WatchAll)
	wNodeA := b.watchNode("node-a")
	wNodeB := b.watchNode("node-b")

	// Presence event in room-a wakes ONLY WatchAll (with WatchPresence) on room-a.
	b.presenceChanged("room-a")
	assertWoken(t, wRoomAAll.C(), "wRoomAAll on agents(room-a)")
	assertNotWoken(t, wRoomAChanged.C(), "wRoomAChanged on agents(room-a)")
	assertNotWoken(t, wRoomBAll.C(), "wRoomBAll on agents(room-a)")
	assertNotWoken(t, wNodeA.C(), "wNodeA on agents(room-a)")
	assertNotWoken(t, wNodeB.C(), "wNodeB on agents(room-a)")

	// Node presence event in room-a for node-a wakes wRoomAAll and wNodeA ONLY.
	b.nodeChanged("room-a", "node-a")
	assertWoken(t, wRoomAAll.C(), "wRoomAAll on node(room-a, node-a)")
	assertWoken(t, wNodeA.C(), "wNodeA on node(room-a, node-a)")
	assertNotWoken(t, wRoomAChanged.C(), "wRoomAChanged on node(room-a, node-a)")
	assertNotWoken(t, wRoomBAll.C(), "wRoomBAll on node(room-a, node-a)")
	assertNotWoken(t, wNodeB.C(), "wNodeB on node(room-a, node-a)")

	// Room change in room-a wakes wRoomAAll and wRoomAChanged ONLY.
	b.roomChanged("room-a")
	assertWoken(t, wRoomAAll.C(), "wRoomAAll on roomChanged(room-a)")
	assertWoken(t, wRoomAChanged.C(), "wRoomAChanged on roomChanged(room-a)")
	assertNotWoken(t, wRoomBAll.C(), "wRoomBAll on roomChanged(room-a)")
	assertNotWoken(t, wNodeA.C(), "wNodeA on roomChanged(room-a)")
	assertNotWoken(t, wNodeB.C(), "wNodeB on roomChanged(room-a)")

	// publishAll (resync/unsubscribed) wakes every watcher.
	b.publishAll()
	assertWoken(t, wRoomAAll.C(), "wRoomAAll on publishAll")
	assertWoken(t, wRoomAChanged.C(), "wRoomAChanged on publishAll")
	assertWoken(t, wRoomBAll.C(), "wRoomBAll on publishAll")
	assertWoken(t, wNodeA.C(), "wNodeA on publishAll")
	assertWoken(t, wNodeB.C(), "wNodeB on publishAll")

	// Close cleans up maps completely with zero leak and is idempotent.
	wRoomAAll.Close()
	wRoomAAll.Close()
	wRoomAChanged.Close()
	wRoomBAll.Close()
	wNodeA.Close()
	wNodeA.Close()
	wNodeB.Close()

	b.mu.Lock()
	roomsLen := len(b.rooms)
	nodesLen := len(b.nodes)
	b.mu.Unlock()
	if roomsLen != 0 || nodesLen != 0 {
		t.Fatalf("after Close all: rooms=%d nodes=%d, want 0, 0", roomsLen, nodesLen)
	}
}

// Multi-edge Redis proof: agents, node.online, and node.offline in Room A wake
// ZERO watchers subscribed to Room B or to a node in Room B, while waking
// watchers subscribed to Room A / node A.
func TestRedisShardedWatchZeroCrossRoomWakeups(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	edgeA := f.edge(t, "a")
	edgeB := f.edge(t, "b")
	edgeA.nodes.(*redisDirectory).presenceWakeDelay = 10 * time.Millisecond

	// Create Room B alongside Room A (f.room).
	adminB := newKey(t)
	roomB, err := edgeA.Store.CreateRoom(adminB)
	if err != nil {
		t.Fatal(err)
	}
	nodeA := f.addNode(t, edgeA, "node-a")
	nodeB := newKey(t)
	if _, err := edgeA.AddNode(roomB.ID, nodeB, "node-b"); err != nil {
		t.Fatal(err)
	}
	fencePubSub(t, edgeA, edgeB)

	// Subscribe on edgeB to Room A, Room B, nodeA, nodeB, and Room A room-only (pair mask).
	wRoomA := edgeB.WatchRoom(f.room, WatchAll)
	defer wRoomA.Close()
	wRoomAPair := edgeB.WatchRoom(f.room, WatchRoomChanged)
	defer wRoomAPair.Close()
	wRoomB := edgeB.WatchRoom(roomB.ID, WatchAll)
	defer wRoomB.Close()
	wNodeA := edgeB.WatchNode(nodeA)
	defer wNodeA.Close()
	wNodeB := edgeB.WatchNode(nodeB)
	defer wNodeB.Close()

	// 1. node.online for nodeA on edgeA wakes wRoomA and wNodeA on edgeB,
	//    and wakes ZERO of wRoomAPair, wRoomB, wNodeB.
	fnA := connectLeased(t, edgeA, nodeA)
	assertWoken(t, wRoomA.C(), "wRoomA on nodeA online")
	assertWoken(t, wNodeA.C(), "wNodeA on nodeA online")
	fencePubSub(t, edgeA, edgeB)
	assertNotWoken(t, wRoomAPair.C(), "wRoomAPair on nodeA online")
	assertNotWoken(t, wRoomB.C(), "wRoomB on nodeA online")
	assertNotWoken(t, wNodeB.C(), "wNodeB on nodeA online")

	// 2. eventPresence for nodeA on edgeA wakes wRoomA on edgeB,
	//    and wakes ZERO of wRoomAPair, wRoomB, wNodeA, wNodeB.
	blob := &proto.PresenceBlob{CT: "ct", Sig: "sig", Keys: map[string]string{"fp": "k"}}
	if err := fnA.ctrl.Send(proto.Msg{Type: proto.TypePresence, Key: "agents", Seq: 1, Blob: blob}); err != nil {
		t.Fatal(err)
	}
	assertWoken(t, wRoomA.C(), "wRoomA on nodeA agents")
	fencePubSub(t, edgeA, edgeB)
	assertNotWoken(t, wRoomAPair.C(), "wRoomAPair on nodeA agents")
	assertNotWoken(t, wRoomB.C(), "wRoomB on nodeA agents")
	assertNotWoken(t, wNodeA.C(), "wNodeA on nodeA agents")
	assertNotWoken(t, wNodeB.C(), "wNodeB on nodeA agents")

	// 3. node.offline for nodeA on edgeA wakes wRoomA and wNodeA on edgeB,
	//    and wakes ZERO of wRoomAPair, wRoomB, wNodeB.
	_ = fnA.sess.Close()
	assertWoken(t, wRoomA.C(), "wRoomA on nodeA offline")
	assertWoken(t, wNodeA.C(), "wNodeA on nodeA offline")
	fencePubSub(t, edgeA, edgeB)
	assertNotWoken(t, wRoomAPair.C(), "wRoomAPair on nodeA offline")
	assertNotWoken(t, wRoomB.C(), "wRoomB on nodeA offline")
	assertNotWoken(t, wNodeB.C(), "wNodeB on nodeA offline")
}

// pongObserveConn wraps a Redis TCP connection and signals pongCh whenever a
// RESP pubsub pong reply is read from the server.
type pongObserveConn struct {
	net.Conn
	pongCh chan<- struct{}
}

func (c *pongObserveConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && bytes.Contains(bytes.ToLower(b[:n]), []byte("pong")) {
		select {
		case c.pongCh <- struct{}{}:
		default:
		}
	}
	return n, err
}

// Proves redisBus.consume stays responsive to pub/sub events and PING/PONG
// watchdogs (never fires onUnsubscribed) while onResync reconciles rooms
// asynchronously.
func TestRedisBusConsumeStaysResponsiveDuringAsyncOnResync(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	pongCh := make(chan struct{}, 8)
	var dialer net.Dialer
	c := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		DialTimeout:  15 * time.Second,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &pongObserveConn{Conn: conn, pongCh: pongCh}, nil
		},
	})
	t.Cleanup(func() { c.Close() })

	reconcileEntered := make(chan struct{}, 1)
	releaseReconcile := make(chan struct{})
	resyncDone := make(chan struct{}, 1)
	liveReceived := make(chan struct{}, 1)
	var unsubscribed atomic.Int32

	st := store.NewCache(store.NewRedis(c, "a"))
	room, err := st.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodeKey := newKey(t)
	if _, err := st.AddNode(room.ID, nodeKey, "n1"); err != nil {
		t.Fatal(err)
	}
	fullRoom, ok, err := st.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room = (%v, %v)", ok, err)
	}

	// Build a Mesh wired like NewRedis, but with short pub/sub ping intervals
	// and a gated Store.Room that blocks reconcileRoom across multiple PING/PONG cycles.
	gStore := &gatedRoomStore{
		Store:       st,
		roomID:      fullRoom.ID,
		resultRoom:  fullRoom,
		returnFound: true,
		entered:     reconcileEntered,
		release:     releaseReconcile,
	}
	m := New(gStore)
	dir := newRedisDirectory(c, "a", "a.internal:7443", "")
	// Hold a node in room.ID so onResync reconciles it without kicking it.
	nd := &Node{Room: room.ID, Key: nodeKey, Kinds: []string{proto.StreamSSH}}
	nd.roomRev.Store(fullRoom.Rev)
	dir.put(nd)
	bus := newRedisBus(c, "a")
	bus.pingInterval = 25 * time.Millisecond
	bus.pingTimeout = 5 * time.Second
	m.reconcile = newRoomReconciler(ctx, m)
	m.nodes, m.events = dir, bus

	bus.onUnsubscribed = func() {
		unsubscribed.Add(1)
	}
	bus.onLiveChanged = func(string, string) {
		select {
		case liveReceived <- struct{}{}:
		default:
		}
	}
	bus.onResync = func() {
		gen := bus.subGen.Add(1)
		m.reconcile.scheduleResync(func() {
			if bus.subGen.Load() != gen {
				return
			}
			st.Resync()
			dir.resyncPresence()
			for _, roomID := range dir.rooms() {
				m.reconcileRoom(roomID)
			}
			m.notifyRoomChanged("")
			select {
			case resyncDone <- struct{}{}:
			default:
			}
		})
	}

	go bus.run(ctx)

	select {
	case <-reconcileEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("async onResync did not start reconcileRoom")
	}

	// Prove consume() processes pub/sub events and completes multiple PING/PONG
	// watchdog cycles while onResync remains blocked (no wall-clock sleep).
	otherBus := newRedisBus(c, "b")
	otherBus.liveChanged(room.ID, "fp-1")
	select {
	case <-liveReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("consume() did not process pub/sub message while onResync was blocked")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-pongCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("consume() did not complete pubsub PING/PONG cycle %d while onResync was blocked", i+1)
		}
	}
	if got := unsubscribed.Load(); got != 0 {
		t.Fatalf("bus unsubscribed %d times while onResync was running asynchronously; want 0", got)
	}

	close(releaseReconcile)
	select {
	case <-resyncDone:
	case <-time.After(5 * time.Second):
		t.Fatal("async onResync did not complete after release")
	}
	if got := unsubscribed.Load(); got != 0 {
		t.Fatalf("bus unsubscribed %d times after onResync; want 0", got)
	}
}

type cmdCountHook struct {
	mu     sync.Mutex
	counts map[string]int
	scans  []string
}

func (h *cmdCountHook) reset() {
	h.mu.Lock()
	h.counts = map[string]int{}
	h.scans = nil
	h.mu.Unlock()
}

func (h *cmdCountHook) count(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[strings.ToLower(name)]
}

func (h *cmdCountHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *cmdCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		if h.counts == nil {
			h.counts = map[string]int{}
		}
		name := strings.ToLower(cmd.Name())
		h.counts[name]++
		if name == "scan" {
			var parts []string
			for _, a := range cmd.Args() {
				if s, ok := a.(string); ok {
					parts = append(parts, s)
				}
			}
			h.scans = append(h.scans, strings.Join(parts, " "))
		}
		h.mu.Unlock()
		return next(ctx, cmd)
	}
}

func (h *cmdCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.mu.Lock()
		if h.counts == nil {
			h.counts = map[string]int{}
		}
		for _, cmd := range cmds {
			h.counts[strings.ToLower(cmd.Name())]++
		}
		h.mu.Unlock()
		return next(ctx, cmds)
	}
}

// Proves HasLiveSubscriber executes at most 1 batched MGET call (and 0 serial
// GET calls) regardless of device count in the room.
func TestHasLiveSubscriberUsesSingleBatchedMGet(t *testing.T) {
	t.Parallel()
	mr, c := newMiniredisClient(t)
	hook := &cmdCountHook{}
	c.AddHook(hook)

	st := store.NewCache(store.NewRedis(c, "a"))
	m := NewRedis(t.Context(), st, c, "a", "a.internal:7443", "")
	t.Cleanup(m.Close)

	// Wait for the Redis pubsub subscription + initial onResync to finish BEFORE
	// any local room mutations (AddDevice itself bumps m.Generation()), so
	// store.Cache is guaranteed live (serving Room from RAM rather than falling
	// back to GET).
	waitFor(t, "mesh subscribed and cache live", func() bool {
		return m.Generation() > 0 && mr.PubSubNumSub(redisEvents)[redisEvents] == 1
	})

	admin := newKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	var lastDev store.Device
	for i := range 5 {
		d, err := m.AddDevice(room.ID, newKey(t), "dev-"+string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
		lastDev = d
	}
	waitFor(t, "room cached", func() bool {
		_, ok, err := st.Room(room.ID)
		return err == nil && ok
	})

	// 1. No live subscriber: 1 MGET, 0 GET.
	hook.reset()
	if m.HasLiveSubscriber(room.ID) {
		t.Fatal("HasLiveSubscriber = true, want false")
	}
	if gets, mgets := hook.count("get"), hook.count("mget"); gets != 0 || mgets != 1 {
		t.Fatalf("HasLiveSubscriber (none) redis calls: GET=%d MGET=%d, want GET=0 MGET=1", gets, mgets)
	}

	// 2. Last device opts in: still 1 MGET, 0 GET, returns true.
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:          lastDev.Fingerprint(),
		RoomID:      room.ID,
		Platform:    "ios",
		Env:         "prod",
		Token:       "tok-1",
		LiveEnabled: true,
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	hook.reset()
	if !m.HasLiveSubscriber(room.ID) {
		t.Fatal("HasLiveSubscriber = false, want true")
	}
	if gets, mgets := hook.count("get"), hook.count("mget"); gets != 0 || mgets != 1 {
		t.Fatalf("HasLiveSubscriber (enabled) redis calls: GET=%d MGET=%d, want GET=0 MGET=1", gets, mgets)
	}
}

// Proves readPresence scans tunn:edge:*:nodes (skipping 30-day :note and 24h
// :seen keys) instead of SCAN tunn:node:*.
func TestReadPresenceScansEdgeNodeSetsNotNodeKeyspace(t *testing.T) {
	t.Parallel()
	mr, c := newMiniredisClient(t)
	hook := &cmdCountHook{}
	c.AddHook(hook)

	dirA := newRedisDirectory(c, "edge-a", "a.internal:7443", "iad")
	dirB := newRedisDirectory(c, "edge-b", "b.internal:7443", "sjc")

	// Plant many 30-day :note and 24h :seen keys in Redis.
	for i := range 200 {
		k := "old-node-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String()
		mr.Set(redisNodeNoteKey(k), "historical note")
		mr.Set(redisNodeSeenKey(k), "1700000000")
	}
	remoteKey := newKey(t)
	dirB.put(&Node{Room: "room-1", Key: remoteKey, Kinds: []string{proto.StreamSSH}})

	hook.reset()
	view, err := dirA.readPresence()
	if err != nil {
		t.Fatalf("readPresence: %v", err)
	}
	if len(view) != 1 || view[remoteKey].EdgeID != "edge-b" {
		t.Fatalf("readPresence view = %+v, want 1 remote node from edge-b", view)
	}
	hook.mu.Lock()
	scans := append([]string(nil), hook.scans...)
	hook.mu.Unlock()
	if len(scans) == 0 {
		t.Fatal("expected SCAN on tunn:edge:*:nodes")
	}
	for _, s := range scans {
		if strings.Contains(s, "tunn:node:") {
			t.Fatalf("readPresence scanned tunn:node:* keyspace: %q", s)
		}
		if !strings.Contains(s, "tunn:edge:*:nodes") {
			t.Fatalf("unexpected SCAN pattern: %q", s)
		}
	}
}

// Proves redisDirectory.refresh() succeeds reliably without TxFailedErr even
// under continuous concurrent put()/remove() churn on tunn:edge:<id>:nodes.
func TestRedisRefreshSucceedsUnderContinuousChurn(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	dir := a.nodes.(*redisDirectory)

	healthyKey := f.addNode(t, a, "healthy")
	dir.put(&Node{Room: f.room, Key: healthyKey, Kinds: []string{proto.StreamSSH}})
	f.mr.SetTTL(redisNodeKey(healthyKey), 5*time.Second)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			k := newKey(t)
			for {
				select {
				case <-stop:
					return
				default:
				}
				n := &Node{Room: f.room, Key: k, Kinds: []string{proto.StreamSSH}}
				dir.put(n)
				dir.remove(n)
			}
		}(g)
	}

	for i := range 20 {
		if !dir.refresh() {
			close(stop)
			wg.Wait()
			t.Fatalf("refresh() attempt %d failed under concurrent put/remove churn", i)
		}
	}
	close(stop)
	wg.Wait()

	if ttl := f.mr.TTL(redisNodeKey(healthyKey)); ttl != leaseTTL {
		t.Fatalf("healthy node lease TTL = %v, want %v", ttl, leaseTTL)
	}
	if fails, _ := dir.refreshState(); fails != 0 {
		t.Fatalf("refreshFails = %d, want 0", fails)
	}
}

// Proves NodeAttachable and NodeRegistration check in-memory held/presence
// with ZERO Redis GETs on misses while d.live is true.
func TestLivePresenceAvoidsRedisGetOnMiss(t *testing.T) {
	t.Parallel()
	_, c := newMiniredisClient(t)
	hook := &cmdCountHook{}
	c.AddHook(hook)

	st := store.NewCache(store.NewRedis(c, "a"))
	m := NewRedis(t.Context(), st, c, "a", "a.internal:7443", "")
	t.Cleanup(m.Close)

	dir := m.nodes.(*redisDirectory)
	waitFor(t, "dir live", func() bool {
		dir.mu.Lock()
		live := dir.live
		dir.mu.Unlock()
		return live
	})

	missingKey := newKey(t)
	hook.reset()
	if m.NodeAttachable("room-1", missingKey) {
		t.Fatal("NodeAttachable for missing node = true, want false")
	}
	if reg, ok := m.NodeRegistration("room-1", missingKey); ok || reg != "" {
		t.Fatalf("NodeRegistration for missing node = (%q, %v), want empty/false", reg, ok)
	}
	if gets := hook.count("get"); gets != 0 {
		t.Fatalf("live presence miss fired %d Redis GETs, want 0", gets)
	}

}

type gateAfterMGetHook struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h *gateAfterMGetHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *gateAfterMGetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *gateAfterMGetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if strings.EqualFold(cmd.Name(), "mget") && h.armed.CompareAndSwap(true, false) {
			select {
			case h.entered <- struct{}{}:
			default:
			}
			<-h.release
		}
		return err
	}
}

// Proves a local put() (and put()+remove()) racing with an in-flight
// resyncPresence() never leaves a stale remote presence entry in d.remoteLeases.
func TestRedisResyncPresenceDoesNotInstallStaleRemoteOverLocalPut(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	cA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	cB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		cA.Close()
		cB.Close()
	})
	hook := &gateAfterMGetHook{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	cA.AddHook(hook)

	dirA := newRedisDirectory(cA, "edge-a", "a.internal:7443", "iad")
	dirB := newRedisDirectory(cB, "edge-b", "b.internal:7443", "sjc")

	heldKey := newKey(t)
	removedKey := newKey(t)
	remoteOnlyKey := newKey(t)
	dirB.put(&Node{Room: "room-1", Key: heldKey, Kinds: []string{proto.StreamSSH}})
	dirB.put(&Node{Room: "room-1", Key: removedKey, Kinds: []string{proto.StreamSSH}})
	dirB.put(&Node{Room: "room-1", Key: remoteOnlyKey, Kinds: []string{proto.StreamSSH}})

	// Arm the hook so readPresence() fetches all 3 edge-b leases from Redis and
	// pauses right before applyPresence() runs.
	hook.armed.Store(true)
	resyncDone := make(chan struct{})
	go func() {
		defer close(resyncDone)
		dirA.resyncPresence()
	}()
	select {
	case <-hook.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resyncPresence MGET")
	}

	// While readPresence() is paused with the stale edge-b snapshot:
	// 1. heldKey reconnects locally to edge-a (remains held).
	// 2. removedKey reconnects locally to edge-a and then disconnects before applyPresence.
	heldNode := &Node{Room: "room-1", Key: heldKey, Kinds: []string{proto.StreamSSH}}
	removedNode := &Node{Room: "room-1", Key: removedKey, Kinds: []string{proto.StreamSSH}}
	dirA.put(heldNode)
	dirA.put(removedNode)
	dirA.remove(removedNode)

	close(hook.release)
	select {
	case <-resyncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resyncPresence to finish")
	}

	dirA.mu.Lock()
	_, staleHeld := dirA.remoteLeases[heldKey]
	_, staleRemoved := dirA.remoteLeases[removedKey]
	remoteLease, hasRemote := dirA.remoteLeases[remoteOnlyKey]
	_, isHeld := dirA.held[heldKey]
	dirA.mu.Unlock()

	if staleHeld {
		t.Fatalf("applyPresence installed stale remote entry for locally held node %s", heldKey)
	}
	if staleRemoved {
		t.Fatalf("applyPresence installed stale remote entry for locally put+removed node %s", removedKey)
	}
	if !isHeld {
		t.Fatalf("heldKey %s missing from dirA.held", heldKey)
	}
	if !hasRemote || remoteLease.EdgeID != "edge-b" {
		t.Fatalf("remoteOnlyKey presence = (%+v, %v), want edge-b", remoteLease, hasRemote)
	}
}

// ── Room change hooks (folded from watch_test.go) ───────────────────────────

func TestOnRoomChangedMultipleHooks(t *testing.T) {
	t.Parallel()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)

	var order []string
	m.OnRoomChanged(nil) // ignored safely
	m.OnRoomChanged(func(roomID string) { order = append(order, "first:"+roomID) })
	m.OnRoomChanged(func(roomID string) { order = append(order, "second:"+roomID) })

	m.notifyRoomChanged("room-1")
	m.notifyRoomChanged("")

	want := []string{"first:room-1", "second:room-1", "first:", "second:"}
	if !slices.Equal(order, want) {
		t.Fatalf("hook invocation order = %v, want %v", order, want)
	}
}
