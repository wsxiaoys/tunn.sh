package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/redisretry"
	"tunn.sh/internal/store"
)

// The redis implementations of the node directory and the event bus share
// the live mesh between edges on one Redis:
//
//	tunn:node:<key>       lease JSON {edge_id, edge_addr, epoch, kinds,
//	                      candidates, room, host_key, platform, shell,
//	                      since}, EX 30
//	tunn:edge:<id>:nodes  set of the node keys edge <id> holds, EX 30
//	tunn:edge:<id>        edge <id>'s inter-edge dial address, EX 30; absent
//	                      when the edge has none (no --edge-addr)
//	tunn:events           the one pub/sub channel, JSON {type, ...}; the
//	                      redis store publishes room.changed on it, in the
//	                      commit of the change
//
// Only routing metadata, the node's display metadata and events are shared:
// a node's tunnel stays on the edge that holds it, and a caller on another
// edge reaches it through the inter-edge splice to the edge its lease names.
// The other edges' nodes are shown from a presence view
// (see presence) composed from node.online / node.offline, which carry the
// lease, and rebuilt from the leases on every (re)subscribe.
const (
	redisNodePrefix = "tunn:node:"
	redisEdgePrefix = "tunn:edge:"
	redisEvents     = store.RedisEvents

	// leaseTTL is how long a lease outlives its edge's last refresh;
	// leaseRefresh is how often an edge refreshes all of its leases.
	// Kept at 30 s / 10 s after the measurement: a caller's outage on
	// a machine stop is bounded by the node reconnecting, not by the TTL.
	leaseTTL     = 30 * time.Second
	leaseRefresh = 10 * time.Second
)

// The background cadence's retry shape (redisretry.Policy) and the one
// operation bound the mesh shares with the store and pair (redisretry.Timeout).
// A failed refresh is otherwise silent until leaseTTL expires; here it grows a
// jittered wait and, past its window, is logged as the edge losing its leases.
var (
	// refreshPolicy backs off a lease refresh that failed: the wait grows from
	// 1 s, fully jittered below a cap doubling to leaseRefresh, and a run that
	// lasts leaseTTL gives up — the leases have expired by then.
	refreshPolicy = redisretry.Policy{Min: time.Second, Max: leaseRefresh, Window: leaseTTL}
	// resubscribePolicy backs off resubscribing after the event stream dies:
	// the wait grows from 1 s, fully jittered below a cap doubling to 30 s, and
	// a run that lasts a minute gives up (logged as the edge being off the
	// mesh) before a fresh run starts.
	resubscribePolicy = redisretry.Policy{Min: time.Second, Max: 30 * time.Second, Window: time.Minute}
)

// presenceResyncInterval is how often the periodic presence resync rebuilds
// this edge's view of the nodes other edges hold from the live leases. An
// edge that dies without publishing node.offline leaves its nodes in the
// other edges' views until then; a timer resync drops the phantoms once the
// leases expire, without a heartbeat or a TTL on the view. It is a test seam:
// captured when a directory is built.
var presenceResyncInterval = 60 * time.Second

func redisNodeKey(key string) string     { return redisNodePrefix + key }
func redisEdgeKey(id string) string      { return redisEdgePrefix + id }
func redisEdgeNodesKey(id string) string { return redisEdgePrefix + id + ":nodes" }

// redisCtx bounds one directory or bus operation: the one bound the mesh
// shares with the store and pair (redisretry.Timeout), rather than the mesh's
// own 3 s drifting from their 10 s.
func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisretry.Timeout)
}

// epoch orders the registrations of one node key: the
// registration time in UnixNano plus a random tiebreak, fixed-width so that
// comparing the strings (in Go and in the Lua lease script) orders them.
type epoch string

func newEpoch() epoch {
	return epoch(fmt.Sprintf("%019d-%016x", time.Now().UnixNano(), rand.Uint64()))
}

