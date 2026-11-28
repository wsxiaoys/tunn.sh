package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// testNow is a fixed timestamp for the seeded rooms and leases.
var testNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func miniredisPair(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	return mr, c
}

// guarded returns the client census uses, connected to addr.
func guarded(t *testing.T, addr string) *redis.Client {
	t.Helper()
	c, err := newGuardedClient("redis://" + addr)
	if err != nil {
		t.Fatalf("newGuardedClient: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// newKey returns a fresh authorized_keys line.
func newKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return store.KeyString(pk)
}

func fp(key string) string { return store.Member{Key: key}.Fingerprint() }

// cleanSeed is the two-room fixture the snapshot and findings tests share.
type cleanSeed struct {
	roomA, roomB        string
	adminA, nodeA, devA string
	adminB, nodeB, devB string
}

// seedClean writes two rooms with node/admin/device members, one live lease
// (nodeA) and none for the other node (nodeB), two edges, and one pairing
// claim. Every key index is present, so it is consistent.
func seedClean(t *testing.T, c *redis.Client) cleanSeed {
	t.Helper()
	ctx := context.Background()
	s := cleanSeed{
		roomA: "amber-otter-01", roomB: "calm-badger-02",
		adminA: newKey(t), nodeA: newKey(t), devA: newKey(t),
		adminB: newKey(t), nodeB: newKey(t), devB: newKey(t),
	}
	putRoom(t, c, s.roomA, 5,
		store.Member{Name: "admin-a", Key: s.adminA, Access: store.Access{Admin: true}, Added: testNow},
		store.Member{Name: "node-a", Key: s.nodeA, Access: store.Access{Node: true, Reachable: true}, Added: testNow},
		store.Member{Name: "chrome", Key: s.devA, Access: store.Access{Device: true}, Added: testNow},
	)
	putRoom(t, c, s.roomB, 2,
		store.Member{Name: "admin-b", Key: s.adminB, Access: store.Access{Admin: true}, Added: testNow},
		store.Member{Name: "node-b", Key: s.nodeB, Access: store.Access{Node: true}, Added: testNow},
		store.Member{Name: "phone", Key: s.devB, Access: store.Access{Device: true}, Added: testNow},
	)

	putLease(t, c, s.nodeA, nodeLease{
		EdgeID: "edge-1", EdgeAddr: "10.0.0.1:7000", Region: "r1",
		Kinds: []string{"shell"}, Room: s.roomA, Platform: "linux", Shell: "bash", Since: testNow,
	})
	putEdge(t, c, "edge-1", "10.0.0.1:7000", s.nodeA)
	putEdge(t, c, "edge-2", "10.0.0.2:7000")

	pair, _ := json.Marshal(pairLink{Kind: "device"})
	if err := c.Set(ctx, pairPrefix+"PAIRSECRET", pair, 120*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	return s
}

func putRoom(t *testing.T, c *redis.Client, id string, rev uint64, members ...store.Member) {
	t.Helper()
	ctx := context.Background()
	b, err := json.Marshal(store.Room{ID: id, Created: testNow, Rev: rev, Members: members})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, roomPrefix+id, b, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.HSet(ctx, roomsKey, id, rev).Err(); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if err := c.Set(ctx, keyPrefix+m.Key, id, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func putLease(t *testing.T, c *redis.Client, key string, l nodeLease) {
	t.Helper()
	b, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Set(context.Background(), nodePrefix+key, b, 30*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
}

func putEdge(t *testing.T, c *redis.Client, id, addr string, nodes ...string) {
	t.Helper()
	ctx := context.Background()
	if addr != "" {
		if err := c.Set(ctx, edgePrefix+id, addr, 30*time.Second).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if len(nodes) > 0 {
		args := make([]any, len(nodes))
		for i, n := range nodes {
			args[i] = n
		}
		if err := c.SAdd(ctx, edgePrefix+id+edgeNodesSuffix, args...).Err(); err != nil {
			t.Fatal(err)
		}
		if err := c.Expire(ctx, edgePrefix+id+edgeNodesSuffix, 30*time.Second).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshot(t *testing.T) {
	mr, c := miniredisPair(t)
	s := seedClean(t, c)
	ce := NewCensus(guarded(t, mr.Addr()))

	snap, err := ce.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if got, want := snap.Totals, (Totals{Rooms: 2, Nodes: 2, NodesOnline: 1, RoomsNoLiveNode: 1, Edges: 2, Pairs: 1}); got != want {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}

	if len(snap.Rooms) != 2 {
		t.Fatalf("rooms = %d, want 2", len(snap.Rooms))
	}
	a, b := snap.Rooms[0], snap.Rooms[1]
	if a.ID != s.roomA || a.Rev != 5 || a.Members != 3 || a.Nodes != 1 || a.OnlineNodes != 1 || a.Devices != 1 || a.Admins != 1 || a.Reachable != 1 {
		t.Fatalf("room A = %+v", a)
	}
	if b.ID != s.roomB || b.Rev != 2 || b.Members != 3 || b.Nodes != 1 || b.OnlineNodes != 0 || b.Devices != 1 || b.Admins != 1 || b.Reachable != 0 {
		t.Fatalf("room B = %+v", b)
	}
	if !a.Created.Equal(testNow) {
		t.Fatalf("room A created = %v, want %v", a.Created, testNow)
	}

	if len(snap.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1 (only the live lease)", len(snap.Nodes))
	}
	n := snap.Nodes[0]
	if n.Name != "node-a" || n.Fingerprint != fp(s.nodeA) || n.Room != s.roomA || n.EdgeID != "edge-1" ||
		n.Region != "r1" || n.Platform != "linux" || n.Shell != "bash" || n.TTLSeconds != 30 {
		t.Fatalf("node = %+v", n)
	}
	if !n.Since.Equal(testNow) {
		t.Fatalf("node since = %v, want %v", n.Since, testNow)
	}
	if strings.Contains(n.Fingerprint, s.nodeA) || strings.Contains(mustJSON(t, snap), "AAAAC3") {
		t.Fatal("snapshot leaked a public key")
	}

	if len(snap.Edges) != 2 {
		t.Fatalf("edges = %d, want 2", len(snap.Edges))
	}
	e1, e2 := snap.Edges[0], snap.Edges[1]
	if e1.EdgeID != "edge-1" || e1.Addr != "10.0.0.1:7000" || e1.NodesHeld != 1 || e1.TTLSeconds != 30 {
		t.Fatalf("edge-1 = %+v", e1)
	}
	if e2.EdgeID != "edge-2" || e2.Addr != "10.0.0.2:7000" || e2.NodesHeld != 0 || e2.TTLSeconds != 30 {
		t.Fatalf("edge-2 = %+v", e2)
	}

	if snap.Pairs.Count != 1 || len(snap.Pairs.Items) != 1 || snap.Pairs.Items[0].Kind != "device" || snap.Pairs.Items[0].TTLSeconds != 120 {
		t.Fatalf("pairs = %+v", snap.Pairs)
	}

	if len(snap.Findings) != 0 {
		t.Fatalf("findings = %+v, want none for a consistent keyspace", snap.Findings)
	}
}

func TestFindings(t *testing.T) {
	mr, c := miniredisPair(t)
	s := seedClean(t, c)
	want := seedInconsistencies(t, c, s)

	snap, err := NewCensus(guarded(t, mr.Addr())).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Findings) != len(want) {
		t.Fatalf("findings = %d, want %d:\n%+v", len(snap.Findings), len(want), snap.Findings)
	}
	for i := range want {
		if snap.Findings[i] != want[i] {
			t.Fatalf("finding %d = %+v, want %+v", i, snap.Findings[i], want[i])
		}
	}
}

// seedInconsistencies adds one deliberate inconsistency for each of the five
// checks and returns the findings they must produce, in order.
func seedInconsistencies(t *testing.T, c *redis.Client, s cleanSeed) []Finding {
	t.Helper()
	ctx := context.Background()

	// 1. a tunn:key: index pointing at a room with no tunn:room:.
	orphanIndex := newKey(t)
	if err := c.Set(ctx, keyPrefix+orphanIndex, "ghost-index-room", 0).Err(); err != nil {
		t.Fatal(err)
	}

	// 2. a room member whose index is missing.
	ghostMember := store.Member{Name: "node-ghost", Key: newKey(t), Access: store.Access{Node: true}, Added: testNow}
	appendRoomMember(t, c, s.roomA, ghostMember)

	// 3. a lease whose room does not exist.
	ghostRoomKey := newKey(t)
	putLease(t, c, ghostRoomKey, nodeLease{EdgeID: "edge-1", Room: "ghost-lease-room", Since: testNow})

	// 4. a member of an edge's node set with no lease.
	ghostSetMember := newKey(t)
	if err := c.SAdd(ctx, edgePrefix+"edge-1"+edgeNodesSuffix, ghostSetMember).Err(); err != nil {
		t.Fatal(err)
	}

	// 5. a lease whose edge_id has no tunn:edge:.
	ghostEdgeKey := newKey(t)
	putLease(t, c, ghostEdgeKey, nodeLease{EdgeID: "ghost-edge", Room: s.roomA, Since: testNow})

	return []Finding{
		{SeverityError, "key index " + fp(orphanIndex) + " points at missing room ghost-index-room"},
		{SeverityError, "room " + s.roomA + " member node-ghost (" + fp(ghostMember.Key) + ") has no key index"},
		{SeverityError, "node " + fp(ghostRoomKey) + " lease names missing room ghost-lease-room"},
		{SeverityWarn, "edge edge-1 holds " + fp(ghostSetMember) + " with no lease"},
		{SeverityWarn, "node " + fp(ghostEdgeKey) + " names edge ghost-edge with no edge key"},
	}
}

// TestLeaseOnEdgeWithoutAddress checks that a node on an edge that advertises
// no inter-edge address (no tunn:edge:<id> key, but a :nodes set) is not a
// finding: an address-less edge is a normal configuration.
func TestLeaseOnEdgeWithoutAddress(t *testing.T) {
	mr, c := miniredisPair(t)
	s := seedClean(t, c)
	ctx := context.Background()

	node := newKey(t)
	putLease(t, c, node, nodeLease{EdgeID: "edge-3", Room: s.roomB, Since: testNow})
	if err := c.SAdd(ctx, edgePrefix+"edge-3"+edgeNodesSuffix, node).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Expire(ctx, edgePrefix+"edge-3"+edgeNodesSuffix, 30*time.Second).Err(); err != nil {
		t.Fatal(err)
	}

	snap, err := NewCensus(guarded(t, mr.Addr())).Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Findings) != 0 {
		t.Fatalf("findings = %+v, want none", snap.Findings)
	}
	var found bool
	for _, e := range snap.Edges {
		if e.EdgeID == "edge-3" {
			found = true
			if e.Addr != "" || e.NodesHeld != 1 || e.TTLSeconds != 30 {
				t.Fatalf("edge-3 = %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("edge-3 missing from the edge list")
	}
}

func TestServerSnapshot(t *testing.T) {
	mr, c := miniredisPair(t)
	seedClean(t, c)
	g := guarded(t, mr.Addr())
	srv := httptest.NewServer(newMux(NewCensus(g), g))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var snap Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Totals.Rooms != 2 || len(snap.Nodes) != 1 {
		t.Fatalf("snapshot = %+v", snap.Totals)
	}
}

// TestEventsStream checks that /api/events forwards a room.changed event from
// store.RedisEvents.
func TestEventsStream(t *testing.T) {
	mr, pub := miniredisPair(t)
	g := guarded(t, mr.Addr())
	srv := httptest.NewServer(newMux(NewCensus(g), g))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}

	lines := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	if err := pub.Publish(context.Background(), store.RedisEvents,
		`{"type":"room.changed","edge":"","room":"amber-otter-01","rev":7}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(context.Background(), store.RedisEvents,
		`{"type":"node.online","key":"x"}`).Err(); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(4 * time.Second)
	for {
		select {
		case line := <-lines:
			if strings.HasPrefix(line, "data: ") {
				if !strings.Contains(line, "room.changed") || !strings.Contains(line, "amber-otter-01") {
					t.Fatalf("data line = %q", line)
				}
				return
			}
		case <-deadline:
			t.Fatal("no room.changed event arrived")
		}
	}
}

func appendRoomMember(t *testing.T, c *redis.Client, id string, m store.Member) {
	t.Helper()
	ctx := context.Background()
	b, err := c.Get(ctx, roomPrefix+id).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var r store.Room
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	r.Members = append(r.Members, m)
	nb, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, roomPrefix+id, nb, 0).Err(); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGuardRefusesWrites(t *testing.T) {
	mr, _ := miniredisPair(t)
	c := guarded(t, mr.Addr())
	ctx := context.Background()

	cases := []struct {
		name string
		err  error
	}{
		{"SET", c.Set(ctx, "k", "v", 0).Err()},
		{"DEL", c.Del(ctx, "k").Err()},
		{"FLUSHALL", c.FlushAll(ctx).Err()},
		{"HSET", c.HSet(ctx, "h", "f", "v").Err()},
		{"EVAL", c.Eval(ctx, "return 1", nil).Err()},
	}
	for _, tc := range cases {
		if !errors.Is(tc.err, errRefused) {
			t.Fatalf("%s: err = %v, want a read-only refusal", tc.name, tc.err)
		}
	}
	if _, err := mr.Get("k"); err == nil {
		t.Fatal("SET reached Redis")
	}

	// A pipeline is refused as a whole, before any command runs.
	if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, "p", "v", 0)
		p.Get(ctx, "p")
		return nil
	}); !errors.Is(err, errRefused) {
		t.Fatalf("pipeline: err = %v, want a read-only refusal", err)
	}
	if _, err := mr.Get("p"); err == nil {
		t.Fatal("pipelined SET reached Redis")
	}

	// Reads still work.
	if err := c.Ping(ctx).Err(); err != nil {
		t.Fatalf("PING refused: %v", err)
	}
	if err := c.Set(ctx, "readable", "yes", 0); err == nil {
		t.Fatal("test setup: SET should be refused")
	}
}

func TestGuardAllowsEventsChannelOnly(t *testing.T) {
	// SUBSCRIBE to a channel other than the events channel is refused by the
	// command check.
	cmd := redis.NewCmd(context.Background(), "subscribe", "some:other:channel")
	if err := checkCommand(cmd); !errors.Is(err, errRefused) {
		t.Fatalf("subscribe to a foreign channel: err = %v, want refusal", err)
	}
	ok := redis.NewCmd(context.Background(), "subscribe", store.RedisEvents)
	if err := checkCommand(ok); err != nil {
		t.Fatalf("subscribe to the events channel: %v", err)
	}
}

func TestMaskRedisURL(t *testing.T) {
	got := maskRedisURL("rediss://default:s3cr3t@example.internal:6379/0")
	if got != "rediss://example.internal:6379" {
		t.Fatalf("masked URL = %q", got)
	}
	if strings.Contains(got, "s3cr3t") || strings.Contains(got, "default") {
		t.Fatalf("masked URL leaks credentials: %q", got)
	}
	if got := maskRedisURL("not a url"); got != "<redis>" {
		t.Fatalf("unparseable URL = %q, want <redis>", got)
	}
}
