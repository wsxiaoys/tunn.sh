package store

import (
	"container/list"
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/redis/go-redis/v9"
)

// cacheMaxRooms caps the rooms one edge keeps in RAM. It is a memory guard,
// not a tuning knob: the least recently used room goes first.
const cacheMaxRooms = 1024

// Cache is an edge's RAM cache in front of the Redis store. It caches rooms by
// id at their revision, plus a key → room index
// derived from the cached rooms' members — never from tunn:key: reads on
// their own, so the index cannot disagree with the rooms it points into.
// Mutations go straight to the Redis store; the room each one commits is
// applied here at its new revision, so the edge reads its own writes.
//
// The two reads differ on purpose (§5.3):
//
//   - Room serves the cached room from RAM. It is what display and
//     reconciliation read.
//   - Lookup is what every grant reads (Mesh.Resolve, the web sign-in, the
//     SSH front door, the TUI and commands), so it revalidates: one
//     HGET tunn:rooms <id> compared to the cached revision, and a read
//     through on any mismatch. A key the cache does not index is
//     always read through: there is no negative caching, so a device just
//     approved on another edge is found at once.
//
// The cache is authoritative only while live: from Unsubscribed until the
// next Resync completes every read goes through to Redis and warms
// nothing. Events are applied compare-and-apply on the revision
// (ApplyRoomChanged), and a room's revision never goes back (see floor).
// There is no TTL.
type Cache struct {
	*Redis

	mu    sync.Mutex
	live  bool                     // subscribed and resynced
	seq   uint64                   // advanced by every change to the cached set; a read through warms only if it did not move
	lru   *list.List               // of *Room, most recently used first
	rooms map[string]*list.Element // room id → its element in lru
	keys  map[string]string        // member key → id of the cached room listing it
	// floor is the highest revision observed for a room, from an event
	// (ApplyRoomChanged) or this edge's own commit (applyCommitted). A room
	// below its floor is never cached again: without it a change that lands
	// after a newer one evicted the entry — a late own-commit for rev N while
	// an event for rev N+1 has already cleared it — reinstalls the older room
	// (compare-and-apply has nothing left to compare against), and the cache
	// is stuck behind the room it serves keys from.
	floor map[string]uint64
}

// floorClosed is the floor recorded for a room that no longer exists: no
// revision can be below it, so a stale read cannot resurrect a closed room.
const floorClosed = ^uint64(0)

// NewCache returns the cache in front of r. It starts not live: until the
// first Resync, every read goes through.
func NewCache(r *Redis) *Cache {
	c := &Cache{Redis: r, lru: list.New(), rooms: map[string]*list.Element{}, keys: map[string]string{}, floor: map[string]uint64{}}
	r.committed = c.applyCommitted
	return c
}

// Room returns a snapshot of room id: from RAM while live, else read
// through.
func (c *Cache) Room(id string) (Room, bool, error) {
	c.mu.Lock()
	if c.live {
		if r, ok := c.get(id); ok {
			c.mu.Unlock()
			return r, true, nil
		}
	}
	seq := c.seq
	c.mu.Unlock()
	r, ok, err := c.Redis.Room(id)
	if ok {
		c.warm(r, seq)
	}
	return r, ok, err
}

// Lookup finds the room and member for key, revalidating a cached room
// against tunn:rooms; see Cache.
func (c *Cache) Lookup(key string) (Room, Member, bool, error) {
	c.mu.Lock()
	var cached Room
	hit := false
	if c.live {
		if id, ok := c.keys[key]; ok {
			cached, hit = c.get(id)
		}
	}
	seq := c.seq
	c.mu.Unlock()
	if hit {
		if m, ok := cached.MemberByKey(key); ok {
			rev, err := c.currentRev(cached.ID)
			if err != nil {
				return Room{}, Member{}, false, unavailable(err)
			}
			if rev == cached.Rev {
				return cached, m, true, nil
			}
		}
	}
	r, m, ok, err := c.Redis.Lookup(key)
	if ok {
		c.warm(r, seq)
	}
	return r, m, ok, err
}

// currentRev reads room id's revision from tunn:rooms: 0 when the entry is
// missing (a closed room), which no cached room matches.
func (c *Cache) currentRev(id string) (uint64, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var s string
	err := readWithRetry(ctx, func(ctx context.Context) (err error) {
		s, err = c.c.HGet(ctx, redisRoomsKey, id).Result()
		return err
	})
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rev, _ := strconv.ParseUint(s, 10, 64)
	return rev, nil
}

// ApplyRoomChanged applies room.changed{id, rev, closed} from another edge:
// a cached copy older than rev is evicted, as is a closed room; an older or
// equal revision is ignored, so reordered events are harmless. The next
// read fetches the room again.
func (c *Cache) ApplyRoomChanged(id string, rev uint64, closed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	if closed {
		c.floor[id] = floorClosed
	} else if rev > c.floor[id] {
		c.floor[id] = rev
	}
	if e, ok := c.rooms[id]; ok && (closed || e.Value.(*Room).Rev < rev) {
		c.evict(id)
	}
	c.pruneFloors()
}

// Unsubscribed marks the event subscription down: events may be missed, so
// the cache stops being authoritative until the next Resync.
func (c *Cache) Unsubscribed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live = false
	c.seq++
}

