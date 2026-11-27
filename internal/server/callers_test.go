package server

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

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
// sessions (M11-D30) and closes exactly those it no longer admits: the
// caller revoked, the caller downgraded, the node no longer reachable to
// it, the room closed.
func TestCallerSessionsRecheckOnRoomChange(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	c := newCallerSessions(st)
	m.OnRoomChanged(c.recheck)

	admin, ops, gpu, peer, watcher, other := testKey(t), testKey(t), testKey(t), testKey(t), testKey(t), testKey(t)
	room, err := st.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, mem := range []struct {
		name, key string
		a         store.Access
	}{
		{"gpu", gpu, store.Access{Node: true, Reachable: true}},
		{"peer", peer, store.Access{Node: true}},
		{"watcher", watcher, store.Access{Node: true}},
		{"ops", ops, store.Access{Admin: true}},
	} {
		if _, err := st.AddMember(room.ID, mem.key, mem.name, mem.a); err != nil {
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
	}
	want := func(step string, closed ...string) {
		t.Helper()
		for name, s := range sessions {
			if wantClosed := slices.Contains(closed, name); s.Load() != wantClosed {
				t.Errorf("%s: %s closed = %v; want %v", step, name, s.Load(), wantClosed)
			}
		}
	}

	if _, err := m.SetNote(room.ID, "gpu", "a note"); err != nil {
		t.Fatal(err)
	}
	want("note set")
	if err := m.RemoveMember(room.ID, "peer"); err != nil {
		t.Fatal(err)
	}
	want("caller revoked", "peer")
	if _, err := m.SetReachable(room.ID, "gpu", false); err != nil {
		t.Fatal(err)
	}
	want("node no longer reachable", "peer", "watcher")
	if _, err := m.UpdateMember(room.ID, "ops", "ops", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	want("caller downgraded", "peer", "watcher", "ops")
	if err := m.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	want("room closed", "peer", "watcher", "ops", "admin")
}

// unavailableStore is a store whose reads all fail, as Redis down.
type unavailableStore struct{ store.Store }

func (unavailableStore) Lookup(string) (store.Room, store.Member, bool, error) {
	return store.Room{}, store.Member{}, false, fmt.Errorf("%w: redis down", store.ErrUnavailable)
}

// A re-check that cannot read the store closes nothing: an outage is no
// answer about the caller (M11-D29, M11-D30).
func TestCallerSessionsRecheckKeepsSessionsOnOutage(t *testing.T) {
	c := newCallerSessions(unavailableStore{})
	s := testCallerSession(c, "room", testKey(t), testKey(t))
	c.recheck("room")
	c.recheck("")
	if s.Load() {
		t.Fatal("a store outage closed a live session")
	}
	if _, _, _, err := c.st.Lookup("k"); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("the fake store's Lookup: %v", err)
	}
}

// A session that ended is no longer re-checked.
func TestCallerSessionsRemove(t *testing.T) {
	c := newCallerSessions(unavailableStore{})
	remove := c.add("room", &callerSession{caller: "k", node: "n", close: func() {}})
	remove()
	if len(c.rooms) != 0 {
		t.Fatalf("registry after remove: %v", c.rooms)
	}
}
