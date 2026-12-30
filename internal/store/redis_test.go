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
	room, _ := s.CreateRoom(newKey(t))
	dk := newKey(t)
	d, err := s.EnrollDevice(room.ID, dk, "Chrome macOS")
	if err != nil || d.Name != "chrome-macos" || d.Label() != "device" {
		t.Fatalf("enroll device: %+v %v", d, err)
	}
	if again, err := s.EnrollDevice(room.ID, dk, "x"); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-enroll: %+v %v", again, err)
	}
	if d2, _ := s.EnrollDevice(room.ID, newKey(t), "chrome-macos"); d2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v", d2)
	}
	if d, _ := s.EnrollDevice(room.ID, newKey(t), "!!"); d.Name != "device" {
		t.Fatalf("unnamed device: %+v", d)
	}
	// A key of another room is taken; re-enrolling an existing device of this
	// room is idempotent; explicit AddDevice on an existing device is ErrKeyTaken.
	other, _ := s.CreateRoom(newKey(t))
	if _, err := s.EnrollDevice(other.ID, dk, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("device of another room: %v", err)
	}
	if _, err := s.AddDevice(room.ID, room.Devices[0].Key, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("existing device key via AddDevice: %v", err)
	}
	if d, err := s.RenameDevice(room.ID, "chrome-macos", "laptop-chrome"); err != nil || d.Name != "laptop-chrome" {
		t.Fatalf("rename: %+v %v", d, err)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices) != 4 || len(r.Nodes) != 0 {
		t.Fatalf("room: %+v", r)
	}
	s2 := openRedis(t, mr)
	if len(s2.Warnings()) != 0 {
		t.Fatalf("warnings: %v", s2.Warnings())
	}
	if res, ok, _ := s2.Lookup(dk); !ok || !res.IsDevice() || res.Name() != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", res)
	}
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
	admin, dual := newKey(t), newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDevice(room.ID, dual, "workstation"); err != nil {
		t.Fatalf("AddDevice: %v", err)
	}
	if _, err := s.AddNode(room.ID, dual, ""); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	res, ok, err := s.Lookup(dual)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() {
		t.Fatalf("Lookup(dual) = (%+v, %v, %v)", res, ok, err)
	}

	if _, err := s.RemoveDevice(room.ID, "workstation"); err != nil {
		t.Fatalf("RemoveDevice: %v", err)
	}
	res, ok, err = s.Lookup(dual)
	if err != nil || !ok || res.IsDevice() || !res.IsNode() {
		t.Fatalf("Lookup after RemoveDevice = (%+v, %v, %v)", res, ok, err)
	}
	if id, err := mr.Get(redisKeyKey(dual)); err != nil || id != room.ID {
		t.Fatalf("tunn:key after RemoveDevice = (%q, %v), want %q", id, err, room.ID)
	}

	if _, err := s.RemoveNode(room.ID, "workstation"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if _, ok, err := s.Lookup(dual); err != nil || ok {
		t.Fatalf("Lookup after RemoveNode = (%v, %v), want (false, nil)", ok, err)
	}
	if mr.Exists(redisKeyKey(dual)) {
		t.Fatal("tunn:key still exists after removal from both lists")
	}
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
	existing, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Exhausted against an active room ID.
	attempts := 0
	rs.roomIDGen = func() string {
		attempts++
		return existing.ID
	}
	if _, err := s.CreateRoom(newKey(t)); err == nil {
		t.Fatal("CreateRoom succeeded despite always colliding with active room")
	}
	if attempts != maxRoomIDAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxRoomIDAttempts)
	}

	// Exhausted against a tombstoned room ID.
	if _, err := s.CloseRoom(existing.ID); err != nil {
		t.Fatal(err)
	}
	attempts = 0
	if _, err := s.CreateRoom(newKey(t)); err == nil {
		t.Fatal("CreateRoom succeeded despite always colliding with closed room")
	}
	if attempts != maxRoomIDAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxRoomIDAttempts)
	}
}

