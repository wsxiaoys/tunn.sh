package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// cmdRecorder is a go-redis hook recording every command a client sends,
// pipelined or not, as "name key" (e.g. "get tunn:room:x"); the handshake
// of a new connection is not recorded.
type cmdRecorder struct {
	mu   sync.Mutex
	cmds []string
}

func (h *cmdRecorder) record(c redis.Cmder) {
	s := c.Name()
	if s == "hello" || s == "client" {
		return
	}
	if args := c.Args(); len(args) > 1 {
		s += fmt.Sprint(" ", args[1])
	}
	h.mu.Lock()
	h.cmds = append(h.cmds, s)
	h.mu.Unlock()
}

// take returns the commands recorded since the last take.
func (h *cmdRecorder) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.cmds
	h.cmds = nil
	return out
}

func (h *cmdRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (h *cmdRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, c redis.Cmder) error {
		h.record(c)
		return next(ctx, c)
	}
}

func (h *cmdRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			h.record(c)
		}
		return next(ctx, cmds)
	}
}

// cacheEdge is one edge's cached store on a shared Redis, with the part of
// the mesh's event bus the cache depends on: a subscription to tunn:events
// that resyncs the cache on subscribe and hands the test each room.changed
// from another edge, so the test decides when (and whether) the cache
// applies it.
type cacheEdge struct {
	*Cache
	rec    *cmdRecorder
	events <-chan roomChangedEvent
}

func newCacheEdge(t *testing.T, mr *miniredis.Miniredis, id string) *cacheEdge {
	t.Helper()
	rec := &cmdRecorder{}
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	c.AddHook(rec)
	e := &cacheEdge{Cache: NewCache(NewRedis(c, id)), rec: rec}

	sub := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { sub.Close() })
	ps := sub.Subscribe(t.Context(), RedisEvents)
	t.Cleanup(func() { ps.Close() })
	if _, err := ps.Receive(t.Context()); err != nil { // the subscribe confirmation
		t.Fatal(err)
	}
	e.Resync()
	events := make(chan roomChangedEvent, 64)
	go func() {
		for msg := range ps.Channel() {
			var ev roomChangedEvent
			if json.Unmarshal([]byte(msg.Payload), &ev) == nil && ev.Edge != id {
				events <- ev
			}
		}
	}()
	e.events = events
	rec.take()
	return e
}

// next returns the next room.changed from another edge, not yet applied.
func (e *cacheEdge) next(t *testing.T) roomChangedEvent {
	t.Helper()
	select {
	case ev := <-e.events:
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no room.changed received")
	}
	return roomChangedEvent{}
}

func (e *cacheEdge) apply(ev roomChangedEvent) { e.ApplyRoomChanged(ev.Room, ev.Rev, ev.Closed) }

// deliver applies the next room.changed from another edge.
func (e *cacheEdge) deliver(t *testing.T) roomChangedEvent {
	t.Helper()
	ev := e.next(t)
	e.apply(ev)
	return ev
}

// cached reports room id's cached revision (0: not cached).
func (e *cacheEdge) cached(id string) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cachedRev(id)
}

func wantCmds(t *testing.T, step string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: redis commands = %q, want %q", step, got, want)
	}
}

// A live cache serves Room and Lookup from RAM — no Redis command at all,
// even with the backing room corrupted behind its back. Out of service
// (unsubscribed), the same reads go to Redis.
func TestCacheServesReadsFromRAM(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	e := newCacheEdge(t, mr, "a")
	admin := newKey(t)
	room, err := e.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	e.rec.take()

	// The bytes in Redis are now garbage: only RAM can still answer.
	mr.Set(redisRoomKey(room.ID), "not json")
	for range 3 {
		r, ok, _ := e.Room(room.ID)
		if !ok || r.ID != room.ID || r.Rev != 1 || len(r.Devices) != 1 {
			t.Fatalf("Room from cache = %+v, %v", r, ok)
		}
	}
	wantCmds(t, "Room", e.rec.take())

	res, ok, _ := e.Lookup(admin)
	if !ok || res.Room.ID != room.ID || !res.IsDevice() {
		t.Fatalf("Lookup from cache = %+v %v", res, ok)
	}
	wantCmds(t, "Lookup", e.rec.take())

	e.Unsubscribed()
	if _, ok, _ := e.Room(room.ID); ok {
		t.Fatal("unsubscribed Room did not read through to Redis")
	}
	wantCmds(t, "unsubscribed Room", e.rec.take(), "get "+redisRoomKey(room.ID))
}

