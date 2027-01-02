package mesh

import (
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"tunn.sh/internal/proto"
)

// nodeDirectory records which nodes are online, by room and member key. It is
// the mesh's internal seam for node registration; localDirectory is the
// in-process implementation.
type nodeDirectory interface {
	// put registers n, returning the node it replaced under the same room
	// and key, if any.
	put(n *Node) (replaced *Node)
	// remove unregisters n, unless a newer node has since replaced it.
	remove(n *Node)
	// get returns the online node of key in roomID, or nil.
	get(roomID, key string) *Node
	// inRoom lists the online nodes of roomID, in no particular order.
	inRoom(roomID string) []*Node
	// all lists every node this edge holds, in no particular order.
	all() []*Node
	// holder returns the lease of node key when another edge, one with an
	// inter-edge address, holds it; ok is false otherwise.
	holder(key string) (l nodeLease, ok bool)
	// holderCached is holder without a Redis GET fallback on miss while the
	// presence view is live, avoiding Redis storms on wakeups.
	holderCached(key string) (l nodeLease, ok bool)
	// updateLease rewrites the shared lease of node n (its candidates
	// changed) under its current registration, so another edge reads the new
	// set on its next lease read without the node reconnecting. It reports
	// whether the lease was rewritten; a no-op where leases are not shared
	// returns true.
	updateLease(n *Node) bool
	// elsewhere lists the nodes of roomID other edges hold, unnamed, from
	// this edge's presence view; forget drops node key from it if
	// its entry is the registration upTo or older, reporting a change.
	elsewhere(roomID string) []NodeInfo
	forget(key string, upTo epoch) bool
	// peers lists every online node of roomID this edge can see — the nodes
	// it holds and, on Redis, those other edges hold from the presence view —
	// with the fields a peer-relay pick ranks on. Unlike inRoom/elsewhere it
	// is room-wide, so PickRelays reads one list however the nodes are held.
	peers(roomID string) []relayPeer
	// setPresence stores n's topic-keyed sealed presence blob (and optional
	// opt-in counters) under (epoch, key, seq) CAS semantics, returning true
	// iff the write committed.
	setPresence(n *Node, key string, seq uint64, blob *proto.PresenceBlob, counters *proto.PresenceCounters) bool
	// presence batch-reads the topic-keyed sealed presence blobs for keys in
	// one round trip (pipelined HGETALL on Redis, in-memory map locally).
	presence(keys []string) map[string]map[string]*proto.PresenceBlob
	// presenceCounters batch-reads the summed opt-in PresenceCounters per node
	// across all presence topics for keys in one round trip.
	presenceCounters(keys []string) map[string]map[string]int
	// lastSeen returns when node key was last seen going offline, if known.
	lastSeen(key string) (since time.Time, ok bool)
	// delLastSeen deletes any cached last-seen timestamp for node key (e.g. on revoke).
	delLastSeen(key string)
	// setLastNote updates or clears the cached last-known note for node key.
	setLastNote(key, note string)
	// lastNotes batch-reads the cached last-known notes for keys in one round
	// trip (MGET on Redis, in-memory map locally).
	lastNotes(keys []string) map[string]string
	// delLastNote deletes any cached last-known note for node key (e.g. on revoke).
	delLastNote(key string)
	// moveLastNote migrates any cached last-known note (or liveNote when
	// non-empty) from oldKey to newKey and deletes oldKey's cached note.
	moveLastNote(oldKey, newKey, liveNote string)
	// registration returns an opaque token identifying the latest known
	// registration of key in roomID, or ("", false) when none is known.
	registration(roomID, key string) (string, bool)
}

// localPresence is one node topic's latest sealed presence blob in the in-process directory.
type localPresence struct {
	n        *Node
	seq      uint64
	blob     *proto.PresenceBlob
	counters *proto.PresenceCounters
}

// localOfflineCap bounds seenAt and lastNote in a standalone localDirectory
// so long-running single-edge processes never grow unbounded across node churn.
const localOfflineCap = 4096

