package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newRedis returns a fresh in-process Redis and a Store opened on it.
func newRedis(t *testing.T) (*miniredis.Miniredis, Store) {
	t.Helper()
	mr := miniredis.RunT(t)
	return mr, openRedis(t, mr)
}

func openRedis(t *testing.T, mr *miniredis.Miniredis) Store {
	t.Helper()
	s, err := OpenRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRedisOpenErrors(t *testing.T) {
	t.Parallel()
	if _, err := OpenRedis("not a url"); err == nil {
		t.Error("bad url accepted")
	}
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	mr.Close()
	if _, err := OpenRedis("redis://" + addr); err == nil {
		t.Error("unreachable redis accepted")
	}
}

// The redis provider keeps the local provider's rules (store_test.go
// TestRoomLifecycle); "reload" is a second Store on the same Redis.
func TestRedisRoomLifecycle(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	admin, box := newKey(t), newKey(t)

	room, err := s.CreateRoom(admin + " dev@Workstation-A.local")
	if err != nil {
		t.Fatal(err)
	}
	res, ok, _ := s.Lookup(admin)
	if !ok || res.Room.ID != room.ID || !res.IsDevice() || res.IsNode() || res.Name() != "workstation-a" {
		t.Fatalf("creator: %+v", res)
	}
	if _, err := s.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddNode(room.ID, box+" me@box-1", "box-1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		room, key, name string
		want            error
	}{
		{room.ID, box, "other", ErrKeyTaken},
		{room.ID, newKey(t), "box-1", ErrNameTaken},
		{room.ID, newKey(t), "Bad Name", ErrBadName},
		{room.ID, newKey(t), "trailing-", ErrBadName},
		{"no-such-room", newKey(t), "x", ErrNoRoom},
	} {
		if _, err := s.AddNode(c.room, c.key, c.name); !errors.Is(err, c.want) {
			t.Errorf("AddNode(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddDevice(room.ID, newKey(t), "Bad Name"); !errors.Is(err, ErrBadName) {
		t.Errorf("AddDevice(bad name): %v, want %v", err, ErrBadName)
	}
	if _, err := s.AddDevice(room.ID, newKey(t), "box-1"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("AddDevice(taken name): %v, want %v", err, ErrNameTaken)
	}
	if _, err := s.AddNode(room.ID, "not a key", "y"); err == nil {
		t.Error("invalid key accepted")
	}

	// Stored as the room file's bytes, with the key index beside it.
	got, err := mr.Get("tunn:room:" + room.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap, _, _ := s.Room(room.ID)
	want, _ := encodeRoom(&snap)
	if !bytes.Equal([]byte(got), want) {
		t.Fatalf("stored room:\n%s\nwant:\n%s", got, want)
	}
	if id, _ := mr.Get("tunn:key:" + box); id != room.ID {
		t.Fatalf("key index = %q", id)
	}

	s2 := openRedis(t, mr)
	res, ok, _ = s2.Lookup(box)
	if !ok || res.Room.ID != room.ID || res.Name() != "box-1" || !res.IsNode() || res.IsDevice() {
		t.Fatalf("reload lookup: %v %+v", ok, res)
	}

	if _, err := s2.RemoveDevice(room.ID, "workstation-a"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("removing last device: %v", err)
	}
	if _, err := s2.RemoveNode(room.ID, "nope"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("removing missing node: %v", err)
	}
	if _, err := s2.RemoveNode(room.ID, "box-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s2.Lookup(box); ok {
		t.Fatal("revoked key still found")
	}
	if mr.Exists("tunn:key:" + box) {
		t.Fatal("revoked key still indexed")
	}
	if _, err := s2.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.CloseRoom(room.ID); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("closing twice: %v", err)
	}
	if keys := mr.Keys(); len(keys) != 1 || keys[0] != redisRoomKey(room.ID) {
		t.Fatalf("closed room left unexpected keys: %v (want only %s)", keys, redisRoomKey(room.ID))
	}
	rawClosed, err := mr.Get(redisRoomKey(room.ID))
	if err != nil {
		t.Fatalf("tombstone missing: %v", err)
	}
	var tomb Room
	if err := json.Unmarshal([]byte(rawClosed), &tomb); err != nil {
		t.Fatalf("unmarshal tombstone: %v", err)
	}
	if tomb.ClosedAt == nil || len(tomb.Devices) != 0 || len(tomb.Nodes) != 0 {
		t.Fatalf("unexpected tombstone: %+v", tomb)
	}
	if _, ok, _ := s2.Room(room.ID); ok {
		t.Fatal("closed room still found via Room")
	}
	if _, ok, _ := s2.Lookup(admin); ok {
		t.Fatal("closed room's key still found")
	}
	if _, err := s2.CreateRoom(admin); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

func TestRedisNodes(t *testing.T)          { _, s := newRedis(t); testNodes(t, s) }
func TestRedisRenameDualRole(t *testing.T) { _, s := newRedis(t); testRenameDualRole(t, s) }
func TestRedisDerivedNames(t *testing.T)   { _, s := newRedis(t); testDerivedNames(t, s) }

// store_test.go TestDevices on redis.
func TestRedisDevices(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	testDevices(t, s, func() Store { return openRedis(t, mr) })
}

// Redis down: Lookup and Room report ErrUnavailable, never "not found".
func TestRedisUnavailable(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	admin := newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	mr.Close()
	if _, ok, err := s.Lookup(admin); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("Lookup with Redis down: ok %v, %v; want %v", ok, err, ErrUnavailable)
	}
	if _, ok, err := s.Room(room.ID); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("Room with Redis down: ok %v, %v; want %v", ok, err, ErrUnavailable)
	}
}

// readWithRetry retries only when Redis did not answer, at most
// len(readAttemptTimeouts) times; an answer — a value, a miss, an error
// reply — is returned after one attempt.
func TestReadWithRetryAttempts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"value", nil, 1},
		{"miss", redis.Nil, 1},
		{"no room", ErrNoRoom, 1},
		{"client closed", redis.ErrClosed, 1},
		{"auth", errors.New("NOAUTH Authentication required."), 1},
		{"eof", io.EOF, 3},
		{"reset", fmt.Errorf("read: %w", syscall.ECONNRESET), 3},
		{"refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), 3},
		{"unavailable", unavailable(io.EOF), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			err := readWithRetry(t.Context(), func(context.Context) error { n++; return tc.err })
			if n != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("attempts %d, err %v; want %d, %v", n, err, tc.want, tc.err)
			}
		})
	}
}