// nodeLease is the value of tunn:node:<key>: which edge holds the node, and
// what the node said in its hello, so that the other edges can show it.
// It is routing and display metadata, never the
// room record: a node connecting is not a room change and bumps no revision.
// The node's name is not in it: names live in the room, which every edge
// already reads, so a rename never leaves a lease stale.
type nodeLease struct {
	EdgeID   string   `json:"edge_id"`
	EdgeAddr string   `json:"edge_addr,omitempty"` // "" = the holder has no inter-edge listener
	Region   string   `json:"region,omitempty"`    // the holder's region ("" = none given)
	Epoch    epoch    `json:"epoch"`
	Kinds    []string `json:"kinds"`
	// Candidates are the node's direct-link candidates (host/srflx ip:port),
	// so an edge other than the holder can answer `resolve` for it, and a live
	// refresh rewrites them in place. Additive and omitempty: a node that
	// reports none, and an old edge that never reads it, both round-trip
	// unchanged.
	Candidates []proto.Candidate `json:"candidates,omitempty"`
	// NAT is the node's NAT classification (internal/stun taxonomy), so an edge
	// other than the holder shows `info` the same way. Additive and omitempty:
	// a node that reported none, and an old edge that never reads it, both
	// round-trip unchanged.
	NAT string `json:"nat,omitempty"`
	// PublicIP is the node's observed TCP source IP at its holding edge, so a
	// peer-relay pick on any edge can detect a co-located relay behind a
	// disjoint private subnet. Additive and omitempty: an edge that never
	// reads it, and a node that reported none, both round-trip unchanged.
	PublicIP string `json:"public_ip,omitempty"`

	Room     string `json:"room"`
	HostKey  string `json:"host_key,omitempty"`
	Platform string `json:"platform,omitempty"`
	Shell    string `json:"shell,omitempty"`
	// Uploads is the node's absolute uploads root (<dataDir>/uploads), so an
	// edge other than the holder shows it the same way. Additive and
	// omitempty: a node that reported none, and an old edge that never reads
	// it, both round-trip unchanged.
	Uploads string    `json:"uploads,omitempty"`
	Since   time.Time `json:"since"`
}

// info is the NodeInfo of the node key under name, as its lease shows it.
// The byte and stream counters stay at the holding edge (advisory).
func (l nodeLease) info(key, name string) NodeInfo {
	return NodeInfo{Name: name, Key: key, HostKey: l.HostKey, Platform: l.Platform, Shell: l.Shell,
		Uploads: l.Uploads, Kinds: l.Kinds, NAT: l.NAT, Since: l.Since, EdgeID: l.EdgeID, Region: l.Region}
}

// Event types on tunn:events.
const (
	eventRoomChanged = store.EventRoomChanged // a room's membership, access or metadata changed
	eventNodeOnline  = "node.online"          // a node registered on an edge
	eventNodeOffline = "node.offline"         // a node disconnected from an edge
	eventNodeKick    = "node.kick"            // a node reconnected: drop its tunnels older than OlderThan
)

// meshEvent is one message on tunn:events. Edge is the sending edge, so an
// edge ignores its own messages. room.changed, published by the redis store,
// carries the room's revision and whether the change closed it; node.online
// carries the lease the edge wrote, for the other edges' presence views.
type meshEvent struct {
	Type      string `json:"type"`
	Edge      string `json:"edge"`
	Room      string `json:"room,omitempty"`
	Rev       uint64 `json:"rev,omitempty"`
	Closed    bool   `json:"closed,omitempty"`
	Key       string `json:"key,omitempty"`
	Epoch     epoch  `json:"epoch,omitempty"`
	OlderThan epoch  `json:"older_than,omitempty"`

	Lease *nodeLease `json:"lease,omitempty"`
}

// publishEvents queues evs on tunn:events in p.
func publishEvents(ctx context.Context, p redis.Pipeliner, evs ...meshEvent) {
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		p.Publish(ctx, redisEvents, b)
	}
}

