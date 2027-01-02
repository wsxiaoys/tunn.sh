package mesh

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/redisretry"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// The redis implementations of the node directory and the event bus share
// the live mesh between edges on one Redis:
//
//	tunn:node:<key>       lease JSON {edge_id, edge_addr, epoch, kinds,
//	                      candidates, room, host_key, platform, shell,
//	                      since}, EX 30
//	tunn:node:<key>:seen  unix seconds of the node's last clean disconnect,
//	                      EX 24h; cleared on reconnect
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
	// lastSeenTTL is how long a node's last-seen timestamp outlives its
	// disconnect in Redis so offline errors can report how long it has been away.
	lastSeenTTL = 24 * time.Hour
	// noteCacheTTL is how long a node's last-known NOTES.md description outlives
	// its disconnect in Redis so sleeping/offline nodes still show it in `info`.
	noteCacheTTL = 30 * 24 * time.Hour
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

func redisNodeKey(key string) string         { return redisNodePrefix + key }
func redisNodePresenceKey(key string) string { return redisNodePrefix + key + ":presence" }
func redisNodeSeenKey(key string) string     { return redisNodePrefix + key + ":seen" }
func redisNodeNoteKey(key string) string     { return redisNodePrefix + key + ":note" }
func redisEdgeKey(id string) string          { return redisEdgePrefix + id }
func redisEdgeNodesKey(id string) string     { return redisEdgePrefix + id + ":nodes" }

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
	Candidates []link.Candidate `json:"candidates,omitempty"`
	// NAT is the node's NAT classification (internal/x/stun taxonomy), so an edge
	// other than the holder shows `info` the same way. Additive and omitempty:
	// a node that reported none, and an old edge that never reads it, both
	// round-trip unchanged.
	NAT string `json:"nat,omitempty"`
	// Note is the node's normalized frontmatter description from its local
	// NOTES.md, carried on the lease so every edge shows it in `info` with zero
	// extra Redis round trips while the node is online.
	Note string `json:"note,omitempty"`
	// PublicIP is the node's observed TCP source IP at its holding edge, so a
	// peer-relay pick on any edge can detect a co-located relay behind a
	// disjoint private subnet. Additive and omitempty: an edge that never
	// reads it, and a node that reported none, both round-trip unchanged.
	PublicIP string `json:"public_ip,omitempty"`
	// Client is the client build the node reported in its hello, so any edge can
	// show what the node runs. Additive and omitempty: an old node omits Client
	// and the key is absent from its lease. The build the fleet SERVES for the
	// node's platform is not stored here: it is a fleet constant for a
	// (release, platform), and the edge that renders info looks up its own.
	Client *proto.ClientBuild `json:"client,omitempty"`

	Room     string    `json:"room"`
	HostKey  string    `json:"host_key,omitempty"`
	Platform string    `json:"platform,omitempty"`
	Shell    string    `json:"shell,omitempty"`
	Since    time.Time `json:"since"`
}

// info is the NodeInfo of the node key under name, as its lease shows it.
// The byte and stream counters stay at the holding edge (advisory).
func (l nodeLease) info(key, name string) NodeInfo {
	return NodeInfo{Name: name, Key: key, HostKey: l.HostKey, Platform: l.Platform, Shell: l.Shell,
		Kinds: l.Kinds, NAT: l.NAT, Note: l.Note, Client: l.Client.Clone(),
		Since: l.Since, EdgeID: l.EdgeID, Region: l.Region}
}

// Event types on tunn:events.
const (
	eventRoomChanged  = store.EventRoomChanged // a room's membership, access or metadata changed
	eventNodeOnline   = "node.online"          // a node registered on an edge
	eventNodeOffline  = "node.offline"         // a node disconnected from an edge
	eventNodeKick     = "node.kick"            // a node reconnected: drop its tunnels older than OlderThan
	eventPresence     = "presence"             // a node's presence snapshot changed (payload-less wake)
	eventLive         = "live"                 // a room's live-summary opt-in changed: clear optional fp and re-sync keys
	eventExposeRevoke = "expose.revoke"        // an expose route was revoked: evict matching local route on holding edge
)

