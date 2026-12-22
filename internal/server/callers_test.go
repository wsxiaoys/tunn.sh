package server

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// testCallerSession registers a session of caller on node in room and
// reports whether it was closed.
func testCallerSession(c *callerSessions, room, caller, node string) *atomic.Bool {
	closed := &atomic.Bool{}
	c.add(room, &callerSession{caller: caller, node: node, fingerprint: "fp", close: func() { closed.Store(true) }})
	return closed
}

// A room change re-runs the admitting predicate for the room's caller
// sessions and closes exactly those it no longer admits: the caller revoked
// (a paired device included), the node revoked or demoted, or the room closed.
// A paired device reaches every node, so only its own revocation, the node's
// removal, or the room's close ends its session.
func TestCallerSessionsRecheckOnRoomChange(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	c := newCallerSessions(st)
	m.OnRoomChanged(c.recheck)

	admin, ops, gpu, peer, watcher, other := testKey(t), testKey(t), testKey(t), testKey(t), testKey(t), testKey(t)
	phone, tablet := testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, nd := range []struct{ name, key string }{
		{"gpu", gpu},
		{"peer", peer},
		{"watcher", watcher},
	} {
		if _, err := st.AddNode(room.ID, nd.key, nd.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddDevice(room.ID, ops, "ops", store.KindSSH); err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"phone": phone, "tablet": tablet} {
		if _, err := m.AddDevice(room.ID, key, name, store.KindApp); err != nil {
			t.Fatal(err)
		}
	}
	otherRoom, err := st.CreateRoom(other)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[string]*atomic.Bool{
		"admin":   testCallerSession(c, room.ID, admin, gpu),
		"ops":     testCallerSession(c, room.ID, ops, gpu),
		"peer":    testCallerSession(c, room.ID, peer, gpu),
		"watcher": testCallerSession(c, room.ID, watcher, gpu),
		"other":   testCallerSession(c, otherRoom.ID, other, gpu),
		"phone":   testCallerSession(c, room.ID, phone, gpu),
		"tablet":  testCallerSession(c, room.ID, tablet, gpu),
	}
	want := func(step string, closed ...string) {
		t.Helper()
		for name, s := range sessions {
			if wantClosed := slices.Contains(closed, name); s.Load() != wantClosed {
				t.Errorf("%s: %s closed = %v; want %v", step, name, s.Load(), wantClosed)
			}
		}
	}

	if _, err := m.SetNodeNote(room.ID, "gpu", "a note"); err != nil {
		t.Fatal(err)
	}
	want("note set")
	if err := m.RemoveNode(room.ID, "peer"); err != nil {
		t.Fatal(err)
	}
	want("caller revoked", "peer")
	if err := m.RemoveDevice(room.ID, "phone"); err != nil {
		t.Fatal(err)
	}
	want("device revoked", "peer", "phone")
	if err := m.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	want("room closed", "peer", "phone", "watcher", "ops", "admin", "tablet")
}

// unavailableStore is a store whose reads all fail, as Redis down.
type unavailableStore struct{ store.Store }

func (unavailableStore) Lookup(string) (store.LookupResult, bool, error) {
	return store.LookupResult{}, false, fmt.Errorf("%w: redis down", store.ErrUnavailable)
}

func (unavailableStore) LookupAuthoritative(string) (store.LookupResult, bool, error) {
	return store.LookupResult{}, false, fmt.Errorf("%w: redis down", store.ErrUnavailable)
}

// A re-check that cannot read the store closes nothing: an outage is no
// answer about the caller.
func TestCallerSessionsRecheckKeepsSessionsOnOutage(t *testing.T) {
	t.Parallel()
	c := newCallerSessions(unavailableStore{})
	s := testCallerSession(c, "room", testKey(t), testKey(t))
	c.recheck("room")
	c.recheck("")
	if s.Load() {
		t.Fatal("a store outage closed a live session")
	}
	if _, _, err := c.st.Lookup("k"); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("the fake store's Lookup: %v", err)
	}
}

// A session that ended is no longer re-checked.
func TestCallerSessionsRemove(t *testing.T) {
	t.Parallel()
	c := newCallerSessions(unavailableStore{})
	remove := c.add("room", &callerSession{caller: "k", node: "n", close: func() {}})
	remove()
	if len(c.rooms) != 0 {
		t.Fatalf("registry after remove: %v", c.rooms)
	}
}

// testSweepInterval is the sweep interval the tests inject.
const testSweepInterval = 20 * time.Millisecond