// ── node directory ─────────────────────────────────────────────────────────

// refreshLeaseScript renews one lease (KEYS[1]) to ARGV[1] with epoch
// ARGV[2] for ARGV[3] seconds, unless a strictly newer registration of the
// node holds it; it returns 0 then (this edge's tunnel is stale), else 1.
var refreshLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur and cjson.decode(cur).epoch > ARGV[2] then
  return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3])
return 1
`)

// deleteLeaseScript deletes the lease KEYS[1] only if it still has epoch
// ARGV[1], so a disconnect never deletes a newer registration's lease.
var deleteLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur and cjson.decode(cur).epoch == ARGV[1] then
  redis.call('DEL', KEYS[1])
end
return 0
`)

// heldNode is a node this edge holds and the epoch of its registration.
type heldNode struct {
	n     *Node
	epoch epoch
}

// redisDirectory is the node directory shared through Redis. The nodes this
// edge holds are in local, as in the in-process directory; every one of them
// also has a lease naming this edge, so other edges can tell where it is.
//
// presence is this edge's view of the nodes other edges hold:
// edge-local RAM, kept by node.online / node.offline and rebuilt from the
// leases on every (re)subscribe, since pub/sub has no replay. It is a display
// view only: Resolve still reads the lease per splice, so a stale entry can
// mislead a page, never a grant.
type redisDirectory struct {
	c                        *redis.Client
	edgeID, edgeAddr, region string

	// resyncInterval is how often runPresenceResync rebuilds the presence
	// view from the live leases (presenceResyncInterval at construction).
	resyncInterval time.Duration

	mu       sync.Mutex
	local    *localDirectory
	held     map[string]heldNode  // node key → the node this edge holds
	presence map[string]nodeLease // node key → its lease, held by another edge

	// refreshFails is how many lease refreshes have failed in a row, and
	// refreshSince is when that run began (zero when the leases are healthy).
	// A failed refresh is otherwise silent until leaseTTL expires; this makes
	// the edge losing its leases an observable state (logged and readable),
	// not only a later expiry someone has to explain. Guarded by mu.
	refreshFails int
	refreshSince time.Time
}

func newRedisDirectory(c *redis.Client, edgeID, edgeAddr, region string) *redisDirectory {
	return &redisDirectory{c: c, edgeID: edgeID, edgeAddr: edgeAddr, region: region,
		resyncInterval: presenceResyncInterval,
		local:          newLocalDirectory(), held: map[string]heldNode{}, presence: map[string]nodeLease{}}
}

func (d *redisDirectory) lease(n *Node, e epoch) nodeLease {
	return nodeLease{EdgeID: d.edgeID, EdgeAddr: d.edgeAddr, Region: d.region, Epoch: e, Kinds: n.Kinds,
		Candidates: n.Candidates(), NAT: n.NAT(), PublicIP: n.PublicIP,
		Room: n.Room, HostKey: n.HostKey, Platform: n.Platform, Shell: n.Shell, Uploads: n.Uploads, Since: n.Since}
}

func (d *redisDirectory) leaseJSON(n *Node, e epoch) []byte {
	b, _ := json.Marshal(d.lease(n, e))
	return b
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
	delete(d.presence, n.Key) // this registration is the newest
	d.mu.Unlock()

	// One MULTI/EXEC: no other client sees the lease without the node in
	// this edge's node set, or the reverse.
	ctx, cancel := redisCtx()
	defer cancel()
	_, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, redisNodeKey(n.Key), d.leaseJSON(n, e), leaseTTL)
		p.SAdd(ctx, redisEdgeNodesKey(d.edgeID), n.Key)
		p.Expire(ctx, redisEdgeNodesKey(d.edgeID), leaseTTL)
		d.setEdgeAddr(ctx, p)
		publishEvents(ctx, p,
			meshEvent{Type: eventNodeOnline, Edge: d.edgeID, Key: n.Key, Epoch: e, Lease: &l},
			meshEvent{Type: eventNodeKick, Edge: d.edgeID, Key: n.Key, OlderThan: e})
		return nil
	})
	if err != nil {
		log.Printf("mesh: redis: register node lease: %v", err)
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
	d.local.remove(n)
	d.mu.Unlock()

	// One MULTI/EXEC, as in put: the lease and the node-set member go together.
	ctx, cancel := redisCtx()
	defer cancel()
	_, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		deleteLeaseScript.Eval(ctx, p, []string{redisNodeKey(n.Key)}, string(h.epoch))
		p.SRem(ctx, redisEdgeNodesKey(d.edgeID), n.Key)
		publishEvents(ctx, p, meshEvent{Type: eventNodeOffline, Edge: d.edgeID, Key: n.Key, Epoch: h.epoch})
		return nil
	})
	if err != nil {
		log.Printf("mesh: redis: delete node lease: %v", err)
	}
}

