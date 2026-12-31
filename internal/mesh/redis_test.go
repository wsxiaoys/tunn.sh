package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/redisretry"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/stun"
)

func TestMain(m *testing.M) {
	// Align the pubsub PING watchdog test seam with the 15s miniredis client
	// timeouts in newRedisFleet/edgeIn so multi-second scheduler stalls under
	// `go test -race ./...` on 3-vCPU CI runners do not spuriously trip the 2s
	// watchdog, drop PubSubNumSub to 0, and enter exponential resubscribe
	// backoff during edge setup. Tests that specifically exercise the watchdog
	// configure bus.pingInterval/bus.pingTimeout directly on their bus instance.
	pubsubPingInterval = 15 * time.Second
	pubsubPingTimeout = 15 * time.Second
	// Bound pubsub resubscribe backoff for tests so a test that closes and
	// restarts miniredis (e.g. TestRedisResubscribeResyncsRoomCache) cannot
	// race a short initial jitter draw against mr.Restart(), escalate the
	// production 1s..30s exponential backoff while miniredis is closed, and
	// sleep past its wait budget. Backoff growth itself is unit-tested with a
	// deterministic clock in internal/redisretry.
	resubscribePolicy = redisretry.Policy{Min: 25 * time.Millisecond, Max: 200 * time.Millisecond, Window: time.Minute}
	os.Exit(m.Run())
}

// redisFleet is several edges sharing one Redis: the rooms (the redis
// store) and one live mesh (the redis directory and bus). Each edge has its
// own store, publishing room.changed under the edge's id, as in a server.
type redisFleet struct {
	mr    *miniredis.Miniredis
	st    store.Store
	edges int
	room  string
	admin string
}

func newRedisFleet(t *testing.T) *redisFleet {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		DialTimeout:  15 * time.Second,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	})
	t.Cleanup(func() { c.Close() })
	st := store.NewRedis(c, "")
	f := &redisFleet{mr: mr, st: st, admin: newKey(t)}
	r, err := st.CreateRoom(f.admin)
	if err != nil {
		t.Fatal(err)
	}
	f.room = r.ID
	return f
}

// edge starts an edge called id on the fleet's Redis and waits until it is
// subscribed to tunn:events and has handled the subscription: its bus wakes
// local watchers once on every (re)subscribe, after Redis already counts the
// subscriber, so a test reading Generation must not start before that.

// addNode registers a new node key under name in the fleet's room and returns its key.
func (f *redisFleet) addNode(t *testing.T, m *Mesh, name string) string {
	t.Helper()
	key := newKey(t)
	if _, err := m.AddNode(f.room, key, name); err != nil {
		t.Fatal(err)
	}
	return key
}

// newMiniredisClient starts an isolated miniredis and a *redis.Client with cleanup.
func newMiniredisClient(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	return mr, c
}

// newMiniredisStoreClient connects via store.ConnectRedis to addr (miniredis or proxy).
func newMiniredisStoreClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	c, err := store.ConnectRedis("redis://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// waitKickAndUnregister asserts that n receives wantErr and its Serve loop exits.
func waitKickAndUnregister(t *testing.T, n *fakeNode, wantErr string) {
	t.Helper()
	if got := recvKick(t, n); got != wantErr {
		t.Fatalf("stale tunnel kicked with %q, want %q", got, wantErr)
	}
	const kickTeardownTimeout = 200*time.Millisecond + 10*time.Second
	select {
	case <-n.done:
	case <-time.After(kickTeardownTimeout):
		t.Fatal("Serve did not finish unregistering kicked node")
	}
}

// gatedRoomStore wraps a store.Store and blocks Room(roomID) until release is closed.
type gatedRoomStore struct {
	store.Store
	roomID      string
	resultRoom  store.Room
	returnFound bool
	entered     chan struct{}
	release     chan struct{}
}

func (g *gatedRoomStore) Room(id string) (store.Room, bool, error) {
	if id != g.roomID {
		if g.Store != nil {
			return g.Store.Room(id)
		}
		return store.Room{}, false, nil
	}
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-time.After(5 * time.Second):
	}
	return g.resultRoom, g.returnFound, nil
}

func (f *redisFleet) edge(t *testing.T, id string) *Mesh {
	t.Helper()
	return f.edgeAt(t, id, id+".internal:7443")
}

// edgeAt is edge with inter-edge address addr ("" = none).
func (f *redisFleet) edgeAt(t *testing.T, id, addr string) *Mesh {
	t.Helper()
	return f.edgeIn(t, id, addr, "")
}

// edgeIn is edgeAt in region ("" = none).
func (f *redisFleet) edgeIn(t *testing.T, id, addr, region string) *Mesh {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr:         f.mr.Addr(),
		DialTimeout:  15 * time.Second,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	})
	t.Cleanup(func() { c.Close() })
	m := NewRedis(t.Context(), store.NewCache(store.NewRedis(c, id)), c, id, addr, region)
	f.edges++
	if !waitForTimeout(20*time.Second, func() bool {
		return m.Generation() > 0 && f.mr.PubSubNumSub(redisEvents)[redisEvents] == f.edges
	}) {
		t.Fatalf("timed out waiting for subscribed (PubSubNumSub=%d want=%d, generation=%d)",
			f.mr.PubSubNumSub(redisEvents)[redisEvents], f.edges, m.Generation())
	}
	return m
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !waitForTimeout(2*time.Second, cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitForTimeout(timeout time.Duration, cond func() bool) bool {
	if cond() {
		return true
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return true
			}
		case <-timer.C:
			return cond()
		}
	}
}

// connectLeased connects a node to edge m and waits until its lease names m.
func connectLeased(t *testing.T, m *Mesh, key string) *fakeNode {
	t.Helper()
	n := connectNode(t, m, key)
	edgeID := m.nodes.(*redisDirectory).edgeID
	waitFor(t, "lease registered", func() bool { l, ok := leaseOf(t, m, key); return ok && l.EdgeID == edgeID })
	return n
}

func leaseOf(t *testing.T, m *Mesh, key string) (nodeLease, bool) {
	t.Helper()
	l, ok, err := m.nodes.(*redisDirectory).leaseOf(key)
	if err != nil {
		t.Fatal(err)
	}
	return l, ok
}

// recvKick waits for the error message a kicked node receives.
func recvKick(t *testing.T, n *fakeNode) string {
	t.Helper()
	got := make(chan proto.Msg, 1)
	go func() {
		for {
			msg, err := n.ctrl.Recv()
			if err != nil {
				close(got)
				return
			}
			if msg.Type == proto.TypeError {
				got <- msg
				return
			}
		}
	}()
	select {
	case msg, ok := <-got:
		if !ok {
			t.Fatal("tunnel closed without a kick")
		}
		return msg.Error
	case <-time.After(2 * time.Second):
		t.Fatal("node was not kicked")
	}
	return ""
}

