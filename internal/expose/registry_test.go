package expose_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

func testKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(spub)))
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestLocalRegisterLookupConflictAndUnregister(t *testing.T) {
	t.Parallel()

	reg := expose.New(t.Context(), expose.Options{SweepInterval: -1})
	defer reg.Close()

	const roomID = "amber-otter-3k9m2a"
	memberKey := testKey(t)

	// Missing member key rejected.
	if _, err := reg.Register(expose.RegisterParams{RoomID: roomID}); !errors.Is(err, expose.ErrInvalidMember) {
		t.Fatalf("Register without member key: err = %v, want ErrInvalidMember", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	rtDefault, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		MemberKey: memberKey,
		Handler:   handler,
		Transport: http.DefaultTransport,
	})
	if err != nil {
		t.Fatalf("Register default: %v", err)
	}
	if rtDefault.HostLabel != roomID {
		t.Fatalf("HostLabel = %q, want %q", rtDefault.HostLabel, roomID)
	}

	rtNamed, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "Web",
		MemberKey: memberKey,
		Handler:   handler,
	})
	if err != nil {
		t.Fatalf("Register named: %v", err)
	}
	if rtNamed.HostLabel != "web-"+roomID {
		t.Fatalf("HostLabel = %q, want %q", rtNamed.HostLabel, "web-"+roomID)
	}

	// Local conflict (case-insensitive).
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "WEB",
		MemberKey: memberKey,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("duplicate named Register err = %v, want ErrConflict", err)
	}
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		MemberKey: memberKey,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("duplicate default Register err = %v, want ErrConflict", err)
	}

	// Lookup hits locally (case-insensitive).
	res, ok, err := reg.Lookup("WEB-" + strings.ToUpper(roomID))
	if err != nil || !ok {
		t.Fatalf("Lookup named = (%+v, %v, %v), want hit", res, ok, err)
	}
	if res.Local != rtNamed || res.RemoteEdgeAddr != "" {
		t.Fatalf("Lookup named got Local=%p Remote=%q, want Local=%p Remote=empty", res.Local, res.RemoteEdgeAddr, rtNamed)
	}
	if res.Lease.RoomID != roomID || res.Lease.MemberKey != memberKey || res.Lease.CreatedAt.IsZero() {
		t.Fatalf("unexpected lease metadata: %+v", res.Lease)
	}

	// Unknown or invalid host label misses cleanly without error.
	if _, ok, err := reg.Lookup("missing-" + roomID); err != nil || ok {
		t.Fatalf("Lookup missing = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := reg.Lookup("bad.label"); err != nil || ok {
		t.Fatalf("Lookup invalid = (%v, %v), want (false, nil)", ok, err)
	}

	// Unregister frees hostname; UnregisterRoute does not remove a newer route.
	if !reg.Unregister("WEB-" + roomID) {
		t.Fatal("Unregister(WEB-...) = false, want true")
	}
	if reg.Unregister("web-" + roomID) {
		t.Fatal("second Unregister = true, want false")
	}
	rtNamed2, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "web",
		MemberKey: memberKey,
	})
	if err != nil {
		t.Fatalf("re-Register after Unregister: %v", err)
	}
	if reg.UnregisterRoute(rtNamed) {
		t.Fatal("UnregisterRoute(stale route) = true, want false")
	}
	if !reg.UnregisterRoute(rtNamed2) {
		t.Fatal("UnregisterRoute(current route) = false, want true")
	}
	if reg.Count() != 1 {
		t.Fatalf("Count = %d, want 1", reg.Count())
	}
}