// meshEvent is one message on tunn:events. Edge is the sending edge, so an
// edge ignores its own messages. room.changed, published by the redis store,
// carries the room's revision and whether the change closed it; node.online
// carries the lease the edge wrote, for the other edges' presence views;
// presence carries only {room, node} as a payload-less wake.
type meshEvent struct {
	Type       string `json:"type"`
	Edge       string `json:"edge"`
	Room       string `json:"room,omitempty"`
	Node       string `json:"node,omitempty"`
	Rev        uint64 `json:"rev,omitempty"`
	Closed     bool   `json:"closed,omitempty"`
	Key        string `json:"key,omitempty"`
	Epoch      epoch  `json:"epoch,omitempty"`
	OlderThan  epoch  `json:"older_than,omitempty"`
	HostLabel  string `json:"host_label,omitempty"`
	OwnerToken string `json:"owner_token,omitempty"`
	By         string `json:"by,omitempty"`

	Lease *nodeLease `json:"lease,omitempty"`
}

// publishEvents queues evs on tunn:events in p.
func publishEvents(ctx context.Context, p redis.Pipeliner, evs ...meshEvent) {
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		p.Publish(ctx, redisEvents, b)
	}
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

	mu           sync.Mutex
	local        *localDirectory
	held         map[string]heldNode  // node key → the node this edge holds
	remoteLeases map[string]nodeLease // node key → its lease, held by another edge
	// live marks the presence view usable for holder's RAM shortcut: set by
	// a successful subscribe-time resync (resyncPresence), cleared by
	// clearPresence on a lost subscription, so from then until the next
	// resync every holder read falls back to Redis. Guarded by mu.
	live bool
	// clearGen increments on every clearPresence so an in-flight async
	// resyncPresence cannot re-enable live after the subscription dropped.
	// resyncActive/resyncOnline/resyncForget capture live node.online and
	// forget events that arrive while readPresence is in flight so they are
	// merged rather than clobbered when applyPresence commits. Guarded by mu.
	clearGen     uint64
	resyncActive int
	resyncOnline map[string]nodeLease
	resyncForget map[string]epoch

	// refreshFails is how many lease refreshes have failed in a row, and
	// refreshSince is when that run began (zero when the leases are healthy).
	// A failed refresh is otherwise silent until leaseTTL expires; this makes
	// the edge losing its leases an observable state (logged and readable),
	// not only a later expiry someone has to explain. Guarded by mu.
	refreshFails int
	refreshSince time.Time

	// presenceWakeTimers coalesces payload-less `presence` wake events per node key
	// over presenceWakeDebounce before publishing on tunn:events. Guarded by mu.
	presenceWakeTimers map[string]*time.Timer
	presenceWakeDelay  time.Duration

	// beforeRefreshTx is an optional test hook invoked in refresh() after
	// snapshotting d.held and before executing the refresh pipeline.
	beforeRefreshTx func()
	// beforeUpdateLease is an optional test hook invoked in updateLease() after
	// snapshotting d.held[n.Key] and before executing refreshLeaseScript.
	beforeUpdateLease func()
}

// presenceWakeDebounce bounds how often a holding edge publishes a payload-less
// `presence` wake event on tunn:events per node. A package var so tests can
// shrink it.
var presenceWakeDebounce = 350 * time.Millisecond

func newRedisDirectory(c *redis.Client, edgeID, edgeAddr, region string) *redisDirectory {
	return &redisDirectory{c: c, edgeID: edgeID, edgeAddr: edgeAddr, region: region,
		resyncInterval:     presenceResyncInterval,
		presenceWakeDelay:  presenceWakeDebounce,
		presenceWakeTimers: map[string]*time.Timer{},
		local:              newLocalDirectory(false), held: map[string]heldNode{}, remoteLeases: map[string]nodeLease{}}
}

func (d *redisDirectory) lease(n *Node, e epoch) nodeLease {
	return nodeLease{EdgeID: d.edgeID, EdgeAddr: d.edgeAddr, Region: d.region, Epoch: e, Kinds: n.Kinds,
		Candidates: n.Candidates(), NAT: n.NAT(), Note: n.Note(), PublicIP: n.PublicIP,
		Client: n.Client.Clone(),
		Room:   n.Room, HostKey: n.HostKey, Platform: n.Platform, Shell: n.Shell, Since: n.Since}
}

func (d *redisDirectory) leaseJSON(n *Node, e epoch) []byte {
	b, _ := json.Marshal(d.lease(n, e))
	return b
}

// ── mesh on Redis ──────────────────────────────────────────────────────────