func (d *redisDirectory) get(roomID, key string) *Node { return d.local.get(roomID, key) }

func (d *redisDirectory) inRoom(roomID string) []*Node { return d.local.inRoom(roomID) }

func (d *redisDirectory) all() []*Node { return d.local.all() }

// updateLease rewrites n's lease with its current candidates under the same
// epoch, renewing the TTL, so another edge reads the new set on its next lease
// GET (Resolve) without waiting for the periodic refresh. A node whose lease a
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
	ttl := int(leaseTTL / time.Second)
	ctx, cancel := redisCtx()
	defer cancel()
	res, err := refreshLeaseScript.Eval(ctx, d.c, []string{redisNodeKey(n.Key)},
		d.leaseJSON(n, h.epoch), string(h.epoch), ttl).Int()
	if err != nil {
		log.Printf("mesh: redis: refresh node lease: %v", err)
		return false
	}
	return res == 1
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
// with an inter-edge address: one GET per splice, the lease being the truth.
// A lease naming this edge, whose node is not here, is offline;
// a read error is logged and offline too.
func (d *redisDirectory) holder(key string) (nodeLease, bool) {
	l, ok, err := d.leaseOf(key)
	if err != nil {
		log.Printf("mesh: redis: read node lease: %v", err)
		return nodeLease{}, false
	}
	if !ok || l.EdgeID == d.edgeID || l.EdgeAddr == "" {
		return nodeLease{}, false
	}
	return l, true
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

// ── presence view ──────────────────────────────────────────────────────────
//
// An edge shows the nodes other edges hold from its presence map.
// Only nodes this edge could splice to are in it: an edge without
// an inter-edge address keeps none (such a node is offline here), and
// a lease without one is skipped. Entries come and go with node.online /
// node.offline (ordered by epoch) and are rebuilt from the leases on every
// (re)subscribe; a lost subscription or a failed rebuild clears the map, so
// the view fails closed to "offline", like the room cache.
//
// An edge that dies without publishing node.offline leaves its nodes in the
// other edges' views until those nodes reconnect (a newer registration
// replaces the entry), the next resync, or a splice to them is answered
// offline (forget). That phantom is accepted: presence is soft display state
// and every grant re-reads the lease, so a click on it is told
// offline. There is deliberately no heartbeat or TTL on the view; a timer
// rebuilds it from the leases (presenceResyncInterval), so a dead edge's
// nodes stop being shown once their leases expire.

// elsewhere lists the nodes of roomID that other edges hold, as this edge
// last heard of them, unnamed (Online names them from the room).
func (d *redisDirectory) elsewhere(roomID string) []NodeInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []NodeInfo
	for key, l := range d.presence {
		if _, held := d.held[key]; l.Room == roomID && !held {
			out = append(out, l.info(key, ""))
		}
	}
	return out
}

// shows reports whether the presence view keeps lease l: another edge's,
// with an inter-edge address, on an edge that has one too.
func (d *redisDirectory) shows(l nodeLease) bool {
	return d.edgeAddr != "" && l.EdgeID != d.edgeID && l.EdgeAddr != "" && l.Room != ""
}

