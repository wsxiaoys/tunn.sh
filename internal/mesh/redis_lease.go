package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/redisretry"
)

// ── node directory ─────────────────────────────────────────────────────────

// refreshLeaseScript renews one lease (KEYS[1]) to ARGV[1] with epoch
// ARGV[2] for ARGV[3] seconds, and atomically updates or clears its cached
// note (KEYS[2]) to ARGV[4] for ARGV[5] seconds, unless a strictly newer
// registration of the node holds the lease; it returns 0 then without
// touching either key (this edge's tunnel is stale), else 1.
var refreshLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur and cjson.decode(cur).epoch > ARGV[2] then
  return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3])
if ARGV[4] ~= '' then
  redis.call('SET', KEYS[2], ARGV[4], 'EX', ARGV[5])
else
  redis.call('DEL', KEYS[2])
end
return 1
`)

// deleteLeaseScript deletes KEYS[1] only if it still has epoch ARGV[1], so a
// disconnect never deletes a newer registration's lease or agents snapshot.
var deleteLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur and cjson.decode(cur).epoch == ARGV[1] then
  redis.call('DEL', KEYS[1])
end
return 0
`)

// deleteLeaseSeenScript deletes KEYS[1] (tunn:node:<key>) and records the
// node's last-seen unix timestamp in KEYS[2] (tunn:node:<key>:seen) with TTL
// ARGV[3] seconds only if KEYS[1] still has epoch ARGV[1], so a disconnect
// never clobbers a newer registration's lease or last-seen timestamp.
var deleteLeaseSeenScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur and cjson.decode(cur).epoch == ARGV[1] then
  redis.call('DEL', KEYS[1])
  redis.call('SET', KEYS[2], ARGV[2], 'EX', ARGV[3])
end
return 0
`)

// deletePresenceScript deletes KEYS[1] (tunn:node:<key>:presence hash) only if
// its stored _epoch equals ARGV[1].
var deletePresenceScript = redis.NewScript(`
local cur = redis.call('HGET', KEYS[1], '_epoch')
if cur and cur == ARGV[1] then
  redis.call('DEL', KEYS[1])
end
return 0
`)

// deleteOlderPresenceScript deletes KEYS[1] (tunn:node:<key>:presence hash) if
// its stored _epoch is strictly older than ARGV[1], so a reconnect clears any
// previous epoch's snapshots without touching a strictly newer epoch's write.
var deleteOlderPresenceScript = redis.NewScript(`
local cur = redis.call('HGET', KEYS[1], '_epoch')
if cur and cur < ARGV[1] then
  redis.call('DEL', KEYS[1])
  return 1
end
return 0
`)

// refreshPresenceScript extends the TTL of KEYS[2] (tunn:node:<key>:presence hash)
// to ARGV[2] seconds only when this edge's epoch (ARGV[1]) still holds the lease
// (KEYS[1] = tunn:node:<key>) and the stored presence hash belongs to ARGV[1].
var refreshPresenceScript = redis.NewScript(`
local lease = redis.call('GET', KEYS[1])
if not lease or cjson.decode(lease).epoch ~= ARGV[1] then
  return 0
end
local cur = redis.call('HGET', KEYS[2], '_epoch')
if cur and cur == ARGV[1] then
  redis.call('EXPIRE', KEYS[2], ARGV[2])
  return 1
end
return 0
`)

// setPresenceScript writes one topic slot in KEYS[2] (tunn:node:<key>:presence hash)
// with TTL ARGV[5] seconds iff KEYS[1] (tunn:node:<key>) still holds epoch ARGV[3]
// and (epoch, topicKey, seq) is strictly newer than the stored slot for topicKey.
// Storing raw slot JSON in hash fields avoids Lua cjson re-encoding empty maps as arrays.
// ARGV[1]=topicKey, ARGV[2]=slotJSON, ARGV[3]=epoch, ARGV[4]=seq, ARGV[5]=ttl, ARGV[6]=maxSlots.
var setPresenceScript = redis.NewScript(`
local lease = redis.call('GET', KEYS[1])
if not lease or cjson.decode(lease).epoch ~= ARGV[3] then
  return 0
end
local curEpoch = redis.call('HGET', KEYS[2], '_epoch')
if curEpoch and curEpoch > ARGV[3] then
  return 0