// The sweep is the bound behind the event path: a session whose
// caller is revoked with no notification delivered at all — as when it was
// registered after a revocation's notification took its snapshot — is
// closed by the next sweep, and an admitted session is left alone. (This is
// the bound, not a reproduction of that interleaving.)
func TestCallerSessionsSweepClosesWithoutNotification(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		c := newCallerSessions(st) // no Mesh, so no room-change notification ever runs
		admin, gpu, peer := testKey(t), testKey(t), testKey(t)
		room, err := st.CreateRoom(admin)
		if err != nil {
			t.Fatal(err)
		}
		for name, key := range map[string]string{"gpu": gpu, "peer": peer} {
			if _, err := st.AddNode(room.ID, key, name); err != nil {
				t.Fatal(err)
			}
		}
		revoked := testCallerSession(c, room.ID, peer, gpu)
		kept := testCallerSession(c, room.ID, admin, gpu)
		if _, err := st.RemoveNode(room.ID, "peer"); err != nil {
			t.Fatal(err)
		}
		if revoked.Load() {
			t.Fatal("closed with no re-check: the test does not isolate the sweep")
		}

		stop := c.sweep(testSweepInterval)
		defer func() {
			stop()
			synctest.Wait()
		}()
		start := time.Now()
		if !revoked.Load() {
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			timer := time.NewTimer(50 * testSweepInterval)
			defer timer.Stop()
		waitSweep:
			for {
				select {
				case <-ticker.C:
					if revoked.Load() {
						break waitSweep
					}
				case <-timer.C:
					if !revoked.Load() {
						t.Fatalf("the revoked session outlived %v of sweeps", time.Since(start))
					}
					break waitSweep
				}
			}
		}
		t.Logf("closed by the sweep %v after it started (interval %v)", time.Since(start).Round(time.Millisecond), testSweepInterval)
		time.Sleep(5 * testSweepInterval)
		synctest.Wait()
		if kept.Load() {
			t.Fatal("the sweep closed an admitted session")
		}
	})
}

// The event path and the sweep can both reach a session: it is closed, and
// the close logged, exactly once.
func TestCallerSessionsEndOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		m := mesh.New(st)
		c := newCallerSessions(st)
		m.OnRoomChanged(c.recheck)
		admin, gpu, peer := testKey(t), testKey(t), testKey(t)
		room, err := st.CreateRoom(admin)
		if err != nil {
			t.Fatal(err)
		}
		for name, key := range map[string]string{"gpu": gpu, "peer": peer} {
			if _, err := st.AddNode(room.ID, key, name); err != nil {
				t.Fatal(err)
			}
		}
		var closes atomic.Int32
		c.add(room.ID, &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closes.Add(1) }})
		var buf bytes.Buffer
		var mu sync.Mutex
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), nil)))
		defer slog.SetDefault(prev)

		stop := c.sweep(time.Millisecond)
		defer func() {
			stop()
			synctest.Wait()
		}()
		if err := m.RemoveNode(room.ID, "peer"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() { defer wg.Done(); c.recheck(room.ID) }()
		}
		wg.Wait()
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		stop()
		synctest.Wait()
		mu.Lock()
		logged := strings.Count(buf.String(), `msg="ssh -J caller revoked" fp=SHA256:peer room=`+room.ID)
		mu.Unlock()
		if n := closes.Load(); n != 1 || logged != 1 {
			t.Fatalf("closed %d times, logged %d times; want 1 and 1", n, logged)
		}
	})
}

// A revocation the event path and the sweep both missed still reaches
// the log. The node enforces the caller keys too and can close a revoked
// caller's session before this edge's re-check runs — its close tears the
// caller's splice down — so the re-check finds nothing to end and would log
// nothing. The session's own close records it (callerSessions.closed), once.
func TestCallerSessionsClosedRecordsMissedRevocation(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	c := newCallerSessions(st) // no Mesh: no room-change notification ever runs
	admin, gpu, peer := testKey(t), testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"gpu": gpu, "peer": peer} {
		if _, err := st.AddNode(room.ID, key, name); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), nil)))
	defer slog.SetDefault(prev)
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), `msg="ssh -J caller revoked" fp=SHA256:peer room=`+room.ID)
	}

	// The caller is revoked, but the re-check never runs on the session: the
	// node closed it first. The close path records the revocation.
	if _, err := st.RemoveNode(room.ID, "peer"); err != nil {
		t.Fatal(err)
	}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() {}}
	c.add(room.ID, sess)
	c.closed(room.ID, sess)
	if n := count(); n != 1 {
		t.Fatalf("the session's close logged the revocation %d times; want 1", n)
	}
	// Once only: a re-check that runs after it must not log again.
	c.recheck(room.ID)
	if n := count(); n != 1 {
		t.Fatalf("logged %d times after a re-check; want 1", n)
	}
}

// staleCacheStore models an edge's store.Cache whose RAM cache serves a
// pre-revocation LookupResult, while LookupAuthoritative reads through to the
// underlying authoritative store.
type staleCacheStore struct {
	store.Store
	stale store.LookupResult
}

func (s *staleCacheStore) Lookup(string) (store.LookupResult, bool, error) {
	return s.stale, true, nil
}

func (s *staleCacheStore) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	return s.Store.Lookup(key)
}