// peers lists the nodes of roomID this edge sees: the ones it holds, and the
// ones other edges hold from its presence view. Region is this edge's own for
// a held node (the node is homed here) and the lease's for a remote one, so a
// ranking that prefers the target's region reads it the same way wherever the
// candidate is held.
func (d *redisDirectory) peers(roomID string) []relayPeer {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []relayPeer
	for _, n := range d.local.inRoom(roomID) {
		out = append(out, relayPeer{
			Key: n.Key, Kinds: n.Kinds, Candidates: n.Candidates(), PublicIP: n.PublicIP,
			HostKey: n.HostKey, Platform: n.Platform, Region: d.region, Since: n.Since,
		})
	}
	for key, l := range d.presence {
		if l.Room != roomID {
			continue
		}
		if _, held := d.held[key]; held {
			continue // held here after all; already listed above
		}
		out = append(out, relayPeer{
			Key: key, Kinds: l.Kinds, Candidates: l.Candidates, PublicIP: l.PublicIP,
			HostKey: l.HostKey, Platform: l.Platform, Region: l.Region, Since: l.Since,
		})
	}
	return out
}

// nodeOnline records another edge's registration of node key, unless the
// view or this edge already has a newer one (an event still in flight when
// the node reconnected here); it reports whether the view changed.
func (d *redisDirectory) nodeOnline(key string, l nodeLease) bool {
	if !d.shows(l) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.presence[key]; ok && cur.Epoch >= l.Epoch {
		return false
	}
	if h, ok := d.held[key]; ok && h.epoch >= l.Epoch {
		return false
	}
	d.presence[key] = l
	return true
}

// forget drops node key from the view if its entry is the registration upTo
// or an older one: on node.offline, and when the edge a splice reached
// answered that it does not hold the node. It reports whether the view
// changed.
func (d *redisDirectory) forget(key string, upTo epoch) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.presence[key]; ok && cur.Epoch <= upTo {
		delete(d.presence, key)
		return true
	}
	return false
}

// clearPresence empties the view: from a lost subscription until the next
// resync, the other edges' nodes read offline here.
func (d *redisDirectory) clearPresence() {
	d.mu.Lock()
	d.presence = map[string]nodeLease{}
	d.mu.Unlock()
}

// resyncPresence rebuilds the view from the leases: one SCAN of
// tunn:node:* (a round trip per presenceScanCount keys) and one MGET, once
// per (re)subscribe, never per view. It is the resync the mesh prescribes:
// pub/sub has no replay, so an edge that just (re)subscribed would otherwise
// never hear of the nodes already online elsewhere. A failure clears it.
func (d *redisDirectory) resyncPresence() {
	if d.edgeAddr == "" {
		return
	}
	view, err := d.readPresence()
	if err != nil {
		// The subscribe-time resync fails closed: from a lost subscription
		// until a rebuild succeeds, the other edges' nodes read offline here.
		log.Printf("mesh: redis: presence resync: %v (other edges' nodes read offline until the next resync)", err)
		d.clearPresence()
		return
	}
	d.applyPresence(view)
	log.Printf("mesh: presence: %d node(s) held by other edges", len(view))
}

// runPresenceResync refreshes the presence view from the live leases every
// resyncInterval until ctx is done, so an edge that crashed without
// publishing node.offline stops being shown as online on its siblings once
// its leases expire. Presence is soft display state, so a failed read keeps
// the current view (logged, retried on the next tick) rather than clearing
// it as the subscribe-time resync does.
func (d *redisDirectory) runPresenceResync(ctx context.Context) {
	t := time.NewTicker(d.resyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.periodicResyncPresence()
		}
	}
}

