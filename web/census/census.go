package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// The Redis layout census reads. It mirrors internal/store and internal/mesh
// and internal/pair; the prefixes are unexported there, so they are repeated
// here with the source named.
const (
	roomPrefix = "tunn:room:" // store.redisRoomPrefix
	keyPrefix  = "tunn:key:"  // store.redisKeyPrefix
	roomsKey   = "tunn:rooms" // store.redisRoomsKey (hash: room id → revision)

	nodePrefix      = "tunn:node:" // mesh.redisNodePrefix (lease JSON, EX 30)
	edgePrefix      = "tunn:edge:" // mesh.redisEdgePrefix
	edgeNodesSuffix = ":nodes"     // mesh.redisEdgeNodesKey suffix (set of node keys)

	pairPrefix = "tunn:pair:" // pair.redisPairPrefix (link JSON, short TTL)
)

// RedisEvents is the one pub/sub channel room.changed is published on
// (store.RedisEvents). The event tail subscribes to it and nothing else.
const RedisEvents = store.RedisEvents

// scanCount is the SCAN batch hint; census never issues KEYS.
const scanCount = 1000

// Severities of a finding.
const (
	SeverityError = "error" // a structural inconsistency in the keyspace
	SeverityWarn  = "warn"  // suspicious, possibly a normal transient
)

// Snapshot is one read of the whole keyspace.
type Snapshot struct {
	Totals   Totals    `json:"totals"`
	Rooms    []Room    `json:"rooms"`
	Nodes    []Node    `json:"nodes"`
	Edges    []Edge    `json:"edges"`
	Pairs    Pairs     `json:"pairs"`
	Findings []Finding `json:"findings"`
}

// Totals is the one-line summary.
//
// Nodes is every node member across all rooms (the declared fleet); NodesOnline
// is the live node leases (a lease exists only while its node is connected).
// RoomsNoLiveNode counts rooms that have members but no live node.
type Totals struct {
	Rooms           int `json:"rooms"`
	Nodes           int `json:"nodes"`
	NodesOnline     int `json:"nodesOnline"`
	RoomsNoLiveNode int `json:"roomsNoLiveNode"`
	Edges           int `json:"edges"`
	Pairs           int `json:"pairs"`
}

// Room is one room's inventory.
type Room struct {
	ID          string    `json:"id"`
	Rev         uint64    `json:"rev"`
	Created     time.Time `json:"created"`
	Members     int       `json:"members"`
	Nodes       int       `json:"nodes"`
	OnlineNodes int       `json:"onlineNodes"`
	Devices     int       `json:"devices"`
	Admins      int       `json:"admins"`
	Reachable   int       `json:"reachable"`
}

// Node is one live node lease. The public key is never exposed: Fingerprint is
// its SHA256 fingerprint. Name is empty when the lease's room exists but no
// longer holds the member (a lease that outlived its member).
type Node struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Platform    string    `json:"platform"`
	Shell       string    `json:"shell"`
	Kinds       []string  `json:"kinds"`
	Region      string    `json:"region"`
	EdgeID      string    `json:"edgeID"`
	Room        string    `json:"room"`
	Since       time.Time `json:"since"`
	TTLSeconds  int64     `json:"ttlSeconds"`
}

// Edge is one edge's advertisement and the nodes it holds.
type Edge struct {
	EdgeID     string `json:"edgeID"`
	Addr       string `json:"addr"`
	NodesHeld  int    `json:"nodesHeld"`
	TTLSeconds int64  `json:"ttlSeconds"`
}

// Pair is one pending pairing claim. Kind is the stored link's kind (device or
// node); nothing else about the link is exposed.
type Pair struct {
	Kind       string `json:"kind,omitempty"`
	TTLSeconds int64  `json:"ttlSeconds"`
}

// Pairs is the pairing-claim inventory: the count and one entry per claim.
type Pairs struct {
	Count int    `json:"count"`
	Items []Pair `json:"items"`
}

// Finding is one consistency problem. An empty list means the keyspace is
// consistent and the UI says nothing.
type Finding struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// nodeLease is the value of tunn:node:<key>, the fields mesh.nodeLease
// marshals. It is decoded here because that type is unexported.
type nodeLease struct {
	EdgeID   string    `json:"edge_id"`
	EdgeAddr string    `json:"edge_addr,omitempty"`
	Region   string    `json:"region,omitempty"`
	Kinds    []string  `json:"kinds"`
	Room     string    `json:"room"`
	HostKey  string    `json:"host_key,omitempty"`
	Platform string    `json:"platform,omitempty"`
	Shell    string    `json:"shell,omitempty"`
	Since    time.Time `json:"since"`
}