// A node registered on edge A resolves in B's directory to A, with a lease
// and A's node set and address under the §2.1 keys; B resolves it to a
// remote target naming A, and a clean disconnect deletes the lease at once.
func TestRedisDirectoryResolvesHoldingEdge(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	key := f.addNode(t, a, "gpu")
	n := connectLeased(t, a, key)

	l, ok := leaseOf(t, b, key)
	if !ok || l.EdgeID != "a" || l.EdgeAddr != "a.internal:7443" || l.Epoch == "" ||
		!sameKeys(l.Kinds, proto.StreamSSH, proto.StreamPunch) {
		t.Fatalf("lease seen from b = %+v, %v", l, ok)
	}
	if ttl := f.mr.TTL(redisNodeKey(key)); ttl != leaseTTL {
		t.Fatalf("lease ttl = %v, want %v", ttl, leaseTTL)
	}
	if ok, _ := f.mr.SIsMember(redisEdgeNodesKey("a"), key); !ok {
		t.Fatal("node missing from a's node set")
	}
	if addr, _ := f.mr.Get(redisEdgeKey("a")); addr != "a.internal:7443" {
		t.Fatalf("a's address = %q", addr)
	}
	if tg, err := b.Resolve(f.admin, "gpu.tunn"); err != nil || tg.node != nil || tg.lease.EdgeID != "a" {
		t.Fatalf("b resolves a's node: %+v, %v; want a remote target held by a", tg, err)
	}
	if tg, err := a.Resolve(f.admin, "gpu.tunn"); err != nil || tg.node == nil {
		t.Fatalf("a resolves its own node: %+v, %v; want local", tg, err)
	}
	// An edge without an inter-edge address cannot splice: offline there.
	if _, err := f.edgeAt(t, "c", "").Resolve(f.admin, "gpu.tunn"); !errors.Is(err, ErrOffline) {
		t.Fatalf("edge without an address: err = %v; want ErrOffline", err)
	}

	n.sess.Close()
	waitFor(t, "lease deleted", func() bool { _, ok := leaseOf(t, b, key); return !ok })
	if ok, _ := f.mr.SIsMember(redisEdgeNodesKey("a"), key); ok {
		t.Fatal("node still in a's node set after disconnect")
	}
}

// A node's NAT classification rides its hello and its live "candidates"
// refresh into the shared lease, so `info` on any edge can say why WAN
// punching is unavailable — and a value the server does not recognize is
// normalized away rather than echoed into the lease.
func TestRedisLeaseCarriesNAT(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	key := f.addNode(t, a, "gpu")
	n := connectHello(t, a, key, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH}, NAT: stun.NATSymmetric})
	waitFor(t, "lease registered with nat", func() bool {
		l, ok := leaseOf(t, a, key)
		return ok && l.NAT == stun.NATSymmetric
	})

	// An unrecognized value is dropped, not persisted.
	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeCandidates, NAT: "bogus"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unrecognized nat dropped", func() bool {
		l, ok := leaseOf(t, a, key)
		return ok && l.NAT == ""
	})

	// A valid refresh propagates to the other edge's view of the lease.
	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeCandidates, NAT: stun.NATCone}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cone reaches the other edge", func() bool {
		l, ok := leaseOf(t, b, key)
		return ok && l.NAT == stun.NATCone
	})
}

// A node's live "candidates" control message rewrites its lease, so a caller on
// another edge reads the new set on its next resolve, without the node
// reconnecting.
func TestRedisLeaseCandidatesRefresh(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	key := f.addNode(t, a, "gpu")
	n := connectHello(t, a, key, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH},
		Candidates: []link.Candidate{
			{Type: "host", Host: "192.168.1.20", Port: 2222},
			{Type: "host", Host: "127.0.0.1", Port: 2222}, // sanitized away
		}})
	waitFor(t, "lease registered with candidates", func() bool {
		l, ok := leaseOf(t, a, key)
		return ok && l.EdgeID == "a" && len(l.Candidates) == 1 && l.Candidates[0].Port == 2222
	})

	l, ok := leaseOf(t, b, key)
	if !ok || len(l.Candidates) != 1 || l.Candidates[0] != (link.Candidate{Type: "host", Host: "192.168.1.20", Port: 2222}) {
		t.Fatalf("b's lease candidates = %+v", l.Candidates)
	}

	// B reads the initial set off the lease (a remote resolve).
	tg, err := b.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node != nil || tg.lease == nil || tg.lease.EdgeID != "a" {
		t.Fatalf("b resolves a's node: %+v, %v", tg, err)
	}
	if got := tg.Candidates(); len(got) != 1 || got[0].Host != "192.168.1.20" || got[0].Port != 2222 {
		t.Fatalf("b's initial candidates = %+v", got)
	}
	// A reads the same candidates off the live node.
	ta, err := a.Resolve(f.admin, "gpu.tunn")
	if err != nil || ta.node == nil {
		t.Fatalf("a resolves its own node: %+v, %v", ta, err)
	}
	if got := ta.Candidates(); len(got) != 1 || got[0].Host != "192.168.1.20" || got[0].Port != 2222 {
		t.Fatalf("a's initial candidates = %+v", got)
	}

	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeCandidates, Candidates: []link.Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
	}}); err != nil {
		t.Fatal(err)
	}

	// A reads the refreshed set off the live node; B reads it off the lease.
	want := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	waitFor(t, "a's node candidates refreshed", func() bool {
		tg, err := a.Resolve(f.admin, "gpu.tunn")
		return err == nil && tg.node != nil && len(tg.Candidates()) == 1 && tg.Candidates()[0] == want
	})
	waitFor(t, "b sees the refreshed candidates", func() bool {
		tg, err := b.Resolve(f.admin, "gpu.tunn")
		return err == nil && len(tg.Candidates()) == 1 && tg.Candidates()[0] == want
	})
}

// A lease refresh that fails is an observable state, not a silent slide
// toward expiry: the directory records the failed run (and logs its start),
// the count grows with each further failure, and a later success clears it.
func TestRedisRefreshFailureIsObservable(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	c := newMiniredisStoreClient(t, mr.Addr())
	d := newRedisDirectory(c, "a", "a.internal:7443", "")

	if fails, _ := d.refreshState(); fails != 0 {
		t.Fatalf("a healthy directory reports %d failed refreshes, want 0", fails)
	}
	if !d.refresh() {
		t.Fatal("refresh against a live Redis failed")
	}

	mr.Close()
	if d.refresh() {
		t.Fatal("refresh reported success against a closed Redis")
	}
	fails, since := d.refreshState()
	if fails != 1 || since.IsZero() {
		t.Fatalf("after one failed refresh: fails=%d since=%v; want 1 and a start time", fails, since)
	}
	if d.refresh() {
		t.Fatal("a second refresh reported success against a closed Redis")
	}
	if fails, _ := d.refreshState(); fails != 2 {
		t.Fatalf("failed refreshes = %d, want 2", fails)
	}

	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	if !d.refresh() {
		t.Fatal("refresh did not recover after Redis returned")
	}
	if fails, since := d.refreshState(); fails != 0 || !since.IsZero() {
		t.Fatalf("after recovery: fails=%d since=%v; want 0 and the zero time", fails, since)
	}
}