// Resync runs on every (re)subscribe, after the subscription is confirmed
// and before its events are handled: it reads the revisions of the cached
// rooms with one HMGET, refetches the rooms whose revision moved in one
// pipeline (evicting those that are gone), and then makes the cache live.
// If Redis fails meanwhile, the cache is emptied instead: an empty cache is
// trivially current, and the events from here on keep it so.
func (c *Cache) Resync() {
	c.mu.Lock()
	c.live = false
	c.seq++
	ids := make([]string, 0, len(c.rooms))
	had := map[string]uint64{}
	for id, e := range c.rooms {
		ids = append(ids, id)
		had[id] = e.Value.(*Room).Rev
	}
	c.mu.Unlock()

	fetched, err := c.fetchMoved(ids, had)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.lru.Init()
		clear(c.rooms)
		clear(c.keys)
	} else {
		for id, r := range fetched {
			switch {
			case r != nil:
				c.put(*r)
			case c.cachedRev(id) == had[id]:
				c.evict(id) // gone, and not rewritten by this edge since
			}
		}
	}
	c.seq++
	c.live = true
}

// fetchMoved returns the rooms among ids whose tunn:rooms revision differs
// from had, read again: nil for a room that no longer exists.
func (c *Cache) fetchMoved(ids []string, had map[string]uint64) (map[string]*Room, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ctx, cancel := redisCtx()
	defer cancel()
	revs, err := c.c.HMGet(ctx, redisRoomsKey, ids...).Result()
	if err != nil {
		return nil, err
	}
	var moved []string
	for i, id := range ids {
		var rev uint64
		if s, ok := revs[i].(string); ok {
			rev, _ = strconv.ParseUint(s, 10, 64)
		}
		if rev != had[id] {
			moved = append(moved, id)
		}
	}
	if len(moved) == 0 {
		return nil, nil
	}
	gets := make([]*redis.StringCmd, len(moved))
	if _, err := c.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, id := range moved {
			gets[i] = p.Get(ctx, redisRoomKey(id))
		}
		return nil
	}); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	out := make(map[string]*Room, len(moved))
	for i, id := range moved {
		b, err := gets[i].Bytes()
		switch {
		case errors.Is(err, redis.Nil):
			out[id] = nil
		case err != nil:
			return nil, err
		default:
			r, err := decodeRedisRoom(id, b)
			if err != nil {
				return nil, err
			}
			out[id] = r
		}
	}
	return out, nil
}

// applyCommitted applies a room this edge just committed (the Redis
// store's committed hook): r at its new revision, or, closed, its removal.
func (c *Cache) applyCommitted(r Room, closed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	if closed {
		c.floor[r.ID] = floorClosed
		c.evict(r.ID)
		return
	}
	if r.Rev > c.floor[r.ID] {
		c.floor[r.ID] = r.Rev
	}
	c.put(r)
}

// warm caches r, read through at seq, unless the cache is not live or its
// contents changed since the read began: the read may then predate an
// event that has already been applied.
func (c *Cache) warm(r Room, seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live && c.seq == seq {
		c.put(r)
	}
}

// get returns a copy of cached room id and marks it recently used.
func (c *Cache) get(id string) (Room, bool) {
	e, ok := c.rooms[id]
	if !ok {
		return Room{}, false
	}
	c.lru.MoveToFront(e)
	return e.Value.(*Room).clone(), true
}

// cachedRev is cached room id's revision, 0 if it is not cached.
func (c *Cache) cachedRev(id string) uint64 {
	if e, ok := c.rooms[id]; ok {
		return e.Value.(*Room).Rev
	}
	return 0
}

// put caches r if it is newer than the cached copy and no older than the
// room's revision floor (compare-and-apply). A room at revision 0 — stored
// before revisions existed — is not cached: tunn:rooms has no entry for it,
// which revalidation cannot tell from a closed room. It is cached from its
// next change on.
func (c *Cache) put(r Room) {
	if r.Rev == 0 || r.Rev < c.floor[r.ID] {
		return
	}
	if e, ok := c.rooms[r.ID]; ok {
		if e.Value.(*Room).Rev >= r.Rev {
			return
		}
		c.evict(r.ID)
	}
	r = r.clone()
	c.rooms[r.ID] = c.lru.PushFront(&r)
	for _, m := range r.Members {
		c.keys[m.Key] = r.ID
	}
	for c.lru.Len() > cacheMaxRooms {
		c.evict(c.lru.Back().Value.(*Room).ID)
	}
	c.pruneFloors()
}

// pruneFloors bounds the revision floor: it is a guard, not a cache — it is
// kept for a room that is no longer cached (that is the point) — so once it
// outgrows the room cap, the floors of rooms nothing holds are dropped.
func (c *Cache) pruneFloors() {
	if len(c.floor) <= cacheMaxRooms {
		return
	}
	for id := range c.floor {
		if _, ok := c.rooms[id]; !ok {
			delete(c.floor, id)
		}
	}
}

// evict drops cached room id and the keys indexed to it.
func (c *Cache) evict(id string) {
	e, ok := c.rooms[id]
	if !ok {
		return
	}
	c.lru.Remove(e)
	delete(c.rooms, id)
	for _, m := range e.Value.(*Room).Members {
		if c.keys[m.Key] == id {
			delete(c.keys, m.Key)
		}
	}
}
