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

// setupCallerRoom opens an in-memory store with one room and "gpu" + "peer" nodes.
func setupCallerRoom(t *testing.T) (store.Store, string, string, string, string) {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	admin, gpu, peer := testKey(t), testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, nd := range []struct{ name, key string }{{"gpu", gpu}, {"peer", peer}} {
		if _, err := st.AddNode(room.ID, nd.key, nd.name); err != nil {
			t.Fatal(err)
		}
	}
	return st, room.ID, admin, gpu, peer
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// captureRevocationLogs redirects slog.Default for the duration of a
// sequential test and returns a thread-safe substring counter.
func captureRevocationLogs(t *testing.T) func(substr string) int {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func(substr string) int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), substr)
	}
}

// A room change re-runs the admitting predicate for the room's caller
// sessions and closes exactly those it no longer admits: the caller revoked
// (a paired device included), the node revoked or demoted, or the room closed.
// A paired device reaches every node, so only its own revocation, the node's
// removal, or the room's close ends its session.
func TestCallerSessionsRecheckOnRoomChange(t *testing.T) {
	t.Parallel()
	st, roomID, admin, gpu, peer := setupCallerRoom(t)
	m := mesh.New(st)
	c := newCallerSessions(st)
	m.OnRoomChanged(c.recheck)

	ops, watcher, other, phone, tablet := testKey(t), testKey(t), testKey(t), testKey(t), testKey(t)
	if _, err := st.AddNode(roomID, watcher, "watcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddDevice(roomID, ops, "ops"); err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"phone": phone, "tablet": tablet} {
		if _, err := m.EnrollDevice(roomID, key, name); err != nil {
			t.Fatal(err)
		}
	}
	otherRoom, err := st.CreateRoom(other)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[string]*atomic.Bool{
		"admin":   testCallerSession(c, roomID, admin, gpu),
		"ops":     testCallerSession(c, roomID, ops, gpu),
		"peer":    testCallerSession(c, roomID, peer, gpu),
		"watcher": testCallerSession(c, roomID, watcher, gpu),
		"other":   testCallerSession(c, otherRoom.ID, other, gpu),
		"phone":   testCallerSession(c, roomID, phone, gpu),
		"tablet":  testCallerSession(c, roomID, tablet, gpu),
	}
	want := func(step string, closed ...string) {
		t.Helper()
		for name, s := range sessions {
			if wantClosed := slices.Contains(closed, name); s.Load() != wantClosed {
				t.Errorf("%s: %s closed = %v; want %v", step, name, s.Load(), wantClosed)
			}
		}
	}

	if _, err := m.UpdateNode(roomID, "gpu", "gpu-renamed"); err != nil {
		t.Fatal(err)
	}
	want("node renamed")
	if err := m.RemoveNode(roomID, "peer"); err != nil {
		t.Fatal(err)
	}
	want("caller revoked", "peer")
	if err := m.RemoveDevice(roomID, "phone"); err != nil {
		t.Fatal(err)
	}
	want("device revoked", "peer", "phone")
	if err := m.CloseRoom(roomID); err != nil {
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
// closed by the next sweep, and an admitted session is left alone.
func TestCallerSessionsSweepClosesWithoutNotification(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st, roomID, admin, gpu, peer := setupCallerRoom(t)
		c := newCallerSessions(st) // no Mesh, so no room-change notification ever runs
		revoked := testCallerSession(c, roomID, peer, gpu)
		kept := testCallerSession(c, roomID, admin, gpu)
		if _, err := st.RemoveNode(roomID, "peer"); err != nil {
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
		st, roomID, _, gpu, peer := setupCallerRoom(t)
		m := mesh.New(st)
		c := newCallerSessions(st)
		m.OnRoomChanged(c.recheck)
		var closes atomic.Int32
		c.add(roomID, &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closes.Add(1) }})
		logCount := captureRevocationLogs(t)

		stop := c.sweep(time.Millisecond)
		defer func() {
			stop()
			synctest.Wait()
		}()
		if err := m.RemoveNode(roomID, "peer"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() { defer wg.Done(); c.recheck(roomID) }()
		}
		wg.Wait()
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		stop()
		synctest.Wait()
		logged := logCount(`msg="ssh -J caller revoked" fp=SHA256:peer room=` + roomID)
		if n := closes.Load(); n != 1 || logged != 1 {
			t.Fatalf("closed %d times, logged %d times; want 1 and 1", n, logged)
		}
	})
}