// periodicResyncPresence is the timer's resync: rebuild the view from the
// leases, keeping the current view when Redis cannot be read.
func (d *redisDirectory) periodicResyncPresence() {
	if d.edgeAddr == "" {
		return
	}
	view, err := d.readPresence()
	if err != nil {
		log.Printf("mesh: redis: presence resync: %v (keeping the current view until the next resync)", err)
		return
	}
	d.applyPresence(view)
}

// applyPresence replaces the view with view.
func (d *redisDirectory) applyPresence(view map[string]nodeLease) {
	d.mu.Lock()
	d.presence = view
	d.mu.Unlock()
}

// presenceScanCount is the SCAN batch hint of resyncPresence.
const presenceScanCount = 1000

func (d *redisDirectory) readPresence() (map[string]nodeLease, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var keys []string
	for cursor := uint64(0); ; {
		batch, next, err := d.c.Scan(ctx, cursor, redisNodePrefix+"*", presenceScanCount).Result()
		if err != nil {
			return nil, err
		}
		keys = append(keys, batch...)
		if cursor = next; cursor == 0 {
			break
		}
	}
	view := map[string]nodeLease{}
	if len(keys) == 0 {
		return view, nil
	}
	vals, err := d.c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		raw, ok := v.(string)
		if !ok {
			continue // expired between SCAN and MGET
		}
		var l nodeLease
		if err := json.Unmarshal([]byte(raw), &l); err != nil || !d.shows(l) {
			continue
		}
		view[strings.TrimPrefix(keys[i], redisNodePrefix)] = l
	}
	return view, nil
}

// refresh renews the leases of every node this edge holds, its node set and
// its address in one transaction — a constant number of round trips per
// edge, however many nodes it holds. A node whose lease a strictly
// newer registration took meanwhile (a kick this edge missed) is dropped. It
// reports whether the refresh committed, and notes the outcome so a failure
// is an observable state (noteRefresh), not a silent slide toward expiry.
func (d *redisDirectory) refresh() bool {
	d.mu.Lock()
	held := make([]heldNode, 0, len(d.held))
	for _, h := range d.held {
		held = append(held, h)
	}
	d.mu.Unlock()

	ctx, cancel := redisCtx()
	defer cancel()
	if err := refreshLeaseScript.Load(ctx, d.c).Err(); err != nil {
		log.Printf("mesh: redis: refresh node leases: %v", err)
		d.noteRefresh(false)
		return false
	}
	ttl := int(leaseTTL / time.Second)
	renews := make([]*redis.Cmd, len(held))
	_, err := d.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		keys := make([]any, len(held))
		for i, h := range held {
			renews[i] = refreshLeaseScript.EvalSha(ctx, p, []string{redisNodeKey(h.n.Key)},
				d.leaseJSON(h.n, h.epoch), string(h.epoch), ttl)
			keys[i] = h.n.Key
		}
		// Rewrite the set so it holds exactly this edge's nodes.
		p.Del(ctx, redisEdgeNodesKey(d.edgeID))
		if len(keys) > 0 {
			p.SAdd(ctx, redisEdgeNodesKey(d.edgeID), keys...)
			p.Expire(ctx, redisEdgeNodesKey(d.edgeID), leaseTTL)
		}
		d.setEdgeAddr(ctx, p)
		return nil
	})
	if err != nil {
		log.Printf("mesh: redis: refresh node leases: %v", err)
		d.noteRefresh(false)
		return false
	}
	for i, h := range held {
		if n, _ := renews[i].Int(); n == 0 {
			d.mu.Lock()
			current := d.held[h.n.Key] == h
			d.mu.Unlock()
			if current {
				h.n.kick("replaced by a newer connection with the same key")
			}
		}
	}
	d.noteRefresh(true)
	return true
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
			log.Printf("mesh: redis: node leases renewed after %d failed refresh(es) over %v",
				d.refreshFails, time.Since(d.refreshSince).Round(time.Second))
		}
		d.refreshFails, d.refreshSince = 0, time.Time{}
		return
	}
	if d.refreshFails == 0 {
		d.refreshSince = time.Now()
		log.Printf("mesh: redis: cannot refresh node leases: their %v TTL is no longer being renewed", leaseTTL)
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
				log.Printf("mesh: redis: node leases unrenewed for %v: this edge is losing its leases", refreshPolicy.Window)
				bo.Reset()
				w, _ = bo.Next()
			}
			wait = w
		} else {
			bo.Reset()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		d.refresh()
	}
}