// pairLink is the parts of tunn:pair:<secret> census reads (pair.redisLink).
type pairLink struct {
	Kind string `json:"kind"`
}

// Census aggregates snapshots from one guarded Redis client.
type Census struct {
	c *redis.Client
}

// NewCensus returns a Census reading through c.
func NewCensus(c *redis.Client) *Census { return &Census{c: c} }

// Snapshot reads the whole keyspace and returns the aggregate. Every key is
// found with SCAN, never KEYS.
func (ce *Census) Snapshot(ctx context.Context) (*Snapshot, error) {
	snap := &Snapshot{Rooms: []Room{}, Nodes: []Node{}, Edges: []Edge{}, Pairs: Pairs{Items: []Pair{}}, Findings: []Finding{}}

	// Room index: tunn:rooms is the complete id → revision hash, so the room
	// total is its length.
	revs, err := ce.c.HGetAll(ctx, roomsKey).Result()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", roomsKey, err)
	}
	roomIDs := make([]string, 0, len(revs))
	for id := range revs {
		roomIDs = append(roomIDs, id)
	}
	sort.Strings(roomIDs)

	rooms := map[string]store.Room{}
	if len(roomIDs) > 0 {
		vals, err := ce.mget(ctx, prefixed(roomPrefix, roomIDs))
		if err != nil {
			return nil, fmt.Errorf("read rooms: %w", err)
		}
		for i, id := range roomIDs {
			if vals[i] == "" {
				continue // a rooms entry whose room value vanished
			}
			var r store.Room
			if err := json.Unmarshal([]byte(vals[i]), &r); err != nil {
				return nil, fmt.Errorf("decode room %s: %w", id, err)
			}
			rooms[id] = r
		}
	}
	// Key index: tunn:key:<pubkey> → room id.
	keyKeys, err := ce.scan(ctx, keyPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("scan %s*: %w", keyPrefix, err)
	}
	keyValues, err := ce.mget(ctx, keyKeys)
	if err != nil {
		return nil, fmt.Errorf("read key index: %w", err)
	}
	keyRooms := map[string]string{} // normalized pubkey → room id
	for i, k := range keyKeys {
		keyRooms[strings.TrimPrefix(k, keyPrefix)] = keyValues[i]
	}

	// Node leases: tunn:node:<pubkey> → lease JSON, TTL 30s. A lease existing
	// means the node is online right now.
	nodeKeys, err := ce.scan(ctx, nodePrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("scan %s*: %w", nodePrefix, err)
	}
	sort.Strings(nodeKeys)
	nodeValues, err := ce.mget(ctx, nodeKeys)
	if err != nil {
		return nil, fmt.Errorf("read node leases: %w", err)
	}
	leases := map[string]nodeLease{} // node key → lease
	leaseTTL := map[string]int64{}
	for i, k := range nodeKeys {
		if nodeValues[i] == "" {
			continue // expired between SCAN and MGET
		}
		var l nodeLease
		if err := json.Unmarshal([]byte(nodeValues[i]), &l); err != nil {
			return nil, fmt.Errorf("decode lease %s: %w", fingerprint(strings.TrimPrefix(k, nodePrefix)), err)
		}
		leases[strings.TrimPrefix(k, nodePrefix)] = l
		ttl, err := ce.c.PTTL(ctx, k).Result()
		if err != nil {
			return nil, fmt.Errorf("pttl %s: %w", k, err)
		}
		leaseTTL[strings.TrimPrefix(k, nodePrefix)] = ttlSeconds(ttl)
	}

	// Edges: tunn:edge:<id> (address, EX 30) and tunn:edge:<id>:nodes (the
	// node-key set it holds, EX 30). A SCAN of tunn:edge:* matches both, so
	// the :nodes suffix is split off before an edge is counted.
	edgeKeys, err := ce.scan(ctx, edgePrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("scan %s*: %w", edgePrefix, err)
	}
	edgeAddr := map[string]string{}
	edgeAddrTTL := map[string]int64{}
	edgeSet := map[string][]string{}
	edgeSetTTL := map[string]int64{}
	for _, k := range edgeKeys {
		rest := strings.TrimPrefix(k, edgePrefix)
		if id, ok := strings.CutSuffix(rest, edgeNodesSuffix); ok {
			members, err := ce.c.SMembers(ctx, k).Result()
			if err != nil {
				return nil, fmt.Errorf("smembers %s: %w", k, err)
			}
			sort.Strings(members)
			edgeSet[id] = members
			ttl, err := ce.c.PTTL(ctx, k).Result()
			if err != nil {
				return nil, fmt.Errorf("pttl %s: %w", k, err)
			}
			edgeSetTTL[id] = ttlSeconds(ttl)
			continue
		}
		addr, err := ce.c.Get(ctx, k).Result()
		if err != nil {
			continue // the address key expired between SCAN and GET
		}
		edgeAddr[rest] = addr
		ttl, err := ce.c.PTTL(ctx, k).Result()
		if err != nil {
			return nil, fmt.Errorf("pttl %s: %w", k, err)
		}
		edgeAddrTTL[rest] = ttlSeconds(ttl)
	}
	edgeIDs := map[string]bool{}
	for id := range edgeAddr {
		edgeIDs[id] = true
	}
	for id := range edgeSet {
		edgeIDs[id] = true
	}
	sortedEdges := make([]string, 0, len(edgeIDs))
	for id := range edgeIDs {
		sortedEdges = append(sortedEdges, id)
	}
	sort.Strings(sortedEdges)

	// Pairing claims: tunn:pair:<secret>, a short-lived link.
	pairKeys, err := ce.scan(ctx, pairPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("scan %s*: %w", pairPrefix, err)
	}
	sort.Strings(pairKeys)
	pairValues, err := ce.mget(ctx, pairKeys)
	if err != nil {
		return nil, fmt.Errorf("read pair links: %w", err)
	}

	// ── aggregate ─────────────────────────────────────────────────────────

	onlineByRoom := map[string]int{}
	for _, l := range leases {
		onlineByRoom[l.Room]++
	}

	declaredNodes := 0
	for _, id := range roomIDs {
		r := rooms[id]
		rv := Room{ID: id, Rev: parseRev(revs[id]), Created: r.Created}
		for _, m := range r.Members {
			rv.Members++
			switch {
			case m.Device:
				rv.Devices++
			default:
				if m.Node {
					rv.Nodes++
					if m.Reachable {
						rv.Reachable++
					}
				}
				if m.Admin {
					rv.Admins++
				}
			}
		}
		rv.OnlineNodes = onlineByRoom[id]
		declaredNodes += rv.Nodes
		snap.Rooms = append(snap.Rooms, rv)
	}

	for _, key := range sortedNodeKeys(leases) {
		l := leases[key]
		name := "" // no member to name it: the room column still shows its room
		if r, ok := rooms[l.Room]; ok {
			if m, ok := r.MemberByKey(key); ok {
				name = m.Name
			}
		}
		snap.Nodes = append(snap.Nodes, Node{
			Name: name, Fingerprint: fingerprint(key), Platform: l.Platform,
			Shell: l.Shell, Kinds: l.Kinds, Region: l.Region, EdgeID: l.EdgeID,
			Room: l.Room, Since: l.Since, TTLSeconds: leaseTTL[key],
		})
	}

	for _, id := range sortedEdges {
		e := Edge{EdgeID: id, Addr: edgeAddr[id], NodesHeld: len(edgeSet[id])}
		if ttl, ok := edgeAddrTTL[id]; ok {
			e.TTLSeconds = ttl
		} else {
			e.TTLSeconds = edgeSetTTL[id]
		}
		snap.Edges = append(snap.Edges, e)
	}

	for i, k := range pairKeys {
		var l pairLink
		if pairValues[i] != "" {
			_ = json.Unmarshal([]byte(pairValues[i]), &l)
		}
		ttl, err := ce.c.PTTL(ctx, k).Result()
		if err != nil {
			return nil, fmt.Errorf("pttl %s: %w", k, err)
		}
		snap.Pairs.Items = append(snap.Pairs.Items, Pair{Kind: l.Kind, TTLSeconds: ttlSeconds(ttl)})
	}
	snap.Pairs.Count = len(snap.Pairs.Items)

	snap.Totals = Totals{
		Rooms:           len(roomIDs),
		Nodes:           declaredNodes,
		NodesOnline:     len(leases),
		RoomsNoLiveNode: countRoomsNoLiveNode(snap.Rooms),
		Edges:           len(sortedEdges),
		Pairs:           snap.Pairs.Count,
	}

	snap.Findings = ce.findings(roomIDs, rooms, keyRooms, leases, edgeIDs, edgeSet, sortedEdges)
	return snap, nil
}