func TestLocalConcurrentRegisterConflict(t *testing.T) {
	t.Parallel()

	reg := expose.New(t.Context(), expose.Options{SweepInterval: -1})
	defer reg.Close()

	const workers = 16
	key := testKey(t)
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
	)
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := reg.Register(expose.RegisterParams{
				RoomID:    "brisk-fox-234567",
				Name:      "app",
				MemberKey: key,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, expose.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected Register error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("succeeded=%d conflicts=%d, want 1 and %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
}

func TestRedisCrossEdgeConflictAndLookup(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	edgeA := expose.New(t.Context(), expose.Options{
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1,
	})
	defer edgeA.Close()

	edgeB := expose.New(t.Context(), expose.Options{
		Redis:         c,
		EdgeID:        "edge-b",
		EdgeAddr:      "10.0.0.2:7443",
		SweepInterval: -1,
	})
	defer edgeB.Close()

	const roomID = "calm-crane-456789"
	keyA := testKey(t)
	keyB := testKey(t)

	rtA, err := edgeA.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "api",
		MemberKey: keyA,
	})
	if err != nil {
		t.Fatalf("edgeA Register: %v", err)
	}
	label := rtA.HostLabel
	rkey := expose.RedisLeaseKey(label)

	// Verify Redis lease payload and EX 30 TTL.
	raw, err := mr.Get(rkey)
	if err != nil {
		t.Fatalf("miniredis Get(%q): %v", rkey, err)
	}
	var stored expose.Lease
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("unmarshal lease: %v", err)
	}
	if stored.EdgeAddr != "10.0.0.1:7443" || stored.RoomID != roomID || stored.MemberKey != keyA || stored.CreatedAt.IsZero() {
		t.Fatalf("unexpected stored lease: %+v", stored)
	}
	if ttl := mr.TTL(rkey); ttl != expose.DefaultLeaseTTL {
		t.Fatalf("TTL = %v, want %v", ttl, expose.DefaultLeaseTTL)
	}

	// Edge B cannot overwrite Edge A's active route.
	if _, err := edgeB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "API",
		MemberKey: keyB,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("edgeB conflicting Register err = %v, want ErrConflict", err)
	}
	// Edge A's lease remains untouched in Redis.
	rawAfter, _ := mr.Get(rkey)
	if rawAfter != raw {
		t.Fatalf("Redis lease mutated on conflict: got %s, want %s", rawAfter, raw)
	}

	// Edge B Lookup resolves remote edge_addr from Redis.
	resB, ok, err := edgeB.Lookup("API-" + roomID)
	if err != nil || !ok {
		t.Fatalf("edgeB Lookup = (%+v, %v, %v), want remote hit", resB, ok, err)
	}
	if resB.Local != nil || resB.RemoteEdgeAddr != "10.0.0.1:7443" {
		t.Fatalf("edgeB Lookup Local=%v RemoteEdgeAddr=%q, want nil and 10.0.0.1:7443", resB.Local, resB.RemoteEdgeAddr)
	}
	if resB.Lease.RoomID != roomID || resB.Lease.MemberKey != keyA {
		t.Fatalf("edgeB Lookup Lease = %+v", resB.Lease)
	}

	// Edge A Lookup resolves locally.
	resA, ok, err := edgeA.Lookup(label)
	if err != nil || !ok || resA.Local != rtA || resA.RemoteEdgeAddr != "" {
		t.Fatalf("edgeA Lookup = (%+v, %v, %v), want local hit", resA, ok, err)
	}

	// Unregister on Edge A deletes the Redis lease so Edge B can take the name.
	if !edgeA.Unregister(label) {
		t.Fatal("edgeA Unregister = false, want true")
	}
	if mr.Exists(rkey) {
		t.Fatalf("Redis key %q still exists after Unregister", rkey)
	}
	if _, ok, err := edgeB.Lookup(label); err != nil || ok {
		t.Fatalf("edgeB Lookup after unregister = (%v, %v), want miss", ok, err)
	}
	if _, err := edgeB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "api",
		MemberKey: keyB,
	}); err != nil {
		t.Fatalf("edgeB Register after release: %v", err)
	}
}