// ── event bus ──────────────────────────────────────────────────────────────

// redisBus is the event bus shared through Redis: local watchers are woken
// as by the in-process bus, and the other edges' messages on tunn:events
// wake local watchers too. Room changes are not published here: the redis
// store publishes room.changed in the commit of the change, so roomChanged
// (localBus's) only wakes local watchers.
type redisBus struct {
	localBus
	c      *redis.Client
	edgeID string

	// Reactions to other edges' messages, set before run.
	onRoomChanged func(roomID string, rev uint64, closed bool)
	onKick        func(key string, olderThan epoch)
	onNodeOnline  func(key string, l nodeLease)
	onNodeOffline func(key string, e epoch)
	// onResync runs on every (re)subscribe: messages may have been missed,
	// so the edge re-reads what it depends on (there is no replay).
	onResync func()
	// onUnsubscribed runs when the subscription fails: from then until the
	// next onResync, messages are being missed.
	onUnsubscribed func()
}

func newRedisBus(c *redis.Client, edgeID string) *redisBus {
	return &redisBus{c: c, edgeID: edgeID}
}

// handle reacts to one message from tunn:events.
func (b *redisBus) handle(payload string) {
	var ev meshEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		log.Printf("mesh: redis: bad event: %v", err)
		return
	}
	if ev.Edge == b.edgeID {
		return // our own, already applied
	}
	switch ev.Type {
	case eventRoomChanged:
		if b.onRoomChanged != nil {
			b.onRoomChanged(ev.Room, ev.Rev, ev.Closed)
		}
		b.publish()
	case eventNodeOnline:
		if b.onNodeOnline != nil && ev.Lease != nil {
			b.onNodeOnline(ev.Key, *ev.Lease)
		}
		b.publish()
	case eventNodeOffline:
		if b.onNodeOffline != nil {
			b.onNodeOffline(ev.Key, ev.Epoch)
		}
		b.publish()
	case eventNodeKick:
		if b.onKick != nil {
			b.onKick(ev.Key, ev.OlderThan)
		}
	}
}

