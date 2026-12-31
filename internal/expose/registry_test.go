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
	if cond() {
		return
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

func TestLocalRegisterLookupConflictAndUnregister(t *testing.T) {
	t.Parallel()

	reg := expose.New(t.Context(), expose.Options{HostKey: testHostKey, SweepInterval: -1})
	defer reg.Close()

	const roomID = "amber-otter-3k9m2a"
	memberKey := testKey(t)

	// Missing host key on a registry fails closed.
	noKeyReg := expose.New(t.Context(), expose.Options{SweepInterval: -1})
	defer noKeyReg.Close()
	if _, err := noKeyReg.BuildHostLabel(roomID, "web"); !errors.Is(err, expose.ErrMissingHostKey) {
		t.Fatalf("BuildHostLabel without HostKey: err = %v, want ErrMissingHostKey", err)
	}
	if _, err := noKeyReg.Register(expose.RegisterParams{RoomID: roomID, Name: "web", MemberKey: memberKey}); !errors.Is(err, expose.ErrMissingHostKey) {
		t.Fatalf("Register without HostKey: err = %v, want ErrMissingHostKey", err)
	}

	// Defensive copy: mutating caller's key slice after New must not change derived labels.
	keyCopy := append([]byte(nil), testHostKey...)
	copyReg := expose.New(t.Context(), expose.Options{HostKey: keyCopy, SweepInterval: -1})
	defer copyReg.Close()
	for i := range keyCopy {
		keyCopy[i] ^= 0xff
	}
	wantWebLabel, err := reg.BuildHostLabel(roomID, "web")
	if err != nil {
		t.Fatalf("BuildHostLabel(web): %v", err)
	}
	if gotCopyLabel, err := copyReg.BuildHostLabel(roomID, "web"); err != nil || gotCopyLabel != wantWebLabel {
		t.Fatalf("defensive copy BuildHostLabel = (%q, %v), want (%q, nil)", gotCopyLabel, err, wantWebLabel)
	}

	// Empty name rejected; missing member key rejected.
	if _, err := reg.Register(expose.RegisterParams{RoomID: roomID, MemberKey: memberKey}); !errors.Is(err, expose.ErrInvalidName) {
		t.Fatalf("Register without name: err = %v, want ErrInvalidName", err)
	}
	if _, err := reg.Register(expose.RegisterParams{RoomID: roomID, Name: "web"}); !errors.Is(err, expose.ErrInvalidMember) {
		t.Fatalf("Register without member key: err = %v, want ErrInvalidMember", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	rtAPI, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "api",
		MemberKey: memberKey,
		Handler:   handler,
		Transport: http.DefaultTransport,
	})
	if err != nil {
		t.Fatalf("Register api: %v", err)
	}
	wantAPILabel, err := reg.BuildHostLabel(roomID, "api")
	if err != nil {
		t.Fatalf("BuildHostLabel(api): %v", err)
	}
	if rtAPI.HostLabel != wantAPILabel {
		t.Fatalf("HostLabel = %q, want %q", rtAPI.HostLabel, wantAPILabel)
	}
	if strings.Contains(rtAPI.HostLabel, roomID) {
		t.Fatalf("HostLabel %q leaked roomID %q", rtAPI.HostLabel, roomID)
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
	if rtNamed.HostLabel != wantWebLabel {
		t.Fatalf("HostLabel = %q, want %q", rtNamed.HostLabel, wantWebLabel)
	}

	// Local conflict for a different room member (case-insensitive).
	otherMemberKey := testKey(t)
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "WEB",
		MemberKey: otherMemberKey,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("duplicate named Register err = %v, want ErrConflict", err)
	}
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "API",
		MemberKey: otherMemberKey,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("duplicate api Register err = %v, want ErrConflict", err)
	}

	// Lookup hits locally (case-insensitive).
	res, ok, err := reg.Lookup(strings.ToUpper(wantWebLabel))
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
	if _, ok, err := reg.Lookup("missing-abcdefgh"); err != nil || ok {
		t.Fatalf("Lookup missing = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := reg.Lookup("bad.label"); err != nil || ok {
		t.Fatalf("Lookup invalid = (%v, %v), want (false, nil)", ok, err)
	}

	// Unregister frees hostname; UnregisterRoute does not remove a newer route.
	if !reg.Unregister(strings.ToUpper(wantWebLabel)) {
		t.Fatal("Unregister(WEB-...) = false, want true")
	}
	if reg.Unregister(wantWebLabel) {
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

	reg := expose.New(t.Context(), expose.Options{HostKey: testHostKey, SweepInterval: -1})
	defer reg.Close()

	const workers = 16
	keys := make([]string, workers)
	for i := range keys {
		keys[i] = testKey(t)
	}
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
	)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(memberKey string) {
			defer wg.Done()
			<-start
			_, err := reg.Register(expose.RegisterParams{
				RoomID:    "brisk-fox-234567",
				Name:      "app",
				MemberKey: memberKey,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, expose.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected Register error: %v", err)
			}
		}(keys[i])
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
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1,
	})
	defer edgeA.Close()

	edgeB := expose.New(t.Context(), expose.Options{
		HostKey:       testHostKey,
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

	// Edge B Lookup resolves remote edge_addr from Redis (case-insensitive).
	resB, ok, err := edgeB.Lookup(strings.ToUpper(label))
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

	edgeA := expose.New(t.Context(), expose.Options{HostKey: testHostKey, Redis: c, EdgeID: "edge-a", EdgeAddr: "10.0.0.1:7443", SweepInterval: -1})
	defer edgeA.Close()
	edgeB := expose.New(t.Context(), expose.Options{HostKey: testHostKey, Redis: c, EdgeID: "edge-b", EdgeAddr: "10.0.0.2:7443", SweepInterval: -1})
	defer edgeB.Close()

	keys := []string{testKey(t), testKey(t)}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins, conflicts atomic.Int32
	for i, reg := range []*expose.Registry{edgeA, edgeB} {
		wg.Add(1)
		go func(r *expose.Registry, memberKey string) {
			defer wg.Done()
			<-start
			_, err := r.Register(expose.RegisterParams{
				RoomID:    "keen-hawk-789abc",
				Name:      "demo",
				MemberKey: memberKey,
			})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, expose.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(reg, keys[i])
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
		HostKey:       testHostKey,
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
		HostKey:       testHostKey,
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
		OnClose: func(expose.CloseReason) {
			closed1.Add(1)
			// Re-entrant calls into registry must never deadlock.
			if lbl, err := reg.BuildHostLabel("lucky-ibis-234567", "web"); err == nil {
				reg.Unregister(lbl)
			}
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
		OnClose:   func(expose.CloseReason) { closed2.Add(1) },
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
		Name:      "web",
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
		HostKey:       testHostKey,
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
			OnClose:   func(expose.CloseReason) { closes.Add(1) },
		})
		if err != nil {
			t.Fatalf("Register(%q, %q): %v", roomID, name, err)
		}
		return rt, &closes
	}

	dev2Default, dev2DefaultClosed := register(room.ID, "app", dev2Key)
	dev2Named, dev2NamedClosed := register(room.ID, "web", dev2Key)
	node1A, node1AClosed := register(room.ID, "api", node1Key)
	node1B, node1BClosed := register(room.ID, "docs", node1Key)
	dualRt, dualClosed := register(room.ID, "dual", dualKey)
	otherRt, otherClosed := register(otherRoom.ID, "web", otherKey)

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
		HostKey:       testHostKey,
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
		OnClose:   func(expose.CloseReason) { devClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register devRt: %v", err)
	}
	nodeRt, err := regA.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "nodeapp",
		MemberKey: node1Key,
		OnClose:   func(expose.CloseReason) { nodeClosed.Add(1) },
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
		HostKey:       testHostKey,
		Store:         errStore{Store: st, err: store.ErrUnavailable},
		SweepInterval: -1,
	})
	defer reg.Close()

	var closed atomic.Int32
	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "quiet-newt-345678",
		Name:      "web",
		MemberKey: testKey(t),
		OnClose:   func(expose.CloseReason) { closed.Add(1) },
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
		HostKey:       testHostKey,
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

	// Different member attempting the same pending hostname must still be rejected.
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "app",
		MemberKey: testKey(t),
		Pending:   true,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("different-member pending Register err = %v, want ErrConflict", err)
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
		OnClose:   func(expose.CloseReason) { closed.Store(true) },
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

func TestSameMemberLocalTakeoverAndDifferentMemberConflict(t *testing.T) {
	t.Parallel()

	for _, withRedis := range []bool{false, true} {
		name := "local_only"
		if withRedis {
			name = "redis_backed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mr *miniredis.Miniredis
				c  *redis.Client
			)
			if withRedis {
				mr = miniredis.RunT(t)
				c = redis.NewClient(&redis.Options{Addr: mr.Addr()})
				t.Cleanup(func() { _ = c.Close() })
			}

			reg := expose.New(t.Context(), expose.Options{
				HostKey:       testHostKey,
				Redis:         c,
				EdgeID:        "edge-a",
				EdgeAddr:      "10.0.0.1:7443",
				SweepInterval: -1,
			})
			defer reg.Close()

			const roomID = "amber-lynx-234567"
			member1 := testKey(t)
			member2 := testKey(t)

			var oldClosed atomic.Int32
			var newClosed atomic.Int32
			var rt1 *expose.Route
			var err error
			rt1, err = reg.Register(expose.RegisterParams{
				RoomID:    roomID,
				Name:      "web",
				MemberKey: member1,
				OnClose: func(expose.CloseReason) {
					oldClosed.Add(1)
					// Re-entrant UnregisterRoute on the replaced route must be a safe no-op.
					if rt1 != nil && reg.UnregisterRoute(rt1) {
						t.Errorf("UnregisterRoute(old) inside OnClose returned true, want false")
					}
				},
			})
			if err != nil {
				t.Fatalf("Register rt1: %v", err)
			}
			oldLease := rt1.Lease()

			// Same (room_id, member_key) takes over immediately (case-insensitive room/name).
			rt2, err := reg.Register(expose.RegisterParams{
				RoomID:    strings.ToUpper(roomID),
				Name:      "WEB",
				MemberKey: member1,
				OnClose:   func(expose.CloseReason) { newClosed.Add(1) },
			})
			if err != nil {
				t.Fatalf("same-member takeover Register: %v", err)
			}
			if oldClosed.Load() != 1 {
				t.Fatalf("old route OnClose count = %d, want 1", oldClosed.Load())
			}
			if newClosed.Load() != 0 {
				t.Fatalf("new route OnClose count = %d, want 0", newClosed.Load())
			}
			if reg.Count() != 1 {
				t.Fatalf("Count = %d, want 1", reg.Count())
			}

			res, ok, err := reg.Lookup(rt2.HostLabel)
			if err != nil || !ok || res.Local != rt2 {
				t.Fatalf("Lookup after takeover = (%+v, %v, %v), want rt2=%p", res, ok, err, rt2)
			}

			// Subsequent UnregisterRoute(old) must not disturb rt2 or delete its Redis lease.
			if reg.UnregisterRoute(rt1) {
				t.Fatal("UnregisterRoute(old) = true, want false")
			}
			if res, ok, err := reg.Lookup(rt2.HostLabel); err != nil || !ok || res.Local != rt2 {
				t.Fatalf("Lookup after UnregisterRoute(old) = (%+v, %v, %v), want rt2", res, ok, err)
			}
			if withRedis {
				rkey := expose.RedisLeaseKey(rt2.HostLabel)
				raw, err := mr.Get(rkey)
				if err != nil {
					t.Fatalf("Redis lease missing after takeover/UnregisterRoute(old): %v", err)
				}
				var stored expose.Lease
				if err := json.Unmarshal([]byte(raw), &stored); err != nil {
					t.Fatalf("unmarshal lease: %v", err)
				}
				if stored.OwnerID == "" || stored.OwnerID == oldLease.OwnerID || stored.OwnerID != rt2.Lease().OwnerID {
					t.Fatalf("stored owner_id = %q, want new owner %q (old %q)", stored.OwnerID, rt2.Lease().OwnerID, oldLease.OwnerID)
				}
			}

			// Different member in the same room is still rejected with ErrConflict.
			if _, err := reg.Register(expose.RegisterParams{
				RoomID:    roomID,
				Name:      "web",
				MemberKey: member2,
			}); !errors.Is(err, expose.ErrConflict) {
				t.Fatalf("different member Register err = %v, want ErrConflict", err)
			}
			if newClosed.Load() != 0 {
				t.Fatalf("new route unexpectedly closed after rejected different-member Register")
			}
			if res, ok, err := reg.Lookup(rt2.HostLabel); err != nil || !ok || res.Local != rt2 {
				t.Fatalf("Lookup after conflict = (%+v, %v, %v), want rt2", res, ok, err)
			}
		})
	}
}