func TestRedisConcurrentCrossEdgeRegisterRace(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	edgeA := expose.New(t.Context(), expose.Options{Redis: c, EdgeID: "edge-a", EdgeAddr: "10.0.0.1:7443", SweepInterval: -1})
	defer edgeA.Close()
	edgeB := expose.New(t.Context(), expose.Options{Redis: c, EdgeID: "edge-b", EdgeAddr: "10.0.0.2:7443", SweepInterval: -1})
	defer edgeB.Close()

	key := testKey(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins, conflicts atomic.Int32
	for _, reg := range []*expose.Registry{edgeA, edgeB} {
		wg.Add(1)
		go func(r *expose.Registry) {
			defer wg.Done()
			<-start
			_, err := r.Register(expose.RegisterParams{
				RoomID:    "keen-hawk-789abc",
				Name:      "demo",
				MemberKey: key,
			})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, expose.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(reg)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != 1 {
		t.Fatalf("wins=%d conflicts=%d, want 1 and 1", wins.Load(), conflicts.Load())
	}
}

func TestRedisOrphanedSelfLeaseAndEmptyEdgeAddrIgnored(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	edgeA := expose.New(t.Context(), expose.Options{
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1,
	})
	defer edgeA.Close()

	// Orphaned lease naming this edge's own address must not self-route.
	selfLease, _ := json.Marshal(expose.Lease{
		EdgeID:    "old-edge-a",
		EdgeAddr:  "10.0.0.1:7443",
		RoomID:    "room-1",
		MemberKey: "ssh-ed25519 AAA",
		CreatedAt: time.Now().UTC(),
	})
	mr.Set(expose.RedisLeaseKey("self-room-1"), string(selfLease))
	if _, ok, err := edgeA.Lookup("self-room-1"); err != nil || ok {
		t.Fatalf("Lookup self-edge lease = (%v, %v), want miss", ok, err)
	}

	// Lease with empty EdgeAddr is not routable across edges.
	emptyLease, _ := json.Marshal(expose.Lease{
		EdgeID:    "edge-b",
		EdgeAddr:  "",
		RoomID:    "room-1",
		MemberKey: "ssh-ed25519 AAA",
		CreatedAt: time.Now().UTC(),
	})
	mr.Set(expose.RedisLeaseKey("noaddr-room-1"), string(emptyLease))
	if _, ok, err := edgeA.Lookup("noaddr-room-1"); err != nil || ok {
		t.Fatalf("Lookup empty-addr lease = (%v, %v), want miss", ok, err)
	}
}

func TestRedisLeaseTTLRefreshTakeoverAndCloseCleanup(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	reg := expose.New(t.Context(), expose.Options{
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		LeaseTTL:      30 * time.Second,
		LeaseRefresh:  40 * time.Millisecond,
		SweepInterval: -1,
	})

	key := testKey(t)
	var closed1, closed2 atomic.Int32
	var reentrantCloseDone atomic.Bool

	rt1, err := reg.Register(expose.RegisterParams{
		RoomID:    "lucky-ibis-234567",
		Name:      "web",
		MemberKey: key,
		OnClose: func() {
			closed1.Add(1)
			// Re-entrant calls into registry must never deadlock.
			reg.Unregister("web-lucky-ibis-234567")
			reg.Close()
			reentrantCloseDone.Store(true)
		},
	})
	if err != nil {
		t.Fatalf("Register rt1: %v", err)
	}
	rt2, err := reg.Register(expose.RegisterParams{
		RoomID:    "lucky-ibis-234567",
		Name:      "api",
		MemberKey: key,
		OnClose:   func() { closed2.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register rt2: %v", err)
	}

	rkey1 := expose.RedisLeaseKey(rt1.HostLabel)
	rkey2 := expose.RedisLeaseKey(rt2.HostLabel)

	// Fast-forward 20s and wait for periodic refresh to restore TTL back to ~30s.
	mr.FastForward(20 * time.Second)
	waitFor(t, "periodic lease refresh restores TTL", func() bool {
		return mr.TTL(rkey1) >= 28*time.Second && mr.TTL(rkey2) >= 28*time.Second
	})

	// Fast-forward another 20s: keys must still be alive because refresh extended TTL.
	mr.FastForward(20 * time.Second)
	if !mr.Exists(rkey1) || !mr.Exists(rkey2) {
		t.Fatalf("leases expired despite periodic refresh: key1=%v key2=%v", mr.Exists(rkey1), mr.Exists(rkey2))
	}

	// Simulate takeover of rt2's key in Redis by another edge's owner_id:
	// RefreshLeases must NOT clobber the other edge's lease, and must evict rt2 locally.
	otherLease, _ := json.Marshal(expose.Lease{
		EdgeID:    "edge-b",
		EdgeAddr:  "10.0.0.2:7443",
		RoomID:    rt2.RoomID,
		MemberKey: key,
		CreatedAt: time.Now().UTC(),
		OwnerID:   "other-owner-token",
	})
	mr.Set(rkey2, string(otherLease))
	mr.SetTTL(rkey2, 12*time.Second)

	if !reg.RefreshLeases() {
		t.Fatal("RefreshLeases returned false, want true")
	}
	if closed2.Load() != 1 {
		t.Fatalf("rt2 OnClose count = %d, want 1 after lease takeover", closed2.Load())
	}
	// Other edge's lease must remain untouched (TTL still 12s, not renewed to 30s).
	if got, _ := mr.Get(rkey2); got != string(otherLease) {
		t.Fatalf("other edge lease overwritten: got %s", got)
	}
	if ttl := mr.TTL(rkey2); ttl > 15*time.Second {
		t.Fatalf("other edge lease TTL renewed unexpectedly: %v", ttl)
	}

	// Close cleans up remaining local route rt1, deletes its Redis lease, and
	// invokes OnClose once (without touching rt2's lease owned by edge-b).
	reg.Close()
	if closed1.Load() != 1 {
		t.Fatalf("rt1 OnClose count = %d, want 1", closed1.Load())
	}
	if !reentrantCloseDone.Load() {
		t.Fatal("re-entrant OnClose callback did not complete")
	}
	if reg.Count() != 0 {
		t.Fatalf("Count after Close = %d, want 0", reg.Count())
	}
	if mr.Exists(rkey1) {
		t.Fatalf("Redis lease %q still exists after Close", rkey1)
	}
	if !mr.Exists(rkey2) {
		t.Fatalf("other edge's Redis lease %q was deleted on Close", rkey2)
	}

	// Register after Close returns ErrClosed.
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    "lucky-ibis-234567",
		MemberKey: key,
	}); !errors.Is(err, expose.ErrClosed) {
		t.Fatalf("Register after Close err = %v, want ErrClosed", err)
	}
}

func TestMemberRevocationAndRestrictionLocalMesh(t *testing.T) {
	t.Parallel()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	reg := expose.New(t.Context(), expose.Options{
		Store:         st,
		SweepInterval: -1, // rely strictly on immediate Mesh.OnRoomChanged hook
	})
	defer reg.Close()
	reg.WatchRoomChanges(m)

	adminKey := testKey(t)
	dev2Key := testKey(t)
	node1Key := testKey(t)
	dualKey := testKey(t)
	otherKey := testKey(t)

	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	otherRoom, err := st.CreateRoom(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddDevice(room.ID, dev2Key, "dev2"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddNode(room.ID, node1Key, "node1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddDevice(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddNode(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}

	register := func(roomID, name, memberKey string) (*expose.Route, *atomic.Int32) {
		t.Helper()
		var closes atomic.Int32
		rt, err := reg.Register(expose.RegisterParams{
			RoomID:    roomID,
			Name:      name,
			MemberKey: memberKey,
			OnClose:   func() { closes.Add(1) },
		})
		if err != nil {
			t.Fatalf("Register(%q, %q): %v", roomID, name, err)
		}
		return rt, &closes
	}

	dev2Default, dev2DefaultClosed := register(room.ID, "", dev2Key)
	dev2Named, dev2NamedClosed := register(room.ID, "web", dev2Key)
	node1A, node1AClosed := register(room.ID, "api", node1Key)
	node1B, node1BClosed := register(room.ID, "docs", node1Key)
	dualRt, dualClosed := register(room.ID, "dual", dualKey)
	otherRt, otherClosed := register(otherRoom.ID, "", otherKey)

	// 1. Revoking dev2 immediately tears down all routes owned by dev2.
	if err := m.RemoveDevice(room.ID, "dev2"); err != nil {
		t.Fatal(err)
	}
	if dev2DefaultClosed.Load() != 1 || dev2NamedClosed.Load() != 1 {
		t.Fatalf("dev2 routes not closed: default=%d named=%d", dev2DefaultClosed.Load(), dev2NamedClosed.Load())
	}
	if _, ok, _ := reg.Lookup(dev2Default.HostLabel); ok {
		t.Fatal("dev2 default route still registered after revocation")
	}
	if _, ok, _ := reg.Lookup(dev2Named.HostLabel); ok {
		t.Fatal("dev2 named route still registered after revocation")
	}
	// Other members untouched.
	if node1AClosed.Load() != 0 || node1BClosed.Load() != 0 || dualClosed.Load() != 0 || otherClosed.Load() != 0 {
		t.Fatal("unrelated routes closed on dev2 revocation")
	}

	// 2. Restricting node1 immediately tears down all routes owned by node1.
	if _, err := m.SetNodeRestricted(room.ID, "node1", true); err != nil {
		t.Fatal(err)
	}
	if node1AClosed.Load() != 1 || node1BClosed.Load() != 1 {
		t.Fatalf("node1 routes not closed on restriction: a=%d b=%d", node1AClosed.Load(), node1BClosed.Load())
	}
	if _, ok, _ := reg.Lookup(node1A.HostLabel); ok {
		t.Fatal("node1 route A still registered after restriction")
	}
	if _, ok, _ := reg.Lookup(node1B.HostLabel); ok {
		t.Fatal("node1 route B still registered after restriction")
	}

	// 3. Restricting a dual (Device + Node) key keeps its route alive while Device role remains.
	if _, err := m.SetNodeRestricted(room.ID, "dual", true); err != nil {
		t.Fatal(err)
	}
	if dualClosed.Load() != 0 {
		t.Fatal("dual (Device+Node) route closed while still a Device")
	}
	// Removing its Device role leaves it as a Restricted Node only -> immediately torn down.
	if err := m.RemoveDevice(room.ID, "dual"); err != nil {
		t.Fatal(err)
	}
	if dualClosed.Load() != 1 {
		t.Fatalf("dual route not closed after losing Device role while Restricted: %d", dualClosed.Load())
	}
	if _, ok, _ := reg.Lookup(dualRt.HostLabel); ok {
		t.Fatal("dual route still registered")
	}

	// 4. Unrestrict node1, register a route, then RemoveNode -> immediately torn down.
	if _, err := m.SetNodeRestricted(room.ID, "node1", false); err != nil {
		t.Fatal(err)
	}
	node1C, node1CClosed := register(room.ID, "worker", node1Key)
	if err := m.RemoveNode(room.ID, "node1"); err != nil {
		t.Fatal(err)
	}
	if node1CClosed.Load() != 1 {
		t.Fatalf("node1C route not closed on RemoveNode: %d", node1CClosed.Load())
	}
	if _, ok, _ := reg.Lookup(node1C.HostLabel); ok {
		t.Fatal("node1C route still registered after RemoveNode")
	}

	// 5. Closing the room tears down remaining routes in that room only.
	adminRt, adminClosed := register(room.ID, "admin", adminKey)
	if err := m.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if adminClosed.Load() != 1 {
		t.Fatalf("admin route not closed on CloseRoom: %d", adminClosed.Load())
	}
	if _, ok, _ := reg.Lookup(adminRt.HostLabel); ok {
		t.Fatal("admin route still registered after CloseRoom")
	}
	if otherClosed.Load() != 0 {
		t.Fatal("other room route closed unexpectedly")
	}
	if _, ok, _ := reg.Lookup(otherRt.HostLabel); !ok {
		t.Fatal("other room route disappeared unexpectedly")
	}
}

func TestMemberRevocationAndRestrictionCrossEdgeRedis(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	cA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	cB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = cA.Close()
		_ = cB.Close()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stA := store.NewCache(store.NewRedis(cA, "edge-a"))
	stB := store.NewCache(store.NewRedis(cB, "edge-b"))
	meshA := mesh.NewRedis(ctx, stA, cA, "edge-a", "10.0.0.1:7443", "")
	meshB := mesh.NewRedis(ctx, stB, cB, "edge-b", "10.0.0.2:7443", "")

	regA := expose.New(ctx, expose.Options{
		Store:         stA,
		Redis:         cA,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1, // prove cross-edge pub/sub hook drives immediate teardown
	})
	defer regA.Close()
	regA.WatchRoomChanges(meshA)

	// Wait until edge A's pubsub subscription is live before publishing mutations from edge B.
	waitFor(t, "edge-a subscribed to tunn:events", func() bool {
		return meshA.Generation() > 0
	})

	adminKey := testKey(t)
	dev2Key := testKey(t)
	node1Key := testKey(t)

	room, err := stB.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := meshB.AddDevice(room.ID, dev2Key, "dev2"); err != nil {
		t.Fatal(err)
	}
	if _, err := meshB.AddNode(room.ID, node1Key, "node1"); err != nil {
		t.Fatal(err)
	}

	var devClosed, nodeClosed atomic.Int32
	devRt, err := regA.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "devapp",
		MemberKey: dev2Key,
		OnClose:   func() { devClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register devRt: %v", err)
	}
	nodeRt, err := regA.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "nodeapp",
		MemberKey: node1Key,
		OnClose:   func() { nodeClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register nodeRt: %v", err)
	}

	devRedisKey := expose.RedisLeaseKey(devRt.HostLabel)
	nodeRedisKey := expose.RedisLeaseKey(nodeRt.HostLabel)
	if !mr.Exists(devRedisKey) || !mr.Exists(nodeRedisKey) {
		t.Fatal("expected Redis leases to exist after Register")
	}

	// Revoke dev2 on Edge B -> Edge A receives room.changed on tunn:events,
	// immediately tears down devRt, and deletes its Redis lease.
	if err := meshB.RemoveDevice(room.ID, "dev2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "devRt revoked on edge-a", func() bool {
		return devClosed.Load() == 1 && !mr.Exists(devRedisKey)
	})
	if _, ok, err := regA.Lookup(devRt.HostLabel); err != nil || ok {
		t.Fatalf("devRt Lookup after cross-edge revocation = (%v, %v), want miss", ok, err)
	}
	if nodeClosed.Load() != 0 || !mr.Exists(nodeRedisKey) {
		t.Fatal("nodeRt unexpectedly affected by dev2 revocation")
	}

	// Restrict node1 on Edge B via EditNode -> Edge A immediately tears down
	// nodeRt and deletes its Redis lease.
	restricted := true
	if _, err := meshB.EditNode(room.ID, "node1", store.EditNodeOptions{Restricted: &restricted}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "nodeRt torn down on edge-a after restriction", func() bool {
		return nodeClosed.Load() == 1 && !mr.Exists(nodeRedisKey)
	})
	if regA.Count() != 0 {
		t.Fatalf("regA.Count() = %d, want 0", regA.Count())
	}
}

type errStore struct {
	store.Store
	err error
}

func (e errStore) Lookup(string) (store.LookupResult, bool, error) {
	return store.LookupResult{}, false, e.err
}

func TestRecheckKeepsRoutesOnStoreOutage(t *testing.T) {
	t.Parallel()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	reg := expose.New(t.Context(), expose.Options{
		Store:         errStore{Store: st, err: store.ErrUnavailable},
		SweepInterval: -1,
	})
	defer reg.Close()

	var closed atomic.Int32
	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "quiet-newt-345678",
		Name:      "web",
		MemberKey: testKey(t),
		OnClose:   func() { closed.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}

	reg.Recheck(rt.RoomID)
	if closed.Load() != 0 || reg.Count() != 1 {
		t.Fatalf("route torn down during store outage: closed=%d count=%d", closed.Load(), reg.Count())
	}
}

func TestPendingRouteHiddenUntilActivateAndStillRevoked(t *testing.T) {
	t.Parallel()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	memberKey := testKey(t)
	room, err := st.CreateRoom(memberKey)
	if err != nil {
		t.Fatal(err)
	}

	reg := expose.New(t.Context(), expose.Options{
		Store:         st,
		SweepInterval: -1,
	})
	defer reg.Close()

	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "app",
		MemberKey: memberKey,
		Pending:   true,
	})
	if err != nil {
		t.Fatalf("Register pending: %v", err)
	}
	if rt.Active() {
		t.Fatal("pending route should not be active before Activate")
	}

	// Lookup must hide pending routes (zero unprotected window).
	if _, ok, err := reg.Lookup(rt.HostLabel); err != nil || ok {
		t.Fatalf("Lookup pending = (%v, %v), want (false, nil)", ok, err)
	}

	// Duplicate registration for the same hostname must still be rejected.
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "app",
		MemberKey: memberKey,
		Pending:   true,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("duplicate pending Register err = %v, want ErrConflict", err)
	}

	// Activate applies RouteConfig atomically and exposes the route.
	var logged []expose.AccessLogEntry
	var logMu sync.Mutex
	ok := reg.Activate(rt, &expose.RouteConfig{
		PreserveHost:  true,
		BasicAuthUser: "alice",
		BasicAuthPass: "secret",
		OnAccess: func(e expose.AccessLogEntry) {
			logMu.Lock()
			logged = append(logged, e)
			logMu.Unlock()
		},
	})
	if !ok {
		t.Fatal("Activate returned false, want true")
	}
	if !rt.Active() {
		t.Fatal("route should be active after Activate")
	}
	res, found, err := reg.Lookup(rt.HostLabel)
	if err != nil || !found || res.Local != rt {
		t.Fatalf("Lookup after Activate = (%+v, %v, %v), want local route", res, found, err)
	}
	cfg := res.Local.Config()
	if !cfg.PreserveHost || !cfg.HasBasicAuth() || cfg.BasicAuthUser != "alice" || cfg.BasicAuthPass != "secret" {
		t.Fatalf("unexpected RouteConfig after Activate: %+v", cfg)
	}
	res.Local.LogAccess(expose.AccessLogEntry{Method: "GET", Path: "/ok", Status: 200})
	logMu.Lock()
	gotLogs := len(logged)
	logMu.Unlock()
	if gotLogs != 1 {
		t.Fatalf("logged entries = %d, want 1", gotLogs)
	}

	// Pending route is still torn down by revocation Recheck.
	var closed atomic.Bool
	rt2, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "admin",
		MemberKey: memberKey,
		Pending:   true,
		OnClose:   func() { closed.Store(true) },
	})
	if err != nil {
		t.Fatalf("Register second pending: %v", err)
	}
	if _, err := st.CloseRoom(room.ID); err != nil {
		t.Fatalf("CloseRoom: %v", err)
	}
	reg.Recheck(room.ID)
	if !closed.Load() {
		t.Fatal("expected pending route OnClose to run on revocation")
	}
	if reg.Activate(rt2, nil) {
		t.Fatal("Activate should fail after revocation")
	}
	if reg.Count() != 0 {
		t.Fatalf("Count after revocation = %d, want 0", reg.Count())
	}
}
