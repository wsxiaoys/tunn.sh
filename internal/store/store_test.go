package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	if r, m, _ := s.Lookup(admin); r.ID != room.ID || !m.Admin || m.IsNode() {
		t.Fatalf("creator: %+v", m)
	}
	if _, err := s.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddMember(room.ID, box+" me@gpu-1", "gpu-1", "box", false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key, name, role string
		admin           bool
		want            error
	}{
		{box, "other", "box", false, ErrKeyTaken},
		{newKey(t), "gpu-1", "box", false, ErrNameTaken},
		{newKey(t), "Bad Name", "box", false, ErrBadName},
		{newKey(t), "x", "root", false, ErrBadRole},
		{newKey(t), "x", "", false, ErrNoAccess},
	} {
		if _, err := s.AddMember(room.ID, c.key, c.name, c.role, c.admin); !errors.Is(err, c.want) {
			t.Errorf("AddMember(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddMember(room.ID, "not a key", "y", "box", false); err == nil {
		t.Error("invalid key accepted")
	}

	// Persisted per room and reloaded.
	if _, err := os.Stat(filepath.Join(dir, RoomFile(room.ID))); err != nil {
		t.Fatalf("room file: %v", err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, m, ok := s2.Lookup(box)
	if !ok || r.ID != room.ID || m.Name != "gpu-1" || m.Role != "box" || m.Admin {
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
	if _, err := s2.CreateRoom(admin); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

func TestKeys(t *testing.T) {
	s, _ := Open("")
	admin, agent, box := newKey(t), newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	s.AddMember(room.ID, agent, "mac", "agent", false)
	s.AddMember(room.ID, box, "gpu", "box", true) // a box that is also an admin
	room, _ = s.Room(room.ID)
	if got := room.AdminKeys(); len(got) != 2 {
		t.Fatalf("AdminKeys = %v", got)
	}
	if got := room.RoleKeys("agent"); len(got) != 1 || got[0] != agent {
		t.Fatalf("RoleKeys(agent) = %v", got)
	}
}

// Node role and admin are independent: either can change without the other.
func TestUpdateMember(t *testing.T) {
	s, _ := Open("")
	admin, box := newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	s.AddMember(room.ID, box, "gpu", "box", false)

	m, err := s.UpdateMember(room.ID, "admin", "laptop", "agent", true)
	if err != nil || m.Name != "laptop" || m.Role != "agent" || !m.Admin || m.Key != admin {
		t.Fatalf("update: %+v %v", m, err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", "agent", false); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("dropping last admin: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", "", false); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("no access at all: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "gpu", "agent", true); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "nope", "x", "box", false); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	if _, _, ok := s.Lookup(admin); !ok {
		t.Fatal("key index lost after update")
	}
}

// Members without a valid role/admin (e.g. the old {"roles": [...]} format)
// are skipped with a warning rather than migrated.
func TestInvalidMembersWarn(t *testing.T) {
	dir := t.TempDir()
	k1, k2 := newKey(t), newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("old-room-01")), []byte(`{"id":"old-room-01","members":[
		{"name":"admin","key":"`+k1+`","roles":["admin","agent"]},
		{"name":"gpu","key":"`+k2+`","role":"box"}]}`), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Lookup(k1); ok {
		t.Error("old-format member loaded")
	}
	if _, m, ok := s.Lookup(k2); !ok || m.Role != "box" {
		t.Errorf("valid member: %+v", m)
	}
	if len(s.Warnings) != 2 || !strings.Contains(s.Warnings[0], `"admin"`) || !strings.Contains(s.Warnings[1], "no admin") {
		t.Errorf("warnings = %q", s.Warnings)
	}
}
