package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

func newKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return KeyString(pk)
}

func TestRoomLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	admin, box := newKey(t), newKey(t)

	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddMember(room.ID, box+" me@gpu-1", "gpu-1", []string{"box", "box"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key, name string
		roles     []string
		want      error
	}{
		{box, "other", []string{"box"}, ErrKeyTaken},
		{newKey(t), "gpu-1", []string{"box"}, ErrNameTaken},
		{newKey(t), "Bad Name", []string{"box"}, ErrBadName},
		{newKey(t), "x", []string{"root"}, ErrBadRoles},
		{newKey(t), "x", nil, ErrBadRoles},
	} {
		if _, err := s.AddMember(room.ID, c.key, c.name, c.roles); !errors.Is(err, c.want) {
			t.Errorf("AddMember(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddMember(room.ID, "not a key", "y", []string{"box"}); err == nil {
		t.Error("invalid key accepted")
	}

	// Persisted and reloaded.
	if _, err := os.Stat(filepath.Join(dir, RoomFile(room.ID))); err != nil {
		t.Fatalf("room file: %v", err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, m, ok := s2.Lookup(box)
	if !ok || r.ID != room.ID || m.Name != "gpu-1" || !m.Has("box") || len(m.Roles) != 1 {
		t.Fatalf("reload lookup: %v %+v %+v", ok, r, m)
	}

	if _, err := s2.RemoveMember(room.ID, "admin"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("removing last admin: %v", err)
	}
	if _, err := s2.RemoveMember(room.ID, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s2.Lookup(box); ok {
		t.Fatal("revoked key still found")
	}
	if _, err := s2.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, RoomFile(room.ID))); !os.IsNotExist(err) {
		t.Fatalf("closed room's file still exists: %v", err)
	}
	if _, _, ok := s2.Lookup(admin); ok {
		t.Fatal("closed room's key still found")
	}
	// A freed key can start over.
	if _, err := s2.CreateRoom(admin); err != nil {
		t.Fatal(err)
	}
}

func TestKeysWith(t *testing.T) {
	s, _ := Open("")
	admin, agent, box := newKey(t), newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	s.AddMember(room.ID, agent, "mac", []string{"agent"})
	s.AddMember(room.ID, box, "gpu", []string{"box"})
	room, _ = s.Room(room.ID)
	if got := room.KeysWith("admin", "agent"); len(got) != 2 {
		t.Fatalf("KeysWith admin,agent = %d keys", len(got))
	}
	if got := room.KeysWith("admin"); len(got) != 1 || got[0] != admin {
		t.Fatalf("KeysWith admin = %v", got)
	}
}

func TestUpdateMember(t *testing.T) {
	s, _ := Open("")
	admin, box := newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	s.AddMember(room.ID, box, "gpu", []string{"box"})

	m, err := s.UpdateMember(room.ID, "admin", "laptop", []string{"agent", "admin"})
	if err != nil || m.Name != "laptop" || !m.Has("agent") || !m.Has("admin") || m.Key != admin {
		t.Fatalf("update: %+v %v", m, err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", []string{"agent"}); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("dropping last admin role: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "gpu", []string{"admin"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "nope", "x", []string{"box"}); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	if _, _, ok := s.Lookup(admin); !ok {
		t.Fatal("key index lost after update")
	}
}