func TestRedisEnrollNodeAtRev(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if room.Rev == 0 {
		t.Fatalf("new room Rev = 0, want > 0")
	}

	k1 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{ExpectedRev: room.Rev}); err != nil {
		t.Fatalf("EnrollNode(matching rev %d): %v", room.Rev, err)
	}

	// Replaying the same expectedRev must fail with ErrRevMismatch.
	k2 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{ExpectedRev: room.Rev}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("EnrollNode(replayed rev %d) = %v, want ErrRevMismatch", room.Rev, err)
	}
	if _, ok, err := s.Lookup(k2); err != nil || ok {
		t.Fatalf("replayed key Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}

	// expectedRev == 0 allows multiple enrollments regardless of current Rev.
	if _, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{}); err != nil {
		t.Fatalf("EnrollNode(rev=0, k2): %v", err)
	}
	k3 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k3, EnrollNodeOptions{}); err != nil {
		t.Fatalf("EnrollNode(rev=0, k3): %v", err)
	}
	r, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room: ok=%v err=%v", ok, err)
	}
	if len(r.Nodes) != 3 {
		t.Fatalf("room nodes = %d, want 3", len(r.Nodes))
	}

	// Also verify Cache embeds and updates on EnrollNode.
	cache := NewCache(s.(*Redis))
	cache.Resync()
	k4 := newKey(t)
	if _, err := cache.EnrollNode(room.ID, k4, EnrollNodeOptions{ExpectedRev: r.Rev}); err != nil {
		t.Fatalf("Cache.EnrollNode(rev %d): %v", r.Rev, err)
	}
	if _, err := cache.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{ExpectedRev: r.Rev}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("Cache.EnrollNode(replayed rev %d) = %v, want ErrRevMismatch", r.Rev, err)
	}
	if res, ok, err := cache.Lookup(k4); err != nil || !ok || !res.IsNode() {
		t.Fatalf("Cache.Lookup(k4) = (%+v, ok=%v, err=%v), want enrolled node", res, ok, err)
	}
	if res, _, _ := cache.Lookup(k4); res.Node.Restricted {
		t.Fatalf("Cache.EnrollNode set Restricted=true, want false")
	}

	// Verify named EnrollNode through Cache.
	r, _, err = cache.Room(room.ID)
	if err != nil {
		t.Fatal(err)
	}
	k5 := newKey(t)
	n5, err := cache.EnrollNode(room.ID, k5, EnrollNodeOptions{ExpectedRev: r.Rev, Name: "rig-redis"})
	if err != nil || n5.Node.Name != "rig-redis" {
		t.Fatalf("Cache.EnrollNode(named) = (%+v, %v), want rig-redis", n5, err)
	}
	if _, err := cache.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "rig-redis"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("Cache.EnrollNode(taken) = %v, want ErrNameTaken", err)
	}
	if _, err := cache.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "BadName"}); !errors.Is(err, ErrBadName) {
		t.Fatalf("Cache.EnrollNode(bad) = %v, want ErrBadName", err)
	}
}