// A revocation the event path and the sweep both missed still reaches the log.
// The node enforces the caller keys too and can close a revoked caller's
// session before this edge's re-check runs, so callerSessions.closed records it
// once.
func TestCallerSessionsClosedRecordsMissedRevocation(t *testing.T) {
	st, roomID, _, gpu, peer := setupCallerRoom(t)
	c := newCallerSessions(st) // no Mesh: no room-change notification ever runs
	logCount := captureRevocationLogs(t)
	wantLog := `msg="ssh -J caller revoked" fp=SHA256:peer room=` + roomID

	if _, err := st.RemoveNode(roomID, "peer"); err != nil {
		t.Fatal(err)
	}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() {}}
	c.add(roomID, sess)
	c.closed(roomID, sess)
	if n := logCount(wantLog); n != 1 {
		t.Fatalf("the session's close logged the revocation %d times; want 1", n)
	}
	// Once only: a re-check that runs after it must not log again.
	c.recheck(roomID)
	if n := logCount(wantLog); n != 1 {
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
	st, roomID, _, gpu, peer := setupCallerRoom(t)
	preRevoke, ok, err := st.Lookup(peer)
	if err != nil || !ok {
		t.Fatalf("pre-revocation Lookup: ok=%v err=%v", ok, err)
	}
	if _, err := st.RemoveNode(roomID, "peer"); err != nil {
		t.Fatal(err)
	}

	c := newCallerSessions(&staleCacheStore{Store: st, stale: preRevoke})
	res, ok, err := c.st.Lookup(peer)
	if err != nil || !admits(res, ok, roomID, gpu, false) {
		t.Fatalf("stale Lookup sanity check: ok=%v err=%v admits=%v", ok, err, admits(res, ok, roomID, gpu, false))
	}

	logCount := captureRevocationLogs(t)
	wantLog := `msg="ssh -J caller revoked" fp=SHA256:peer room=` + roomID

	closed := &atomic.Bool{}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closed.Store(true) }}
	remove := c.add(roomID, sess)
	c.closed(roomID, sess)
	remove()

	if n := logCount(wantLog); n != 1 {
		t.Fatalf("after closed + remove: logged %d times; want 1", n)
	}
	if closed.Load() {
		t.Fatal("closed() called s.close() on an already-closed session")
	}
	if c.Count() != 0 {
		t.Fatalf("after remove: active count = %d; want 0", c.Count())
	}

	c.recheck("")
	c.recheck(roomID)
	if n := logCount(wantLog); n != 1 {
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
	st, roomID, _, gpu, peer := setupCallerRoom(t)
	c := newCallerSessions(st)
	logCount := captureRevocationLogs(t)

	closed := &atomic.Bool{}
	sess := &callerSession{caller: peer, node: gpu, fingerprint: "SHA256:peer", close: func() { closed.Store(true) }}
	remove := c.add(roomID, sess)
	c.closed(roomID, sess)
	remove()
	if closed.Load() {
		t.Fatal("a session whose caller is still admitted was closed")
	}
	if c.Count() != 0 {
		t.Fatalf("after remove: active count = %d; want 0", c.Count())
	}

	if _, err := st.RemoveNode(roomID, "peer"); err != nil {
		t.Fatal(err)
	}
	c.recheck(roomID)
	if c.Count() != 0 {
		t.Fatalf("after recheck: active count = %d; want 0", c.Count())
	}
	if logged := logCount(`msg="ssh -J caller revoked"`); logged != 0 {
		t.Fatalf("logged %d revocation(s) for already-finished session; want 0", logged)
	}
}

// A store outage during closed() logs nothing (an outage is no answer about
// the caller).
func TestCallerSessionsClosedLogsNothingOnOutage(t *testing.T) {
	c := newCallerSessions(unavailableStore{})
	logCount := captureRevocationLogs(t)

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
	if logged := logCount(`msg="ssh -J caller revoked"`); logged != 0 {
		t.Fatalf("logged %d revocation(s) during store outage; want 0", logged)
	}
}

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