func TestRedisCrossEdgeSameMemberTakeoverAndConflict(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	edgeA := expose.New(t.Context(), expose.Options{
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1,
	})
	defer edgeA.Close()

	edgeB := expose.New(t.Context(), expose.Options{
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-b",
		EdgeAddr:      "10.0.0.2:7443",
		SweepInterval: -1,
	})
	defer edgeB.Close()

	const roomID = "brisk-otter-456789"
	member1 := testKey(t)
	member2 := testKey(t)

	var closedA atomic.Int32
	rtA, err := edgeA.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "app",
		MemberKey: member1,
		OnClose:   func(expose.CloseReason) { closedA.Add(1) },
	})
	if err != nil {
		t.Fatalf("edgeA Register: %v", err)
	}
	label := rtA.HostLabel
	rkey := expose.RedisLeaseKey(label)

	// Edge B registers the same label for the same member1 -> succeeds immediately.
	rtB, err := edgeB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "APP",
		MemberKey: member1,
	})
	if err != nil {
		t.Fatalf("edgeB same-member takeover Register: %v", err)
	}

	// Redis lease now points to edgeB with a fresh owner_id.
	raw, err := mr.Get(rkey)
	if err != nil {
		t.Fatalf("miniredis Get: %v", err)
	}
	var stored expose.Lease
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("unmarshal lease: %v", err)
	}
	if stored.EdgeID != "edge-b" || stored.EdgeAddr != "10.0.0.2:7443" || stored.OwnerID != rtB.Lease().OwnerID {
		t.Fatalf("unexpected taken-over lease: %+v", stored)
	}
	if ttl := mr.TTL(rkey); ttl != expose.DefaultLeaseTTL {
		t.Fatalf("TTL after takeover = %v, want %v", ttl, expose.DefaultLeaseTTL)
	}

	// Lookup on Edge B resolves locally to rtB.
	resB, ok, err := edgeB.Lookup(label)
	if err != nil || !ok || resB.Local != rtB {
		t.Fatalf("edgeB Lookup = (%+v, %v, %v), want local rtB", resB, ok, err)
	}

	// Edge A RefreshLeases detects owner_id mismatch, evicts stale rtA, and invokes OnClose.
	if !edgeA.RefreshLeases() {
		t.Fatal("edgeA.RefreshLeases() = false, want true")
	}
	if closedA.Load() != 1 {
		t.Fatalf("rtA OnClose count = %d, want 1", closedA.Load())
	}
	if edgeA.Count() != 0 {
		t.Fatalf("edgeA.Count() = %d, want 0", edgeA.Count())
	}

	// Lookup on Edge A now resolves remotely to Edge B.
	resA, ok, err := edgeA.Lookup(label)
	if err != nil || !ok || resA.Local != nil || resA.RemoteEdgeAddr != "10.0.0.2:7443" {
		t.Fatalf("edgeA Lookup after refresh = (%+v, %v, %v), want remote edge-b", resA, ok, err)
	}

	// Late UnregisterRoute(rtA) does not disturb Edge B's lease.
	if edgeA.UnregisterRoute(rtA) {
		t.Fatal("edgeA.UnregisterRoute(rtA) = true, want false")
	}
	if !mr.Exists(rkey) {
		t.Fatal("Edge B lease deleted by late UnregisterRoute(rtA)")
	}

	// Cross-edge conflict: Edge A holds a route for member1, Edge B tries with member2 -> ErrConflict.
	var closedA2 atomic.Int32
	rtA2, err := edgeA.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "api",
		MemberKey: member1,
		OnClose:   func(expose.CloseReason) { closedA2.Add(1) },
	})
	if err != nil {
		t.Fatalf("edgeA Register api: %v", err)
	}
	apiKey := expose.RedisLeaseKey(rtA2.HostLabel)
	rawBefore, _ := mr.Get(apiKey)

	if _, err := edgeB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "api",
		MemberKey: member2,
	}); !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("edgeB different-member Register err = %v, want ErrConflict", err)
	}
	if closedA2.Load() != 0 {
		t.Fatal("edgeA route unexpectedly closed on different-member conflict")
	}
	if rawAfter, _ := mr.Get(apiKey); rawAfter != rawBefore {
		t.Fatalf("Redis lease mutated on conflict: got %s, want %s", rawAfter, rawBefore)
	}

	// Unparseable or malformed existing Redis leases must fail with ErrConflict (never overwritten).
	for i, badVal := range []string{"not-json", "null", "{}", `{"room_id":123,"member_key":"x"}`} {
		badName := "bad" + string(rune('a'+i))
		badLabel, err := edgeB.BuildHostLabel(roomID, badName)
		if err != nil {
			t.Fatalf("BuildHostLabel(%q): %v", badName, err)
		}
		badRedisKey := expose.RedisLeaseKey(badLabel)
		mr.Set(badRedisKey, badVal)
		if _, err := edgeB.Register(expose.RegisterParams{
			RoomID:    roomID,
			Name:      badName,
			MemberKey: member1,
		}); !errors.Is(err, expose.ErrConflict) {
			t.Fatalf("malformed lease %q: Register err = %v, want ErrConflict", badVal, err)
		}
		if got, _ := mr.Get(badRedisKey); got != badVal {
			t.Fatalf("malformed lease %q was mutated to %q", badVal, got)
		}
	}

	// Case-insensitive room_id match in Redis allows same-member takeover.
	upperLabel, err := edgeB.BuildHostLabel(roomID, "ci")
	if err != nil {
		t.Fatalf("BuildHostLabel(ci): %v", err)
	}
	upperLease, _ := json.Marshal(expose.Lease{
		EdgeID:    "edge-old",
		EdgeAddr:  "10.0.0.9:7443",
		RoomID:    strings.ToUpper(roomID),
		MemberKey: member1,
		CreatedAt: time.Now().UTC(),
		OwnerID:   "old-owner",
	})
	mr.Set(expose.RedisLeaseKey(upperLabel), string(upperLease))
	if _, err := edgeB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "ci",
		MemberKey: member1,
	}); err != nil {
		t.Fatalf("case-insensitive room_id takeover failed: %v", err)
	}
}