type cachedNote struct {
	note string
	at   time.Time
}

// localDirectory is the in-process node directory: a node not in its map is
// offline. When cacheOffline is false (e.g. embedded inside redisDirectory,
// which reads lastSeen/lastNotes exclusively from Redis), seenAt and lastNote
// are left unpopulated.
type localDirectory struct {
	mu           sync.Mutex
	cacheOffline bool
	nowFn        func() time.Time            // optional clock seam for tests; nil uses time.Now
	maxOffline   int                         // cap on len(seenAt) and len(lastNote); <= 0 uses localOfflineCap
	nodes        map[string]map[string]*Node // room → member key → node
	regs         map[string]uint64           // member key → registration seq for current node
	nextReg      uint64
	presenceMap  map[string]map[string]localPresence // member key → topic key → latest presence snapshot
	seenAt       map[string]time.Time                // member key → last clean disconnect time
	lastNote     map[string]cachedNote               // member key → last-known normalized note + timestamp
}

func newLocalDirectory(cacheOffline bool) *localDirectory {
	d := &localDirectory{
		cacheOffline: cacheOffline,
		nodes:        map[string]map[string]*Node{},
		regs:         map[string]uint64{},
		presenceMap:  map[string]map[string]localPresence{},
	}
	if cacheOffline {
		d.seenAt = map[string]time.Time{}
		d.lastNote = map[string]cachedNote{}
	}
	return d
}

func (d *localDirectory) now() time.Time {
	if d.nowFn != nil {
		return d.nowFn()
	}
	return time.Now()
}

func (d *localDirectory) offlineCap() int {
	if d.maxOffline > 0 {
		return d.maxOffline
	}
	return localOfflineCap
}

type agedKey struct {
	key string
	at  time.Time
}

func (d *localDirectory) setLastSeenLocked(key string, now time.Time) {
	if d.seenAt == nil {
		d.seenAt = map[string]time.Time{}
	}
	d.seenAt[key] = now
	limit := d.offlineCap()
	if len(d.seenAt) <= limit {
		return
	}
	for k, t := range d.seenAt {
		if now.Sub(t) >= lastSeenTTL {
			delete(d.seenAt, k)
		}
	}
	excess := len(d.seenAt) - limit
	if excess <= 0 {
		return
	}
	if excess == 1 {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, t := range d.seenAt {
			if k == key {
				continue
			}
			if first || t.Before(oldestAt) {
				oldestKey = k
				oldestAt = t
				first = false
			}
		}
		if !first {
			delete(d.seenAt, oldestKey)
		}
		return
	}
	entries := make([]agedKey, 0, len(d.seenAt)-1)
	for k, t := range d.seenAt {
		if k == key {
			continue
		}
		entries = append(entries, agedKey{key: k, at: t})
	}
	slices.SortFunc(entries, func(a, b agedKey) int { return a.at.Compare(b.at) })
	for i := 0; i < excess && i < len(entries); i++ {
		delete(d.seenAt, entries[i].key)
	}
}

func (d *localDirectory) setLastNoteLocked(key, note string, now time.Time) {
	if d.lastNote == nil {
		d.lastNote = map[string]cachedNote{}
	}
	d.lastNote[key] = cachedNote{note: note, at: now}
	limit := d.offlineCap()
	if len(d.lastNote) <= limit {
		return
	}
	for k, entry := range d.lastNote {
		if now.Sub(entry.at) >= noteCacheTTL {
			delete(d.lastNote, k)
		}
	}
	excess := len(d.lastNote) - limit
	if excess <= 0 {
		return
	}
	if excess == 1 {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, entry := range d.lastNote {
			if k == key {
				continue
			}
			if first || entry.at.Before(oldestAt) {
				oldestKey = k
				oldestAt = entry.at
				first = false
			}
		}
		if !first {
			delete(d.lastNote, oldestKey)
		}
		return
	}
	entries := make([]agedKey, 0, len(d.lastNote)-1)
	for k, entry := range d.lastNote {
		if k == key {
			continue
		}
		entries = append(entries, agedKey{key: k, at: entry.at})
	}
	slices.SortFunc(entries, func(a, b agedKey) int { return a.at.Compare(b.at) })
	for i := 0; i < excess && i < len(entries); i++ {
		delete(d.lastNote, entries[i].key)
	}
}

