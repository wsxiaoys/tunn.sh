package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
)

// seedLocal writes two rooms to a local store in a fresh dir and returns the
// dir and the rooms.
func seedLocal(t *testing.T) (string, []Room) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var rooms []Room
	for range 2 {
		r, err := s.CreateRoom(newKey(t) + " me@laptop")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddMember(r.ID, newKey(t)+" me@gpu-1", "gpu-1", reachable); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetNote(r.ID, "gpu-1", "the big box"); err != nil {
			t.Fatal(err)
		}
		r, _ = s.Room(r.ID)
		rooms = append(rooms, r)
	}
	return dir, rooms
}

// readFiles returns every file in dir by name.
func readFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = b
	}
	return files
}

func TestMigrateToRedis(t *testing.T) {
	dir, rooms := seedLocal(t)
	before := readFiles(t, dir)
	mr := miniredis.RunT(t)
	url := "redis://" + mr.Addr()

	rep, err := MigrateToRedis(dir, url)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rooms != 2 || rep.Written != 2 || rep.Skipped != 0 {
		t.Fatalf("first run: %+v", rep)
	}

	// A server on Redis alone resolves every room and every key.
	s := openRedis(t, mr)
	for _, want := range rooms {
		got, ok := s.Room(want.ID)
		if !ok || len(got.Members) != len(want.Members) {
			t.Fatalf("room %s: %+v %v", want.ID, got, ok)
		}
		for _, m := range want.Members {
			r, gm, ok := s.Lookup(m.Key)
			if !ok || r.ID != want.ID || gm != m {
				t.Fatalf("lookup %s: %s %+v %v", m.Name, r.ID, gm, ok)
			}
		}
		// The value is the room file, byte for byte.
		v, err := mr.Get(redisRoomKey(want.ID))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal([]byte(v), before[RoomFile(want.ID)]) {
			t.Fatalf("room %s: redis value differs from the file", want.ID)
		}
	}

	// Re-running changes nothing.
	rep, err = MigrateToRedis(dir, url)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rooms != 2 || rep.Written != 0 || rep.Skipped != 2 {
		t.Fatalf("second run: %+v", rep)
	}

	// A missing index entry is completed, not skipped.
	mr.Del(redisKeyKey(rooms[0].Members[1].Key))
	rep, err = MigrateToRedis(dir, url)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Written != 1 || rep.Skipped != 1 {
		t.Fatalf("repair run: %+v", rep)
	}
	if r, _, ok := s.Lookup(rooms[0].Members[1].Key); !ok || r.ID != rooms[0].ID {
		t.Fatal("index entry not restored")
	}

	// The local store is left exactly as it was.
	after := readFiles(t, dir)
	if len(after) != len(before) {
		t.Fatalf("files: %d before, %d after", len(before), len(after))
	}
	for name, b := range before {
		if !bytes.Equal(after[name], b) {
			t.Fatalf("%s changed", name)
		}
	}
}

// A key Redis already gives to another room is never reassigned.
func TestMigrateToRedisKeyConflict(t *testing.T) {
	dir, rooms := seedLocal(t)
	mr := miniredis.RunT(t)
	key := rooms[1].Members[1].Key
	mr.Set(redisKeyKey(key), "other-room-00")

	_, err := MigrateToRedis(dir, "redis://"+mr.Addr())
	if err == nil || !strings.Contains(err.Error(), "other-room-00") {
		t.Fatalf("err = %v", err)
	}
	if owner, _ := mr.Get(redisKeyKey(key)); owner != "other-room-00" {
		t.Fatalf("index clobbered: %q", owner)
	}
	if mr.Exists(redisRoomKey(rooms[1].ID)) {
		t.Fatal("conflicting room written")
	}
}

// A room Redis already has with other content is never overwritten.
func TestMigrateToRedisRoomConflict(t *testing.T) {
	dir, rooms := seedLocal(t)
	mr := miniredis.RunT(t)
	url := "redis://" + mr.Addr()
	if _, err := MigrateToRedis(dir, url); err != nil {
		t.Fatal(err)
	}
	s := openRedis(t, mr)
	if _, err := s.SetNote(rooms[0].ID, "gpu-1", "changed in redis"); err != nil {
		t.Fatal(err)
	}
	v, _ := mr.Get(redisRoomKey(rooms[0].ID))

	if _, err := MigrateToRedis(dir, url); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("err = %v", err)
	}
	if now, _ := mr.Get(redisRoomKey(rooms[0].ID)); now != v {
		t.Fatal("room overwritten")
	}
}

func TestMigrateToRedisErrors(t *testing.T) {
	mr := miniredis.RunT(t)
	url := "redis://" + mr.Addr()
	if _, err := MigrateToRedis("", url); err == nil {
		t.Error("empty dir accepted")
	}
	missing := filepath.Join(t.TempDir(), "nope")
	if _, err := MigrateToRedis(missing, url); err == nil {
		t.Error("missing dir accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Error("missing dir was created")
	}
	dir, _ := seedLocal(t)
	if _, err := MigrateToRedis(dir, "not a url"); err == nil {
		t.Error("bad url accepted")
	}
}