end
if curEpoch and curEpoch < ARGV[3] then
  redis.call('DEL', KEYS[2])
  curEpoch = false
end
local seqField = 'seq:' .. ARGV[1]
local slotField = 'slot:' .. ARGV[1]
if curEpoch == ARGV[3] then
  local curSeq = redis.call('HGET', KEYS[2], seqField)
  if curSeq then
    if tonumber(curSeq) >= tonumber(ARGV[4]) then
      return 0
    end
  else
    local hlen = tonumber(redis.call('HLEN', KEYS[2]))
    if math.floor((hlen - 1) / 2) >= tonumber(ARGV[6]) then
      return 0
    end
  end
end
redis.call('HSET', KEYS[2], '_epoch', ARGV[3], seqField, ARGV[4], slotField, ARGV[2])
redis.call('EXPIRE', KEYS[2], ARGV[5])
return 1
`)

// nodePresenceSlot is the JSON value stored at field "slot:<topic>" in
// tunn:node:<key>:presence.
type nodePresenceSlot struct {
	Seq       uint64                  `json:"seq"`
	UpdatedAt string                  `json:"updated_at"`
	Blob      *proto.PresenceBlob     `json:"blob"`
	Counters  *proto.PresenceCounters `json:"counters,omitempty"`
}

// heldNode is a node this edge holds and the epoch of its registration.
type heldNode struct {
	n     *Node
	epoch epoch
}

// setEdgeAddr queues the refresh of tunn:edge:<id>, this edge's advertised
// inter-edge address, in p. An edge without one advertises nothing.
func (d *redisDirectory) setEdgeAddr(ctx context.Context, p redis.Pipeliner) {
	if d.edgeAddr != "" {
		p.Set(ctx, redisEdgeKey(d.edgeID), d.edgeAddr, leaseTTL)
	}
}

// put registers n with a new epoch: its lease is overwritten to name this
// edge, and a kick tells the edge holding an older registration to drop it.
func (d *redisDirectory) put(n *Node) *Node {
	e := newEpoch()
	l := d.lease(n, e)
	d.mu.Lock()
	old := d.local.put(n)
	d.held[n.Key] = heldNode{n: n, epoch: e}
	delete(d.remoteLeases, n.Key) // this registration is the newest
	d.recordResyncForgetLocked(n.Key, e)
	d.mu.Unlock()

	// One MULTI/EXEC: no other client sees the lease without the node in
	// this edge's node set, or the reverse.
	ctx, cancel := redisCtx()
	defer cancel()
	_, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, redisNodeKey(n.Key), d.leaseJSON(n, e), leaseTTL)
		p.Del(ctx, redisNodeSeenKey(n.Key))
		if note := n.Note(); note != "" {
			p.Set(ctx, redisNodeNoteKey(n.Key), note, noteCacheTTL)
		} else {
			p.Del(ctx, redisNodeNoteKey(n.Key))
		}
		deleteOlderPresenceScript.Eval(ctx, p, []string{redisNodePresenceKey(n.Key)}, string(e))
		p.SAdd(ctx, redisEdgeNodesKey(d.edgeID), n.Key)
		p.Expire(ctx, redisEdgeNodesKey(d.edgeID), leaseTTL)
		d.setEdgeAddr(ctx, p)
		publishEvents(ctx, p,
			meshEvent{Type: eventNodeOnline, Edge: d.edgeID, Room: n.Room, Key: n.Key, Epoch: e, Lease: &l},
			meshEvent{Type: eventNodeKick, Edge: d.edgeID, Key: n.Key, OlderThan: e})
		return nil
	})
	if err != nil {
		slog.Warn("mesh redis register node lease failed", "room", n.Room, "err", err)
	}
	return old
}

// remove unregisters n (a clean disconnect): its lease is deleted at once
// unless a newer registration has replaced it.
func (d *redisDirectory) remove(n *Node) {
	d.mu.Lock()
	h, ok := d.held[n.Key]
	if !ok || h.n != n {
		d.mu.Unlock()
		return // replaced here; the newer node keeps the lease
	}
	delete(d.held, n.Key)
	if t, ok := d.presenceWakeTimers[n.Key]; ok {
		t.Stop()
		delete(d.presenceWakeTimers, n.Key)
	}
	d.local.remove(n)
	d.mu.Unlock()

	// One MULTI/EXEC, as in put: the lease, the last-seen timestamp, the
	// agents snapshot, and the node-set member go together.
	ctx, cancel := redisCtx()
	defer cancel()
	seenTTL := int(lastSeenTTL / time.Second)
	now := time.Now().Unix()
	_, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		deleteLeaseSeenScript.Eval(ctx, p, []string{redisNodeKey(n.Key), redisNodeSeenKey(n.Key)},
			string(h.epoch), now, seenTTL)
		deletePresenceScript.Eval(ctx, p, []string{redisNodePresenceKey(n.Key)}, string(h.epoch))
		if n.Note() != "" {
			p.Expire(ctx, redisNodeNoteKey(n.Key), noteCacheTTL)
		}
		p.SRem(ctx, redisEdgeNodesKey(d.edgeID), n.Key)
		publishEvents(ctx, p, meshEvent{Type: eventNodeOffline, Edge: d.edgeID, Room: n.Room, Key: n.Key, Epoch: h.epoch})
		return nil
	})
	if err != nil {
		slog.Warn("mesh redis delete node lease failed", "room", n.Room, "err", err)
	}
}

// lastSeen reads tunn:node:<key>:seen and parses its unix-seconds value.
// Any miss, read error, or parse error returns (zero, false).
func (d *redisDirectory) lastSeen(key string) (time.Time, bool) {
	ctx, cancel := redisCtx()
	defer cancel()
	s, err := d.c.Get(ctx, redisNodeSeenKey(key)).Result()
	if err != nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// delLastSeen deletes tunn:node:<key>:seen (called when a node is revoked,
// rotated, pruned, or a room is closed).
func (d *redisDirectory) delLastSeen(key string) {
	ctx, cancel := redisCtx()
	defer cancel()
	if err := d.c.Del(ctx, redisNodeSeenKey(key)).Err(); err != nil {
		slog.Warn("mesh redis del node seen failed", "err", err)
	}
}

// setLastNote is a no-op on Redis: lastNotes reads exclusively from Redis,
// where note persistence is handled atomically with the lease in put and
// refreshLeaseScript.
func (d *redisDirectory) setLastNote(string, string) {}

// lastNotes batch-reads tunn:node:<key>:note for keys in one MGET round trip.
func (d *redisDirectory) lastNotes(keys []string) map[string]string {
	if len(keys) == 0 {
		return nil
	}
	rkeys := make([]string, len(keys))
	for i, k := range keys {
		rkeys[i] = redisNodeNoteKey(k)
	}
	ctx, cancel := redisCtx()
	defer cancel()
	vals, err := d.c.MGet(ctx, rkeys...).Result()
	if err != nil {
		slog.Warn("mesh redis mget node notes failed", "count", len(keys), "err", err)
		return nil
	}
	out := make(map[string]string, len(keys))
	for i, v := range vals {
		raw, ok := mgetValueBytes(v)
		if !ok {
			continue
		}
		if note := proto.NormalizeNote(string(raw)); note != "" {
			out[keys[i]] = note
		}
	}
	return out
}

// delLastNote deletes tunn:node:<key>:note (called when a node is revoked or a room is closed).
func (d *redisDirectory) delLastNote(key string) {
	ctx, cancel := redisCtx()
	defer cancel()
	if err := d.c.Del(ctx, redisNodeNoteKey(key)).Err(); err != nil {
		slog.Warn("mesh redis del node note failed", "err", err)
	}
}

// moveLastNote migrates tunn:node:<oldKey>:note (or liveNote when non-empty)
// to tunn:node:<newKey>:note and deletes the old key.
func (d *redisDirectory) moveLastNote(oldKey, newKey, liveNote string) {
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	ctx, cancel := redisCtx()
	defer cancel()
	note := proto.NormalizeNote(liveNote)
	if note == "" {
		if raw, err := d.c.Get(ctx, redisNodeNoteKey(oldKey)).Result(); err == nil {
			note = proto.NormalizeNote(raw)
		}
	}
	if note != "" {
		if _, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, redisNodeNoteKey(newKey), note, noteCacheTTL)
			p.Del(ctx, redisNodeNoteKey(oldKey))
			return nil
		}); err != nil {
			slog.Warn("mesh redis migrate node note failed", "err", err)
		}
		return
	}
	if err := d.c.Del(ctx, redisNodeNoteKey(oldKey)).Err(); err != nil {
		slog.Warn("mesh redis del node note failed", "err", err)
	}
}

func (d *redisDirectory) get(roomID, key string) *Node { return d.local.get(roomID, key) }

func (d *redisDirectory) inRoom(roomID string) []*Node { return d.local.inRoom(roomID) }

func (d *redisDirectory) all() []*Node { return d.local.all() }

// updateLease rewrites n's lease with its current candidates under the same
// epoch, renewing the TTL, so another edge reads the new set on its next lease
// GET (Resolve) without waiting for the periodic refresh, and republishes
// node.online so the other edges' presence views — what their holder serves
// from — pick the refresh up at once too. A node whose lease a
// strictly newer registration took meanwhile is left alone (the refresh script
// no-ops), and a node this edge no longer holds is not written at all.
func (d *redisDirectory) updateLease(n *Node) bool {
	d.mu.Lock()
	h, ok := d.held[n.Key]
	current := ok && h.n == n
	d.mu.Unlock()
	if !current {
		return false
	}
	if d.beforeUpdateLease != nil {
		d.beforeUpdateLease()
	}
	ttl := int(leaseTTL / time.Second)
	noteTTL := int(noteCacheTTL / time.Second)
	ctx, cancel := redisCtx()
	defer cancel()
	l := d.lease(n, h.epoch)
	leaseBytes, _ := json.Marshal(l)
	res, err := refreshLeaseScript.Eval(ctx, d.c, []string{redisNodeKey(n.Key), redisNodeNoteKey(n.Key)},
		leaseBytes, string(h.epoch), ttl, l.Note, noteTTL).Int()
	if err != nil {
		slog.Warn("mesh redis refresh node lease failed", "room", n.Room, "err", err)
		return false
	}
	if res == 0 {
		return false
	}
	d.mu.Lock()
	cur, ok := d.held[n.Key]
	stillCurrent := ok && cur == h
	d.mu.Unlock()
	if !stillCurrent {
		seenTTL := int(lastSeenTTL / time.Second)
		now := time.Now().Unix()
		_ = deleteLeaseSeenScript.Eval(ctx, d.c, []string{redisNodeKey(n.Key), redisNodeSeenKey(n.Key)},
			string(h.epoch), now, seenTTL).Err()
		return false
	}
	b, _ := json.Marshal(meshEvent{Type: eventNodeOnline, Edge: d.edgeID, Room: n.Room, Key: n.Key, Epoch: h.epoch, Lease: &l})
	if err := d.c.Publish(ctx, redisEvents, b).Err(); err != nil {
		slog.Warn("mesh redis publish node refresh failed", "room", n.Room, "err", err)
	}
	return true
}

// leaseOf returns the lease of node key: the edge holding it, whichever edge
// that is. ok is false when no edge holds the node.
func (d *redisDirectory) leaseOf(key string) (l nodeLease, ok bool, err error) {
	ctx, cancel := redisCtx()
	defer cancel()
	b, err := d.c.Get(ctx, redisNodeKey(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nodeLease{}, false, nil
	}
	if err != nil {
		return nodeLease{}, false, err
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nodeLease{}, false, fmt.Errorf("node lease: %w", err)
	}
	return l, true, nil
}

// holder reads node key's lease and returns it when it names another edge
// with an inter-edge address: the cached presence entry while the view is
// live (subscribed and resynced), so a warm edge pays no Redis round trip,
// and a GET otherwise. A miss, or a view out of service (unsubscribed or
// after a splice answered offline), falls back to the lease in Redis, which
// is the truth. A lease naming this edge, whose node is not here, is offline;
// a read error is logged and offline too.
func (d *redisDirectory) holder(key string) (nodeLease, bool) {
	if l, found, _ := d.lookupPresence(key); found {
		return l, true
	}
	return d.holderFromRedis(key)
}

// holderCached returns node key's remote lease from the in-memory presence
// view without falling back to a Redis GET on miss while d.live is true.
// When the presence view is not live (e.g. unsubscribed), it falls back to
// Redis GET.
func (d *redisDirectory) holderCached(key string) (nodeLease, bool) {
	l, found, live := d.lookupPresence(key)
	if found {
		return l, true
	}
	if live {
		return nodeLease{}, false
	}
	return d.holderFromRedis(key)
}

// lookupPresence checks node key in the live in-memory presence view under a
// single lock acquisition.
func (d *redisDirectory) lookupPresence(key string) (l nodeLease, found, live bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.live {
		return nodeLease{}, false, false
	}
	if l, ok := d.remoteLeases[key]; ok && d.shows(l) {
		return l, true, true
	}
	return nodeLease{}, false, true
}

func (d *redisDirectory) holderFromRedis(key string) (nodeLease, bool) {
	l, ok, err := d.leaseOf(key)
	if err != nil {
		slog.Warn("mesh redis read node lease failed", "err", err)
		return nodeLease{}, false
	}
	if !ok || l.EdgeID == d.edgeID || l.EdgeAddr == "" {
		return nodeLease{}, false
	}
	return l, true
}

// registration returns the latest known registration epoch for key in roomID,
// considering this edge's held node, its presence view, and (when the presence
// view is not live) the Redis lease. When d.live is true, both hits and misses
// are served from in-memory held/presence without a Redis GET. Remote entries
// are counted only when they belong to roomID and pass shows (another edge
// with an inter-edge address, on an edge that has one too), so a stale lease
// naming this edge never counts as a live registration.
func (d *redisDirectory) registration(roomID, key string) (string, bool) {
	var best epoch
	d.mu.Lock()
	if h, ok := d.held[key]; ok && h.n.Room == roomID && h.epoch > best {
		best = h.epoch
	}
	if l, ok := d.remoteLeases[key]; ok && d.shows(l) && l.Room == roomID && l.Epoch > best {
		best = l.Epoch
	}
	live := d.live
	d.mu.Unlock()

	if !live && d.edgeAddr != "" {
		if l, ok, err := d.leaseOf(key); err == nil && ok && l.Room == roomID && d.shows(l) && l.Epoch > best {
			best = l.Epoch
		}
	}
	if best == "" {
		return "", false
	}
	return string(best), true
}

// rooms lists the rooms this edge holds nodes of.
func (d *redisDirectory) rooms() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, h := range d.held {
		if !seen[h.n.Room] {
			seen[h.n.Room] = true
			out = append(out, h.n.Room)
		}
	}
	return out
}

// kickOlder drops this edge's tunnel of node key if its registration is
// strictly older than olderThan: the node reconnected elsewhere. The same
// registration (a renew) is never kicked.
func (d *redisDirectory) kickOlder(key string, olderThan epoch) {
	d.mu.Lock()
	h, ok := d.held[key]
	d.mu.Unlock()
	if ok && h.epoch < olderThan {
		h.n.kick("replaced by a newer connection with the same key")
	}
}

// pruneStaleEdgeNodesScript removes candidate node keys from KEYS[1]
// (tunn:edge:<id>:nodes) only when their lease key (KEYS[2..]) is missing or
// owned by another edge (edge_id ~= ARGV[1]). This lets stale pruning run
// outside any WATCH without ever removing a node added by a concurrent put().
var pruneStaleEdgeNodesScript = redis.NewScript(`
local removed = 0
for i = 2, #KEYS do
  local cur = redis.call('GET', KEYS[i])
  local owned = false
  if cur then
    local ok, decoded = pcall(cjson.decode, cur)
    if ok and type(decoded) == 'table' and decoded.edge_id == ARGV[1] then
      owned = true
    end
  end
  if not owned then
    removed = removed + redis.call('SREM', KEYS[1], ARGV[i])
  end