func (d *localDirectory) put(n *Node) *Node {
	d.mu.Lock()
	defer d.mu.Unlock()
	room := d.nodes[n.Room]
	if room == nil {
		room = map[string]*Node{}
		d.nodes[n.Room] = room
	}
	old := room[n.Key]
	room[n.Key] = n
	d.nextReg++
	d.regs[n.Key] = d.nextReg
	if d.cacheOffline {
		delete(d.seenAt, n.Key)
		if note := n.Note(); note != "" {
			d.setLastNoteLocked(n.Key, note, d.now())
		} else {
			delete(d.lastNote, n.Key)
		}
	}
	if old != nil {
		delete(d.presenceMap, n.Key)
	}
	return old
}

func (d *localDirectory) remove(n *Node) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if room := d.nodes[n.Room]; room != nil && room[n.Key] == n {
		delete(room, n.Key)
		if len(room) == 0 {
			delete(d.nodes, n.Room)
		}
		delete(d.regs, n.Key)
		if topics, ok := d.presenceMap[n.Key]; ok {
			for tk, cur := range topics {
				if cur.n == n {
					delete(topics, tk)
				}
			}
			if len(topics) == 0 {
				delete(d.presenceMap, n.Key)
			}
		}
		if d.cacheOffline {
			now := d.now()
			d.setLastSeenLocked(n.Key, now)
			if cur, ok := d.lastNote[n.Key]; ok {
				cur.at = now
				d.lastNote[n.Key] = cur
			}
		}
	}
}

func (d *localDirectory) registration(roomID, key string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nodes[roomID][key] == nil {
		return "", false
	}
	return strconv.FormatUint(d.regs[key], 10), true
}