// findings runs the consistency checks. Each returns at most one finding per
// offending object.
func (ce *Census) findings(
	roomIDs []string,
	rooms map[string]store.Room,
	keyRooms map[string]string,
	leases map[string]nodeLease,
	edgePresent map[string]bool,
	edgeSet map[string][]string,
	sortedEdges []string,
) []Finding {
	out := []Finding{}
	add := func(severity, format string, args ...any) {
		out = append(out, Finding{Severity: severity, Message: fmt.Sprintf(format, args...)})
	}
	// 1. A tunn:key: index pointing at a room with no tunn:room:.
	sortedKeyKeys := make([]string, 0, len(keyRooms))
	for k := range keyRooms {
		sortedKeyKeys = append(sortedKeyKeys, k)
	}
	sort.Strings(sortedKeyKeys)
	for _, k := range sortedKeyKeys {
		if id := keyRooms[k]; id == "" {
			add(SeverityError, "key index %s has an empty room", fingerprint(k))
		} else if _, ok := rooms[id]; !ok {
			add(SeverityError, "key index %s points at missing room %s", fingerprint(k), id)
		}
	}

	// 2. A room member whose index is missing or names a different room.
	for _, id := range roomIDs {
		r := rooms[id]
		for _, m := range r.Members {
			owner, ok := keyRooms[m.Key]
			switch {
			case !ok:
				add(SeverityError, "room %s member %s (%s) has no key index", id, m.Name, m.Fingerprint())
			case owner != id:
				add(SeverityError, "room %s member %s (%s) is indexed to room %s", id, m.Name, m.Fingerprint(), owner)
			}
		}
	}

	// 3. A lease whose room does not exist.
	for _, key := range sortedNodeKeys(leases) {
		if l := leases[key]; !roomExistsIn(rooms, l.Room) {
			add(SeverityError, "node %s lease names missing room %s", fingerprint(key), l.Room)
		}
	}

	// 4. A member of a tunn:edge:*:nodes set with no lease.
	for _, id := range sortedEdges {
		for _, member := range edgeSet[id] {
			if _, ok := leases[member]; !ok {
				add(SeverityWarn, "edge %s holds %s with no lease", id, fingerprint(member))
			}
		}
	}

	// 5. A lease whose edge_id has no tunn:edge: key and no node set: the
	// edge left no trace, so the lease outlived it. An edge without an
	// inter-edge address has no tunn:edge:<id> key (mesh only writes it when
	// --edge-addr is set) but does have a :nodes set, so it is not flagged.
	for _, key := range sortedNodeKeys(leases) {
		l := leases[key]
		if l.EdgeID == "" {
			continue
		}
		if !edgePresent[l.EdgeID] {
			add(SeverityWarn, "node %s names edge %s with no edge key", fingerprint(key), l.EdgeID)
		}
	}
	return out
}