func TestRedisEnrollNodeAtRevRestricted(t *testing.T) {
	t.Parallel()
	_, s := newRedis(t)
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Newly enrolled restricted node has Restricted=true.
	kRestricted := newKey(t)
	nd, err := s.EnrollNode(room.ID, kRestricted, EnrollNodeOptions{ExpectedRev: room.Rev, Restricted: true})
	if err != nil {
		t.Fatalf("EnrollNode(restricted=true): %v", err)
	}
	if !nd.Node.Restricted {
		t.Fatalf("returned node Restricted = false, want true")
	}
	if res, ok, err := s.Lookup(kRestricted); err != nil || !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("Lookup(kRestricted) = (%+v, ok=%v, err=%v), want Restricted=true", res, ok, err)
	}

	// Idempotent re-enroll with restricted=false preserves prior Restricted=true and does not advance Rev.
	rBefore, _, _ := s.Room(room.ID)
	nd2, err := s.EnrollNode(room.ID, kRestricted, EnrollNodeOptions{})
	if err != nil {
		t.Fatalf("re-enroll kRestricted(false): %v", err)
	}
	if !nd2.Node.Restricted {
		t.Fatalf("re-enroll kRestricted(false) changed Restricted to false, want preserved true")
	}
	rAfter, _, _ := s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev {
		t.Fatalf("idempotent re-enroll advanced Rev %d -> %d", rBefore.Rev, rAfter.Rev)
	}

	// Default EnrollNode creates an unrestricted node; re-enrolling with restricted=true preserves false.
	kUnrestricted := newKey(t)
	un, err := s.EnrollNode(room.ID, kUnrestricted, EnrollNodeOptions{})
	if err != nil {
		t.Fatalf("EnrollNode: %v", err)
	}
	if un.Node.Restricted {
		t.Fatalf("EnrollNode Restricted = true, want false")
	}
	rBefore, _, _ = s.Room(room.ID)
	un2, err := s.EnrollNode(room.ID, kUnrestricted, EnrollNodeOptions{Restricted: true})
	if err != nil {
		t.Fatalf("re-enroll kUnrestricted(true): %v", err)
	}
	if un2.Node.Restricted {
		t.Fatalf("re-enroll kUnrestricted(true) changed Restricted to true, want preserved false")
	}
	rAfter, _, _ = s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev {
		t.Fatalf("idempotent re-enroll advanced Rev %d -> %d", rBefore.Rev, rAfter.Rev)
	}

	// Cache embeds and persists Restricted=true on EnrollNode.
	cache := NewCache(s.(*Redis))
	cache.Resync()
	kCached := newKey(t)
	rNow, _, _ := cache.Room(room.ID)
	cnd, err := cache.EnrollNode(room.ID, kCached, EnrollNodeOptions{ExpectedRev: rNow.Rev, Restricted: true})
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
	mr := miniredis.RunT(t)
	s, err := OpenRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	k1 := newKey(t)
	n1, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		ExpectedRev:   room.Rev,
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil || n1.Node.Name != "sb-a1b2" || !n1.Node.Restricted || n1.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("n1 = (%+v, %v), want name=sb-a1b2 restricted=true upstream=now/sb-a1b2", n1, err)
	}

	k2 := newKey(t)
	n2, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil || n2.Node.Name != "sb-a1b2-1" || !n2.Node.Restricted || n2.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("n2 = (%+v, %v), want name=sb-a1b2-1 restricted=true upstream=now/sb-a1b2", n2, err)
	}

	// Reconnect keeps original name & upstream.
	n1Again, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		Name:          "sb-a1b2",
		Restricted:    true,
		SuffixOnClash: true,
	})
	if err != nil || n1Again.Node.Name != "sb-a1b2" || n1Again.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("re-enroll k1 = (%+v, %v), want preserved name=sb-a1b2 upstream=now/sb-a1b2", n1Again, err)
	}

	// Strict door still rejects with ErrNameTaken.
	if _, err := s.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "sb-a1b2"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("EnrollNode(taken) = %v, want ErrNameTaken", err)
	}

	// Renaming via UpdateNode preserves Upstream unchanged.
	renamed, err := s.UpdateNode(room.ID, "sb-a1b2", "my-box")
	if err != nil || renamed.Name != "my-box" || renamed.Upstream != "now/sb-a1b2" {
		t.Fatalf("UpdateNode = (%+v, %v), want name=my-box upstream=now/sb-a1b2", renamed, err)
	}

	// Persisted in Redis.
	res, ok, err := s.Lookup(k1)
	if err != nil || !ok || !res.IsNode() || res.Node.Name != "my-box" || res.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("Lookup(k1) = (%+v, ok=%v, err=%v), want name=my-box upstream=now/sb-a1b2", res, ok, err)
	}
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
	mr, s := newRedis(t)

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

	past := time.Now().UTC().Add(-time.Minute)
	future := time.Now().UTC().Add(time.Hour)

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
	shortTTL := time.Now().UTC().Add(40 * time.Millisecond)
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
	time.Sleep(60 * time.Millisecond)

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