// When the edge's RAM cache still serves a pre-revocation room, closed()
// settles the audit from an authoritative read immediately so remove()
// deregisters the session and a stale sweep recheck cannot lose or double-log.
func TestCallerSessionsClosedReadsAuthoritativeRoom(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	admin, gpu, peer := testKey(t), testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"gpu": gpu, "peer": peer} {
		if _, err := st.AddNode(room.ID, key, name); err != nil {
			t.Fatal(err)
		}
	}
	preRevoke, ok, err := st.Lookup(peer)
	if err != nil || !ok {
		t.Fatalf("pre-revocation Lookup: ok=%v err=%v", ok, err)
	}
	if _, err := st.RemoveNode(room.ID, "peer"); err != nil {
		t.Fatal(err)
	}

	c := newCallerSessions(&staleCacheStore{Store: st, stale: preRevoke})
	res, ok, err := c.st.Lookup(peer)
	if err != nil || !admits(res, ok, room.ID, gpu) {
		t.Fatalf("stale Lookup sanity check: ok=%v err=%v admits=%v", ok, err, admits(res, ok, room.ID, gpu))
	}

	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), nil)))
	defer slog.SetDefault(prev)
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), `msg="ssh -J caller revoked" fp=SHA256:peer room=`+room.ID)
	}

	closed := &atomic.Bool{}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closed.Store(true) }}
	remove := c.add(room.ID, sess)
	c.closed(room.ID, sess)
	remove()

	if n := count(); n != 1 {
		t.Fatalf("after closed + remove: logged %d times; want 1", n)
	}
	if closed.Load() {
		t.Fatal("closed() called s.close() on an already-closed session")
	}
	if c.Count() != 0 {
		t.Fatalf("after remove: active count = %d; want 0", c.Count())
	}

	c.recheck("")
	c.recheck(room.ID)
	if n := count(); n != 1 {
		t.Fatalf("after rechecks: logged %d times; want 1", n)
	}
	if c.Count() != 0 {
		t.Fatalf("after rechecks: active count = %d; want 0", c.Count())
	}
}

// A session whose caller is still admitted ended for some other reason (the
// caller disconnected): the close path leaves it alone, and a later revocation
// does not log a false positive for the already-finished session.
func TestCallerSessionsClosedIgnoresNonRevocation(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	c := newCallerSessions(st)
	admin, gpu, peer := testKey(t), testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"gpu": gpu, "peer": peer} {
		if _, err := st.AddNode(room.ID, key, name); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), nil)))
	defer slog.SetDefault(prev)

	closed := &atomic.Bool{}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closed.Store(true) }}
	remove := c.add(room.ID, sess)
	c.closed(room.ID, sess)
	remove()
	if closed.Load() {
		t.Fatal("a session whose caller is still admitted was closed")
	}
	if c.Count() != 0 {
		t.Fatalf("after remove: active count = %d; want 0", c.Count())
	}

	if _, err := st.RemoveNode(room.ID, "peer"); err != nil {
		t.Fatal(err)
	}
	c.recheck(room.ID)
	if c.Count() != 0 {
		t.Fatalf("after recheck: active count = %d; want 0", c.Count())
	}
	mu.Lock()
	logged := strings.Count(buf.String(), `msg="ssh -J caller revoked"`)
	mu.Unlock()
	if logged != 0 {
		t.Fatalf("logged %d revocation(s) for already-finished session; want 0", logged)
	}
}

// A store outage during closed() logs nothing (an outage is no answer about
// the caller).
func TestCallerSessionsClosedLogsNothingOnOutage(t *testing.T) {
	c := newCallerSessions(unavailableStore{})
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), nil)))
	defer slog.SetDefault(prev)

	closed := &atomic.Bool{}
	sess := &callerSession{caller: testKey(t), node: testKey(t), fingerprint: "SHA256:peer", close: func() { closed.Store(true) }}
	remove := c.add("room", sess)
	c.closed("room", sess)
	remove()
	if closed.Load() {
		t.Fatal("closed() called s.close() during a store outage")
	}
	if c.Count() != 0 {
		t.Fatalf("after remove: active count = %d; want 0", c.Count())
	}
	mu.Lock()
	logged := strings.Count(buf.String(), `msg="ssh -J caller revoked"`)
	mu.Unlock()
	if logged != 0 {
		t.Fatalf("logged %d revocation(s) during store outage; want 0", logged)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A sweep that cannot read the store closes nothing.
func TestCallerSessionsSweepKeepsSessionsOnOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newCallerSessions(unavailableStore{})
		s := testCallerSession(c, "room", testKey(t), testKey(t))
		stop := c.sweep(testSweepInterval)
		time.Sleep(10 * testSweepInterval)
		synctest.Wait()
		stop()
		synctest.Wait()
		if s.Load() {
			t.Fatal("a sweep during a store outage closed a live session")
		}
	})
}