func TestRedisErrorDuringLocalTakeoverKeepsExistingRoute(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	reg := expose.New(t.Context(), expose.Options{
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7443",
		SweepInterval: -1,
	})
	defer reg.Close()

	const roomID = "steady-ibis-567890"
	member := testKey(t)

	var closed atomic.Int32
	rt1, err := reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "web",
		MemberKey: member,
		OnClose:   func(expose.CloseReason) { closed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register rt1: %v", err)
	}
	rkey := expose.RedisLeaseKey(rt1.HostLabel)
	rawBefore, _ := mr.Get(rkey)

	// Simulate transient Redis failure during same-member local takeover.
	mr.SetError("ERR simulated redis outage")
	_, err = reg.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "web",
		MemberKey: member,
	})
	mr.SetError("")

	if err == nil {
		t.Fatal("expected Redis error during takeover, got nil")
	}
	if errors.Is(err, expose.ErrConflict) {
		t.Fatalf("expected transient Redis error, got ErrConflict: %v", err)
	}

	// Existing route and its Redis lease must remain completely intact and unclosed.
	if closed.Load() != 0 {
		t.Fatalf("rt1 OnClose count = %d, want 0", closed.Load())
	}
	if reg.Count() != 1 {
		t.Fatalf("Count = %d, want 1", reg.Count())
	}
	res, ok, err := reg.Lookup(rt1.HostLabel)
	if err != nil || !ok || res.Local != rt1 {
		t.Fatalf("Lookup after failed takeover = (%+v, %v, %v), want rt1", res, ok, err)
	}
	if rawAfter, _ := mr.Get(rkey); rawAfter != rawBefore {
		t.Fatalf("Redis lease changed after failed takeover: got %s, want %s", rawAfter, rawBefore)
	}
	if !reg.RefreshLeases() {
		t.Fatal("RefreshLeases after Redis recovery returned false, want true")
	}
	if closed.Load() != 0 {
		t.Fatalf("rt1 unexpectedly closed on RefreshLeases after recovery")
	}
}

