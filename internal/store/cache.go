package store

import (
	"container/list"
	"errors"
	"strconv"
	"sync"
	"time"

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
// Both reads serve from RAM while the cache is live:
//
//   - Room serves the cached room. It is what display and
//     reconciliation read.
//   - Lookup is what every grant reads (Mesh.Resolve, the web sign-in, the
//     SSH front door, the TUI and commands). A live hit is served from
//     RAM with no Redis round trip; a key the cache does not index is
//     always read through: there is no negative caching, so a device just
//     approved on another edge is found at once.
//
// The cache is authoritative only while live: from Unsubscribed until the
// next Resync completes every read goes through to Redis and warms
// nothing. Events are applied compare-and-apply on the revision
// (ApplyRoomChanged), and a room's revision never goes back (see floor).
// There is no TTL.
//
// Serving a hit from RAM makes the cache eventually consistent rather than
// synchronously revalidated: a revocation, a downgrade or a close made on
// another edge is seen once its room.changed is applied, which is bounded by
// the pubsub delivery (~100 ms cross-region) — and any live session of the
// affected key is torn down by the mesh's own reconcile, from the same
// event. A silently blackholed Redis is what the subscription's PING
// watchdog bounds: it takes the cache out of service (Unsubscribed) within
// seconds, after which every read fails closed through Redis rather than
// serving a stale room.
type Cache struct {
	*Redis

	mu       sync.Mutex
	live     bool                     // subscribed and resynced
	seq      uint64                   // advanced by every change to the cached set; a read through warms only if it did not move
	unsubGen uint64                   // incremented on every Unsubscribed; prevents a stale async Resync from re-enabling live
	lru      *list.List               // of *Room, most recently used first
	rooms    map[string]*list.Element // room id → its element in lru
	keys     map[string]string        // member key → id of the cached room listing it
	// floor is the highest revision observed for a room, from an event
	// (ApplyRoomChanged) or this edge's own commit (applyCommitted). A room
	// below its floor is never cached again: without it a change that lands
	// after a newer one evicted the entry — a late own-commit for rev N while
	// an event for rev N+1 has already cleared it — reinstalls the older room
	// (compare-and-apply has nothing left to compare against), and the cache
	// is stuck behind the room it serves keys from.
	floor map[string]uint64
	// now overrides time.Now in tests (falls back to Redis.nowTime, then time.Now).
	now func() time.Time
}

func (c *Cache) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	if c != nil && c.Redis != nil {
		return c.Redis.nowTime()
	}
	return time.Now()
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
	raw, ok, err := c.Redis.roomRaw(id)
	if err != nil || !ok {
		return Room{}, false, err
	}
	c.warm(raw, seq)
	filtered, _ := raw.filterExpiredNodes(c.nowTime())
	return filtered, true, nil
}

// Lookup finds the room and membership for key from RAM while the cache is live,
// with no Redis round trip; see Cache. A miss (a key the cache does not
// index) or any call when the cache is not live reads through to Redis, so
// it fails closed with store.ErrUnavailable while Redis is down.
func (c *Cache) Lookup(key string) (LookupResult, bool, error) {
	now := c.nowTime()
	c.mu.Lock()
	if c.live {
		if id, ok := c.keys[key]; ok {
			if e, hit := c.rooms[id]; hit {
				raw := e.Value.(*Room)
				cached, _ := c.getAt(id, now)
				if res, ok := lookupInRoom(cached, key, now); ok {
					c.mu.Unlock()
					return res, true, nil
				}
				if nd, found := raw.NodeByKey(key); found && nd.Expired(now) {
					c.mu.Unlock()
					return LookupResult{}, false, nil
				}
			}
		}
	}
	seq := c.seq
	c.mu.Unlock()
	raw, err := c.Redis.lookupRoomRaw(key)
	if err != nil || raw == nil {
		return LookupResult{}, false, err
	}
	res, ok := lookupInRoom(*raw, key, c.nowTime())
	if ok || raw.HasKey(key) {
		c.warm(*raw, seq)
	}
	return res, ok, nil
}

// LookupAuthoritative reads key directly from Redis, bypassing the RAM cache
// without reading or warming it. The edge's close-time revocation audit must
// not be answered from a cached room that can predate a revocation committed on
// another edge (whose room.changed has not yet evicted this edge's cache). The
// underlying Redis is authoritative here because the revoke commit lands in
// Redis before the node reacts to it and closes the caller.
func (c *Cache) LookupAuthoritative(key string) (LookupResult, bool, error) {
	return c.Redis.Lookup(key)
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
	c.unsubGen++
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
	startUnsubGen := c.unsubGen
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
	if c.unsubGen != startUnsubGen {
		return
	}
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
			if r.ClosedAt != nil {
				out[id] = nil
			} else {
				out[id] = r
			}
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

// get returns a copy of cached room id with expired nodes filtered out and
// marks it recently used.
func (c *Cache) get(id string) (Room, bool) {
	return c.getAt(id, c.nowTime())
}

func (c *Cache) getAt(id string, now time.Time) (Room, bool) {
	e, ok := c.rooms[id]
	if !ok {
		return Room{}, false
	}
	c.lru.MoveToFront(e)
	r, _ := e.Value.(*Room).clone().filterExpiredNodes(now)
	return r, true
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
	if r.Rev == 0 || r.ClosedAt != nil || r.Rev < c.floor[r.ID] {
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
	for _, d := range r.Devices {
		c.keys[d.Key] = r.ID
	}
	for _, n := range r.Nodes {
		c.keys[n.Key] = r.ID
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
	for _, d := range e.Value.(*Room).Devices {
		if c.keys[d.Key] == id {
			delete(c.keys, d.Key)
		}
	}
	for _, n := range e.Value.(*Room).Nodes {
		if c.keys[n.Key] == id {
			delete(c.keys, n.Key)
		}
	}
}