// A lease an edge stops refreshing (a crash) expires after its TTL, and the
// refresh renews every lease an edge holds.
func TestRedisLeaseRefreshAndExpiry(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	key := f.addNode(t, a, "gpu")
	connectLeased(t, a, key)
	f.mr.FastForward(leaseTTL - time.Second)
	a.nodes.(*redisDirectory).refresh()
	if ttl := f.mr.TTL(redisNodeKey(key)); ttl != leaseTTL {
		t.Fatalf("lease ttl after refresh = %v, want %v", ttl, leaseTTL)
	}
	if ttl := f.mr.TTL(redisEdgeNodesKey("a")); ttl != leaseTTL {
		t.Fatalf("node set ttl after refresh = %v, want %v", ttl, leaseTTL)
	}
	f.mr.FastForward(leaseTTL + time.Second)
	if f.mr.Exists(redisNodeKey(key)) || f.mr.Exists(redisEdgeNodesKey("a")) || f.mr.Exists(redisEdgeKey("a")) {
		t.Fatal("leases outlived their TTL")
	}
}

// An edge without an inter-edge address (no --edge-addr) advertises none:
// its node's lease names the edge but no address, and tunn:edge:<id> is not
// written, on registration or on refresh.
func TestRedisEdgeWithoutAddressAdvertisesNone(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edgeAt(t, "a", "")
	key := f.addNode(t, a, "gpu")
	connectLeased(t, a, key)
	a.nodes.(*redisDirectory).refresh()
	raw, err := f.mr.Get(redisNodeKey(key))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "edge_addr") {
		t.Fatalf("lease %s advertises an address", raw)
	}
	if f.mr.Exists(redisEdgeKey("a")) {
		t.Fatal("tunn:edge:a written for an edge without an address")
	}
}

// A revoke on edge A reaches edge B: B drops the revoked node's tunnel,
// pushes the new caller keys to its other nodes, and wakes its watchers.
func TestRedisRoomChangedReachesPeerEdge(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	mac, gpu := f.addNode(t, a, "mac"), f.addNode(t, a, "gpu")
	macNode, gpuNode := connectLeased(t, b, mac), connectLeased(t, b, gpu)
	if !sameKeys(gpuNode.w.AuthorizedKeys, f.admin, mac) {
		t.Fatalf("gpu welcome keys = %v", gpuNode.w.AuthorizedKeys)
	}

	watch := b.Watch()
	if err := a.RemoveNode(f.room, "mac"); err != nil {
		t.Fatal(err)
	}
	if got := recvKick(t, macNode); got != ErrMemberRevoke.Error() {
		t.Fatalf("mac kicked with %q", got)
	}
	// Earlier room changes may still push the old set first.
	timeout := time.AfterFunc(2*time.Second, func() { gpuNode.sess.Close() })
	defer timeout.Stop()
	for {
		msg, err := gpuNode.ctrl.Recv()
		if err != nil || msg.Type != proto.TypeKeys {
			t.Fatalf("gpu keys push = %+v, %v", msg, err)
		}
		if sameKeys(msg.AuthorizedKeys, f.admin) {
			break
		}
	}
	select {
	case <-watch:
	case <-time.After(2 * time.Second):
		t.Fatal("b's watchers were not woken")
	}
}

// An edge ignores its own messages: a room change on A advances A's
// generation once, not again when it comes back over tunn:events.
func TestRedisBusIgnoresOwnEvents(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gen := a.Generation()
	if _, err := a.AddNode(f.room, newKey(t), "gpu"); err != nil {
		t.Fatal(err)
	}
	// b's change is published after a's, so a handles it after its own echo.
	if _, err := b.SetNodeRestricted(f.room, "gpu", true); err != nil {
		t.Fatal(err)
	}
	fencePubSub(t, b, a)
	if got := a.Generation(); got != gen+2 {
		t.Fatalf("a's generation advanced %d times, want 2 (own change + b's)", got-gen)
	}
}

// A node reconnecting on edge C takes over its lease with a newer epoch and
// kicks edge B's stale tunnel; B renewing its own registration (same epoch)
// never kicks it.
func TestRedisReconnectKicksOlderLease(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	b, c := f.edge(t, "b"), f.edge(t, "c")
	key := f.addNode(t, b, "gpu")
	stale := connectLeased(t, b, key)
	before, _ := leaseOf(t, b, key)

	// A renew keeps the epoch and the tunnel; a same-epoch kick is a no-op.
	bd := b.nodes.(*redisDirectory)
	bd.refresh()
	bd.kickOlder(key, before.Epoch)
	if after, _ := leaseOf(t, b, key); after.EdgeID != before.EdgeID || after.Epoch != before.Epoch {
		t.Fatalf("renew changed the lease: %+v → %+v", before, after)
	}
	if b.node(f.room, key) == nil {
		t.Fatal("renew dropped b's node")
	}

	fresh := connectLeased(t, c, key)
	waitKickAndUnregister(t, stale, "replaced by a newer connection with the same key")
	if b.node(f.room, key) != nil {
		t.Fatal("b did not drop the stale node")
	}
	l, _ := leaseOf(t, b, key)
	if l.EdgeID != "c" || !(l.Epoch > before.Epoch) {
		t.Fatalf("lease after reconnect = %+v, want c's newer epoch", l)
	}
	if c.node(f.room, key) == nil {
		t.Fatal("c lost the reconnected node")
	}
	select {
	case err := <-fresh.done:
		t.Fatalf("reconnected tunnel ended: %v", err)
	default:
	}
}

// A kick an edge missed (pub/sub is best-effort) is repaired by its next
// refresh: a strictly newer lease is not overwritten, and the stale tunnel is
// dropped.
func TestRedisRefreshDropsOverwrittenLease(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	b := f.edge(t, "b")
	key := f.addNode(t, b, "gpu")
	stale := connectLeased(t, b, key)
	newer, _ := json.Marshal(nodeLease{EdgeID: "c", EdgeAddr: "c.internal:7443", Epoch: newEpoch()})
	f.mr.Set(redisNodeKey(key), string(newer))

	b.nodes.(*redisDirectory).refresh()
	waitKickAndUnregister(t, stale, "replaced by a newer connection with the same key")
	if l, _ := leaseOf(t, b, key); l.EdgeID != "c" {
		t.Fatalf("refresh overwrote the newer lease: %+v", l)
	}
	if b.node(f.room, key) != nil {
		t.Fatal("b did not drop the stale node")
	}
	if l, _ := leaseOf(t, b, key); l.EdgeID != "c" {
		t.Fatalf("stale disconnect deleted the newer lease: %+v", l)
	}
}