func (d *localDirectory) lastSeen(key string) (time.Time, bool) {
	if !d.cacheOffline {
		return time.Time{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.seenAt[key]
	if !ok {
		return time.Time{}, false
	}
	if d.now().Sub(t) >= lastSeenTTL {
		delete(d.seenAt, key)
		return time.Time{}, false
	}
	return t, true
}

func (d *localDirectory) delLastSeen(key string) {
	if !d.cacheOffline {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.seenAt, key)
}

func (d *localDirectory) setLastNote(key, note string) {
	if !d.cacheOffline {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if note != "" {
		d.setLastNoteLocked(key, note, d.now())
	} else {
		delete(d.lastNote, key)
	}
}

func (d *localDirectory) lastNotes(keys []string) map[string]string {
	if len(keys) == 0 || !d.cacheOffline {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		entry, ok := d.lastNote[k]
		if !ok {
			continue
		}
		if now.Sub(entry.at) >= noteCacheTTL {
			delete(d.lastNote, k)
			continue
		}
		if entry.note != "" {
			out[k] = entry.note
		}
	}
	return out
}

func (d *localDirectory) delLastNote(key string) {
	if !d.cacheOffline {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.lastNote, key)
}

func (d *localDirectory) moveLastNote(oldKey, newKey, liveNote string) {
	if !d.cacheOffline || oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	note := proto.NormalizeNote(liveNote)
	if note == "" {
		if entry, ok := d.lastNote[oldKey]; ok && now.Sub(entry.at) < noteCacheTTL {
			note = entry.note
		}
	}
	delete(d.lastNote, oldKey)
	if note != "" {
		d.setLastNoteLocked(newKey, note, now)
	}
}

func (d *localDirectory) get(roomID, key string) *Node {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nodes[roomID][key]
}

// holder is always false: in one process no other edge holds a node.
func (d *localDirectory) holder(string) (nodeLease, bool)       { return nodeLease{}, false }
func (d *localDirectory) holderCached(string) (nodeLease, bool) { return nodeLease{}, false }

// updateLease reports whether n is still the active registration for its key.
// In one process the node's in-memory fields are already the truth for every
// resolve, so no external lease write is needed.
func (d *localDirectory) updateLease(n *Node) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nodes[n.Room][n.Key] == n
}

// elsewhere is always empty: in one process no other edge holds a node.
func (d *localDirectory) elsewhere(string) []NodeInfo { return nil }

func (d *localDirectory) forget(string, epoch) bool { return false }

func (d *localDirectory) all() []*Node {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*Node
	for _, room := range d.nodes {
		for _, n := range room {
			out = append(out, n)
		}
	}
	return out
}

func (d *localDirectory) inRoom(roomID string) []*Node {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*Node
	for _, n := range d.nodes[roomID] {
		out = append(out, n)
	}
	return out
}

// peers lists the nodes of roomID this edge holds. A local mesh holds every
// node, so this is the whole room; Region is left empty (a local mesh has no
// edge region).
func (d *localDirectory) peers(roomID string) []relayPeer {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []relayPeer
	for _, n := range d.nodes[roomID] {
		out = append(out, relayPeer{
			Key: n.Key, Kinds: n.Kinds, Candidates: n.Candidates(), PublicIP: n.PublicIP,
			HostKey: n.HostKey, Platform: n.Platform, Since: n.Since,
		})
	}
	return out
}

func clonePresenceBlob(b *proto.PresenceBlob) *proto.PresenceBlob {
	if b == nil {
		return nil
	}
	keys := make(map[string]string, len(b.Keys))
	maps.Copy(keys, b.Keys)
	return &proto.PresenceBlob{
		CT:   b.CT,
		Sig:  b.Sig,
		Keys: keys,
	}
}

func (d *localDirectory) setPresence(n *Node, key string, seq uint64, blob *proto.PresenceBlob, counters *proto.PresenceCounters) bool {
	if !proto.ValidPresenceKey(key) || !proto.PresenceBlobWithinCap(blob) || (counters != nil && !counters.Valid()) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if room := d.nodes[n.Room]; room == nil || room[n.Key] != n {
		return false
	}
	topics := d.presenceMap[n.Key]
	if topics == nil {
		topics = make(map[string]localPresence)
		d.presenceMap[n.Key] = topics
	}
	if cur, ok := topics[key]; ok {
		if cur.n == n && seq <= cur.seq {
			return false
		}
	} else if len(topics) >= proto.MaxPresenceKeysPerNode {
		return false
	}
	topics[key] = localPresence{n: n, seq: seq, blob: clonePresenceBlob(blob), counters: counters.Clone()}
	return true
}

func (d *localDirectory) presence(keys []string) map[string]map[string]*proto.PresenceBlob {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]map[string]*proto.PresenceBlob, len(keys))
	for _, k := range keys {
		topics, ok := d.presenceMap[k]
		if !ok || len(topics) == 0 {
			continue
		}
		byTopic := make(map[string]*proto.PresenceBlob, len(topics))
		for tk, cur := range topics {
			if cur.blob != nil {
				byTopic[tk] = clonePresenceBlob(cur.blob)
			}
		}
		if len(byTopic) > 0 {
			out[k] = byTopic
		}
	}
	return out
}

func (d *localDirectory) presenceCounters(keys []string) map[string]map[string]int {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]map[string]int, len(keys))
	for _, k := range keys {
		topics, ok := d.presenceMap[k]
		if !ok || len(topics) == 0 {
			continue
		}
		var nodeSum map[string]int
		for _, cur := range topics {
			if cur.counters == nil || !cur.counters.Valid() {
				continue
			}
			if nodeSum == nil {
				nodeSum = make(map[string]int, len(*cur.counters))
			}
			for ck, cv := range *cur.counters {
				nodeSum[ck] += int(cv)
			}
		}
		if nodeSum != nil {
			out[k] = nodeSum
		}
	}
	return out
}
