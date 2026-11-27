package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/store"
)

// The redis implementations of the node directory and the event bus share
// the live mesh between edges on one Redis (PLAN-M10 §2.1, M10.2):
//
//	tunn:node:<key>       lease JSON {edge_id, edge_addr, epoch, kinds}, EX 30
//	tunn:edge:<id>:nodes  set of the node keys edge <id> holds, EX 30
//	tunn:edge:<id>        edge <id>'s inter-edge dial address, EX 30; absent
//	                      when the edge has none (no --edge-addr)
//	tunn:events           the one pub/sub channel, JSON {type, ...}; the
//	                      redis store publishes room.changed on it, in the
//	                      commit of the change (PLAN-M11 M11-D11)
//
// Only routing metadata and events are shared: a node's tunnel stays on the
// edge that holds it, and a caller on another edge reaches it through the
// inter-edge splice to the edge its lease names (PLAN-M11 §2.2).
const (
	redisNodePrefix = "tunn:node:"
	redisEdgePrefix = "tunn:edge:"
	redisEvents     = store.RedisEvents

	// leaseTTL is how long a lease outlives its edge's last refresh;
	// leaseRefresh is how often an edge refreshes all of its leases.
	leaseTTL     = 30 * time.Second
	leaseRefresh = 10 * time.Second

	// redisTimeout bounds one directory or bus operation.
	redisTimeout = 10 * time.Second
	// resubscribeDelay paces resubscribing after the event stream fails.
	resubscribeDelay = time.Second
)

func redisNodeKey(key string) string     { return redisNodePrefix + key }
func redisEdgeKey(id string) string      { return redisEdgePrefix + id }
func redisEdgeNodesKey(id string) string { return redisEdgePrefix + id + ":nodes" }

func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisTimeout)
}

// epoch orders the registrations of one node key (M10-D10): the
// registration time in UnixNano plus a random tiebreak, fixed-width so that
// comparing the strings (in Go and in the Lua lease script) orders them.
type epoch string

func newEpoch() epoch {
	return epoch(fmt.Sprintf("%019d-%016x", time.Now().UnixNano(), rand.Uint64()))
}

// nodeLease is the value of tunn:node:<key>: which edge holds the node.
type nodeLease struct {
	EdgeID   string   `json:"edge_id"`
	EdgeAddr string   `json:"edge_addr,omitempty"` // "" = the holder has no inter-edge listener
	Epoch    epoch    `json:"epoch"`
	Kinds    []string `json:"kinds"`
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
// carries the room's revision and whether the change closed it.
type meshEvent struct {
	Type      string `json:"type"`
	Edge      string `json:"edge"`
	Room      string `json:"room,omitempty"`
	Rev       uint64 `json:"rev,omitempty"`
	Closed    bool   `json:"closed,omitempty"`
	Key       string `json:"key,omitempty"`
	Epoch     epoch  `json:"epoch,omitempty"`
	OlderThan epoch  `json:"older_than,omitempty"`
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
type redisDirectory struct {
	c                *redis.Client
	edgeID, edgeAddr string

	mu    sync.Mutex
	local *localDirectory
	held  map[string]heldNode // node key → the node this edge holds
}

func newRedisDirectory(c *redis.Client, edgeID, edgeAddr string) *redisDirectory {
	return &redisDirectory{c: c, edgeID: edgeID, edgeAddr: edgeAddr,
		local: newLocalDirectory(), held: map[string]heldNode{}}
}

func (d *redisDirectory) leaseJSON(n *Node, e epoch) []byte {
	b, _ := json.Marshal(nodeLease{EdgeID: d.edgeID, EdgeAddr: d.edgeAddr, Epoch: e, Kinds: n.Kinds})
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
	d.mu.Lock()
	old := d.local.put(n)
	d.held[n.Key] = heldNode{n: n, epoch: e}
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
			meshEvent{Type: eventNodeOnline, Edge: d.edgeID, Key: n.Key, Epoch: e},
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

// lease returns the lease of node key: the edge holding it, whichever edge
// that is. ok is false when no edge holds the node.
func (d *redisDirectory) lease(key string) (l nodeLease, ok bool, err error) {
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
// with an inter-edge address: one GET per splice, the lease being the truth
// (M11-D6). A lease naming this edge, whose node is not here, is offline
// (M11-D7); a read error is logged and offline too.
func (d *redisDirectory) holder(key string) (nodeLease, bool) {
	l, ok, err := d.lease(key)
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

// refresh renews the leases of every node this edge holds, its node set and
// its address in one transaction — a constant number of round trips per
// edge, however many nodes it holds (M10-D9). A node whose lease a strictly
// newer registration took meanwhile (a kick this edge missed) is dropped.
func (d *redisDirectory) refresh() {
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
		return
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
		return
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
}

// run refreshes the leases every leaseRefresh until ctx is done.
func (d *redisDirectory) run(ctx context.Context) {
	t := time.NewTicker(leaseRefresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refresh()
		}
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
	case eventNodeOnline, eventNodeOffline:
		b.publish()
	case eventNodeKick:
		if b.onKick != nil {
			b.onKick(ev.Key, ev.OlderThan)
		}
	}
}

// run subscribes to tunn:events and handles its messages until ctx is done.
// A failed subscription is logged and retried; every (re)subscribe resyncs.
func (b *redisBus) run(ctx context.Context) {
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
		select {
		case <-ctx.Done():
		case <-time.After(resubscribeDelay):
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
// server serves ServeSplice on its listener. Lease refresh and the event
// subscription run until ctx is done.
//
// The event subscription keeps st's room cache current (PLAN-M11 §5.4):
// another edge's room.changed is applied to the cache before the live
// sessions are reconciled, so the reconciliation reads the new room; a
// failed subscription takes the cache out of service, and every
// (re)subscribe resyncs it first.
func NewRedis(ctx context.Context, st *store.Cache, c *redis.Client, edgeID, edgeAddr string) *Mesh {
	m := New(st)
	dir := newRedisDirectory(c, edgeID, edgeAddr)
	bus := newRedisBus(c, edgeID)
	bus.onRoomChanged = func(roomID string, rev uint64, closed bool) {
		st.ApplyRoomChanged(roomID, rev, closed)
		m.reconcileRoom(roomID)
	}
	bus.onKick = dir.kickOlder
	bus.onUnsubscribed = st.Unsubscribed
	bus.onResync = func() {
		st.Resync()
		dir.refresh()
		for _, roomID := range dir.rooms() {
			m.reconcileRoom(roomID)
		}
	}
	m.nodes, m.events = dir, bus
	if edgeAddr != "" {
		m.peers = interedge.NewPool(edgeID)
		context.AfterFunc(ctx, m.peers.Close)
	}
	go dir.run(ctx)
	go bus.run(ctx)
	return m
}

// Peers is the pool dialing the other edges' inter-edge listeners, or nil
// without an inter-edge address.
func (m *Mesh) Peers() *interedge.Pool { return m.peers }

// reconcileRoom applies a change to roomID made on another edge to the live
// sessions on this one: it drops the tunnels of nodes no longer allowed, the
// sockets of revoked devices, and pushes the new caller-key sets.
func (m *Mesh) reconcileRoom(roomID string) {
	room, ok := m.Store.Room(roomID)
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
		if _, mem, ok := m.Store.Lookup(key); !ok || !mem.Device {
			m.kickDevice(key)
		}
	}
}