// A change made through an edge's mesh is announced once, by the store in
// its commit: the mesh no longer publishes its own room.changed,
// and the event carries the room's revision, and closed when it closed it.
func TestRedisRoomChangedPublishedOnceByStore(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	c := redis.NewClient(&redis.Options{Addr: f.mr.Addr()})
	t.Cleanup(func() { c.Close() })
	ps := c.Subscribe(t.Context(), redisEvents)
	t.Cleanup(func() { ps.Close() })
	if _, err := ps.Receive(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := ps.Channel()
	next := func() meshEvent {
		t.Helper()
		select {
		case msg := <-events:
			var ev meshEvent
			if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
				t.Fatal(err)
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("no event")
		}
		return meshEvent{}
	}
	room, _, _ := f.st.Room(f.room)

	gen := a.Generation()
	if _, err := a.AddNode(f.room, newKey(t), "gpu"); err != nil {
		t.Fatal(err)
	}
	if got := a.Generation(); got != gen+1 {
		t.Fatalf("a's local watchers woken %d times, want 1", got-gen)
	}
	if ev := next(); ev != (meshEvent{Type: eventRoomChanged, Edge: "a", Room: f.room, Rev: room.Rev + 1}) {
		t.Fatalf("event = %+v", ev)
	}
	if err := a.CloseRoom(f.room); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev != (meshEvent{Type: eventRoomChanged, Edge: "a", Room: f.room, Rev: room.Rev + 2, Closed: true}) {
		t.Fatalf("close event = %+v", ev)
	}
	select {
	case msg := <-events:
		t.Fatalf("extra event: %s", msg.Payload)
	case <-time.After(50 * time.Millisecond):
	}
}

// The event subscription keeps the edge's room cache in service: a dropped
// subscription takes it out, and the resync on resubscribe refetches a room
// that changed while no event could arrive, after which the edge serves the
// new room from RAM again.
func TestRedisResubscribeResyncsRoomCache(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	b := f.edge(t, "b")
	roomKey := "tunn:room:" + f.room
	// fromRAM reports whether b serves the room at rev with its bytes in
	// Redis corrupted, which only its cache can do.
	fromRAM := func(rev uint64) bool {
		good, _ := f.mr.Get(roomKey)
		f.mr.Set(roomKey, "not json")
		defer f.mr.Set(roomKey, good)
		r, ok, _ := b.Store.Room(f.room)
		return ok && r.Rev == rev
	}
	room, _, _ := f.st.Room(f.room)
	waitFor(t, "b caches the room", func() bool { b.Store.Room(f.room); return fromRAM(room.Rev) })

	// resynced fires once for every resync the bus runs, which the mesh
	// reports as a room change with no room id. fromRAM puts "not json" in
	// the room's Redis key and the resync reads it back, so a probe that runs
	// while a resync is in flight can fail the resync itself (it reads the
	// corruption and, unable to decode it, drops the cache) rather than
	// observe it: the probe below waits for the resync to finish first.
	resynced := make(chan struct{}, 1)
	b.OnRoomChanged(func(roomID string) {
		if roomID == "" {
			select {
			case resynced <- struct{}{}:
			default:
			}
		}
	})

	// Drop every connection, then change the room with no event published.
	// Stage the new room bytes before closing and wake immediately on b.Watch()
	// (closed by onUnsubscribed -> publishAll) instead of 5ms polling so
	// f.mr.Restart() runs as soon as b has taken its cache out of service.
	room.Rev++
	room.Devices[0].Name = "changed-while-b-was-not-subscribed"
	raw, err := json.Marshal(room)
	if err != nil {
		t.Fatal(err)
	}
	watch := b.Watch()
	f.mr.Close()
	f.mr.Set(roomKey, string(raw))
	f.mr.HSet("tunn:rooms", f.room, strconv.FormatUint(room.Rev, 10))
	select {
	case <-watch:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for b to lose its subscription")
	}
	if err := f.mr.Restart(); err != nil {
		t.Fatal(err)
	}

	// The resubscribe's resync runs before this probe: once it has, the cache
	// must serve the room at its new revision, which only a cache that was
	// resynced can do.
	select {
	case <-resynced:
	case <-time.After(15 * time.Second):
		t.Fatal("b did not resync its room cache after resubscribing")
	}
	if !fromRAM(room.Rev) {
		t.Fatalf("b did not serve the resynced room at rev %d from its cache", room.Rev)
	}
}

// Redis unavailable is no answer about a node (it is not a refusal, which
// would stop the node for good): a reconcile that cannot read the room
// leaves the tunnel alone, and a node connecting meanwhile gets no error
// message, only a closed tunnel it retries.
func TestRedisOutageNeverRefusesANode(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	key := f.addNode(t, a, "gpu")
	n := connectLeased(t, a, key)

	f.mr.Close()
	waitFor(t, "a's room reads unavailable", func() bool {
		_, _, err := a.Store.Room(f.room)
		return errors.Is(err, store.ErrUnavailable)
	})
	a.reconcileRoom(f.room)

	late := newKey(t)
	c, s := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- a.Serve(c, late, "") }()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	// Serve closes the tunnel before yamux when the store is unavailable, so
	// OpenStream, Send, or Recv may observe the closed pipe; in no case may a
	// protocol message (especially TypeError) be delivered.
	if st, err := sess.OpenStream(); err == nil {
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{Type: proto.TypeHello}); err == nil {
			if m, err := ctrl.Recv(); err == nil {
				t.Fatalf("a node connecting with Redis down was sent %+v; want the tunnel closed", m)
			}
		}
	}
	if err := <-done; !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("Serve with Redis down = %v; want %v", err, store.ErrUnavailable)
	}

	// Redis back: the next message the connected node gets is its keys,
	// so the reconcile sent it nothing.
	if err := f.mr.Restart(); err != nil {
		t.Fatal(err)
	}
	a.syncKeys(f.room)
	if m, err := n.ctrl.Recv(); err != nil || m.Type != proto.TypeKeys {
		t.Fatalf("connected node's next message = %+v, %v; want %s", m, err, proto.TypeKeys)
	}
}

// blackHoleProxy forwards TCP to a Redis at target until swallow is set;
// from then on it drops what clients send, so a command's reply never
// comes and the client's read blocks until a deadline fires. stallOpen does
// the same to the connections open at the time only.
type blackHoleProxy struct {
	addr    string
	swallow atomic.Bool

	mu      sync.Mutex
	conns   []io.Closer
	stalled []*atomic.Bool // one per client connection, in accept order
}

// stallOpen black-holes every client connection open now, as a network
// blip leaves a client's pooled connections dead; connections accepted
// later pass through. It returns how many it stalled.
func (p *blackHoleProxy) stallOpen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, s := range p.stalled {
		if !s.Swap(true) {
			n++
		}
	}
	return n
}

// track keeps c to close when the test ends; false if it has ended.
func (p *blackHoleProxy) track(c io.Closer) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns == nil {
		c.Close()
		return false
	}
	p.conns = append(p.conns, c)
	return true
}

func newBlackHoleProxy(t *testing.T, target string) *blackHoleProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &blackHoleProxy{addr: ln.Addr().String(), conns: []io.Closer{ln}}
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if !p.track(c) {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			if !p.track(up) {
				return
			}
			stalled := new(atomic.Bool)
			p.mu.Lock()
			p.stalled = append(p.stalled, stalled)
			p.mu.Unlock()
			go io.Copy(c, up)
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if p.swallow.Load() || stalled.Load() {
						continue
					}
					if _, err := up.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}

// A blocked Redis read in the mesh is bounded by the one operation bound the
// mesh shares with the store and pair (redisretry.Timeout): with
// ContextTimeoutEnabled the client reads under the context's deadline, so the
// read gives up at the bound rather than hanging on the socket. This is the
// mesh's bound moving from its old 3 s to the store's and pair's 10 s, one
// explicit set instead of three.
func TestRedisBlockedReadBoundedByContext(t *testing.T) {
	// Not t.Parallel(): asserts wall-clock duration of redisretry.Timeout (10 s);
	// running alongside 130+ parallel -race mesh tests on 3-vCPU CI runners can
	// stall goroutine scheduling past the slack window.
	mr := miniredis.RunT(t)
	p := newBlackHoleProxy(t, mr.Addr())
	c := newMiniredisStoreClient(t, p.addr)
	d := newRedisDirectory(c, "a", "", "")

	key := newKey(t)

	p.swallow.Store(true)
	type leaseResult struct {
		err  error
		took time.Duration
	}
	done := make(chan leaseResult, 1)
	go func() {
		start := time.Now()
		_, _, err := d.leaseOf(key)
		done <- leaseResult{err: err, took: time.Since(start)}
	}()
	const maxSlack = 4 * time.Second
	select {
	case res := <-done:
		t.Logf("blocked leaseOf returned after %v: %v", res.took.Round(time.Millisecond), res.err)
		if res.err == nil {
			t.Fatal("leaseOf against a silent Redis succeeded")
		}
		if res.took > redisretry.Timeout+maxSlack {
			t.Fatalf("blocked leaseOf took %v; want about redisretry.Timeout (%v)", res.took, redisretry.Timeout)
		}
	case <-time.After(redisretry.Timeout + maxSlack + time.Second):
		t.Fatal("blocked leaseOf never returned")
	}
}