// NewRedis returns a Mesh on st whose node directory and event bus are
// shared through c with the other edges on the same Redis. edgeID names this
// edge and must be the id st publishes room.changed with (store.NewRedis);
// edgeAddr is its inter-edge dial address ("" = none: no listener, nothing
// advertised, and a node another edge holds is offline here); with one, the
// mesh dials the edges holding other nodes through a pool (Peers), and the
// server serves ServeSpliceOpen on its listener. region is this edge's region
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
	m.reconcile = newRoomReconciler(ctx, m)
	bus.onRoomChanged = func(roomID string, rev uint64, closed bool) { m.peerRoomChanged(st, roomID, rev, closed) }
	bus.onKick = dir.kickOlder
	bus.onNodeOnline = func(key string, l nodeLease) { dir.nodeOnline(key, l) }
	bus.onNodeOffline = func(key string, e epoch) string {
		room, _ := dir.forgetRoom(key, e)
		return room
	}
	bus.onExposeRevoke = m.notifyExposeRevoke
	bus.onLiveChanged = func(roomID, fp string) {
		if fp != "" {
			if obs := m.live(); obs != nil {
				obs.ClearSubscriber(roomID, fp)
			}
		}
		m.reconcile.schedule(roomID)
	}
	bus.onUnsubscribed = func() {
		bus.subGen.Add(1)
		st.Unsubscribed()
		dir.clearPresence()
		bus.publishAll()
	}
	bus.onResync = func() {
		gen := bus.subGen.Add(1)
		m.reconcile.scheduleResync(func() {
			if bus.subGen.Load() != gen {
				return
			}
			st.Resync()
			if bus.subGen.Load() != gen {
				return
			}
			dir.refresh()
			if bus.subGen.Load() != gen {
				return
			}
			dir.resyncPresence()
			if bus.subGen.Load() != gen {
				return
			}
			for _, roomID := range dir.rooms() {
				if bus.subGen.Load() != gen {
					return
				}
				m.reconcileRoom(roomID)
			}
			if bus.subGen.Load() != gen {
				return
			}
			m.notifyRoomChanged("")
			bus.publishAll()
		})
	}
	m.nodes, m.events = dir, bus
	if edgeAddr != "" {
		m.peers = interedge.NewPool(edgeID)
		context.AfterFunc(ctx, m.peers.Close)
	}
	context.AfterFunc(ctx, m.Close)
	go dir.run(ctx)
	go dir.runPresenceResync(ctx)
	go bus.run(ctx)
	return m
}

// Peers is the pool dialing the other edges' inter-edge listeners, or nil
// without an inter-edge address.
func (m *Mesh) Peers() *interedge.Pool { return m.peers }

// peerRoomChanged applies another edge's room.changed to the cache inline —
// an in-memory lock, no I/O, so the cache is current before the next event is
// read — and dispatches the reconciliation and the watcher notification to the
// async reconciler, so a reconcile's Redis read (up to the operation timeout)
// can never stall the invalidation of the rooms behind it.
func (m *Mesh) peerRoomChanged(st *store.Cache, roomID string, rev uint64, closed bool) {
	st.ApplyRoomChanged(roomID, rev, closed)
	m.reconcile.schedule(roomID)
}

// reconcileRoom applies a change to roomID made on another edge to the live
// sessions on this one: it drops the tunnels of nodes no longer allowed and
// pushes the new caller-key sets.
//
// A store it cannot read changes nothing: an outage is no revocation, and
// the resync after Redis returns reconciles again.
func (m *Mesh) reconcileRoom(roomID string) {
	// Snapshot held nodes before reading the room so a node admitted from a
	// newer room revision after this read begins is never checked against an
	// older snapshot.
	nodes := m.nodes.inRoom(roomID)
	room, ok, err := m.Store.Room(roomID)
	if err != nil {
		slog.Warn("mesh reconcile room failed", "room", roomID, "err", err)
		return
	}
	for _, n := range nodes {
		if !ok {
			n.kick(ErrRoomClosed.Error())
			continue
		}
		if rev := n.roomRev.Load(); rev > 0 && room.Rev < rev {
			continue // snapshot predates the node's own admission; a newer reconcile is in flight
		}
		if _, found := room.NodeByKey(n.Key); !found {
			if _, isDev := room.DeviceByKey(n.Key); isDev {
				n.kick(ErrNoLongerNode.Error())
			} else {
				n.kick(ErrMemberRevoke.Error())
			}
		}
	}
	if ok {
		m.syncKeys(roomID)
	} else if obs := m.live(); obs != nil {
		obs.DropRoom(roomID)
	}
}