// isRoomChanged reports whether a tunn:events payload is a room.changed event.
func isRoomChanged(payload string) bool {
	var ev struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return false
	}
	return ev.Type == store.EventRoomChanged
}

// scan collects every key matching pattern, one SCAN cursor at a time.
func (ce *Census) scan(ctx context.Context, pattern string) ([]string, error) {
	var keys []string
	var cursor uint64
	for {
		batch, next, err := ce.c.Scan(ctx, cursor, pattern, scanCount).Result()
		if err != nil {
			return nil, err
		}
		keys = append(keys, batch...)
		if cursor = next; cursor == 0 {
			return keys, nil
		}
	}
}

// mget reads keys in one round trip; a key that vanished reads as "".
func (ce *Census) mget(ctx context.Context, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	vals, err := ce.c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[i] = s
		}
	}
	return out, nil
}

// fingerprint is the SHA256 fingerprint of an authorized_keys line, or "" if
// it does not parse. The public key itself is never exposed.
func fingerprint(authorizedKey string) string {
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(pk)
}

// ttlSeconds is a PTTL as whole seconds, rounded to the nearest second so a
// fresh 30s lease reads as 30 and not 29; a key without expiry reads as -1.
func ttlSeconds(d time.Duration) int64 {
	if d < 0 {
		return -1
	}
	return int64((d + 500*time.Millisecond) / time.Second)
}

// parseRev parses a tunn:rooms hash value; a malformed revision reads as 0.
func parseRev(s string) uint64 {
	var rev uint64
	_, _ = fmt.Sscan(s, &rev)
	return rev
}

// prefixed returns prefix+id for each id.
func prefixed(prefix string, ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = prefix + id
	}
	return out
}

// sortedNodeKeys returns the lease keys in a stable order.
func sortedNodeKeys(leases map[string]nodeLease) []string {
	keys := make([]string, 0, len(leases))
	for k := range leases {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// roomExistsIn reports whether room id exists.
func roomExistsIn(rooms map[string]store.Room, id string) bool {
	_, ok := rooms[id]
	return ok
}

// countRoomsNoLiveNode counts rooms that have members but no live node.
func countRoomsNoLiveNode(rooms []Room) int {
	n := 0
	for _, r := range rooms {
		if r.Members > 0 && r.OnlineNodes == 0 {
			n++
		}
	}
	return n
}