// storeBehindProxy is a Redis store whose client, built by
// store.ConnectRedis, reaches miniredis through a blackHoleProxy, with a
// room whose admin is key; the client's pool holds pooled idle connections.
func storeBehindProxy(t *testing.T, pooled int) (mr *miniredis.Miniredis, p *blackHoleProxy, st *store.Cache, room, key string) {
	t.Helper()
	mr = miniredis.RunT(t)
	p = newBlackHoleProxy(t, mr.Addr())
	c := newMiniredisStoreClient(t, p.addr)
	st = store.NewCache(store.NewRedis(c, "a"))
	key = newKey(t)
	r, err := st.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}
	// Hold pooled connections at once so the pool dials that many, then
	// give them back idle.
	conns := make([]*redis.Conn, pooled)
	for i := range conns {
		conns[i] = c.Conn()
		if err := conns[i].Ping(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
	}
	for _, cn := range conns {
		cn.Close()
	}
	if idle := c.PoolStats().IdleConns; int(idle) != pooled {
		t.Fatalf("pool holds %d idle connections; want %d", idle, pooled)
	}
	return mr, p, st, r.ID, key
}

// timedLookup runs st.Lookup(key), the read the holding edge's splice
// re-check makes, and reports how long it took.
func timedLookup(t *testing.T, st *store.Cache, key string) (store.Room, bool, error, time.Duration) {
	t.Helper()
	start := time.Now()
	res, ok, err := st.Lookup(key)
	took := time.Since(start)
	t.Logf("Lookup after %v: ok %v, %v", took.Round(time.Millisecond), ok, err)
	return res.Room, ok, err, took
}

// Regression (prod, 2026-11-27): a blip that leaves two of an edge's
// pooled Redis connections dead must not fail a connect. The splice
// re-check's Lookup took each dead connection's 5 s socket timeout in turn
// and answered "unavailable" at its 10 s bound; retried with a growing
// per-attempt budget, each attempt spends one dead connection in about its
// budget (1 s, 2 s) and the third reads the room on a fresh one. That the
// per-attempt context bounds a blocked read at all relies on the client's
// ContextTimeoutEnabled (store.ConnectRedis).
func TestRedisStoreReadSurvivesDeadPooledConns(t *testing.T) {
	// Not t.Parallel(): exercises real 1s/2s/3s per-attempt retry budgets;
	// running alongside 130+ parallel -race mesh tests can starve loopback
	// dials on 3-vCPU CI runners and exhaust attempt 3 before it connects.
	_, p, st, room, key := storeBehindProxy(t, 2)
	if n := p.stallOpen(); n != 2 {
		t.Fatalf("stalled %d connections; want 2", n)
	}
	r, ok, err, took := timedLookup(t, st, key)
	if err != nil || !ok || r.ID != room {
		t.Fatalf("Lookup with two dead pooled connections: room %q, ok %v, %v; want room %s", r.ID, ok, err, room)
	}
	if took > 6*time.Second {
		t.Fatalf("Lookup took %v; want about 3 s (1 s + 2 s attempts, well under two 5 s socket timeouts)", took)
	}
}

// One dead pooled connection costs one short attempt, not the client's 5 s
// socket timeout before go-redis's own retry on a fresh connection.
func TestRedisStoreReadDeadConnCostsOneAttempt(t *testing.T) {
	// Not t.Parallel(): asserts wall-clock duration of the 1 s retry budget.
	_, p, st, room, key := storeBehindProxy(t, 1)
	p.stallOpen()
	r, ok, err, took := timedLookup(t, st, key)
	if err != nil || !ok || r.ID != room {
		t.Fatalf("Lookup with a dead pooled connection: room %q, ok %v, %v; want room %s", r.ID, ok, err, room)
	}
	if took > 3*time.Second {
		t.Fatalf("Lookup took %v; want about 1 s (one attempt, well under the 5 s socket timeout)", took)
	}
}

// A Redis that stays silent still yields ErrUnavailable (fail closed,
// never "not found"), once the attempts are spent and well inside
// the store's 10 s bound.
func TestRedisStoreReadSilentRedisUnavailable(t *testing.T) {
	// Not t.Parallel(): asserts wall-clock duration of the 1s+2s+3s retry budgets.
	_, p, st, _, key := storeBehindProxy(t, 1)
	p.swallow.Store(true)
	_, ok, err, took := timedLookup(t, st, key)
	if ok || !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("Lookup against a silent Redis: ok %v, %v; want %v", ok, err, store.ErrUnavailable)
	}
	if took < 6*time.Second || took > 9500*time.Millisecond {
		t.Fatalf("Lookup took %v; want the three attempts (~6 s, inside the 10 s store bound)", took)
	}
}

// A miss is an answer: a key no room lists is read once, not retried.
func TestRedisStoreReadMissNotRetried(t *testing.T) {
	t.Parallel()
	mr, _, st, _, _ := storeBehindProxy(t, 1)
	before := mr.CommandCount()
	_, ok, err, _ := timedLookup(t, st, newKey(t))
	if ok || err != nil {
		t.Fatalf("Lookup of an unknown key: ok %v, %v; want not found", ok, err)
	}
	if n := mr.CommandCount() - before; n != 1 {
		t.Fatalf("Lookup of an unknown key ran %d commands; want 1 (GET tunn:key:…)", n)
	}
}

func TestRedisLastSeenOnDisconnect(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	b := f.edge(t, "b")
	gpu := f.addNode(t, a, "gpu")

	// Connect on edge a, then cleanly disconnect.
	n := connectNode(t, a, gpu)
	waitOnline(t, a, f.room, 1)
	_ = n.sess.Close()
	waitOnline(t, a, f.room, 0)

	seenKey := redisNodeSeenKey(gpu)
	waitFor(t, "redis seen key written", func() bool {
		return f.mr.Exists(seenKey)
	})
	if ttl := f.mr.TTL(seenKey); ttl <= 0 || ttl > lastSeenTTL {
		t.Fatalf("TTL(%s) = %v; want in (0, %v]", seenKey, ttl, lastSeenTTL)
	}

	// Wait for edge b to process node.offline so its RAM presence view no
	// longer caches a's stale lease before we test Resolve.
	fencePubSub(t, a, b)

	// Presence SCAN must skip :seen keys cleanly.
	view, err := b.nodes.(*redisDirectory).readPresence()
	if err != nil {
		t.Fatalf("readPresence: %v", err)
	}
	if len(view) != 0 {
		t.Fatalf("readPresence returned %v; want empty view", view)
	}

	// Backdate :seen by 10m and verify edge b's Resolve reports the duration.
	tenMinAgo := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	if err := f.mr.Set(seenKey, tenMinAgo); err != nil {
		t.Fatal(err)
	}
	_, err = b.Resolve(f.admin, "gpu.tunn")
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("b.Resolve(gpu.tunn) err = %v; want ErrOffline", err)
	}
	if !strings.Contains(err.Error(), "node is offline for 10m") {
		t.Fatalf("b.Resolve(gpu.tunn) err = %q; want substring %q", err.Error(), "node is offline for 10m")
	}

	// Reconnecting must clear :seen so a later unclean disconnect does not
	// report the stale timestamp from an earlier disconnect.
	connectLeased(t, a, gpu)
	if f.mr.Exists(seenKey) {
		t.Fatalf("%s still exists after reconnect", seenKey)
	}
}

