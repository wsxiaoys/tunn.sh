package mesh

import (
	"maps"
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
	// setAgents stores n's sealed agent blob (and optional opt-in counts) under
	// (epoch, seq) CAS semantics, returning true iff the write committed.
	setAgents(n *Node, seq uint64, blob *proto.AgentsBlob, counts *proto.AgentCounts) bool
	// agents batch-reads the sealed agent blobs for keys in one round trip
	// (MGET on Redis, in-memory map locally).
	agents(keys []string) map[string]*proto.AgentsBlob
	// agentCounts batch-reads the opt-in desensitized AgentCounts for keys in
	// one round trip (MGET on Redis, in-memory map locally).
	agentCounts(keys []string) map[string]proto.AgentCounts
	// lastSeen returns when node key was last seen going offline, if known.
	lastSeen(key string) (since time.Time, ok bool)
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

// localAgents is one node's latest sealed agent blob in the in-process directory.
type localAgents struct {
	n      *Node
	seq    uint64
	blob   *proto.AgentsBlob
	counts *proto.AgentCounts
}

// localDirectory is the in-process node directory: a node not in its map is
// offline.
type localDirectory struct {
	mu        sync.Mutex
	nodes     map[string]map[string]*Node // room → member key → node
	regs      map[string]uint64           // member key → registration seq for current node
	nextReg   uint64
	agentsMap map[string]localAgents // member key → latest agent snapshot
	seenAt    map[string]time.Time   // member key → last clean disconnect time
	lastNote  map[string]string      // member key → last-known normalized note
}

func newLocalDirectory() *localDirectory {
	return &localDirectory{
		nodes:     map[string]map[string]*Node{},
		regs:      map[string]uint64{},
		agentsMap: map[string]localAgents{},
		seenAt:    map[string]time.Time{},
		lastNote:  map[string]string{},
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
	delete(d.seenAt, n.Key)
	if note := n.Note(); note != "" {
		d.lastNote[n.Key] = note
	} else {
		delete(d.lastNote, n.Key)
	}
	if old != nil {
		delete(d.agentsMap, n.Key)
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
		if cur, ok := d.agentsMap[n.Key]; ok && cur.n == n {
			delete(d.agentsMap, n.Key)
		}
		d.seenAt[n.Key] = time.Now()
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
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.seenAt[key]
	return t, ok
}

func (d *localDirectory) setLastNote(key, note string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if note != "" {
		d.lastNote[key] = note
	} else {
		delete(d.lastNote, key)
	}
}

func (d *localDirectory) lastNotes(keys []string) map[string]string {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if note := d.lastNote[k]; note != "" {
			out[k] = note
		}
	}
	return out
}

func (d *localDirectory) delLastNote(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.lastNote, key)
}

func (d *localDirectory) moveLastNote(oldKey, newKey, liveNote string) {
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	note := proto.NormalizeNote(liveNote)
	if note == "" {
		note = d.lastNote[oldKey]
	}
	if note != "" {
		d.lastNote[newKey] = note
	}
	delete(d.lastNote, oldKey)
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

func cloneAgentsBlob(b *proto.AgentsBlob) *proto.AgentsBlob {
	if b == nil {
		return nil
	}
	keys := make(map[string]string, len(b.Keys))
	maps.Copy(keys, b.Keys)
	return &proto.AgentsBlob{
		CT:   b.CT,
		Sig:  b.Sig,
		Keys: keys,
	}
}

func (d *localDirectory) setAgents(n *Node, seq uint64, blob *proto.AgentsBlob, counts *proto.AgentCounts) bool {
	if !agentsBlobWithinCap(blob) || (counts != nil && !counts.Valid()) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if room := d.nodes[n.Room]; room == nil || room[n.Key] != n {
		return false
	}
	if cur, ok := d.agentsMap[n.Key]; ok && cur.n == n && seq <= cur.seq {
		return false
	}
	d.agentsMap[n.Key] = localAgents{n: n, seq: seq, blob: cloneAgentsBlob(blob), counts: counts.Clone()}
	return true
}

func (d *localDirectory) agents(keys []string) map[string]*proto.AgentsBlob {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]*proto.AgentsBlob, len(keys))
	for _, k := range keys {
		if cur, ok := d.agentsMap[k]; ok && cur.blob != nil {
			out[k] = cloneAgentsBlob(cur.blob)
		}
	}
	return out
}

func (d *localDirectory) agentCounts(keys []string) map[string]proto.AgentCounts {
	if len(keys) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]proto.AgentCounts, len(keys))
	for _, k := range keys {
		if cur, ok := d.agentsMap[k]; ok && cur.counts != nil && cur.counts.Valid() {
			out[k] = *cur.counts
		}
	}
	return out
}