// Room-scoped caller sessions (node == "", such as `signal`) stay open across
// unrelated room edits (renames, adding/removing other members, restricting a
// node, or rotating the node role of a dual device+node key), and close
// promptly when the caller key is removed, rotated out of the room, or the
// room is closed.
func TestCallerSessionsRoomScopedRecheck(t *testing.T) {
	st, roomID, admin, gpu, peer := setupCallerRoom(t)
	m := mesh.New(st)
	c := newCallerSessions(st)
	m.OnRoomChanged(c.recheck)

	ops, rotatedNode, other := testKey(t), testKey(t), testKey(t)
	if _, err := st.AddDevice(roomID, ops, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddNode(roomID, rotatedNode, "rot"); err != nil {
		t.Fatal(err)
	}
	// Make admin a dual key (device + node) to ensure rotating its node key
	// preserves its room-scoped device session.
	if _, err := st.AddNode(roomID, admin, "admin-node"); err != nil {
		t.Fatal(err)
	}
	otherRoom, err := st.CreateRoom(other)
	if err != nil {
		t.Fatal(err)
	}

	logCount := captureRevocationLogs(t)
	addSignal := func(room, caller, fp string) *atomic.Bool {
		closed := &atomic.Bool{}
		c.add(room, &callerSession{
			caller:      caller,
			kind:        "signal",
			fingerprint: fp,
			close:       func() { closed.Store(true) },
		})
		return closed
	}

	sessions := map[string]*atomic.Bool{
		"admin": addSignal(roomID, admin, "SHA256:admin"),
		"ops":   addSignal(roomID, ops, "SHA256:ops"),
		"gpu":   addSignal(roomID, gpu, "SHA256:gpu"),
		"peer":  addSignal(roomID, peer, "SHA256:peer"),
		"rot":   addSignal(roomID, rotatedNode, "SHA256:rot"),
		"other": addSignal(otherRoom.ID, other, "SHA256:other"),
	}
	want := func(step string, closed ...string) {
		t.Helper()
		for name, s := range sessions {
			if wantClosed := slices.Contains(closed, name); s.Load() != wantClosed {
				t.Errorf("%s: %s closed = %v; want %v", step, name, s.Load(), wantClosed)
			}
		}
	}

	// Unrelated room edits and node restriction must not drop signal sessions.
	if _, err := m.UpdateNode(roomID, "gpu", "gpu-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetNodeRestricted(roomID, "peer", true); err != nil {
		t.Fatal(err)
	}
	want("unrelated edits and restrict")

	// Rotating a dual key's node key leaves the device key in the room.
	if _, err := m.RotateNodeKey(roomID, admin, testKey(t)); err != nil {
		t.Fatal(err)
	}
	want("dual key node rotation")

	// Rotating a node-only key revokes the old key's signal session.
	if _, err := m.RotateNodeKey(roomID, rotatedNode, testKey(t)); err != nil {
		t.Fatal(err)
	}
	want("node key rotated", "rot")
	if n := logCount(`msg="signal caller revoked" fp=SHA256:rot room=` + roomID); n != 1 {
		t.Fatalf("signal revocation log count = %d, want 1", n)
	}

	// Removing a node or device revokes only its signal session.
	if err := m.RemoveNode(roomID, "peer"); err != nil {
		t.Fatal(err)
	}
	want("node removed", "rot", "peer")
	if err := m.RemoveDevice(roomID, "ops"); err != nil {
		t.Fatal(err)
	}
	want("device removed", "rot", "peer", "ops")

	// Closing the room revokes all remaining sessions in that room only.
	if err := m.CloseRoom(roomID); err != nil {
		t.Fatal(err)
	}
	want("room closed", "rot", "peer", "ops", "admin", "gpu")
}

// Device-only sessions (kind: "tui", deviceOnly: true) require res.IsDevice():
// demoting a dual-role key via RemoveDevice immediately kicks the TUI session
// while keeping its non-deviceOnly room-scoped signal session alive.
func TestCallerSessionsDeviceOnlyTUI(t *testing.T) {
	st, roomID, admin, gpu, _ := setupCallerRoom(t)
	m := mesh.New(st)
	c := newCallerSessions(st)
	m.OnRoomChanged(c.recheck)

	dualKey, devOnlyKey := testKey(t), testKey(t)
	if _, err := st.AddDevice(roomID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddNode(roomID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddDevice(roomID, devOnlyKey, "devonly"); err != nil {
		t.Fatal(err)
	}
	_ = admin
	_ = gpu

	logCount := captureRevocationLogs(t)
	addSession := func(caller, kind string, deviceOnly bool, fp string) *atomic.Bool {
		closed := &atomic.Bool{}
		c.add(roomID, &callerSession{
			caller:      caller,
			kind:        kind,
			deviceOnly:  deviceOnly,
			fingerprint: fp,
			close:       func() { closed.Store(true) },
		})
		return closed
	}

	dualTUI := addSession(dualKey, "tui", true, "SHA256:dual")
	dualSignal := addSession(dualKey, "signal", false, "SHA256:dual")
	devOnlyTUI := addSession(devOnlyKey, "tui", true, "SHA256:devonly")
	adminTUI := addSession(admin, "tui", true, "SHA256:admin")

	// Unrelated edits keep all TUI sessions alive.
	if _, err := m.UpdateNode(roomID, "gpu", "gpu-2"); err != nil {
		t.Fatal(err)
	}
	if dualTUI.Load() || dualSignal.Load() || devOnlyTUI.Load() || adminTUI.Load() {
		t.Fatal("unrelated node edit closed a session")
	}

	// Demoting dualKey from device to node-only kicks dualTUI immediately
	// while keeping dualSignal alive.
	if err := m.RemoveDevice(roomID, "dual"); err != nil {
		t.Fatal(err)
	}
	if !dualTUI.Load() {
		t.Fatal("demoting dual-role key via RemoveDevice did not kick deviceOnly TUI session")
	}
	if dualSignal.Load() {
		t.Fatal("demoting dual-role key wrongly closed non-deviceOnly signal session")
	}
	if devOnlyTUI.Load() || adminTUI.Load() {
		t.Fatal("demoting dual-role key closed unrelated TUI sessions")
	}
	if n := logCount(`msg="tui caller revoked" fp=SHA256:dual room=` + roomID); n != 1 {
		t.Fatalf("tui revocation log count for dual = %d, want 1", n)
	}

	// Revoking a device-only key kicks its TUI session.
	if err := m.RemoveDevice(roomID, "devonly"); err != nil {
		t.Fatal(err)
	}
	if !devOnlyTUI.Load() {
		t.Fatal("revoking device-only key did not kick its TUI session")
	}
	if n := logCount(`msg="tui caller revoked" fp=SHA256:devonly room=` + roomID); n != 1 {
		t.Fatalf("tui revocation log count for devonly = %d, want 1", n)
	}

	// Closing the room kicks adminTUI and dualSignal.
	if err := m.CloseRoom(roomID); err != nil {
		t.Fatal(err)
	}
	if !adminTUI.Load() || !dualSignal.Load() {
		t.Fatalf("CloseRoom: adminTUI=%v dualSignal=%v, want both closed", adminTUI.Load(), dualSignal.Load())
	}

	// Store outage keeps deviceOnly TUI sessions alive.
	outageCallers := newCallerSessions(unavailableStore{})
	outageClosed := &atomic.Bool{}
	outageCallers.add("room", &callerSession{
		caller:      testKey(t),
		kind:        "tui",
		deviceOnly:  true,
		fingerprint: "SHA256:outage",
		close:       func() { outageClosed.Store(true) },
	})
	outageCallers.recheck("room")
	if outageClosed.Load() {
		t.Fatal("store outage closed a live TUI session")
	}

	// closed() with stale cache detects authoritative dual-role demotion.
	st2, room2, _, _, _ := setupCallerRoom(t)
	d2 := testKey(t)
	if _, err := st2.AddDevice(room2, d2, "d2"); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.AddNode(room2, d2, "d2"); err != nil {
		t.Fatal(err)
	}
	preDemote, ok, err := st2.Lookup(d2)
	if err != nil || !ok {
		t.Fatalf("preDemote lookup: ok=%v err=%v", ok, err)
	}
	if _, err := st2.RemoveDevice(room2, "d2"); err != nil {
		t.Fatal(err)
	}
	c2 := newCallerSessions(&staleCacheStore{Store: st2, stale: preDemote})
	s2 := &callerSession{caller: d2, kind: "tui", deviceOnly: true, fingerprint: "SHA256:d2", close: func() {}}
	rem2 := c2.add(room2, s2)
	c2.closed(room2, s2)
	rem2()
	if n := logCount(`msg="tui caller revoked" fp=SHA256:d2 room=` + room2); n != 1 {
		t.Fatalf("stale-cache closed() log count for demoted TUI = %d, want 1", n)
	}
}