end
return removed
`)

const pruneStaleChunk = 500

// refresh renews the leases of every node this edge holds, its node set and
// its address in one pipeline — with no WATCH on tunn:edge:<id>:nodes, so
// concurrent put()/remove() churn can never abort healthy lease renewals.
// Stale members of tunn:edge:<id>:nodes are pruned in a separate best-effort
// pass afterwards. A node whose lease a strictly newer registration took
// meanwhile (a kick this edge missed) is dropped.
func (d *redisDirectory) refresh() bool {
	ctx, cancel := redisCtx()
	defer cancel()
	if err := refreshLeaseScript.Load(ctx, d.c).Err(); err != nil {
		slog.Warn("mesh redis load refresh lease script failed", "err", err)
		d.noteRefresh(false)
		return false
	}
	if err := refreshPresenceScript.Load(ctx, d.c).Err(); err != nil {
		slog.Warn("mesh redis load refresh presence script failed", "err", err)
		d.noteRefresh(false)
		return false
	}
	ttl := int(leaseTTL / time.Second)
	noteTTL := int(noteCacheTTL / time.Second)
	edgeNodesKey := redisEdgeNodesKey(d.edgeID)

	d.mu.Lock()
	held := make([]heldNode, 0, len(d.held))
	for _, h := range d.held {
		held = append(held, h)
	}
	d.mu.Unlock()

	if d.beforeRefreshTx != nil {
		d.beforeRefreshTx()
	}

	renews := make([]*redis.Cmd, len(held))
	_, err := d.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		keys := make([]any, len(held))
		for i, h := range held {
			l := d.lease(h.n, h.epoch)
			leaseBytes, _ := json.Marshal(l)
			renews[i] = refreshLeaseScript.EvalSha(ctx, p, []string{redisNodeKey(h.n.Key), redisNodeNoteKey(h.n.Key)},
				leaseBytes, string(h.epoch), ttl, l.Note, noteTTL)
			refreshPresenceScript.EvalSha(ctx, p, []string{redisNodeKey(h.n.Key), redisNodePresenceKey(h.n.Key)},
				string(h.epoch), ttl)
			keys[i] = h.n.Key
		}
		if len(keys) > 0 {
			p.SAdd(ctx, edgeNodesKey, keys...)
			p.Expire(ctx, edgeNodesKey, leaseTTL)
		}
		d.setEdgeAddr(ctx, p)
		return nil
	})
	if err != nil {
		slog.Warn("mesh redis refresh node leases failed", "count", len(held), "err", err)
		d.noteRefresh(false)
		return false
	}
	var (
		kicks   []*Node
		removed []heldNode
	)
	d.mu.Lock()
	for i, h := range held {
		cur, ok := d.held[h.n.Key]
		if !ok || cur != h {
			if n, _ := renews[i].Int(); n != 0 {
				removed = append(removed, h)
			}
			continue
		}
		if n, _ := renews[i].Int(); n == 0 {
			kicks = append(kicks, h.n)
		}
	}
	d.mu.Unlock()
	for _, n := range kicks {
		n.kick("replaced by a newer connection with the same key")
	}
	if len(removed) > 0 {
		// A node may have disconnected via remove() between our d.held snapshot
		// and the refresh pipeline above, causing refreshLeaseScript (which
		// creates missing keys so Redis restarts recover) to resurrect its
		// lease. Roll back any resurrected lease for that exact epoch before
		// pruneStaleEdgeNodes cleans edgeNodesKey; epoch guards guarantee a
		// newer registration is never touched.
		seenTTL := int(lastSeenTTL / time.Second)
		now := time.Now().Unix()
		if _, rerr := d.c.Pipelined(ctx, func(p redis.Pipeliner) error {
			for _, h := range removed {
				deleteLeaseSeenScript.Eval(ctx, p, []string{redisNodeKey(h.n.Key), redisNodeSeenKey(h.n.Key)},
					string(h.epoch), now, seenTTL)
				deletePresenceScript.Eval(ctx, p, []string{redisNodePresenceKey(h.n.Key)}, string(h.epoch))
			}
			return nil
		}); rerr != nil {
			slog.Warn("mesh redis rollback removed node leases failed", "count", len(removed), "err", rerr)
		}
	}
	d.pruneStaleEdgeNodes(ctx, edgeNodesKey)
	d.noteRefresh(true)
	return true
}

// pruneStaleEdgeNodes removes stale members from edgeNodesKey (e.g. from a
// prior crash or a disconnect that raced with refresh's SAdd) without ever
// aborting lease renewals or removing a node added by a concurrent put().
func (d *redisDirectory) pruneStaleEdgeNodes(ctx context.Context, edgeNodesKey string) {
	existing, err := d.c.SMembers(ctx, edgeNodesKey).Result()
	if err != nil || len(existing) == 0 {
		return
	}
	d.mu.Lock()
	var stale []string
	for _, k := range existing {
		if _, ok := d.held[k]; !ok {
			stale = append(stale, k)
		}
	}
	d.mu.Unlock()
	if len(stale) == 0 {
		return
	}
	for start := 0; start < len(stale); start += pruneStaleChunk {
		end := min(start+pruneStaleChunk, len(stale))
		chunk := stale[start:end]
		keys := make([]string, 1+len(chunk))
		argv := make([]any, 1+len(chunk))
		keys[0] = edgeNodesKey
		argv[0] = d.edgeID
		for i, k := range chunk {
			keys[i+1] = redisNodeKey(k)
			argv[i+1] = k
		}
		if err := pruneStaleEdgeNodesScript.Run(ctx, d.c, keys, argv...).Err(); err != nil {
			slog.Warn("mesh redis prune stale edge nodes failed", "count", len(chunk), "err", err)
			return
		}
	}
}

// noteRefresh records a refresh outcome: a failure starts (or extends) a run
// of failed refreshes, a success ends it. The run beginning is logged, so an
// operator sees the edge start to lose its leases rather than only their
// later expiry.
func (d *redisDirectory) noteRefresh(ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ok {
		if d.refreshFails > 0 {
			slog.Info("mesh redis node leases renewed", "fails", d.refreshFails, "duration", time.Since(d.refreshSince).Round(time.Second))
		}
		d.refreshFails, d.refreshSince = 0, time.Time{}
		return
	}
	if d.refreshFails == 0 {
		d.refreshSince = time.Now()
		slog.Warn("mesh redis cannot refresh node leases", "ttl", leaseTTL)
	}
	d.refreshFails++
}

// refreshState returns the current run of failed refreshes: how many have
// failed in a row (0 when the leases are healthy) and when the run began. It
// is the observable state of an edge losing its leases.
func (d *redisDirectory) refreshState() (fails int, since time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.refreshFails, d.refreshSince
}

// run refreshes the leases until ctx is done: every leaseRefresh while Redis
// answers, and, after a failure, with exponential backoff and full jitter —
// the wait growing from refreshPolicy.Min, below a cap doubling to
// refreshPolicy.Max, the run giving up at refreshPolicy.Window. So a Redis
// outage does not have every edge retry on the same schedule, and a failure
// is not silent: refresh notes it, and a run that reaches the window is
// logged as the edge losing its leases.
func (d *redisDirectory) run(ctx context.Context) {
	bo := refreshPolicy.New()
	for {
		wait := redisretry.Jitter(leaseRefresh)
		if fails, _ := d.refreshState(); fails > 0 {
			w, ok := bo.Next()
			if !ok {
				slog.Error("mesh redis losing node leases", "window", refreshPolicy.Window)
				bo.Reset()
				w, _ = bo.Next()
			}
			wait = w
		} else {
			bo.Reset()
		}
		select {
		case <-ctx.Done():
			d.stopPresenceWakes()
			return
		case <-time.After(wait):
		}
		d.refresh()
	}
}

// setPresence writes n's topic-keyed sealed presence blob (and optional opt-in
// counters) to tunn:node:<key>:presence using a Lua CAS on (epoch, key, seq)
// with EX 30. When committed, it schedules a debounced payload-less `presence`
// wake event on tunn:events.
func (d *redisDirectory) setPresence(n *Node, key string, seq uint64, blob *proto.PresenceBlob, counters *proto.PresenceCounters) bool {
	if !proto.ValidPresenceKey(key) || !proto.PresenceBlobWithinCap(blob) || (counters != nil && !counters.Valid()) {
		return false
	}
	d.mu.Lock()
	h, ok := d.held[n.Key]
	current := ok && h.n == n
	d.mu.Unlock()
	if !current {
		return false
	}
	slot := nodePresenceSlot{
		Seq:       seq,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Blob:      blob,
		Counters:  counters.Clone(),
	}
	val, err := json.Marshal(slot)
	if err != nil {
		return false
	}
	ttl := int(leaseTTL / time.Second)
	ctx, cancel := redisCtx()
	defer cancel()
	res, err := setPresenceScript.Eval(ctx, d.c, []string{redisNodeKey(n.Key), redisNodePresenceKey(n.Key)},
		key, val, string(h.epoch), seq, ttl, proto.MaxPresenceKeysPerNode).Int()
	if err != nil {
		slog.Warn("mesh redis set node presence failed", "room", n.Room, "key", key, "err", err)
		return false
	}
	if res == 0 {
		return false
	}
	d.schedulePresenceWake(n)
	return true
}

// schedulePresenceWake debounces publishing a payload-less `presence` wake event
// ({room, node}) on tunn:events per node key, only while n is still the held
// registration for its key.
func (d *redisDirectory) schedulePresenceWake(n *Node) {
	roomID, nodeKey := n.Room, n.Key
	publish := func() {
		ctx, cancel := redisCtx()
		defer cancel()
		b, _ := json.Marshal(meshEvent{Type: eventPresence, Edge: d.edgeID, Room: roomID, Node: nodeKey})
		if err := d.c.Publish(ctx, redisEvents, b).Err(); err != nil {
			slog.Warn("mesh redis publish presence wake failed", "room", roomID, "err", err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if h, ok := d.held[nodeKey]; !ok || h.n != n {
		return
	}
	if d.presenceWakeDelay <= 0 {
		go publish()
		return
	}
	if t, ok := d.presenceWakeTimers[nodeKey]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(d.presenceWakeDelay, func() {
		d.mu.Lock()
		if d.presenceWakeTimers[nodeKey] == timer {
			delete(d.presenceWakeTimers, nodeKey)
		}
		h, ok := d.held[nodeKey]
		stillHeld := ok && h.n == n
		d.mu.Unlock()
		if !stillHeld {
			return
		}
		publish()
	})
	d.presenceWakeTimers[nodeKey] = timer
}

// stopPresenceWakes cancels any pending debounced wake timers on shutdown.
func (d *redisDirectory) stopPresenceWakes() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, t := range d.presenceWakeTimers {
		t.Stop()
		delete(d.presenceWakeTimers, k)
	}
}

func mgetValueBytes(v any) ([]byte, bool) {
	switch s := v.(type) {
	case string:
		return []byte(s), true
	case []byte:
		return s, true
	default:
		return nil, false
	}
}

func (d *redisDirectory) readPresenceSlots(keys []string, what string) map[string]map[string]nodePresenceSlot {
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := redisCtx()
	defer cancel()
	cmds := make([]*redis.MapStringStringCmd, len(keys))
	_, err := d.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range keys {
			cmds[i] = p.HGetAll(ctx, redisNodePresenceKey(k))
		}
		return nil
	})
	if err != nil {
		slog.Warn("mesh redis pipeline "+what+" failed", "count", len(keys), "err", err)
		return nil
	}
	out := make(map[string]map[string]nodePresenceSlot, len(keys))
	for i, cmd := range cmds {
		fields, err := cmd.Result()
		if err != nil || len(fields) == 0 {
			continue
		}
		byTopic := make(map[string]nodePresenceSlot)
		for f, raw := range fields {
			if !strings.HasPrefix(f, "slot:") {
				continue
			}
			topic := strings.TrimPrefix(f, "slot:")
			if !proto.ValidPresenceKey(topic) {
				continue
			}
			var slot nodePresenceSlot
			if err := json.Unmarshal([]byte(raw), &slot); err != nil {
				continue
			}
			byTopic[topic] = slot
		}
		if len(byTopic) > 0 {
			out[keys[i]] = byTopic
		}
	}
	return out
}

// presence batch-reads tunn:node:<key>:presence hashes for keys in one pipelined round trip.
func (d *redisDirectory) presence(keys []string) map[string]map[string]*proto.PresenceBlob {
	slots := d.readPresenceSlots(keys, "node presence")
	if slots == nil {
		return nil
	}
	out := make(map[string]map[string]*proto.PresenceBlob, len(slots))
	for nodeKey, byTopic := range slots {
		blobs := make(map[string]*proto.PresenceBlob, len(byTopic))
		for topic, slot := range byTopic {
			if slot.Blob != nil {
				blobs[topic] = slot.Blob
			}
		}
		if len(blobs) > 0 {
			out[nodeKey] = blobs
		}
	}
	return out
}

// presenceCounters batch-reads opt-in PresenceCounters from tunn:node:<key>:presence
// hashes for keys in one pipelined round trip, summing across topics per node.
func (d *redisDirectory) presenceCounters(keys []string) map[string]map[string]int {
	slots := d.readPresenceSlots(keys, "node presence counters")
	if slots == nil {
		return nil
	}
	out := make(map[string]map[string]int, len(slots))
	for nodeKey, byTopic := range slots {
		var nodeSum map[string]int
		for _, slot := range byTopic {
			if slot.Counters == nil || !slot.Counters.Valid() {
				continue
			}
			if nodeSum == nil {
				nodeSum = make(map[string]int, len(*slot.Counters))
			}
			for ck, cv := range *slot.Counters {
				nodeSum[ck] += int(cv)
			}
		}
		if nodeSum != nil {
			out[nodeKey] = nodeSum
		}
	}
	return out
}