// A room returned by the cache is a copy: changing it changes nothing
// cached.
func TestCacheReturnsCopies(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	e := newCacheEdge(t, mr, "a")
	room, err := e.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	r, _, _ := e.Room(room.ID)
	r.Devices[0].Name = "changed"
	if r, _, _ := e.Room(room.ID); r.Devices[0].Name == "changed" {
		t.Fatal("caller's change reached the cache")
	}
}

// The cached store keeps the store's rules (store_test.go).
func TestCacheNodes(t *testing.T) { testNodes(t, newCacheEdge(t, miniredis.RunT(t), "a")) }
func TestCacheRenameDualRole(t *testing.T) {
	t.Parallel()
	testRenameDualRole(t, newCacheEdge(t, miniredis.RunT(t), "a"))
}
func TestCacheDerivedNames(t *testing.T) {
	t.Parallel()
	testDerivedNames(t, newCacheEdge(t, miniredis.RunT(t), "a"))
}
func TestCacheRevIncrements(t *testing.T) {
	t.Parallel()
	testRevIncrements(t, newCacheEdge(t, miniredis.RunT(t), "a"))
}

// The 2-instance test: two edges with caches on one Redis.
func TestCacheTwoInstances(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")
	admin, box := newKey(t), newKey(t)

	// Created on A → resolves on B: a miss reads through and warms.
	room, err := a.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	b.deliver(t) // B caches nothing of it yet: ignored
	if res, ok, _ := b.Lookup(admin); !ok || res.Room.ID != room.ID || !res.IsDevice() {
		t.Fatalf("B lookup of A's room: %+v %v", res, ok)
	}
	wantCmds(t, "B miss", b.rec.take(), "get "+redisKeyKey(admin), "get "+redisRoomKey(room.ID))
	if _, ok, _ := b.Room(room.ID); !ok || b.cached(room.ID) != 1 {
		t.Fatalf("B did not warm the room: cached rev %d", b.cached(room.ID))
	}
	wantCmds(t, "B warm", b.rec.take())

	// Node revoked on A → B keeps granting the key until the room.changed
	// is applied: with the cache live, Lookup serves from RAM, so a
	// revocation is seen when its event arrives (the eventual-consistency
	// contract), not synchronously.
	if _, err := a.AddNode(room.ID, box, "gpu"); err != nil {
		t.Fatal(err)
	}
	b.deliver(t)
	if _, ok, _ := b.Lookup(box); !ok {
		t.Fatal("B does not find A's new node")
	}
	if _, err := a.RemoveNode(room.ID, "gpu"); err != nil {
		t.Fatal(err)
	}
	if b.cached(room.ID) != 2 {
		t.Fatalf("B's cached rev = %d, want the pre-revocation 2", b.cached(room.ID))
	}
	b.rec.take()
	if _, ok, _ := b.Lookup(box); !ok {
		t.Fatal("B stopped granting a key removed on A before the event arrived: the cache is live")
	}
	wantCmds(t, "B serves the live cache from RAM", b.rec.take())
	b.deliver(t)
	if r, _, _ := b.Room(room.ID); r.Rev != 3 || b.cached(room.ID) != 3 {
		t.Fatalf("after the event B holds rev %d (cached %d), want 3", r.Rev, b.cached(room.ID))
	}
	if _, ok, _ := b.Lookup(box); ok {
		t.Fatal("B still grants the key after its revocation event was applied")
	}

	// Events delivered out of order (rev 5, then 4) leave rev 5.
	for _, n := range []string{"n4", "n5"} {
		if _, err := a.AddNode(room.ID, newKey(t), n); err != nil {
			t.Fatal(err)
		}
	}
	ev4, ev5 := b.next(t), b.next(t)
	if ev4.Rev != 4 || ev5.Rev != 5 {
		t.Fatalf("events = rev %d, %d", ev4.Rev, ev5.Rev)
	}
	b.apply(ev5)
	if r, _, _ := b.Room(room.ID); r.Rev != 5 {
		t.Fatalf("after rev 5 B reads rev %d", r.Rev)
	}
	b.apply(ev4)
	if b.cached(room.ID) != 5 {
		t.Fatalf("a late rev 4 left B at rev %d", b.cached(room.ID))
	}
	b.rec.take()
	if r, _, _ := b.Room(room.ID); r.Rev != 5 {
		t.Fatalf("B reads rev %d after the late event", r.Rev)
	}
	wantCmds(t, "B after reorder", b.rec.take())

	// Pairing read-your-writes: A approves a device while B still holds
	// the room from before the approval; B's claim finds the device.
	browser := newKey(t)
	if _, err := a.EnrollDevice(room.ID, browser, "chrome-macos"); err != nil {
		t.Fatal(err)
	}
	if b.cached(room.ID) != 5 {
		t.Fatalf("B's cached rev = %d, want the pre-approval 5", b.cached(room.ID))
	}
	if res, ok, _ := b.Lookup(browser); !ok || res.Room.ID != room.ID || !res.IsDevice() {
		t.Fatalf("B claim lookup of the approved device: %+v %v", res, ok)
	}
	b.deliver(t)

	// B's subscription drops while A writes: B reads through meanwhile, and
	// the resync on resubscribe refetches exactly the changed rooms.
	other, err := a.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	b.deliver(t)
	b.Room(other.ID)
	b.Room(room.ID)
	if b.cached(other.ID) != 1 || b.cached(room.ID) != 6 {
		t.Fatalf("B cached revs %d, %d; want 1, 6", b.cached(other.ID), b.cached(room.ID))
	}
	b.Unsubscribed()
	if _, err := a.SetNodeRestricted(room.ID, "n4", true); err != nil {
		t.Fatal(err)
	}
	b.next(t) // the event B misses
	b.rec.take()
	if r, _, _ := b.Room(room.ID); r.Rev != 7 {
		t.Fatalf("unsubscribed B reads rev %d, want 7", r.Rev)
	}
	wantCmds(t, "B unsubscribed", b.rec.take(), "get "+redisRoomKey(room.ID))
	if b.cached(room.ID) != 6 {
		t.Fatalf("unsubscribed B warmed rev %d", b.cached(room.ID))
	}
	b.Resync()
	cmds := b.rec.take()
	if len(cmds) != 2 || !strings.HasPrefix(cmds[0], "hmget tunn:rooms") || cmds[1] != "get "+redisRoomKey(room.ID) {
		t.Fatalf("resync: redis commands = %q, want one hmget and a get of the changed room", cmds)
	}
	if b.cached(room.ID) != 7 || b.cached(other.ID) != 1 {
		t.Fatalf("after resync B cached revs %d, %d; want 7, 1", b.cached(room.ID), b.cached(other.ID))
	}
	b.Room(room.ID)
	wantCmds(t, "B after resync", b.rec.take())

	// CloseRoom on A evicts on B and frees its keys.
	if _, err := a.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if ev := b.deliver(t); !ev.Closed {
		t.Fatalf("close event = %+v", ev)
	}
	if b.cached(room.ID) != 0 {
		t.Fatal("B still caches the closed room")
	}
	b.mu.Lock()
	for _, k := range []string{admin, browser} {
		if _, ok := b.keys[k]; ok {
			t.Errorf("B still indexes a key of the closed room")
		}
	}
	b.mu.Unlock()
	if _, ok, _ := b.Room(room.ID); ok {
		t.Fatal("B reads the closed room")
	}
	if _, err := b.CreateRoom(admin); err != nil {
		t.Fatalf("the closed room's key cannot start a room on B: %v", err)
	}
}