// TestRedisRefreshPreservesConcurrentPutAndPrunesStale verifies that a
// concurrent put() landing between refresh()'s snapshot of d.held and its
// Redis transaction is never wiped from tunn:edge:<id>:nodes, while stale
// members from a prior crash are still pruned and the set TTL is refreshed.
func TestRedisRefreshPreservesConcurrentPutAndPrunesStale(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	dir := a.nodes.(*redisDirectory)

	keyA, keyB := f.addNode(t, a, "node-a"), f.addNode(t, a, "node-b")

	// Register node A and inject a stale member (simulating a prior crash).
	dir.put(&Node{Room: f.room, Key: keyA, Kinds: []string{proto.StreamSSH}})
	edgeNodesKey := redisEdgeNodesKey("a")
	if _, err := f.mr.SAdd(edgeNodesKey, "stale-crashed-node"); err != nil {
		t.Fatal(err)
	}
	f.mr.SetTTL(edgeNodesKey, 5*time.Second)

	// Simulate a concurrent put(node B) landing right after refresh() snapshots
	// d.held and before its transaction commits.
	var once sync.Once
	dir.beforeRefreshTx = func() {
		once.Do(func() {
			dir.put(&Node{Room: f.room, Key: keyB, Kinds: []string{proto.StreamSSH}})
		})
	}
	defer func() { dir.beforeRefreshTx = nil }()

	if !dir.refresh() {
		t.Fatal("refresh() returned false; want true")
	}

	if ok, _ := f.mr.SIsMember(edgeNodesKey, keyA); !ok {
		t.Fatal("node A missing from edge node set after refresh")
	}
	if ok, _ := f.mr.SIsMember(edgeNodesKey, keyB); !ok {
		t.Fatal("concurrently added node B was wiped from edge node set by refresh")
	}
	if ok, _ := f.mr.SIsMember(edgeNodesKey, "stale-crashed-node"); ok {
		t.Fatal("stale member was not pruned from edge node set by refresh")
	}
	if ttl := f.mr.TTL(edgeNodesKey); ttl != leaseTTL {
		t.Fatalf("TTL(%s) = %v; want %v", edgeNodesKey, ttl, leaseTTL)
	}
}

// TestRedisRefreshDoesNotResurrectConcurrentRemove verifies that when a node
// disconnects (remove()) between refresh()'s snapshot of d.held and its Redis
// pipeline, refresh() rolls back any resurrected lease for that epoch and
// prunes the node from tunn:edge:<id>:nodes instead of leaving a 30s zombie
// lease, while leaving any newer re-registration untouched.
func TestRedisRefreshDoesNotResurrectConcurrentRemove(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	dir := a.nodes.(*redisDirectory)

	keyA, keyB := f.addNode(t, a, "node-a"), f.addNode(t, a, "node-b")

	nodeA := &Node{Room: f.room, Key: keyA, Kinds: []string{proto.StreamSSH}}
	nodeB1 := &Node{Room: f.room, Key: keyB, Kinds: []string{proto.StreamSSH}}
	dir.put(nodeA)
	dir.put(nodeB1)
	edgeNodesKey := redisEdgeNodesKey("a")

	// Simulate nodeA disconnecting and nodeB reconnecting with a newer epoch
	// right after refresh() snapshots d.held and before its pipeline executes.
	var once sync.Once
	dir.beforeRefreshTx = func() {
		once.Do(func() {
			dir.remove(nodeA)
			dir.put(&Node{Room: f.room, Key: keyB, Kinds: []string{proto.StreamSSH}})
		})
	}
	defer func() { dir.beforeRefreshTx = nil }()

	if !dir.refresh() {
		t.Fatal("refresh() returned false; want true")
	}

	if f.mr.Exists(redisNodeKey(keyA)) {
		t.Fatal("refresh() resurrected lease for concurrently removed nodeA")
	}
	if ok, _ := f.mr.SIsMember(edgeNodesKey, keyA); ok {
		t.Fatal("concurrently removed nodeA remained in edge node set after refresh")
	}
	if !f.mr.Exists(redisNodeKey(keyB)) {
		t.Fatal("refresh() rollback deleted newer registration lease for nodeB")
	}
	if ok, _ := f.mr.SIsMember(edgeNodesKey, keyB); !ok {
		t.Fatal("newer registration nodeB missing from edge node set after refresh")
	}
}

func TestRedisUpdateLeaseDoesNotResurrectConcurrentRemove(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	dir := a.nodes.(*redisDirectory)

	keyA, keyB := f.addNode(t, a, "node-a"), f.addNode(t, a, "node-b")

	nodeA := &Node{Room: f.room, Key: keyA, Kinds: []string{proto.StreamSSH}}
	dir.put(nodeA)
	dir.beforeUpdateLease = func() {
		dir.remove(nodeA)
	}
	if dir.updateLease(nodeA) {
		t.Fatal("updateLease(nodeA) returned true after concurrent remove; want false")
	}
	dir.beforeUpdateLease = nil
	if f.mr.Exists(redisNodeKey(keyA)) {
		t.Fatal("updateLease() resurrected lease for concurrently removed nodeA")
	}

	nodeB1 := &Node{Room: f.room, Key: keyB, Kinds: []string{proto.StreamSSH}}
	nodeB2 := &Node{Room: f.room, Key: keyB, Kinds: []string{proto.StreamSSH}}
	dir.put(nodeB1)
	dir.beforeUpdateLease = func() {
		dir.put(nodeB2)
	}
	if dir.updateLease(nodeB1) {
		t.Fatal("updateLease(nodeB1) returned true after concurrent replacement; want false")
	}
	dir.beforeUpdateLease = nil
	if !f.mr.Exists(redisNodeKey(keyB)) {
		t.Fatal("updateLease() rollback deleted newer registration lease for nodeB")
	}
}

type staleRoomStore struct {
	store.Store
	roomFn func(string) (store.Room, bool, error)
}

func (s *staleRoomStore) Room(id string) (store.Room, bool, error) {
	if s.roomFn != nil {
		return s.roomFn(id)
	}
	return s.Store.Room(id)
}