func TestLocalConflictErrorListByRoomAndRevoke(t *testing.T) {
	t.Parallel()

	reg := expose.New(t.Context(), expose.Options{HostKey: testHostKey, SweepInterval: -1})
	defer reg.Close()

	keyA := testKey(t)
	keyB := testKey(t)
	const room1 = "amber-otter-3k9m2a"
	const room2 = "brisk-fox-234567"

	var gotReason expose.CloseReason
	var closed atomic.Int32
	rt1, err := reg.Register(expose.RegisterParams{
		RoomID:    room1,
		Name:      "web",
		MemberKey: keyA,
		OnClose: func(reason expose.CloseReason) {
			gotReason = reason
			closed.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Register web: %v", err)
	}
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    room1,
		Name:      "api",
		MemberKey: keyB,
	}); err != nil {
		t.Fatalf("Register api: %v", err)
	}
	// Pending route is not returned by local ListByRoom until activated.
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    room1,
		Name:      "pending-app",
		MemberKey: keyB,
		Pending:   true,
	}); err != nil {
		t.Fatalf("Register pending: %v", err)
	}
	if _, err := reg.Register(expose.RegisterParams{
		RoomID:    room2,
		Name:      "other",
		MemberKey: keyB,
	}); err != nil {
		t.Fatalf("Register other room: %v", err)
	}

	// Conflict returns *ConflictError with same-room MemberKey and unwraps to ErrConflict.
	_, err = reg.Register(expose.RegisterParams{
		RoomID:    room1,
		Name:      "WEB",
		MemberKey: keyB,
	})
	if !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("conflict err = %v, want ErrConflict", err)
	}
	var ce *expose.ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("conflict err = %T, want *expose.ConflictError", err)
	}
	if ce.HostLabel != rt1.HostLabel || ce.Name != "web" || ce.MemberKey != keyA {
		t.Fatalf("ConflictError = %+v, want label=%q name=web memberKey=%q", ce, rt1.HostLabel, keyA)
	}

	// ListByRoom returns sorted active routes for room1 only.
	routes, err := reg.ListByRoom(t.Context(), room1)
	if err != nil {
		t.Fatalf("ListByRoom: %v", err)
	}
	if len(routes) != 2 || routes[0].Name != "api" || routes[1].Name != "web" {
		t.Fatalf("ListByRoom(room1) = %+v, want [api, web]", routes)
	}

	// Revoke removes route and delivers CloseReason{Revoked: true, RevokedBy: ...}.
	found, err := reg.Revoke(t.Context(), room1, "web", `device "laptop"`)
	if err != nil || !found {
		t.Fatalf("Revoke(web) = (%v, %v), want (true, nil)", found, err)
	}
	if closed.Load() != 1 || !gotReason.Revoked || gotReason.RevokedBy != `device "laptop"` {
		t.Fatalf("OnClose = (count=%d, reason=%+v), want revoked by device laptop", closed.Load(), gotReason)
	}
	found, err = reg.Revoke(t.Context(), room1, "web", `device "laptop"`)
	if err != nil || found {
		t.Fatalf("second Revoke(web) = (%v, %v), want (false, nil)", found, err)
	}
}

