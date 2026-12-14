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
	if res, ok, _ := b.Lookup(admin); !ok || res.Room.ID != room.ID || !res.IsDevice() {
		t.Fatalf("B lookup of A's room: %v %+v", ok, res)
	}
	if _, err := b.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("B CreateRoom with A's key: %v", err)
	}

	box := newKey(t)
	if _, err := a.AddNode(room.ID, box, "gpu"); err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := b.Lookup(box); !ok || res.Room.ID != room.ID || res.Name() != "gpu" {
		t.Fatalf("B lookup of A's node: %v %+v", ok, res)
	}
	if _, err := b.AddDevice(room.ID, box, "", KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := b.UpdateNode(room.ID, "gpu", "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if res, _, _ := a.Lookup(box); res.Name() != "gpu-1" || !res.IsDevice() || res.Device.Kind != KindSSH || !res.IsNode() {
		t.Fatalf("A sees B's update: %+v", res)
	}
	if _, err := a.RemoveDevice(room.ID, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RemoveNode(room.ID, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.Lookup(box); ok {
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
	if res, ok, _ := b.Lookup(key); !ok || res.Room.ID != won[0].ID {
		t.Fatalf("lookup: %v %+v", ok, res)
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
		wg.Go(func() { _, e1 = a.AddNode(r1.ID, key, "") })
		wg.Go(func() { _, e2 = b.AddNode(r2.ID, key, "") })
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
		in1 := x.HasKey(key)
		in2 := y.HasKey(key)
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
		wg.Go(func() { _, errs[i] = s.AddNode(room.ID, key, fmt.Sprintf("n%d", i)) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("AddNode %d: %v", i, err)
		}
	}
	r, _, _ := b.Room(room.ID)
	if got := len(r.Nodes); got != n {
		t.Fatalf("room has %d nodes, want %d", got, n)
	}
	// One revision per change, however many retries the races cost.
	if r.Rev != room.Rev+n {
		t.Fatalf("rev = %d, want %d", r.Rev, room.Rev+n)
	}
	for _, nd := range r.Nodes {
		if id, _ := mr.Get("tunn:key:" + nd.Key); id != room.ID {
			t.Fatalf("%s indexed to %q", nd.Name, id)
		}
	}
}