// Regression test for reconcileRoom kicking a live node with ErrMemberRevoke
// when a reconcile reads a room snapshot older than the node's admission (either
// because the node connected while Room() was in flight or because a stale
// cached snapshot had a lower revision than the node's roomRev).
func TestRedisReconcileIgnoresStaleRoomForNewerNode(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	mac, gpu := newKey(t), newKey(t)
	if _, err := f.st.AddNode(f.room, mac, "mac"); err != nil {
		t.Fatal(err)
	}
	staleRoom, ok, err := f.st.Room(f.room)
	if err != nil || !ok {
		t.Fatalf("Room = %v, %v", ok, err)
	}
	if _, err := f.st.AddNode(f.room, gpu, "gpu"); err != nil {
		t.Fatal(err)
	}

	var m *Mesh
	var gpuNode *fakeNode
	var once sync.Once
	st := &staleRoomStore{
		Store: f.st,
		roomFn: func(id string) (store.Room, bool, error) {
			// Simulate gpu connecting after Room() was called on the first pass,
			// and on the second pass return the stale pre-gpu snapshot directly.
			once.Do(func() {
				gpuNode = connectNode(t, m, gpu)
			})
			return staleRoom, true, nil
		},
	}
	m = New(st)
	t.Cleanup(m.Close)

	// Pass 1: gpu connects while Room() is in flight.
	m.reconcileRoom(f.room)
	// Pass 2: gpu is already held with roomRev > staleRoom.Rev.
	m.reconcileRoom(f.room)

	// A kick writes TypeError to the node's control stream synchronously, so a
	// kick from either pass is already readable. HoldsNode alone cannot tell:
	// kick closes the session 200ms later, so a kicked node is still held when
	// reconcileRoom returns.
	got := make(chan proto.Msg, 1)
	go func() {
		if msg, err := gpuNode.ctrl.Recv(); err == nil {
			got <- msg
		}
	}()
	select {
	case msg := <-got:
		t.Fatalf("gpu received %+v; want no kick message", msg)
	case <-time.After(300 * time.Millisecond):
	}
	if !m.HoldsNode(f.room, gpu) {
		t.Fatal("gpu was kicked by reconcileRoom on a stale room snapshot")
	}
}

// ── Live bus watchdog, reconciler, and presence RAM holder (folded from redis_live_test.go) ──

// ── pubsub PING watchdog ───────────────────────────────────────────────────

// A Redis that goes silent — the connection stays open but stops answering —
// is what the TCP keepalive would take ~45 s to notice. The bus's PING
// watchdog notices in pingTimeout instead: the unanswered PING ends the
// subscription and fires onUnsubscribed, so the cache is taken out of service
// within seconds.
func TestRedisBusWatchdogFailsClosedOnSilentRedis(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	p := newBlackHoleProxy(t, mr.Addr())
	c := newMiniredisStoreClient(t, p.addr)

	// Buffered(1): onResync/onUnsubscribed use non-blocking sends so a signal
	// arriving before the test enters select (e.g. under CI -race preemption
	// between `go b.run(ctx)` and `select`) is never dropped.
	subscribed, unsubscribed := make(chan struct{}, 1), make(chan struct{}, 1)
	b := newRedisBus(c, "a")
	b.pingInterval, b.pingTimeout = 100*time.Millisecond, 100*time.Millisecond
	b.onResync = func() {
		select {
		case subscribed <- struct{}{}:
		default:
		}
	}
	b.onUnsubscribed = func() {
		if !p.swallow.Load() {
			return
		}
		select {
		case unsubscribed <- struct{}{}:
		default:
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		b.run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	select {
	case <-subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("the bus never subscribed")
	}

	// The proxy stops forwarding what the bus sends: the PING is never
	// answered, and nothing is read back.
	p.swallow.Store(true)
	start := time.Now()
	select {
	case <-unsubscribed:
		if took := time.Since(start); took > time.Second {
			t.Fatalf("a silent Redis was noticed after %v; want within the watchdog timeout", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a silent Redis did not fail the subscription closed: the PING watchdog is not running")
	}
}

// ── async reconcile ────────────────────────────────────────────────────────

// A slow reconcile for one room does not stall the event reader: the cache
// invalidation of the next room's event is applied inline, while the
// reconciliation runs on the worker.
func TestRoomReconcilerKeepsTheReaderFree(t *testing.T) {
	t.Parallel()
	g := &gatedRoomStore{roomID: "slow", entered: make(chan struct{}, 1), release: make(chan struct{})}
	m := New(g)
	m.reconcile = newRoomReconciler(t.Context(), m)
	notified := make(chan string, 8)
	m.OnRoomChanged(func(roomID string) { notified <- roomID })
	cache := store.NewCache(store.NewRedis(nil, "a"))

	start := time.Now()
	m.peerRoomChanged(cache, g.roomID, 1, false)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("applying a room.changed took %v: the reconcile is not dispatched off the reader", took)
	}
	select {
	case <-g.entered: // the worker is now blocked inside the room read
	case <-time.After(time.Second):
		t.Fatal("the reconciler never ran")
	}

	// A second room's event is applied and queued while the first reconcile
	// is still blocked: the reader never waits on the reconcile.
	start = time.Now()
	m.peerRoomChanged(cache, "other", 1, false)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a second room's room.changed waited %v for the first reconcile", took)
	}
	select {
	case id := <-notified:
		t.Fatalf("room %q was notified while another room's reconcile was still blocked", id)
	default:
	}

	// Releasing the slow read reconciles both rooms, in turn.
	close(g.release)
	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case id := <-notified:
			seen[id] = true
		case <-deadline:
			t.Fatalf("rooms notified = %v; want both", seen)
		}
	}
	if !seen["slow"] || !seen["other"] {
		t.Fatalf("rooms notified = %v", seen)
	}
}

// ── holder from the live presence view ─────────────────────────────────────

// holder serves a remote node's lease from the live presence view with no
// Redis round trip — proven by answering with Redis down — and falls back to
// the lease in Redis on a miss, when the view is out of service, and after a
// splice answered offline (forget) so a node that moved edges self-heals.
func TestRedisDirectoryHolderServesFromRAM(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	c := newMiniredisStoreClient(t, mr.Addr())
	d := newRedisDirectory(c, "a", "a.internal:7443", "")

	key := newKey(t)
	l := nodeLease{EdgeID: "b", EdgeAddr: "b.internal:7443", Epoch: newEpoch(),
		Kinds: []string{proto.StreamSSH}, Room: "room-1"}
	raw, _ := json.Marshal(l)
	mr.Set(redisNodeKey(key), string(raw))
	_, _ = mr.SAdd(redisEdgeNodesKey("b"), key)

	d.resyncPresence() // builds the view and marks it live
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder after resync = %+v, %v; want b's lease", got, ok)
	}

	// Redis gone: the RAM view still answers, so no round trip was made.
	mr.Close()
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" || got.EdgeAddr != "b.internal:7443" {
		t.Fatalf("holder from RAM with Redis down = %+v, %v; want b's cached lease", got, ok)
	}
	// A key the view does not hold falls back to Redis: with Redis down that
	// is offline, not a stale answer.
	if got, ok := d.holder(newKey(t)); ok {
		t.Fatalf("holder of an unknown key with Redis down = %+v; want offline", got)
	}
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}

	// Out of service (a lost subscription), the view is not trusted: the
	// fallback reads the lease from Redis.
	d.clearPresence()
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder out of service = %+v, %v; want the lease from Redis", got, ok)
	}

	// A splice answered offline forgets the entry, so the next read falls
	// back to Redis and the node's move is seen at once.
	d.resyncPresence()
	if _, ok := d.holder(key); !ok {
		t.Fatal("holder after resync = offline; want b's lease")
	}
	d.forget(key, l.Epoch)
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder after forget = %+v, %v; want the lease from Redis", got, ok)
	}
}

