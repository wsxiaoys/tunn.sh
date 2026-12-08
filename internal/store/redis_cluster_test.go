package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

// Two instances (A and B) share one Redis, as two relay machines would:
// each sees the other's writes, and concurrent writes keep
// one key in at most one room without losing room updates.
func TestRedisTwoInstances(t *testing.T) {
	t.Parallel()
	mr, a := newRedis(t)
	b := openRedis(t, mr)

	admin := newKey(t)
	room, err := a.CreateRoom(admin + " me@laptop")
	if err != nil {
		t.Fatal(err)
	}
	if r, m, ok, _ := b.Lookup(admin); !ok || r.ID != room.ID || m.Kind == "" {
		t.Fatalf("B lookup of A's room: %v %+v %+v", ok, r, m)
	}
	if _, err := b.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("B CreateRoom with A's key: %v", err)
	}

	box := newKey(t)
	if _, err := a.AddMember(room.ID, box, "gpu", nodeOnly); err != nil {
		t.Fatal(err)
	}
	if r, m, ok, _ := b.Lookup(box); !ok || r.ID != room.ID || m.Name != "gpu" {
		t.Fatalf("B lookup of A's member: %v %+v", ok, m)
	}
	if _, err := b.UpdateMember(room.ID, "gpu", "gpu-1", Access{Kind: KindSSH, Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, m, _, _ := a.Lookup(box); m.Name != "gpu-1" || m.Kind != KindSSH || !m.Node {
		t.Fatalf("A sees B's update: %+v", m)
	}
	if _, err := a.RemoveMember(room.ID, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := b.Lookup(box); ok {
		t.Fatal("B still finds the key A revoked")
	}
}

// Many concurrent CreateRoom calls for one key, split across A and B,
// create exactly one room.
func TestRedisConcurrentCreateSameKey(t *testing.T) {
	t.Parallel()
	mr, a := newRedis(t)
	b := openRedis(t, mr)
	key := newKey(t)

	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	rooms := make([]Room, n)
	for i := range n {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Go(func() { rooms[i], errs[i] = s.CreateRoom(key) })
	}
	wg.Wait()

	var won []Room
	for i, err := range errs {
		switch {
		case err == nil:
			won = append(won, rooms[i])
		case !errors.Is(err, ErrRoomCreated):
			t.Fatalf("CreateRoom %d: %v", i, err)
		}
	}
	if len(won) != 1 {
		t.Fatalf("%d rooms created for one key", len(won))
	}
	if got := len(mr.Keys()); got != 3 { // one room + one key index + tunn:rooms
		t.Fatalf("redis holds %d keys: %v", got, mr.Keys())
	}
	if r, _, ok, _ := b.Lookup(key); !ok || r.ID != won[0].ID {
		t.Fatalf("lookup: %v %+v", ok, r)
	}
}

// One key added concurrently to two rooms (A to one, B to the other) lands in
// exactly one of them.
func TestRedisConcurrentAddSameKey(t *testing.T) {
	t.Parallel()
	mr, a := newRedis(t)
	b := openRedis(t, mr)
	r1, _ := a.CreateRoom(newKey(t))
	r2, _ := b.CreateRoom(newKey(t))

	for round := range 20 {
		key := newKey(t)
		var wg sync.WaitGroup
		var e1, e2 error
		wg.Go(func() { _, e1 = a.AddMember(r1.ID, key, "", nodeOnly) })
		wg.Go(func() { _, e2 = b.AddMember(r2.ID, key, "", nodeOnly) })
		wg.Wait()
		if (e1 == nil) == (e2 == nil) {
			t.Fatalf("round %d: both or neither added: %v / %v", round, e1, e2)
		}
		for _, err := range []error{e1, e2} {
			if err != nil && !errors.Is(err, ErrKeyTaken) {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		x, _, _ := a.Room(r1.ID)
		y, _, _ := a.Room(r2.ID)
		_, in1 := x.MemberByKey(key)
		_, in2 := y.MemberByKey(key)
		if in1 == in2 {
			t.Fatalf("round %d: key in room1=%v room2=%v", round, in1, in2)
		}
	}
}

// Concurrent adds of different keys to one room from A and B lose no member.
func TestRedisConcurrentAddNoLostUpdate(t *testing.T) {
	t.Parallel()
	mr, a := newRedis(t)
	b := openRedis(t, mr)
	room, _ := a.CreateRoom(newKey(t))

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		s := a
		if i%2 == 1 {
			s = b
		}
		key := newKey(t)
		wg.Go(func() { _, errs[i] = s.AddMember(room.ID, key, fmt.Sprintf("n%d", i), nodeOnly) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("AddMember %d: %v", i, err)
		}
	}
	r, _, _ := b.Room(room.ID)
	if got := len(r.Nodes()); got != n {
		t.Fatalf("room has %d nodes, want %d", got, n)
	}
	// One revision per change, however many retries the races cost.
	if r.Rev != room.Rev+n {
		t.Fatalf("rev = %d, want %d", r.Rev, room.Rev+n)
	}
	for _, m := range r.Nodes() {
		if id, _ := mr.Get("tunn:key:" + m.Key); id != room.ID {
			t.Fatalf("%s indexed to %q", m.Name, id)
		}
	}
}
