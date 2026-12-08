package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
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
	r, m, _, _ := s.Lookup(admin)
	if r.ID != room.ID || m.Kind != KindSSH || m.Node || m.Name != "workstation-a" {
		t.Fatalf("creator: %+v", m)
	}
	if _, err := s.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddMember(room.ID, box+" me@box-1", "box-1", nodeOnly); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		room, key, name string
		a               Access
		want            error
	}{
		{room.ID, box, "other", nodeOnly, ErrKeyTaken},
		{room.ID, newKey(t), "box-1", nodeOnly, ErrNameTaken},
		{room.ID, newKey(t), "Bad Name", nodeOnly, ErrBadName},
		{room.ID, newKey(t), "trailing-", nodeOnly, ErrBadName},
		{room.ID, newKey(t), "x", Access{}, ErrNoAccess},
		{"no-such-room", newKey(t), "x", nodeOnly, ErrNoRoom},
	} {
		if _, err := s.AddMember(c.room, c.key, c.name, c.a); !errors.Is(err, c.want) {
			t.Errorf("AddMember(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddMember(room.ID, "not a key", "y", nodeOnly); err == nil {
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
	r, m, ok, _ := s2.Lookup(box)
	if !ok || r.ID != room.ID || m.Name != "box-1" || !m.Node || m.Kind != "" {
		t.Fatalf("reload lookup: %v %+v %+v", ok, r, m)
	}

	if _, err := s2.RemoveMember(room.ID, "workstation-a"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("removing last device: %v", err)
	}
	if _, err := s2.RemoveMember(room.ID, "nope"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("removing missing member: %v", err)
	}
	if _, err := s2.RemoveMember(room.ID, "box-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s2.Lookup(box); ok {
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
	if keys := mr.Keys(); len(keys) != 0 {
		t.Fatalf("closed room left keys: %v", keys)
	}
	if _, _, ok, _ := s2.Lookup(admin); ok {
		t.Fatal("closed room's key still found")
	}
	if _, err := s2.CreateRoom(admin); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

func TestRedisSetNote(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	room, _ := s.CreateRoom(newKey(t))
	box := newKey(t)
	s.AddMember(room.ID, box, "gpu", nodeOnly)

	m, err := s.SetNote(room.ID, "gpu", "  gpu:   training\n")
	if err != nil || m.Note != "gpu: training" {
		t.Fatalf("SetNote: %+v %v", m, err)
	}
	if _, err := s.SetNote(room.ID, "nope", "x"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	if _, err := s.SetNote("no-such-room", "gpu", "x"); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing room: %v", err)
	}
	if _, m, ok, _ := openRedis(t, mr).Lookup(box); !ok || m.Note != "gpu: training" {
		t.Fatalf("reloaded note: %+v", m)
	}
	m, _ = s.SetNote(room.ID, "gpu", strings.Repeat("é", MaxNote+10))
	if got := []rune(m.Note); len(got) != MaxNote {
		t.Fatalf("capped note has %d runes", len(got))
	}
}

func TestRedisNodes(t *testing.T)        { _, s := newRedis(t); testNodes(t, s) }
func TestRedisUpdateMember(t *testing.T) { _, s := newRedis(t); testUpdateMember(t, s) }
func TestRedisDerivedNames(t *testing.T) { _, s := newRedis(t); testDerivedNames(t, s) }

// store_test.go TestDevices on redis.
func TestRedisDevices(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	room, _ := s.CreateRoom(newKey(t))
	dk := newKey(t)
	m, err := s.AddDevice(room.ID, dk, "Chrome macOS")
	if err != nil || m.Name != "chrome-macos" || m.Kind != KindApp || m.Node || m.Label() != "app" {
		t.Fatalf("add device: %+v %v", m, err)
	}
	if again, err := s.AddDevice(room.ID, dk, "x"); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	if m2, _ := s.AddDevice(room.ID, newKey(t), "chrome-macos"); m2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v", m2)
	}
	if m, _ := s.AddDevice(room.ID, newKey(t), "!!"); m.Name != "app" {
		t.Fatalf("unnamed device: %+v", m)
	}
	// A key of another room, or a non-device of this one, is taken.
	other, _ := s.CreateRoom(newKey(t))
	if _, err := s.AddDevice(other.ID, dk, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("device of another room: %v", err)
	}
	if _, err := s.AddDevice(room.ID, room.Members[0].Key, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("a non-app key as a device: %v", err)
	}
	if m, _ := s.UpdateMember(room.ID, "chrome-macos", "laptop-chrome", Access{Kind: KindApp, Node: true}); m.Kind != KindApp || m.Node {
		t.Fatalf("update: %+v", m)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices()) != 4 || len(r.Nodes()) != 0 || len(r.DeviceKeys()) != 4 {
		t.Fatalf("room: %+v", r)
	}
	s2 := openRedis(t, mr)
	if len(s2.Warnings()) != 0 {
		t.Fatalf("warnings: %v", s2.Warnings())
	}
	if _, m, ok, _ := s2.Lookup(dk); !ok || m.Kind != KindApp || m.Name != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", m)
	}
}

// Redis down: Lookup and Room report ErrUnavailable, never "not found".
func TestRedisUnavailable(t *testing.T) {
	mr, s := newRedis(t)
	admin := newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	mr.Close()
	if _, _, ok, err := s.Lookup(admin); ok || !errors.Is(err, ErrUnavailable) {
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

// ConnectRedis reaps idle pooled connections: ConnMaxIdleTime is set to the
// short redisConnMaxIdleTime rather than go-redis's own 30-minute default, so a
// socket a NAT or firewall dropped after a few idle minutes is not handed to
// the next caller. The TCP-keepalive policy is left to go-redis's default
// dialer (a custom Dialer would mean re-implementing its TLS branch).
func TestConnectRedisSetsConnMaxIdleTime(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	c, err := ConnectRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got := c.Options().ConnMaxIdleTime
	if got != redisConnMaxIdleTime {
		t.Fatalf("ConnMaxIdleTime = %v, want %v", got, redisConnMaxIdleTime)
	}
	if got <= 0 || got > 5*time.Minute {
		t.Fatalf("ConnMaxIdleTime = %v, want in (0, 5m]", got)
	}
}

func TestRedisUpdateMemberPushEndpointCleanup(t *testing.T) {
	t.Parallel()

	setupAppWithPush := func(t *testing.T) (*miniredis.Miniredis, Store, PushRegistry, Room, Member, string) {
		t.Helper()
		mr, s := newRedis(t)
		reg := s.(PushRegistry)
		claimer := s.(LiveStartClaimer)

		room, err := s.CreateRoom(newKey(t))
		if err != nil {
			t.Fatal(err)
		}
		mem, err := s.AddDevice(room.ID, newKey(t), "iphone")
		if err != nil {
			t.Fatal(err)
		}
		fp := mem.Fingerprint()
		if err := reg.PutPushEndpoint(PushEndpoint{
			FP: fp, RoomID: room.ID, Platform: "ios", Env: "prod",
			Token: "deadbeef", UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if ok, err := claimer.ClaimLiveStart(fp, "start-tok", time.Minute); err != nil || !ok {
			t.Fatalf("ClaimLiveStart = (%v, %v)", ok, err)
		}
		return mr, s, reg, room, mem, fp
	}

	t.Run("rename preserving KindApp keeps push endpoint", func(t *testing.T) {
		t.Parallel()
		mr, s, reg, room, mem, fp := setupAppWithPush(t)

		updated, err := s.UpdateMember(room.ID, mem.Name, "iphone-renamed", Access{Kind: KindApp})
		if err != nil {
			t.Fatalf("UpdateMember rename: %v", err)
		}
		if updated.Kind != KindApp || updated.Name != "iphone-renamed" {
			t.Fatalf("updated = %+v, want KindApp iphone-renamed", updated)
		}
		if !mr.Exists(redisPushKey(fp)) || !mr.Exists(redisLiveStartKey(fp)) {
			t.Fatal("rename of KindApp member removed push/live-start keys")
		}
		if _, ok, err := reg.GetPushEndpoint(fp); err != nil || !ok {
			t.Fatalf("GetPushEndpoint after rename = (%v, %v), want (true, nil)", ok, err)
		}
	})

	for _, tc := range []struct {
		name   string
		access Access
	}{
		{name: "KindApp to KindSSH", access: Access{Kind: KindSSH}},
		{name: "KindApp to node-only", access: Access{Node: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mr, s, reg, room, mem, fp := setupAppWithPush(t)

			updated, err := s.UpdateMember(room.ID, mem.Name, mem.Name, tc.access)
			if err != nil {
				t.Fatalf("UpdateMember(%+v): %v", tc.access, err)
			}
			if updated.Kind == KindApp {
				t.Fatalf("updated.Kind = %q, expected non-app", updated.Kind)
			}
			if mr.Exists(redisPushKey(fp)) {
				t.Fatalf("%s still exists after UpdateMember", redisPushKey(fp))
			}
			if mr.Exists(redisLiveStartKey(fp)) {
				t.Fatalf("%s still exists after UpdateMember", redisLiveStartKey(fp))
			}
			if _, ok, err := reg.GetPushEndpoint(fp); err != nil || ok {
				t.Fatalf("GetPushEndpoint after retype = (%v, %v), want (false, nil)", ok, err)
			}
		})
	}
}