func TestRedisEnrollNodeRotateMatchingHostKeyMultiEdge(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")

	legacyKey := newKey(t)
	hostKey := newKey(t)
	peerKey := f.addNode(t, a, "peer-box")
	if _, err := a.EnrollNode(f.room, legacyKey, store.EnrollNodeOptions{
		Name:       "workstation-a",
		HostKey:    hostKey,
		Restricted: false,
	}); err != nil {
		t.Fatal(err)
	}

	// Connect both legacyKey (with a Note) and peerKey on edge B.
	legacyNode := connectHello(t, b, legacyKey, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Shell:    "herdr",
		Note:     "edge-b workstation note",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
	})
	waitFor(t, "legacy lease registered on b", func() bool {
		l, ok := leaseOf(t, b, legacyKey)
		return ok && l.EdgeID == "b"
	})
	peerNode := connectLeased(t, b, peerKey)

	// Rotate matching HostKey on edge A.
	rBefore, _, _ := a.Store.Room(f.room)
	nd, err := a.EnrollNode(f.room, hostKey, store.EnrollNodeOptions{
		ExpectedRev:           rBefore.Rev,
		HostKey:               hostKey,
		Restricted:            true, // must preserve Restricted=false
		RotateMatchingHostKey: true,
	})
	if err != nil || nd.Key != hostKey || nd.Name != "workstation-a" || nd.Restricted {
		t.Fatalf("a.EnrollNode(rotate) = (%+v, %v)", nd, err)
	}

	// Edge B reconciles room.changed, kicks legacyNode, and pushes updated caller keys to peerNode.
	if got := recvKick(t, legacyNode); got != ErrMemberRevoke.Error() {
		t.Fatalf("legacyNode kicked with %q, want %q", got, ErrMemberRevoke.Error())
	}
	timeout := time.AfterFunc(2*time.Second, func() { peerNode.sess.Close() })
	defer timeout.Stop()
	for {
		msg, err := peerNode.ctrl.Recv()
		if err != nil || msg.Type != proto.TypeKeys {
			t.Fatalf("peer keys push = %+v, %v", msg, err)
		}
		if sameKeys(msg.AuthorizedKeys, f.admin, hostKey) {
			break
		}
	}

	// Redis note migrated from legacyKey to hostKey and visible from edge B.
	if got, err := f.mr.Get(redisNodeNoteKey(hostKey)); err != nil || got != "edge-b workstation note" {
		t.Fatalf("redis note for hostKey = (%q, %v), want %q", got, err, "edge-b workstation note")
	}
	if f.mr.Exists(redisNodeNoteKey(legacyKey)) {
		t.Fatalf("redis note for legacyKey still exists")
	}
	if got := b.LastNotes([]string{hostKey})[hostKey]; got != "edge-b workstation note" {
		t.Fatalf("b.LastNotes(hostKey) = %q, want %q", got, "edge-b workstation note")
	}
}

func TestRedisRotateNodeKeyMigratesNoteMultiEdge(t *testing.T) {
	t.Parallel()

	t.Run("offline_rotate_migrates_note_and_deletes_old_key", func(t *testing.T) {
		t.Parallel()
		f := newRedisFleet(t)
		a, b := f.edge(t, "a"), f.edge(t, "b")

		oldKey := f.addNode(t, a, "workstation-a")
		newKey := newKey(t)

		sess := connectHello(t, b, oldKey, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "edge-b offline cached note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		waitFor(t, "lease registered on b", func() bool {
			l, ok := leaseOf(t, b, oldKey)
			return ok && l.EdgeID == "b"
		})
		_ = sess.sess.Close()
		<-sess.done

		if got, err := f.mr.Get(redisNodeNoteKey(oldKey)); err != nil || got != "edge-b offline cached note" {
			t.Fatalf("pre-rotate redis note = (%q, %v), want %q", got, err, "edge-b offline cached note")
		}

		nd, err := a.RotateNodeKey(f.room, oldKey, newKey)
		if err != nil || nd.Key != newKey {
			t.Fatalf("a.RotateNodeKey = (%+v, %v), want key=%q", nd, err, newKey)
		}

		if got, err := f.mr.Get(redisNodeNoteKey(newKey)); err != nil || got != "edge-b offline cached note" {
			t.Fatalf("redis note for newKey = (%q, %v), want %q", got, err, "edge-b offline cached note")
		}
		if f.mr.Exists(redisNodeNoteKey(oldKey)) {
			t.Fatalf("redis note for oldKey still exists")
		}
		notes := b.LastNotes([]string{oldKey, newKey})
		if notes[newKey] != "edge-b offline cached note" || notes[oldKey] != "" {
			t.Fatalf("b.LastNotes = %+v, want newKey=%q oldKey=\"\"", notes, "edge-b offline cached note")
		}
	})

	t.Run("online_type_rotate_key_migrates_note_and_deletes_old_key", func(t *testing.T) {
		t.Parallel()
		f := newRedisFleet(t)
		a, b := f.edge(t, "a"), f.edge(t, "b")

		oldKey := f.addNode(t, a, "workstation-b")
		newSigner, newKey := newSignerAndKey(t)

		sess := connectHello(t, a, oldKey, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "edge-a online rotated note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		waitFor(t, "lease registered on a", func() bool {
			l, ok := leaseOf(t, a, oldKey)
			return ok && l.EdgeID == "a"
		})

		sig := signRotateKey(t, newSigner, f.room, sess.w.NodeKey, newKey, sess.w.RotateChallenge)
		if err := sess.ctrl.Send(proto.Msg{
			Type:      proto.TypeRotateKey,
			NewKey:    newKey,
			Challenge: sess.w.RotateChallenge,
			Sig:       sig,
		}); err != nil {
			t.Fatal(err)
		}
		ack := recvUntilType(t, sess.ctrl, proto.TypeRotateKeyAck)
		if !ack.OK {
			t.Fatalf("RotateKeyAck = %+v, want OK=true", ack)
		}

		if got, err := f.mr.Get(redisNodeNoteKey(newKey)); err != nil || got != "edge-a online rotated note" {
			t.Fatalf("redis note for newKey = (%q, %v), want %q", got, err, "edge-a online rotated note")
		}
		if f.mr.Exists(redisNodeNoteKey(oldKey)) {
			t.Fatalf("redis note for oldKey still exists")
		}
		notes := b.LastNotes([]string{oldKey, newKey})
		if notes[newKey] != "edge-a online rotated note" || notes[oldKey] != "" {
			t.Fatalf("b.LastNotes = %+v, want newKey=%q oldKey=\"\"", notes, "edge-a online rotated note")
		}

		_ = sess.sess.Close()
		<-sess.done
		if f.mr.Exists(redisNodeNoteKey(oldKey)) {
			t.Fatalf("redis note for oldKey reappeared after session close")
		}
		if got := b.LastNotes([]string{newKey})[newKey]; got != "edge-a online rotated note" {
			t.Fatalf("b.LastNotes(newKey) after close = %q, want %q", got, "edge-a online rotated note")
		}
	})
}