// Each attempt is bounded by its own timeout and by the caller's context:
// a caller with a shorter deadline is never kept past it, and a caller
// that cancels gets its answer at once, with no further attempts.
func TestReadWithRetryHonoursCallerContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		block := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		start := time.Now()
		n := 0
		err := readWithRetry(ctx, func(ctx context.Context) error { n++; return block(ctx) })
		if took := time.Since(start); err == nil || took > 1700*time.Millisecond {
			t.Fatalf("blocked read under a 1.5s caller took %v (%d attempts): %v", took, n, err)
		}

		ctx, cancel = context.WithCancel(t.Context())
		n = 0
		start = time.Now()
		err = readWithRetry(ctx, func(ctx context.Context) error {
			n++
			cancel()
			return block(ctx)
		})
		if took := time.Since(start); !errors.Is(err, context.Canceled) || n != 1 || took > 100*time.Millisecond {
			t.Fatalf("cancelled read: %d attempts in %v: %v; want 1 attempt, at once", n, took, err)
		}
	})
}

// stallConns listens on loopback in front of the Redis at target. The first
// silent connections it accepts are held open and never sent a byte — Redis
// reachable but silent, as in a burst at boot — and every later connection
// is passed through to target. accepted counts the connections accepted.
func stallConns(t *testing.T, target string, silent int32) (addr string, accepted *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted = new(atomic.Int32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			if accepted.Add(1) <= silent {
				go io.Copy(io.Discard, c)
				continue
			}
			go func() {
				up, err := net.Dial("tcp", target)
				if err != nil {
					c.Close()
					return
				}
				t.Cleanup(func() { up.Close() })
				go io.Copy(up, c)
				io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String(), accepted
}

// ConnectRedis's boot check is retried like a store read, so it survives
// Redis staying silent on up to two fresh connections and gives up on the
// third, after about 6.6 s (1 s + 2 s + 3 s budgets plus jitter), with the
// same error observed in production: a per-attempt expiry surfaces
// as "read tcp …: i/o timeout", not as a context error. The lower bounds are
// the attempt budgets; the upper bounds only leave room for a loaded machine.
func TestConnectRedisSilentConns(t *testing.T) {
	for _, tc := range []struct {
		silent   int32
		ok       bool
		accepted int32
		min, max time.Duration
	}{
		{silent: 1, ok: true, accepted: 2, min: time.Second, max: 2500 * time.Millisecond},
		{silent: 2, ok: true, accepted: 3, min: 3 * time.Second, max: 5 * time.Second},
		{silent: 3, ok: false, accepted: 3, min: 6 * time.Second, max: 9 * time.Second},
	} {
		t.Run(fmt.Sprintf("silent=%d", tc.silent), func(t *testing.T) {
			t.Parallel()
			mr := miniredis.RunT(t)
			addr, accepted := stallConns(t, mr.Addr(), tc.silent)
			start := time.Now()
			c, err := ConnectRedis("redis://" + addr)
			took := time.Since(start)
			if c != nil {
				defer c.Close()
			}
			t.Logf("took %v, %d connections, err %v", took, accepted.Load(), err)
			if tc.ok && err != nil {
				t.Fatalf("ConnectRedis failed after %v: %v", took, err)
			}
			var netErr net.Error
			if !tc.ok && (err == nil || !errors.As(err, &netErr) || !netErr.Timeout() || !strings.Contains(err.Error(), "read tcp")) {
				t.Fatalf("ConnectRedis = %v after %v; want a read i/o timeout", err, took)
			}
			if n := accepted.Load(); n != tc.accepted {
				t.Errorf("%d connections accepted, want %d", n, tc.accepted)
			}
			if took < tc.min || took > tc.max {
				t.Errorf("took %v, want %v–%v", took, tc.min, tc.max)
			}
		})
	}
}

func TestRedisRenameDevicePushEndpointPreserved(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	reg := s.(PushRegistry)
	claimer := s.(LiveStartClaimer)

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	dev, err := s.AddDevice(room.ID, newKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}
	fp := dev.Fingerprint()
	if err := reg.PutPushEndpoint(PushEndpoint{
		FP: fp, RoomID: room.ID, Platform: "ios", Env: "prod",
		Token: "deadbeef", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := claimer.ClaimLiveStart(fp, "start-tok", time.Minute); err != nil || !ok {
		t.Fatalf("ClaimLiveStart = (%v, %v)", ok, err)
	}

	updated, err := s.RenameDevice(room.ID, dev.Name, "iphone-renamed")
	if err != nil {
		t.Fatalf("RenameDevice: %v", err)
	}
	if updated.Name != "iphone-renamed" {
		t.Fatalf("updated = %+v, want iphone-renamed", updated)
	}
	if !mr.Exists(redisPushKey(fp)) || !mr.Exists(redisLiveStartKey(fp)) {
		t.Fatal("rename of device removed push/live-start keys")
	}
	if _, ok, err := reg.GetPushEndpoint(fp); err != nil || !ok {
		t.Fatalf("GetPushEndpoint after rename = (%v, %v), want (true, nil)", ok, err)
	}
}

// Dual-presence key index on Redis: tunn:key:<key> remains set until the key
// is removed from both Devices and Nodes.
func TestRedisDualPresenceKeyIndex(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	testDualPresenceKeyIndex(t, s, func(key string) (string, bool) {
		if !mr.Exists(redisKeyKey(key)) {
			return "", false
		}
		id, err := mr.Get(redisKeyKey(key))
		if err != nil {
			t.Fatalf("mr.Get(%s): %v", redisKeyKey(key), err)
		}
		return id, true
	})
}

func TestRedisCloseRoomTombstoneAndReload(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	owner := newKey(t)
	room, err := s.CreateRoom(owner)
	if err != nil {
		t.Fatal(err)
	}
	closedID := room.ID

	if _, err := s.CloseRoom(closedID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseRoom(closedID); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("second CloseRoom = %v, want ErrNoRoom", err)
	}
	if _, ok, err := s.Room(closedID); err != nil || ok {
		t.Fatalf("Room(closed) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := s.Lookup(owner); err != nil || ok {
		t.Fatalf("Lookup(owner) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := s.AddNode(closedID, newKey(t), "box"); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("AddNode(closed) = %v, want ErrNoRoom", err)
	}

	// Fresh Redis client sees the tombstone and refuses to reuse closedID.
	s2 := openRedis(t, mr).(*Redis)
	if _, ok, err := s2.Room(closedID); err != nil || ok {
		t.Fatalf("fresh client Room(closed) = (%v, %v), want (false, nil)", ok, err)
	}
	freshID := "calm-otter-234567"
	calls := 0
	s2.roomIDGen = func() string {
		calls++
		if calls == 1 {
			return closedID
		}
		return freshID
	}
	next, err := s2.CreateRoom(owner)
	if err != nil {
		t.Fatalf("CreateRoom after close: %v", err)
	}
	if next.ID != freshID {
		t.Fatalf("CreateRoom got %q, want %q", next.ID, freshID)
	}
	if calls != 2 {
		t.Fatalf("roomIDGen called %d times, want 2", calls)
	}
}

func TestRedisCreateRoomBoundedRetries(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	rs := s.(*Redis)
	testCreateRoomBoundedRetries(t, s, func(fn func() string) { rs.roomIDGen = fn })
}

func TestRedisEnrollNodeAtRev(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	roomID := testEnrollNodeAtRev(t, s)

	// Also verify Cache embeds and updates on EnrollNode.
	r, ok, err := s.Room(roomID)
	if err != nil || !ok {
		t.Fatalf("Room: ok=%v err=%v", ok, err)
	}
	cache := NewCache(s.(*Redis))
	cache.Resync()
	k4 := newKey(t)
	if _, err := cache.EnrollNode(roomID, k4, EnrollNodeOptions{ExpectedRev: r.Rev}); err != nil {
		t.Fatalf("Cache.EnrollNode(rev %d): %v", r.Rev, err)
	}
	if _, err := cache.EnrollNode(roomID, newKey(t), EnrollNodeOptions{ExpectedRev: r.Rev}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("Cache.EnrollNode(replayed rev %d) = %v, want ErrRevMismatch", r.Rev, err)
	}
	if res, ok, err := cache.Lookup(k4); err != nil || !ok || !res.IsNode() {
		t.Fatalf("Cache.Lookup(k4) = (%+v, ok=%v, err=%v), want enrolled node", res, ok, err)
	}
	if res, _, _ := cache.Lookup(k4); res.Node.Restricted {
		t.Fatalf("Cache.EnrollNode set Restricted=true, want false")
	}

	// Verify named EnrollNode through Cache.
	r, _, err = cache.Room(roomID)
	if err != nil {
		t.Fatal(err)
	}
	k5 := newKey(t)
	n5, err := cache.EnrollNode(roomID, k5, EnrollNodeOptions{ExpectedRev: r.Rev, Name: "rig-redis"})
	if err != nil || n5.Node.Name != "rig-redis" {
		t.Fatalf("Cache.EnrollNode(named) = (%+v, %v), want rig-redis", n5, err)
	}
	if _, err := cache.EnrollNode(roomID, newKey(t), EnrollNodeOptions{Name: "rig-redis"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("Cache.EnrollNode(taken) = %v, want ErrNameTaken", err)
	}
	if _, err := cache.EnrollNode(roomID, newKey(t), EnrollNodeOptions{Name: "BadName"}); !errors.Is(err, ErrBadName) {
		t.Fatalf("Cache.EnrollNode(bad) = %v, want ErrBadName", err)
	}
}

func TestRedisEnrollNodeAtRevRestricted(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	roomID := testEnrollNodeAtRevRestricted(t, s)

	// Cache embeds and persists Restricted=true on EnrollNode.
	cache := NewCache(s.(*Redis))
	cache.Resync()
	kCached := newKey(t)
	rNow, _, _ := cache.Room(roomID)
	cnd, err := cache.EnrollNode(roomID, kCached, EnrollNodeOptions{ExpectedRev: rNow.Rev, Restricted: true})
	if err != nil {
		t.Fatalf("Cache.EnrollNode(restricted=true): %v", err)
	}
	if !cnd.Node.Restricted {
		t.Fatalf("Cache.EnrollNode returned Restricted=false, want true")
	}
	if res, ok, err := cache.Lookup(kCached); err != nil || !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("Cache.Lookup(kCached) = (%+v, ok=%v, err=%v), want Restricted=true", res, ok, err)
	}
}

func TestRedisEnrollDoorSuffixAndUpstream(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	testEnrollDoorSuffixAndUpstream(t, s, func() Store { return openRedis(t, mr) })
}

func TestRedisRotateNodeKeyAndIndex(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	testRotateNodeKey(t, s)

	// Explicit Redis key-index assertions for dual Device+Node vs Node-only rotation,
	// plus store.Cache live-read consistency.
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewCache(NewRedis(client, "edge-1"))
	cache.Resync()

	devKey := newKey(t)
	room, err := cache.CreateRoomWithName(devKey, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.EnrollNode(room.ID, devKey, EnrollNodeOptions{Name: "laptop", Restricted: true}); err != nil {
		t.Fatal(err)
	}

	// Rotate dual Device+Node key -> newKey1: old devKey index MUST be preserved in Redis.
	newKey1 := newKey(t)
	if _, err := cache.RotateNodeKey(room.ID, devKey, newKey1); err != nil {
		t.Fatalf("RotateNodeKey(dual): %v", err)
	}
	if got, err := mr.Get(redisKeyKey(devKey)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<devKey> = (%q, %v), want %q (must stay indexed for Device)", got, err, room.ID)
	}
	if got, err := mr.Get(redisKeyKey(newKey1)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<newKey1> = (%q, %v), want %q", got, err, room.ID)
	}
	if lr, ok, err := cache.Lookup(devKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("Cache.Lookup(devKey) = (%+v, %v, %v), want Device-only", lr, ok, err)
	}
	if lr, ok, err := cache.Lookup(newKey1); err != nil || !ok || lr.IsDevice() || !lr.IsNode() {
		t.Fatalf("Cache.Lookup(newKey1) = (%+v, %v, %v), want Node-only", lr, ok, err)
	}

	// Rotate Node-only key newKey1 -> newKey2: old newKey1 index MUST be deleted from Redis.
	newKey2 := newECDSAKey(t)
	if _, err := cache.RotateNodeKey(room.ID, newKey1, newKey2); err != nil {
		t.Fatalf("RotateNodeKey(node-only): %v", err)
	}
	if mr.Exists(redisKeyKey(newKey1)) {
		t.Fatalf("tunn:key:<newKey1> still exists after node-only rotation")
	}
	if got, err := mr.Get(redisKeyKey(newKey2)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<newKey2> = (%q, %v), want %q", got, err, room.ID)
	}
	if lr, ok, err := cache.Lookup(newKey1); err != nil || ok {
		t.Fatalf("Cache.Lookup(released newKey1) = (%+v, %v, %v), want miss", lr, ok, err)
	}
	if lr, ok, err := cache.Lookup(newKey2); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != newKey1 {
		t.Fatalf("Cache.Lookup(newKey2) = (%+v, %v, %v), want HostKey=%q", lr, ok, err, newKey1)
	}
}

func TestRedisEnrollNodeHostKey(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	testEnrollNodeHostKey(t, s)
}

func TestRedisEnrollNodeRotateMatchingHostKeyAndIndex(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	testEnrollNodeRotateMatchingHostKey(t, s)

	// Explicit Redis tunn:key:* and store.Cache live-read assertions for both
	// dual Device+Node and Node-only in-place HostKey rotation.
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewCache(NewRedis(client, "edge-1"))
	cache.Resync()

	dualKey := newKey(t)
	room, err := cache.CreateRoomWithName(dualKey, "workstation-a")
	if err != nil {
		t.Fatal(err)
	}
	hostKeyA := newKey(t)
	if _, err := cache.EnrollNode(room.ID, dualKey, EnrollNodeOptions{
		Name:       "workstation-a",
		HostKey:    hostKeyA,
		Restricted: false,
	}); err != nil {
		t.Fatal(err)
	}

	// Rotate dual Device+Node key via matching HostKey: tunn:key:<dualKey> stays indexed.
	r1, _, _ := cache.Room(room.ID)
	rotDual, err := cache.EnrollNode(room.ID, hostKeyA, EnrollNodeOptions{
		ExpectedRev:           r1.Rev,
		HostKey:               hostKeyA,
		Restricted:            true,
		RotateMatchingHostKey: true,
	})
	if err != nil || rotDual.RotatedFrom != dualKey || rotDual.Node.Restricted || rotDual.Node.Name != "workstation-a" {
		t.Fatalf("Cache.EnrollNode(rotate dual) = (%+v, %v)", rotDual, err)
	}
	if got, err := mr.Get(redisKeyKey(dualKey)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<dualKey> = (%q, %v), want %q", got, err, room.ID)
	}
	if got, err := mr.Get(redisKeyKey(hostKeyA)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<hostKeyA> = (%q, %v), want %q", got, err, room.ID)
	}
	if lr, ok, err := cache.Lookup(dualKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("Cache.Lookup(dualKey) = (%+v, %v, %v), want Device-only", lr, ok, err)
	}
	if lr, ok, err := cache.Lookup(hostKeyA); err != nil || !ok || lr.IsDevice() || !lr.IsNode() || lr.Node.Name != "workstation-a" {
		t.Fatalf("Cache.Lookup(hostKeyA) = (%+v, %v, %v), want Node-only workstation-a", lr, ok, err)
	}

	// Rotate Node-only key via matching HostKey: old tunn:key:<oldNodeKey> MUST be deleted.
	oldNodeKey := newKey(t)
	hostKeyB := newKey(t)
	if _, err := cache.EnrollNode(room.ID, oldNodeKey, EnrollNodeOptions{
		Name:       "workstation-b",
		HostKey:    hostKeyB,
		Restricted: false,
	}); err != nil {
		t.Fatal(err)
	}
	r2, _, _ := cache.Room(room.ID)
	rotNode, err := cache.EnrollNode(room.ID, hostKeyB, EnrollNodeOptions{
		ExpectedRev:           r2.Rev,
		Name:                  "workstation-b-renamed",
		HostKey:               hostKeyB,
		Restricted:            true,
		RotateMatchingHostKey: true,
	})
	if err != nil || rotNode.RotatedFrom != oldNodeKey || rotNode.Node.Name != "workstation-b-renamed" || rotNode.Node.Restricted {
		t.Fatalf("Cache.EnrollNode(rotate node-only) = (%+v, %v)", rotNode, err)
	}
	if mr.Exists(redisKeyKey(oldNodeKey)) {
		t.Fatalf("tunn:key:<oldNodeKey> still exists after node-only HostKey rotation")
	}
	if got, err := mr.Get(redisKeyKey(hostKeyB)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<hostKeyB> = (%q, %v), want %q", got, err, room.ID)
	}
	if lr, ok, err := cache.Lookup(oldNodeKey); err != nil || ok {
		t.Fatalf("Cache.Lookup(oldNodeKey) = (%+v, %v, %v), want miss", lr, ok, err)
	}
	if lr, ok, err := cache.Lookup(hostKeyB); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "workstation-b-renamed" {
		t.Fatalf("Cache.Lookup(hostKeyB) = (%+v, %v, %v), want workstation-b-renamed", lr, ok, err)
	}
}

func TestRedisNodeExpiryFilterReEnrollAndPrune(t *testing.T) {
	t.Parallel()
	mr, raw := newRedis(t)
	s := raw.(*Redis)
	var clockMu sync.Mutex
	now := time.Now().UTC()
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	admin := newKey(t)
	dualKey := newKey(t)
	ephKey := newKey(t)

	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDevice(room.ID, dualKey, "laptop"); err != nil {
		t.Fatal(err)
	}

	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	if _, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
		Name:      "ci-1",
		ExpiresAt: &past,
	}); err != nil {
		t.Fatal(err)
	}

	// Read-time filtering hides expired node even while key index still exists.
	if !mr.Exists(redisKeyKey(ephKey)) {
		t.Fatal("expected tunn:key:<ephKey> to exist before prune")
	}
	if res, ok, err := s.Lookup(ephKey); err != nil || ok {
		t.Fatalf("Redis.Lookup(expired) = (%+v, %v, %v), want miss", res, ok, err)
	}
	rSnap, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Redis.Room: (%v, %v)", ok, err)
	}
	if _, found := rSnap.Node("ci-1"); found {
		t.Fatalf("Redis.Room exposed expired node: %+v", rSnap.Nodes)
	}

	// Same-room re-enroll of expired ephKey must NOT delete tunn:key:<ephKey>.
	reRes, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
		Name:      "ci-1",
		ExpiresAt: &future,
	})
	if err != nil {
		t.Fatalf("Redis same-room re-enroll expired key: %v", err)
	}
	if reRes.Node.ExpiresAt == nil || !reRes.Node.ExpiresAt.Equal(future) {
		t.Fatalf("re-enrolled ExpiresAt = %v, want %v", reRes.Node.ExpiresAt, future)
	}
	if got, err := mr.Get(redisKeyKey(ephKey)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<ephKey> after re-enroll = (%q, %v), want %q", got, err, room.ID)
	}
	if res, ok, err := s.Lookup(ephKey); err != nil || !ok || !res.IsNode() || res.Node.Name != "ci-1" {
		t.Fatalf("Redis.Lookup(re-enrolled) = (%+v, %v, %v)", res, ok, err)
	}

	// PruneExpiredNodes releases non-device expired key, preserves dual-role device key,
	// and is idempotent.
	shortTTL := now.Add(time.Minute)
	if _, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
		Name:      "ci-1",
		ExpiresAt: &shortTTL,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollNode(room.ID, dualKey, EnrollNodeOptions{
		Name:      "laptop",
		ExpiresAt: &shortTTL,
	}); err != nil {
		t.Fatal(err)
	}
	clockMu.Lock()
	now = shortTTL.Add(time.Second)
	clockMu.Unlock()

	// Dual-role key returns Device with Node == nil before prune.
	dualRes, dualOK, err := s.Lookup(dualKey)
	if err != nil || !dualOK || !dualRes.IsDevice() || dualRes.IsNode() {
		t.Fatalf("Redis.Lookup(dual expired) = (%+v, %v, %v), want Device-only", dualRes, dualOK, err)
	}

	rPre, _, _ := s.Room(room.ID)
	pruned, err := s.PruneExpiredNodes(room.ID)
	if err != nil || len(pruned) != 2 {
		t.Fatalf("Redis.PruneExpiredNodes = (%+v, %v), want 2", pruned, err)
	}
	if mr.Exists(redisKeyKey(ephKey)) {
		t.Fatal("tunn:key:<ephKey> still exists after prune")
	}
	if got, err := mr.Get(redisKeyKey(dualKey)); err != nil || got != room.ID {
		t.Fatalf("tunn:key:<dualKey> after prune = (%q, %v), want %q", got, err, room.ID)
	}
	rPost, _, _ := s.Room(room.ID)
	if rPost.Rev != rPre.Rev+1 {
		t.Fatalf("Rev after prune = %d, want %d", rPost.Rev, rPre.Rev+1)
	}

	// Second prune is a no-op and does not bump Rev.
	pruned2, err := s.PruneExpiredNodes(room.ID)
	if err != nil || len(pruned2) != 0 {
		t.Fatalf("second Redis.PruneExpiredNodes = (%+v, %v), want empty", pruned2, err)
	}
	rPost2, _, _ := s.Room(room.ID)
	if rPost2.Rev != rPost.Rev {
		t.Fatalf("second prune bumped Rev from %d to %d", rPost.Rev, rPost2.Rev)
	}
}

func TestRedisForeignExpiredNodePruneOnCreateAndCrossRoomMutations(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rec := &cmdRecorder{}
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	c.AddHook(rec)
	s := NewRedis(c, "edge-1")

	var clockMu sync.Mutex
	now := time.Now().UTC()
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	adminA := newKey(t)
	adminB := newKey(t)
	roomA, err := s.CreateRoom(adminA)
	if err != nil {
		t.Fatal(err)
	}
	roomB, err := s.CreateRoom(adminB)
	if err != nil {
		t.Fatal(err)
	}
	rotOldKey := newKey(t)
	if _, err := s.AddNode(roomB.ID, rotOldKey, "box-b"); err != nil {
		t.Fatal(err)
	}

	kCreate := newKey(t)
	kAddNode := newKey(t)
	kAddNodeOpts := newKey(t)
	kEnrollNode := newKey(t)
	kAddDev := newKey(t)
	kEnrollDev := newKey(t)
	kRotate := newKey(t)
	kDual := newKey(t)
	kLive := newKey(t)
	kFast := newKey(t)

	if _, err := s.AddDevice(roomA.ID, kDual, "dual-dev"); err != nil {
		t.Fatal(err)
	}

	enrollExpiredInA := func(key, name string) uint64 {
		t.Helper()
		exp := s.nowTime().Add(time.Minute)
		if _, err := s.EnrollNode(roomA.ID, key, EnrollNodeOptions{
			Name:      name,
			ExpiresAt: &exp,
		}); err != nil {
			t.Fatalf("enrollExpiredInA(%s): %v", name, err)
		}
		rA, _, _ := s.Room(roomA.ID)
		advance(2 * time.Minute)
		return rA.Rev
	}

	// Enroll live node and dual-role node in room A.
	longExp := s.nowTime().Add(24 * time.Hour)
	if _, err := s.EnrollNode(roomA.ID, kLive, EnrollNodeOptions{Name: "live-node", ExpiresAt: &longExp}); err != nil {
		t.Fatal(err)
	}
	dualExp := s.nowTime().Add(time.Minute)
	if _, err := s.EnrollNode(roomA.ID, kDual, EnrollNodeOptions{Name: "dual-dev", ExpiresAt: &dualExp}); err != nil {
		t.Fatal(err)
	}
	advance(2 * time.Minute)

	// 1. Non-collision fast path does zero reads of room A.
	rec.take()
	if _, err := s.AddNode(roomB.ID, kFast, "fast-node"); err != nil {
		t.Fatalf("AddNode(fast): %v", err)
	}
	for _, cmd := range rec.take() {
		if strings.Contains(cmd, roomA.ID) {
			t.Fatalf("non-collision fast path touched roomA: %q", cmd)
		}
	}

	// 2. Dual-role key (device + expired node in room A) MUST still fail with ErrRoomCreated / ErrKeyTaken
	// and MUST preserve tunn:key:<kDual> -> roomA.
	if _, err := s.CreateRoomWithName(kDual, "steal-dual"); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("CreateRoomWithName(dual) = %v, want ErrRoomCreated", err)
	}
	if _, err := s.AddNode(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddNode(dual) = %v, want ErrKeyTaken", err)
	}
	if _, err := s.EnrollNode(roomB.ID, kDual, EnrollNodeOptions{Name: "steal-dual"}); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("EnrollNode(dual) = %v, want ErrKeyTaken", err)
	}
	if _, err := s.AddDevice(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddDevice(dual) = %v, want ErrKeyTaken", err)
	}
	if _, err := s.EnrollDevice(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("EnrollDevice(dual) = %v, want ErrKeyTaken", err)
	}
	if _, err := s.RotateNodeKey(roomB.ID, rotOldKey, kDual); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("RotateNodeKey(dual) = %v, want ErrKeyTaken", err)
	}
	if got, err := mr.Get(redisKeyKey(kDual)); err != nil || got != roomA.ID {
		t.Fatalf("tunn:key:<kDual> = (%q, %v), want %q", got, err, roomA.ID)
	}
	if res, ok, err := s.Lookup(kDual); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsDevice() {
		t.Fatalf("Lookup(kDual) = (%+v, %v, %v)", res, ok, err)
	}

	// 3. Non-expired node in room A fails immediately with at most 1 prune read of room A and no writes.
	rABeforeLive, _, _ := s.Room(roomA.ID)
	rec.take()
	if _, err := s.CreateRoomWithName(kLive, "steal-live"); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("CreateRoomWithName(live) = %v, want ErrRoomCreated", err)
	}
	var roomAGets, roomASets int
	for _, cmd := range rec.take() {
		if cmd == "get "+redisRoomKey(roomA.ID) {
			roomAGets++
		}
		if cmd == "set "+redisRoomKey(roomA.ID) {
			roomASets++
		}
	}
	if roomAGets != 1 || roomASets != 0 {
		t.Fatalf("CreateRoomWithName(live) roomA gets=%d sets=%d, want 1/0", roomAGets, roomASets)
	}
	rec.take()
	if _, err := s.AddNode(roomB.ID, kLive, "steal-live"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddNode(live) = %v, want ErrKeyTaken", err)
	}
	roomAGets, roomASets = 0, 0
	for _, cmd := range rec.take() {
		if cmd == "get "+redisRoomKey(roomA.ID) {
			roomAGets++
		}
		if cmd == "set "+redisRoomKey(roomA.ID) {
			roomASets++
		}
	}
	if roomAGets != 1 || roomASets != 0 {
		t.Fatalf("AddNode(live) roomA gets=%d sets=%d, want 1/0", roomAGets, roomASets)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != rABeforeLive.Rev {
		t.Fatalf("live collision bumped roomA.Rev from %d to %d", rABeforeLive.Rev, rA.Rev)
	}

	// 4. Non-ErrKeyTaken errors in room B do not prune room A.
	revA := enrollExpiredInA(kCreate, "eph-create")
	if _, err := s.EnrollNode(roomB.ID, kCreate, EnrollNodeOptions{ExpectedRev: 999, Name: "rev-fail"}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("EnrollNode(rev mismatch) = %v, want ErrRevMismatch", err)
	}
	if _, err := s.RotateNodeKey(roomB.ID, newKey(t), kCreate); !errors.Is(err, ErrNoMember) {
		t.Fatalf("RotateNodeKey(missing old) = %v, want ErrNoMember", err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA {
		t.Fatalf("non-ErrKeyTaken failure bumped roomA.Rev from %d to %d", revA, rA.Rev)
	}

	// 5. CreateRoomWithName on expired ephemeral node in room A succeeds and updates room A.
	roomC, err := s.CreateRoomWithName(kCreate, "fresh-dev")
	if err != nil {
		t.Fatalf("CreateRoomWithName(expired): %v", err)
	}
	if roomC.Rev != 1 {
		t.Fatalf("roomC.Rev = %d, want 1", roomC.Rev)
	}
	if got, err := mr.Get(redisKeyKey(kCreate)); err != nil || got != roomC.ID {
		t.Fatalf("tunn:key:<kCreate> = (%q, %v), want %q", got, err, roomC.ID)
	}
	if res, ok, err := s.Lookup(kCreate); err != nil || !ok || res.Room.ID != roomC.ID || !res.IsDevice() || res.Device.Name != "fresh-dev" {
		t.Fatalf("Lookup(kCreate) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after CreateRoomWithName = %d, want %d", rA.Rev, revA+1)
	}

	// 6. Cross-room mutations (room A -> room B): AddNode, AddNodeWithOptions, EnrollNode, AddDevice, EnrollDevice, RotateNodeKey.
	revA = enrollExpiredInA(kAddNode, "eph-addnode")
	if _, err := s.AddNode(roomB.ID, kAddNode, "moved-addnode"); err != nil {
		t.Fatalf("AddNode(expired foreign): %v", err)
	}
	if got, err := mr.Get(redisKeyKey(kAddNode)); err != nil || got != roomB.ID {
		t.Fatalf("tunn:key:<kAddNode> = (%q, %v), want %q", got, err, roomB.ID)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after AddNode = %d, want %d", rA.Rev, revA+1)
	}

	revA = enrollExpiredInA(kAddNodeOpts, "eph-addnode-opts")
	if _, err := s.AddNodeWithOptions(roomB.ID, kAddNodeOpts, AddNodeOptions{Name: "moved-opts", Restricted: true}); err != nil {
		t.Fatalf("AddNodeWithOptions(expired foreign): %v", err)
	}
	if res, ok, err := s.Lookup(kAddNodeOpts); err != nil || !ok || res.Room.ID != roomB.ID || !res.Node.Restricted {
		t.Fatalf("Lookup(kAddNodeOpts) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after AddNodeWithOptions = %d, want %d", rA.Rev, revA+1)
	}

	revA = enrollExpiredInA(kEnrollNode, "eph-enrollnode")
	rBSnap, _, _ := s.Room(roomB.ID)
	if _, err := s.EnrollNode(roomB.ID, kEnrollNode, EnrollNodeOptions{Name: "moved-enrollnode", ExpectedRev: rBSnap.Rev}); err != nil {
		t.Fatalf("EnrollNode(expired foreign): %v", err)
	}
	if res, ok, err := s.Lookup(kEnrollNode); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() {
		t.Fatalf("Lookup(kEnrollNode) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after EnrollNode = %d, want %d", rA.Rev, revA+1)
	}

	revA = enrollExpiredInA(kAddDev, "eph-adddev")
	if _, err := s.AddDevice(roomB.ID, kAddDev, "moved-adddev"); err != nil {
		t.Fatalf("AddDevice(expired foreign): %v", err)
	}
	if res, ok, err := s.Lookup(kAddDev); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsDevice() {
		t.Fatalf("Lookup(kAddDev) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after AddDevice = %d, want %d", rA.Rev, revA+1)
	}

	revA = enrollExpiredInA(kEnrollDev, "eph-enrolldev")
	if _, err := s.EnrollDevice(roomB.ID, kEnrollDev, "moved-enrolldev"); err != nil {
		t.Fatalf("EnrollDevice(expired foreign): %v", err)
	}
	if res, ok, err := s.Lookup(kEnrollDev); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsDevice() {
		t.Fatalf("Lookup(kEnrollDev) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after EnrollDevice = %d, want %d", rA.Rev, revA+1)
	}

	revA = enrollExpiredInA(kRotate, "eph-rotate")
	if _, err := s.RotateNodeKey(roomB.ID, rotOldKey, kRotate); err != nil {
		t.Fatalf("RotateNodeKey(expired foreign): %v", err)
	}
	if res, ok, err := s.Lookup(kRotate); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() || res.Node.Name != "box-b" {
		t.Fatalf("Lookup(kRotate) = (%+v, %v, %v)", res, ok, err)
	}
	if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
		t.Fatalf("roomA.Rev after RotateNodeKey = %d, want %d", rA.Rev, revA+1)
	}

	// 7. Bounded 1 attempt per owner: even a dangling tunn:key:<k> pointing to a missing
	// room or to roomA (without listing k) must not spin and must return ErrRoomCreated / ErrKeyTaken.
	kDanglingMissing := newKey(t)
	_ = mr.Set(redisKeyKey(kDanglingMissing), "ghost-room")
	rec.take()
	if _, err := s.CreateRoomWithName(kDanglingMissing, "ghost"); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("CreateRoomWithName(dangling missing) = %v, want ErrRoomCreated", err)
	}
	var ghostGets int
	for _, cmd := range rec.take() {
		if cmd == "get "+redisRoomKey("ghost-room") {
			ghostGets++
		}
	}
	if ghostGets != 1 {
		t.Fatalf("CreateRoomWithName(dangling missing) ghost-room gets = %d, want 1", ghostGets)
	}
	rec.take()
	if _, err := s.AddNode(roomB.ID, kDanglingMissing, "ghost-node"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddNode(dangling missing) = %v, want ErrKeyTaken", err)
	}
	ghostGets = 0
	for _, cmd := range rec.take() {
		if cmd == "get "+redisRoomKey("ghost-room") {
			ghostGets++
		}
	}
	if ghostGets != 1 {
		t.Fatalf("AddNode(dangling missing) ghost-room gets = %d, want 1", ghostGets)
	}
}