func TestRedisRoomIndexListByRoomPruneAndCrossEdgeRevoke(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })

	stA := store.NewCache(store.NewRedis(c, "edge-a"))
	stB := store.NewCache(store.NewRedis(c, "edge-b"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meshA := mesh.NewRedis(ctx, stA, c, "edge-a", "10.0.0.1:7000", "sea")
	meshB := mesh.NewRedis(ctx, stB, c, "edge-b", "10.0.0.2:7000", "iad")

	regA := expose.New(ctx, expose.Options{
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-a",
		EdgeAddr:      "10.0.0.1:7000",
		LeaseTTL:      10 * time.Second,
		LeaseRefresh:  time.Hour,
		SweepInterval: -1,
	})
	defer regA.Close()
	regA.WatchExposeRevokes(meshA)

	regB := expose.New(ctx, expose.Options{
		HostKey:       testHostKey,
		Redis:         c,
		EdgeID:        "edge-b",
		EdgeAddr:      "10.0.0.2:7000",
		LeaseTTL:      10 * time.Second,
		LeaseRefresh:  time.Hour,
		SweepInterval: -1,
	})
	defer regB.Close()
	regB.WatchExposeRevokes(meshB)

	// Wait for both Redis pub/sub subscriptions to be live.
	waitFor(t, "pubsub subscribers", func() bool {
		m, err := c.PubSubNumSub(t.Context(), store.RedisEvents).Result()
		return err == nil && m[store.RedisEvents] >= 2
	})

	const roomID = "amber-otter-3k9m2a"
	keyA := testKey(t)
	keyB := testKey(t)

	var revokeMu sync.Mutex
	var revokedReason expose.CloseReason
	var closedA atomic.Int32
	rtA, err := regA.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "fct",
		MemberKey: keyA,
		OnClose: func(reason expose.CloseReason) {
			revokeMu.Lock()
			revokedReason = reason
			revokeMu.Unlock()
			closedA.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("regA.Register(fct): %v", err)
	}

	// Verify Redis ZSET index and unchanged Lease JSON schema (no owner_name).
	idxKey := expose.RedisRoomExposesKey(roomID)
	members, err := mr.ZMembers(idxKey)
	if err != nil || len(members) != 1 || members[0] != rtA.HostLabel {
		t.Fatalf("ZMembers(%s) = (%v, %v), want [%s]", idxKey, members, err, rtA.HostLabel)
	}
	rawLease, err := mr.Get(expose.RedisLeaseKey(rtA.HostLabel))
	if err != nil {
		t.Fatalf("Get lease: %v", err)
	}
	var leaseMap map[string]any
	if err := json.Unmarshal([]byte(rawLease), &leaseMap); err != nil {
		t.Fatalf("unmarshal lease: %v", err)
	}
	if _, hasOwnerName := leaseMap["owner_name"]; hasOwnerName {
		t.Fatalf("lease JSON unexpectedly contains owner_name: %s", rawLease)
	}

	// Cross-edge conflict returns *ConflictError with MemberKey from Redis lease.
	_, err = regB.Register(expose.RegisterParams{
		RoomID:    roomID,
		Name:      "fct",
		MemberKey: keyB,
	})
	var ce *expose.ConflictError
	if !errors.As(err, &ce) || !errors.Is(err, expose.ErrConflict) {
		t.Fatalf("cross-edge conflict err = %v, want *ConflictError", err)
	}
	if ce.MemberKey != keyA || ce.HostLabel != rtA.HostLabel || ce.Name != "fct" {
		t.Fatalf("cross-edge ConflictError = %+v, want member=%q label=%q name=fct", ce, keyA, rtA.HostLabel)
	}

	// Inject an expired-score ZSET member and a missing-lease stale ZSET member.
	_, _ = c.ZAdd(t.Context(), idxKey,
		redis.Z{Score: float64(time.Now().Unix() - 60), Member: "old-abcdefgh"},
		redis.Z{Score: float64(time.Now().Unix() + 60), Member: "ghost-abcdefgh"},
	).Result()

	// ListByRoom on Edge B prunes both dead entries and returns only fct.
	routes, err := regB.ListByRoom(t.Context(), roomID)
	if err != nil {
		t.Fatalf("regB.ListByRoom: %v", err)
	}
	if len(routes) != 1 || routes[0].Name != "fct" || routes[0].Lease.MemberKey != keyA {
		t.Fatalf("regB.ListByRoom = %+v, want [fct owned by keyA]", routes)
	}
	members, err = mr.ZMembers(idxKey)
	if err != nil || len(members) != 1 || members[0] != rtA.HostLabel {
		t.Fatalf("ZMembers after prune = (%v, %v), want [%s]", members, err, rtA.HostLabel)
	}

	// RefreshLeases keeps ZSET index fresh.
	if !regA.RefreshLeases() {
		t.Fatal("regA.RefreshLeases() = false")
	}

	// Stale HandleRemoteRevoke with wrong owner token does NOT evict rtA.
	regA.HandleRemoteRevoke(rtA.HostLabel, "wrong-token", `node "intruder"`)
	if closedA.Load() != 0 || regA.Count() != 1 {
		t.Fatalf("wrong-token HandleRemoteRevoke evicted active route (closed=%d, count=%d)", closedA.Load(), regA.Count())
	}

	// Cross-edge Revoke from Edge B deletes Redis lease + ZSET and publishes expose.revoke to Edge A.
	found, err := regB.Revoke(t.Context(), roomID, "fct", `node "devbox"`)
	if err != nil || !found {
		t.Fatalf("regB.Revoke(fct) = (%v, %v), want (true, nil)", found, err)
	}
	if mr.Exists(expose.RedisLeaseKey(rtA.HostLabel)) {
		t.Fatal("Redis lease still exists after cross-edge Revoke")
	}
	waitFor(t, "edge A route evicted via expose.revoke", func() bool {
		return closedA.Load() == 1 && regA.Count() == 0
	})
	revokeMu.Lock()
	gotRev := revokedReason
	revokeMu.Unlock()
	if !gotRev.Revoked || gotRev.RevokedBy != `node "devbox"` {
		t.Fatalf("edge A CloseReason = %+v, want Revoked=true RevokedBy=node devbox", gotRev)
	}

	// ListByRoom is now empty.
	routes, err = regB.ListByRoom(t.Context(), roomID)
	if err != nil || len(routes) != 0 {
		t.Fatalf("post-revoke ListByRoom = (%+v, %v), want empty", routes, err)
	}
}

func assertRouteDoneOpen(t *testing.T, rt *expose.Route, label string) {
	t.Helper()
	done := rt.Done()
	if done == nil {
		t.Fatalf("%s: Done() = nil, want non-nil channel", label)
	}
	select {
	case <-done:
		t.Fatalf("%s: Done() already closed", label)
	default:
	}
}

func assertRouteDoneClosed(t *testing.T, rt *expose.Route, label string) {
	t.Helper()
	done := rt.Done()
	if done == nil {
		t.Fatalf("%s: Done() = nil, want closed channel", label)
	}
	select {
	case <-done:
	default:
		t.Fatalf("%s: Done() is still open, want closed", label)
	}
}

func TestRouteDoneLifecycleAndUnregisterOnCloseSemantics(t *testing.T) {
	t.Parallel()

	// Nil and unregistered literal Route safely return nil Done().
	var nilRt *expose.Route
	if nilRt.Done() != nil {
		t.Fatal("(*Route)(nil).Done() != nil")
	}
	if (&expose.Route{}).Done() != nil {
		t.Fatal("(&Route{}).Done() != nil")
	}

	st, err := store.Open("")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	reg := expose.New(t.Context(), expose.Options{
		HostKey:       testHostKey,
		Store:         st,
		SweepInterval: -1,
	})
	defer reg.Close()

	ownerKey := testKey(t)
	room, err := st.CreateRoom(ownerKey)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	nodeKey := testKey(t)
	if _, err := st.AddNode(room.ID, nodeKey, "n1"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	// 1. Unregister closes Done() without invoking OnClose.
	var unregClosed atomic.Int32
	rtUnreg, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "unreg",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { unregClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register unreg: %v", err)
	}
	assertRouteDoneOpen(t, rtUnreg, "rtUnreg before Unregister")
	if !reg.Unregister(rtUnreg.HostLabel) {
		t.Fatal("Unregister = false, want true")
	}
	assertRouteDoneClosed(t, rtUnreg, "rtUnreg after Unregister")
	if unregClosed.Load() != 0 {
		t.Fatalf("Unregister invoked OnClose %d times, want 0", unregClosed.Load())
	}

	// 2. UnregisterRoute closes Done() without invoking OnClose; stale UnregisterRoute
	// does not close a replacement route's Done().
	var unregRtClosed atomic.Int32
	rtUnreg2, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "unreg-rt",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { unregRtClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register unreg-rt: %v", err)
	}
	assertRouteDoneOpen(t, rtUnreg2, "rtUnreg2 before UnregisterRoute")
	if !reg.UnregisterRoute(rtUnreg2) {
		t.Fatal("UnregisterRoute(rtUnreg2) = false, want true")
	}
	assertRouteDoneClosed(t, rtUnreg2, "rtUnreg2 after UnregisterRoute")
	if unregRtClosed.Load() != 0 {
		t.Fatalf("UnregisterRoute invoked OnClose %d times, want 0", unregRtClosed.Load())
	}

	// 3. Same-member takeover closes replaced route's Done() and invokes OnClose;
	// stale UnregisterRoute(old) leaves replacement Done() open.
	var takeoverOldClosed atomic.Int32
	rtOld, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "takeover",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { takeoverOldClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register old takeover: %v", err)
	}
	rtNew, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "takeover",
		MemberKey: nodeKey,
	})
	if err != nil {
		t.Fatalf("Register new takeover: %v", err)
	}
	assertRouteDoneClosed(t, rtOld, "rtOld after takeover")
	if takeoverOldClosed.Load() != 1 {
		t.Fatalf("rtOld OnClose = %d, want 1", takeoverOldClosed.Load())
	}
	assertRouteDoneOpen(t, rtNew, "rtNew after takeover")
	if reg.UnregisterRoute(rtOld) {
		t.Fatal("UnregisterRoute(stale rtOld) = true, want false")
	}
	assertRouteDoneOpen(t, rtNew, "rtNew after stale UnregisterRoute")

	// 4. Revoke closes Done() and invokes OnClose, leaving sibling route Done() open.
	var revClosed atomic.Int32
	rtRev, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "rev",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { revClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register rev: %v", err)
	}
	found, err := reg.Revoke(t.Context(), room.ID, "rev", `device "owner"`)
	if err != nil || !found {
		t.Fatalf("Revoke(rev) = (%v, %v), want (true, nil)", found, err)
	}
	assertRouteDoneClosed(t, rtRev, "rtRev after Revoke")
	if revClosed.Load() != 1 {
		t.Fatalf("rtRev OnClose = %d, want 1", revClosed.Load())
	}
	assertRouteDoneOpen(t, rtNew, "sibling rtNew after rev Revoke")

	// 5. HandleRemoteRevoke closes Done() and invokes OnClose.
	var remClosed atomic.Int32
	rtRem, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "rem",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { remClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register rem: %v", err)
	}
	reg.HandleRemoteRevoke(rtRem.HostLabel, "", `device "remote"`)
	assertRouteDoneClosed(t, rtRem, "rtRem after HandleRemoteRevoke")
	if remClosed.Load() != 1 {
		t.Fatalf("rtRem OnClose = %d, want 1", remClosed.Load())
	}

	// 6. Recheck member removal closes Done() and invokes OnClose.
	var recheckClosed atomic.Int32
	rtRecheck, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "recheck",
		MemberKey: nodeKey,
		OnClose:   func(expose.CloseReason) { recheckClosed.Add(1) },
	})
	if err != nil {
		t.Fatalf("Register recheck: %v", err)
	}
	if _, err := st.RemoveNode(room.ID, "n1"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	reg.Recheck(room.ID)
	assertRouteDoneClosed(t, rtRecheck, "rtRecheck after Recheck")
	assertRouteDoneClosed(t, rtNew, "rtNew after Recheck")
	if recheckClosed.Load() != 1 {
		t.Fatalf("rtRecheck OnClose = %d, want 1", recheckClosed.Load())
	}

	// 7. Registry.Close closes Done() for remaining routes.
	rtClose, err := reg.Register(expose.RegisterParams{
		RoomID:    room.ID,
		Name:      "onclose",
		MemberKey: ownerKey,
	})
	if err != nil {
		t.Fatalf("Register onclose: %v", err)
	}
	assertRouteDoneOpen(t, rtClose, "rtClose before Registry.Close")
	reg.Close()
	assertRouteDoneClosed(t, rtClose, "rtClose after Registry.Close")
}