// run subscribes to tunn:events and handles its messages until ctx is done.
// A failed subscription is logged and retried with exponential backoff and
// full jitter (resubscribePolicy), so a Redis outage does not have every edge
// resubscribe on the same schedule; a run that lasts the policy's whole window
// is logged as the edge being off the mesh. Every (re)subscribe resyncs.
func (b *redisBus) run(ctx context.Context) {
	bo := resubscribePolicy.New()
	for ctx.Err() == nil {
		ps := b.c.Subscribe(ctx, redisEvents)
		for {
			msg, err := ps.Receive(ctx)
			if err != nil {
				if b.onUnsubscribed != nil {
					b.onUnsubscribed()
				}
				if ctx.Err() == nil {
					log.Printf("mesh: redis: events: %v", err)
				}
				break
			}
			switch msg := msg.(type) {
			case *redis.Subscription:
				if msg.Kind == "subscribe" {
					bo.Reset()
					if b.onResync != nil {
						b.onResync()
					}
					b.publish()
				}
			case *redis.Message:
				b.handle(msg.Payload)
			}
		}
		_ = ps.Close()
		wait, ok := bo.Next()
		if !ok {
			log.Printf("mesh: redis: events: no subscription for %v: this edge is off the mesh", resubscribePolicy.Window)
			bo.Reset()
			wait, _ = bo.Next()
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// ── mesh on Redis ──────────────────────────────────────────────────────────

// NewRedis returns a Mesh on st whose node directory and event bus are
// shared through c with the other edges on the same Redis. edgeID names this
// edge and must be the id st publishes room.changed with (store.NewRedis);
// edgeAddr is its inter-edge dial address ("" = none: no listener, nothing
// advertised, and a node another edge holds is offline here); with one, the
// mesh dials the edges holding other nodes through a pool (Peers), and the
// server serves ServeSplice on its listener. region is this edge's region
// ("" = none), carried with edgeID in its leases and on the nodes it holds
// (NodeInfo). Lease refresh and the event subscription run until ctx is
// done.
//
// The event subscription keeps st's room cache current:
// another edge's room.changed is applied to the cache before the live
// sessions are reconciled, so the reconciliation reads the new room; a
// failed subscription takes the cache out of service, and every
// (re)subscribe resyncs it first.
func NewRedis(ctx context.Context, st *store.Cache, c *redis.Client, edgeID, edgeAddr, region string) *Mesh {
	m := New(st)
	m.edgeID, m.region = edgeID, region
	dir := newRedisDirectory(c, edgeID, edgeAddr, region)
	bus := newRedisBus(c, edgeID)
	bus.onRoomChanged = func(roomID string, rev uint64, closed bool) {
		st.ApplyRoomChanged(roomID, rev, closed)
		m.reconcileRoom(roomID)
		m.notifyRoomChanged(roomID)
	}
	bus.onKick = dir.kickOlder
	bus.onNodeOnline = func(key string, l nodeLease) { dir.nodeOnline(key, l) }
	bus.onNodeOffline = func(key string, e epoch) { dir.forget(key, e) }
	bus.onUnsubscribed = func() {
		st.Unsubscribed()
		dir.clearPresence()
		bus.publish()
	}
	bus.onResync = func() {
		st.Resync()
		dir.refresh()
		dir.resyncPresence()
		for _, roomID := range dir.rooms() {
			m.reconcileRoom(roomID)
		}
		m.notifyRoomChanged("")
	}
	m.nodes, m.events = dir, bus
	if edgeAddr != "" {
		m.peers = interedge.NewPool(edgeID)
		context.AfterFunc(ctx, m.peers.Close)
	}
	go dir.run(ctx)
	go dir.runPresenceResync(ctx)
	go bus.run(ctx)
	return m
}

// Peers is the pool dialing the other edges' inter-edge listeners, or nil
// without an inter-edge address.
func (m *Mesh) Peers() *interedge.Pool { return m.peers }

// reconcileRoom applies a change to roomID made on another edge to the live
// sessions on this one: it drops the tunnels of nodes no longer allowed, the
// sockets of revoked devices, and pushes the new caller-key sets.
//
// A store it cannot read changes nothing: an outage is no revocation, and
// the resync after Redis returns reconciles again.
func (m *Mesh) reconcileRoom(roomID string) {
	room, ok, err := m.Store.Room(roomID)
	if err != nil {
		log.Printf("mesh: reconcile room %s: %v", roomID, err)
		return
	}
	for _, n := range m.nodes.inRoom(roomID) {
		if !ok {
			n.kick(ErrRoomClosed.Error())
			continue
		}
		switch mem, found := room.MemberByKey(n.Key); {
		case !found:
			n.kick(ErrMemberRevoke.Error())
		case !mem.Node:
			n.kick(ErrNoLongerNode.Error())
		}
	}
	m.kickRevokedDevices()
	if ok {
		m.syncKeys(roomID)
	}
}

// kickRevokedDevices closes the relay sockets of attached device keys that
// are no longer devices.
func (m *Mesh) kickRevokedDevices() {
	m.mu.Lock()
	keys := make([]string, 0, len(m.devices))
	for key := range m.devices {
		keys = append(keys, key)
	}
	m.mu.Unlock()
	for _, key := range keys {
		if _, mem, ok, err := m.Store.Lookup(key); err == nil && (!ok || !mem.Device) {
			m.kickDevice(key)
		}
	}
}