// A room closed on A is seen by B once the close event is applied: with the
// cache live, Lookup serves the room from RAM, so a close is an event
// (ApplyRoomChanged closed=true), not a synchronous revalidation. A close the
// cache never hears of is caught by reading through while out of service.
func TestCacheRevalidationSeesClose(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")
	admin := newKey(t)
	room, err := a.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.Lookup(admin); !ok {
		t.Fatal("B lookup")
	}
	b.deliver(t) // the create event, before B's room is closed

	// Live, B keeps serving the room until the close event arrives.
	if _, err := a.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.Lookup(admin); !ok {
		t.Fatal("B stopped serving the room before the close event was applied")
	}
	ev := b.deliver(t)
	if !ev.Closed {
		t.Fatalf("close event = %+v", ev)
	}
	if _, ok, _ := b.Lookup(admin); ok {
		t.Fatal("B granted a key of a room closed on A after the close event")
	}

	// A close while B is out of service (its event is missed) is caught by
	// the read through: the room is gone from Redis.
	other, err := a.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	otherKey := other.Devices[0].Key
	if _, ok, _ := b.Lookup(otherKey); !ok {
		t.Fatal("B lookup of another room")
	}
	b.Unsubscribed()
	if _, err := a.CloseRoom(other.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.Lookup(other.Devices[0].Key); ok {
		t.Fatal("out-of-service B granted a key of a room closed on A")
	}
}

// A read through that began before an event was applied does not warm the
// cache: it may have read the room from before that event.
func TestCacheReadThroughRacingEventDoesNotWarm(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	e := newCacheEdge(t, mr, "a")
	room, err := e.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	stale, _, _ := e.Room(room.ID)
	e.ApplyRoomChanged(room.ID, 2, false)
	e.mu.Lock()
	seq := e.seq
	e.mu.Unlock()
	e.ApplyRoomChanged("another-room", 1, false)
	e.warm(stale, seq)
	if e.cached(room.ID) != 0 {
		t.Fatal("a read racing an event warmed the cache")
	}
}

// A room's revision never goes back. A change that lands after a newer one has
// already been applied must not reinstall the older room: an edge that evicted
// its copy on the newer event, and then skipped warming the newer read because
// its sequence had moved, would otherwise cache the older room behind the room
// it serves from — and keep serving that room's stale member keys, so a node
// keeps refusing a browser whose key was just re-authorized (or, in the other
// order, keeps accepting a key just revoked) until the room changes again.
func TestCacheRevisionNeverGoesBack(t *testing.T) {
	t.Parallel()
	c := NewCache(NewRedis(nil, "a"))
	at := func(rev uint64) Room {
		return Room{ID: "r", Rev: rev, Devices: []Device{{Name: "admin", Key: "k"}}}
	}
	c.put(at(7))                      // the room as this edge last served it
	c.ApplyRoomChanged("r", 9, false) // a newer revision on another edge evicts it
	c.applyCommitted(at(8), false)    // ...and this edge's own commit for an older revision lands late
	if _, ok := c.rooms["r"]; ok {
		t.Fatalf("cached rev %d after a newer revision was applied", c.cachedRev("r"))
	}
	c.put(at(9)) // a room at the floor is still cached
	if _, ok := c.rooms["r"]; !ok {
		t.Fatal("a room at the floor was not cached")
	}
}

// A closed room cannot be resurrected by a late read of the revision before
// it: the close raises the floor past every revision that may still arrive.
func TestCacheCloseBlocksStaleWarm(t *testing.T) {
	t.Parallel()
	c := NewCache(NewRedis(nil, "a"))
	stale := Room{ID: "r", Rev: 3, Devices: []Device{{Name: "admin", Key: "k"}}}
	c.ApplyRoomChanged("r", 4, true) // the room is gone
	c.put(stale)
	if _, ok := c.rooms["r"]; ok {
		t.Fatal("a stale read resurrected a closed room")
	}
}

// The cache holds at most cacheMaxRooms rooms, evicting the least recently
// used with its keys; a room at revision 0 is never cached.
func TestCacheBounds(t *testing.T) {
	t.Parallel()
	c := NewCache(NewRedis(nil, "a"))
	room := func(i int) Room {
		return Room{ID: fmt.Sprintf("room-%d", i), Rev: 1, Devices: []Device{{Key: fmt.Sprintf("key-%d", i)}}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range cacheMaxRooms {
		c.put(room(i))
	}
	c.get("room-0") // recently used: room-1 is now the oldest
	c.put(room(cacheMaxRooms))
	if c.lru.Len() != cacheMaxRooms || len(c.rooms) != cacheMaxRooms || len(c.keys) != cacheMaxRooms {
		t.Fatalf("sizes %d %d %d, want %d", c.lru.Len(), len(c.rooms), len(c.keys), cacheMaxRooms)
	}
	if _, ok := c.rooms["room-1"]; ok {
		t.Fatal("least recently used room kept")
	}
	if _, ok := c.keys["key-1"]; ok {
		t.Fatal("evicted room's key kept")
	}
	if _, ok := c.rooms["room-0"]; !ok {
		t.Fatal("recently used room evicted")
	}
	c.put(Room{ID: "legacy", Devices: []Device{{Key: "legacy-key"}}})
	if _, ok := c.rooms["legacy"]; ok {
		t.Fatal("a room at revision 0 was cached")
	}
}

// Redis down: a live cache holding the room still serves Lookup from RAM —
// that is the point of not revalidating synchronously — until the pubsub drop
// (or the PING watchdog) takes it out of service. From then every Lookup
// fails closed with ErrUnavailable, never a hit or a miss, and caches nothing
// of the failure: with Redis back the key is found.
func TestCacheUnavailable(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	e := newCacheEdge(t, mr, "a")
	admin := newKey(t)
	if _, err := e.CreateRoom(admin); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Lookup(admin); !ok || err != nil {
		t.Fatalf("Lookup: ok %v, %v", ok, err)
	}
	mr.Close()
	if _, ok, err := e.Lookup(admin); !ok || err != nil {
		t.Errorf("live Lookup with Redis down: ok %v, %v; want the cached room", ok, err)
	}
	e.Unsubscribed()
	if _, ok, err := e.Lookup(admin); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("cached Lookup out of service with Redis down: ok %v, %v; want %v", ok, err, ErrUnavailable)
	}
	if _, ok, err := e.Lookup(newKey(t)); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("uncached Lookup out of service with Redis down: ok %v, %v; want %v", ok, err, ErrUnavailable)
	}
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	e.Resync()
	if _, ok, err := e.Lookup(admin); !ok || err != nil {
		t.Errorf("Lookup with Redis back: ok %v, %v", ok, err)
	}
}

// A room closed (tombstoned) on A while B is unsubscribed is evicted by B's
// Resync rather than cached as a tombstone.
func TestCacheResyncEvictsTombstonedRoom(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")
	admin := newKey(t)
	room, err := a.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	b.deliver(t)
	if _, ok, err := b.Lookup(admin); !ok || err != nil {
		t.Fatalf("B Lookup: ok=%v err=%v", ok, err)
	}
	if b.cached(room.ID) != 1 {
		t.Fatalf("B did not cache room: rev=%d", b.cached(room.ID))
	}

	b.Unsubscribed()
	if _, err := a.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	b.next(t) // B misses the close event while unsubscribed

	b.Resync()
	if b.cached(room.ID) != 0 {
		t.Fatalf("B cached tombstoned room after Resync: rev=%d", b.cached(room.ID))
	}
	if _, ok, err := b.Room(room.ID); ok || err != nil {
		t.Fatalf("B Room(tombstoned) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := b.Lookup(admin); ok || err != nil {
		t.Fatalf("B Lookup(tombstoned) = (%v, %v), want (false, nil)", ok, err)
	}
}

// LookupAuthoritative reads through to Redis and sees a revocation committed on
// another edge even when the local RAM cache still serves the pre-revocation
// room, and does not warm or alter the RAM cache.
func TestCacheLookupAuthoritativeBypassesStaleCache(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")
	admin, box := newKey(t), newKey(t)

	room, err := a.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddNode(room.ID, box, "gpu"); err != nil {
		t.Fatal(err)
	}
	b.deliver(t)
	if _, ok, err := b.Lookup(box); !ok || err != nil {
		t.Fatalf("B initial Lookup(box) = (%v, %v), want (true, nil)", ok, err)
	}
	if b.cached(room.ID) != 2 {
		t.Fatalf("B cached rev = %d, want 2", b.cached(room.ID))
	}

	// Revoke on A without delivering the room.changed event to B.
	if _, err := a.RemoveNode(room.ID, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := b.Lookup(box); !ok || err != nil {
		t.Fatalf("B stale Lookup(box) = (%v, %v), want (true, nil)", ok, err)
	}
	if _, ok, err := b.LookupAuthoritative(box); ok || err != nil {
		t.Fatalf("B LookupAuthoritative(box) = (%v, %v), want (false, nil)", ok, err)
	}
	// Cache remains untouched at rev 2 until the event is delivered.
	if b.cached(room.ID) != 2 {
		t.Fatalf("B cached rev after LookupAuthoritative = %d, want 2", b.cached(room.ID))
	}
	if _, ok, err := b.Lookup(box); !ok || err != nil {
		t.Fatalf("B Lookup(box) after LookupAuthoritative = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestCacheExpiryFilteringAndNoRedisHammer(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")

	var clockMu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	a.Redis.now, a.now = clock, clock
	b.Redis.now, b.now = clock, clock

	admin := newKey(t)
	dualKey := newKey(t)
	ephKey := newKey(t)

	room, err := a.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddDevice(room.ID, dualKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	exp := now.Add(time.Minute)
	if _, err := a.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
		Name:      "ci-runner",
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EnrollNode(room.ID, dualKey, EnrollNodeOptions{
		Name:      "laptop",
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		b.deliver(t)
	}
	// Warm edge B's cache before expiry.
	if res, ok, err := b.Lookup(ephKey); err != nil || !ok || !res.IsNode() {
		t.Fatalf("B pre-expiry Lookup(ephKey) = (%+v, %v, %v)", res, ok, err)
	}
	a.rec.take()
	b.rec.take()

	// Advance clock deterministically past ExpiresAt with zero wall-clock sleep.
	clockMu.Lock()
	now = exp.Add(time.Second)
	clockMu.Unlock()

	// Repeated Cache.Lookup(ephKey) must return miss directly from RAM with ZERO Redis hits.
	for range 5 {
		if res, ok, err := a.Lookup(ephKey); err != nil || ok {
			t.Fatalf("A Lookup(expired ephKey) = (%+v, %v, %v), want miss", res, ok, err)
		}
		if res, ok, err := b.Lookup(ephKey); err != nil || ok {
			t.Fatalf("B Lookup(expired ephKey) = (%+v, %v, %v), want miss", res, ok, err)
		}
	}
	wantCmds(t, "A expired Cache.Lookup", a.rec.take())
	wantCmds(t, "B expired Cache.Lookup", b.rec.take())

	// Cache.Room filters expired nodes from RAM with ZERO Redis hits.
	rA, ok, err := a.Room(room.ID)
	if err != nil || !ok || len(rA.Nodes) != 0 {
		t.Fatalf("A Room(expired) = (%+v, %v, %v), want 0 nodes", rA.Nodes, ok, err)
	}
	wantCmds(t, "A expired Cache.Room", a.rec.take())

	// Dual-role key returns Device with Node == nil from RAM with ZERO Redis hits.
	dualRes, dualOK, err := b.Lookup(dualKey)
	if err != nil || !dualOK || !dualRes.IsDevice() || dualRes.IsNode() || len(dualRes.Room.Nodes) != 0 {
		t.Fatalf("B Lookup(dual expired) = (%+v, %v, %v), want Device-only with 0 nodes", dualRes, dualOK, err)
	}
	wantCmds(t, "B dual expired Cache.Lookup", b.rec.take())

	// LookupAuthoritative hits Redis and also filters expired nodes.
	if res, ok, err := b.LookupAuthoritative(ephKey); err != nil || ok {
		t.Fatalf("B LookupAuthoritative(expired) = (%+v, %v, %v), want miss", res, ok, err)
	}
	if len(b.rec.take()) == 0 {
		t.Fatal("LookupAuthoritative did not read from Redis")
	}

	// PruneExpiredNodes on A publishes room.changed and evicts expired keys cleanly on B.
	pruned, err := a.PruneExpiredNodes(room.ID)
	if err != nil || len(pruned) != 2 {
		t.Fatalf("A PruneExpiredNodes = (%+v, %v), want 2", pruned, err)
	}
	ev := b.deliver(t)
	if ev.Room != room.ID {
		t.Fatalf("unexpected room.changed event: %+v", ev)
	}
	if mr.Exists(redisKeyKey(ephKey)) {
		t.Fatal("tunn:key:<ephKey> not deleted after PruneExpiredNodes")
	}
}

func TestCacheForeignExpiredNodePruneCoherence(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a, b := newCacheEdge(t, mr, "a"), newCacheEdge(t, mr, "b")

	var clockMu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	a.Redis.now, a.now = clock, clock
	b.Redis.now, b.now = clock, clock

	adminA, adminB := newKey(t), newKey(t)
	kCreate, kMove, kDual := newKey(t), newKey(t), newKey(t)

	roomA, err := a.CreateRoom(adminA)
	if err != nil {
		t.Fatal(err)
	}
	roomB, err := a.CreateRoom(adminB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddDevice(roomA.ID, kDual, "dual-dev"); err != nil {
		t.Fatal(err)
	}
	exp := now.Add(time.Minute)
	if _, err := a.EnrollNode(roomA.ID, kCreate, EnrollNodeOptions{Name: "ci-create", ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EnrollNode(roomA.ID, kDual, EnrollNodeOptions{Name: "dual-dev", ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		b.deliver(t)
	}
	// Warm edge B cache for both rooms before expiry.
	if _, ok, err := b.Lookup(kCreate); err != nil || !ok {
		t.Fatalf("B warm Lookup(kCreate): ok=%v err=%v", ok, err)
	}
	if _, ok, err := b.Lookup(adminB); err != nil || !ok {
		t.Fatalf("B warm Lookup(adminB): ok=%v err=%v", ok, err)
	}
	rAPreRev := b.cached(roomA.ID)

	// Advance past expiry.
	clockMu.Lock()
	now = exp.Add(time.Second)
	clockMu.Unlock()

	// 1. CreateRoomWithName on edge A prunes room A through commitRoom, updating edge A cache
	// and publishing room.changed for room A and the new room C to edge B.
	roomC, err := a.CreateRoomWithName(kCreate, "fresh")
	if err != nil {
		t.Fatalf("A CreateRoomWithName(expired): %v", err)
	}
	if res, ok, err := a.Lookup(kCreate); err != nil || !ok || res.Room.ID != roomC.ID || !res.IsDevice() {
		t.Fatalf("A Lookup(kCreate) = (%+v, %v, %v)", res, ok, err)
	}
	if a.cached(roomA.ID) != rAPreRev+1 {
		t.Fatalf("A cached rev(roomA) = %d, want %d", a.cached(roomA.ID), rAPreRev+1)
	}

	ev1 := b.deliver(t)
	ev2 := b.deliver(t)
	if ev1.Room != roomA.ID || ev1.Rev != rAPreRev+1 {
		t.Fatalf("B event 1 = %+v, want roomA rev %d", ev1, rAPreRev+1)
	}
	if ev2.Room != roomC.ID || ev2.Rev != 1 {
		t.Fatalf("B event 2 = %+v, want roomC rev 1", ev2)
	}
	if res, ok, err := b.Lookup(kCreate); err != nil || !ok || res.Room.ID != roomC.ID || !res.IsDevice() {
		t.Fatalf("B Lookup(kCreate) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, ok, err := b.Room(roomA.ID); err != nil || !ok || rA.Rev != rAPreRev+1 {
		t.Fatalf("B Room(roomA) = (rev=%d, %v, %v), want rev %d", rA.Rev, ok, err, rAPreRev+1)
	}

	// 2. Dual-role key in room A remains protected across both edges.
	if _, err := a.CreateRoomWithName(kDual, "steal"); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("A CreateRoomWithName(dual) = %v, want ErrRoomCreated", err)
	}
	if _, err := a.AddNode(roomB.ID, kDual, "steal"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("A AddNode(dual) = %v, want ErrKeyTaken", err)
	}
	if res, ok, err := a.Lookup(kDual); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsDevice() {
		t.Fatalf("A Lookup(kDual) = (%+v, %v, %v)", res, ok, err)
	}
	if res, ok, err := b.Lookup(kDual); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsDevice() {
		t.Fatalf("B Lookup(kDual) = (%+v, %v, %v)", res, ok, err)
	}

	// 3. Cross-room EnrollNode from room A into room B prunes room A and stays coherent across edges.
	exp2 := clock().Add(time.Minute)
	if _, err := a.EnrollNode(roomA.ID, kMove, EnrollNodeOptions{Name: "ci-move", ExpiresAt: &exp2}); err != nil {
		t.Fatal(err)
	}
	b.deliver(t)
	if _, ok, err := b.Lookup(kMove); err != nil || !ok {
		t.Fatalf("B warm Lookup(kMove): ok=%v err=%v", ok, err)
	}
	rAMovePreRev := b.cached(roomA.ID)
	rBMovePreRev := b.cached(roomB.ID)

	clockMu.Lock()
	now = exp2.Add(time.Second)
	clockMu.Unlock()

	if _, err := a.EnrollNode(roomB.ID, kMove, EnrollNodeOptions{Name: "moved-ci"}); err != nil {
		t.Fatalf("A EnrollNode(roomB, expired in roomA): %v", err)
	}
	if res, ok, err := a.Lookup(kMove); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() || res.Node.Name != "moved-ci" {
		t.Fatalf("A Lookup(kMove) = (%+v, %v, %v)", res, ok, err)
	}
	if a.cached(roomA.ID) != rAMovePreRev+1 {
		t.Fatalf("A cached rev(roomA) after move = %d, want %d", a.cached(roomA.ID), rAMovePreRev+1)
	}

	evA := b.deliver(t)
	evB := b.deliver(t)
	if evA.Room != roomA.ID || evA.Rev != rAMovePreRev+1 {
		t.Fatalf("B move event 1 = %+v, want roomA rev %d", evA, rAMovePreRev+1)
	}
	if evB.Room != roomB.ID || evB.Rev != rBMovePreRev+1 {
		t.Fatalf("B move event 2 = %+v, want roomB rev %d", evB, rBMovePreRev+1)
	}
	if res, ok, err := b.Lookup(kMove); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() || res.Node.Name != "moved-ci" {
		t.Fatalf("B Lookup(kMove) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, ok, err := b.Room(roomA.ID); err != nil || !ok || rA.Rev != rAMovePreRev+1 {
		t.Fatalf("B Room(roomA) after move = (rev=%d, %v, %v), want rev %d", rA.Rev, ok, err, rAMovePreRev+1)
	}
}
