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

var (
	nodeOnly  = Access{Node: true}
	reachable = Access{Node: true, Reachable: true}
	adminOnly = Access{Admin: true}
)

func TestRoomLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	admin, box := newKey(t), newKey(t)

	room, err := s.CreateRoom(admin + " meng@MacBook-Pro.local")
	if err != nil {
		t.Fatal(err)
	}
	r, m, _, _ := s.Lookup(admin)
	if r.ID != room.ID || !m.Admin || m.Node || m.Name != "macbook-pro" || !m.NameAuto {
		t.Fatalf("creator: %+v", m)
	}
	if _, err := s.CreateRoom(admin); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddMember(room.ID, box+" me@gpu-1", "gpu-1", reachable); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key, name string
		a         Access
		want      error
	}{
		{box, "other", nodeOnly, ErrKeyTaken},
		{newKey(t), "gpu-1", nodeOnly, ErrNameTaken},
		{newKey(t), "Bad Name", nodeOnly, ErrBadName},
		{newKey(t), "a.b", nodeOnly, ErrBadName},
		{newKey(t), "a_b", nodeOnly, ErrBadName},
		{newKey(t), "trailing-", nodeOnly, ErrBadName},
		{newKey(t), "x", Access{Reachable: true}, ErrNoAccess},
	} {
		if _, err := s.AddMember(room.ID, c.key, c.name, c.a); !errors.Is(err, c.want) {
			t.Errorf("AddMember(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddMember(room.ID, "not a key", "y", nodeOnly); err == nil {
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
	r, m, ok, _ := s2.Lookup(box)
	if !ok || r.ID != room.ID || m.Name != "gpu-1" || !m.Node || !m.Reachable || m.Admin || m.NameAuto {
		t.Fatalf("reload lookup: %v %+v %+v", ok, r, m)
	}

	if _, err := s2.RemoveMember(room.ID, "macbook-pro"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("removing last admin: %v", err)
	}
	if _, err := s2.RemoveMember(room.ID, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s2.Lookup(box); ok {
		t.Fatal("revoked key still found")
	}
	if _, err := s2.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, RoomFile(room.ID))); !os.IsNotExist(err) {
		t.Fatalf("closed room's file still exists: %v", err)
	}
	if _, _, ok, _ := s2.Lookup(admin); ok {
		t.Fatal("closed room's key still found")
	}
	if _, err := s2.CreateRoom(admin); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

// A node's free-text note round-trips through the room file and is capped.
func TestSetNote(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	room, _ := s.CreateRoom(newKey(t))
	box := newKey(t)
	s.AddMember(room.ID, box, "gpu", nodeOnly)

	m, err := s.SetNote(room.ID, "gpu", "  gpu:   training\n")
	if err != nil || m.Note != "gpu: training" {
		t.Fatalf("SetNote: %+v %v", m, err)
	}
	if _, m, ok, _ := s.Lookup(box); !ok || m.Note != "gpu: training" {
		t.Fatalf("lookup note: %+v", m)
	}
	if _, err := s.SetNote(room.ID, "nope", "x"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	// Persisted and reloaded.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, m, ok, _ := s2.Lookup(box); !ok || m.Note != "gpu: training" {
		t.Fatalf("reloaded note: %+v", m)
	}
	// Long notes are capped at MaxNote runes, not bytes.
	m, _ = s.SetNote(room.ID, "gpu", strings.Repeat("é", MaxNote+10))
	if got := []rune(m.Note); len(got) != MaxNote {
		t.Fatalf("capped note has %d runes", len(got))
	}
}

func TestNormalizeNote(t *testing.T) {
	for in, want := range map[string]string{
		"  gpu:  training \n": "gpu: training",
		"a\tb\rc":             "a b c",
		"":                    "",
		"\x1b[31mred":         "[31mred",
	} {
		if got := NormalizeNote(in); got != want {
			t.Errorf("NormalizeNote(%q) = %q, want %q", in, got, want)
		}
	}
}

func memStore(t *testing.T) Store {
	t.Helper()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNodes(t *testing.T) { testNodes(t, memStore(t)) }

func testNodes(t *testing.T, s Store) {
	admin, a, b := newKey(t), newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	s.AddMember(room.ID, b, "zeta", nodeOnly)
	s.AddMember(room.ID, a, "alpha", Access{Node: true, Admin: true})
	room, _, _ = s.Room(room.ID)
	if got := room.AdminKeys(); len(got) != 2 {
		t.Fatalf("AdminKeys = %v", got)
	}
	if n := room.Nodes(); len(n) != 2 || n[0].Name != "alpha" || n[1].Name != "zeta" {
		t.Fatalf("Nodes = %+v", n)
	}
}

// Node and admin are independent: either can change without the other.
func TestUpdateMember(t *testing.T) { testUpdateMember(t, memStore(t)) }

func testUpdateMember(t *testing.T, s Store) {
	admin, box := newKey(t), newKey(t)
	room, _ := s.CreateRoom(admin)
	self := room.Members[0].Name
	s.AddMember(room.ID, box, "gpu", nodeOnly)

	m, err := s.UpdateMember(room.ID, self, "laptop", Access{Node: true, Admin: true})
	if err != nil || m.Name != "laptop" || !m.Node || !m.Admin || m.Key != admin || m.NameAuto {
		t.Fatalf("update: %+v %v", m, err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", nodeOnly); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("dropping last admin: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", Access{}); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("no access at all: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "gpu", Access{Node: true, Admin: true}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "nope", "x", nodeOnly); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	// Reachable is meaningless without node.
	if m, _ := s.UpdateMember(room.ID, "laptop", "laptop", Access{Reachable: true, Admin: true}); m.Reachable {
		t.Fatalf("reachable non-node: %+v", m)
	}
	if _, _, ok, _ := s.Lookup(admin); !ok {
		t.Fatal("key index lost after update")
	}
}

func TestNormalizeName(t *testing.T) {
	for in, want := range map[string]string{
		"meng@MacBook-Pro.local":       "macbook-pro",
		"GPU-1.example.com":            "gpu-1",
		"laptop":                       "laptop",
		"":                             "",
		"me@my host":                   "my-host",
		"a__b--c":                      "a-b-c",
		"--x--":                        "x",
		"me@":                          "",
		"user@a@b.c":                   "b",
		"Ünïcode box":                  "n-code-box",
		strings.Repeat("ab", 20):       strings.Repeat("ab", 16),
		strings.Repeat("a", 31) + "-b": strings.Repeat("a", 31),
	} {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
		if got := NormalizeName(in); got != "" && !ValidName(got) {
			t.Errorf("NormalizeName(%q) = %q is not a valid name", in, got)
		}
	}
}

func TestDerivedNames(t *testing.T) { testDerivedNames(t, memStore(t)) }

func testDerivedNames(t *testing.T, s Store) {
	admin := newKey(t)
	room, _ := s.CreateRoom(admin) // no comment: fallback
	if n := room.Members[0].Name; !strings.HasPrefix(n, "admin-") || len(n) != len("admin-")+4 {
		t.Fatalf("fallback admin name %q", n)
	}
	k1, k2, k3, k4 := newKey(t), newKey(t), newKey(t), newKey(t)
	for i, c := range []struct{ key, want string }{
		{k1 + " me@gpu", "gpu"},
		{k2 + " other@gpu.lan", "gpu-1"},
		{k3 + " gpu", "gpu-2"},
	} {
		m, err := s.AddMember(room.ID, c.key, "", nodeOnly)
		if err != nil || m.Name != c.want || !m.NameAuto {
			t.Fatalf("%d: %+v %v, want %q", i, m, err, c.want)
		}
	}
	m, _ := s.AddMember(room.ID, k4, "", nodeOnly)
	if !strings.HasPrefix(m.Name, "node-") {
		t.Fatalf("fallback node name %q", m.Name)
	}

	// First connect renames an automatic node after its hostname, once.
	m, changed, err := s.NameFromHost(room.ID, k4, "Build-Box.corp.example")
	if err != nil || !changed || m.Name != "build-box" || m.NameAuto {
		t.Fatalf("first connect: %+v %v %v", m, changed, err)
	}
	if m, changed, _ := s.NameFromHost(room.ID, k4, "other"); changed || m.Name != "build-box" {
		t.Fatalf("second connect renamed: %+v", m)
	}
	// Conflicts get a suffix; the node's own name doesn't conflict.
	if m, _, _ := s.NameFromHost(room.ID, k3, "gpu"); m.Name != "gpu-2" || m.NameAuto {
		t.Fatalf("own name: %+v", m)
	}
	if m, _, _ := s.NameFromHost(room.ID, k2, "gpu-2"); m.Name != "gpu-2-1" {
		t.Fatalf("conflict: %+v", m)
	}
	// A manual name is never overwritten.
	s.UpdateMember(room.ID, "gpu", "mine", nodeOnly)
	if m, changed, _ := s.NameFromHost(room.ID, k1, "host"); changed || m.Name != "mine" {
		t.Fatalf("manual name changed: %+v", m)
	}

	// Suffixes trim the base to fit 32.
	long := strings.Repeat("x", 32)
	r := Room{Members: []Member{{Name: long, Key: "a"}}}
	if got := UniqueName(r, long, ""); got != strings.Repeat("x", 30)+"-1" {
		t.Fatalf("UniqueName long = %q", got)
	}
}

// Members with neither node nor admin (e.g. the M1 {"role": "box"} format)
// are skipped with a warning rather than migrated.
func TestInvalidMembersWarn(t *testing.T) {
	dir := t.TempDir()
	k1, k2 := newKey(t), newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("old-room-01")), []byte(`{"id":"old-room-01","members":[
		{"name":"admin","key":"`+k1+`","role":"agent"},
		{"name":"gpu","key":"`+k2+`","node":true}]}`), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s.Lookup(k1); ok {
		t.Error("old-format member loaded")
	}
	if _, m, ok, _ := s.Lookup(k2); !ok || !m.Node {
		t.Errorf("valid member: %+v", m)
	}
	if len(s.Warnings()) != 2 || !strings.Contains(s.Warnings()[0], `"admin"`) || !strings.Contains(s.Warnings()[1], "no admin") {
		t.Errorf("warnings = %q", s.Warnings())
	}
}

// A device (paired browser) is neither node nor admin, persists, and is
// named after its label.
func TestDevices(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	room, _ := s.CreateRoom(newKey(t))
	dk := newKey(t)
	m, err := s.AddDevice(room.ID, dk, "Chrome macOS")
	if err != nil || m.Name != "chrome-macos" || !m.Device || m.Node || m.Admin || m.Label() != "device" {
		t.Fatalf("add device: %+v %v", m, err)
	}
	// Same key again is a no-op; another browser with the same label is renamed.
	if again, err := s.AddDevice(room.ID, dk, "x"); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	if m2, _ := s.AddDevice(room.ID, newKey(t), "chrome-macos"); m2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v", m2)
	}
	// Device access excludes the other flags.
	if m, _ := s.UpdateMember(room.ID, "chrome-macos", "laptop-chrome", Access{Device: true, Admin: true, Node: true}); m.Admin || m.Node || !m.Device {
		t.Fatalf("update: %+v", m)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices()) != 2 || len(r.Nodes()) != 0 || len(r.AdminKeys()) != 1 {
		t.Fatalf("room: %+v", r)
	}
	s2, err := Open(dir)
	if err != nil || len(s2.Warnings()) != 0 {
		t.Fatalf("reopen: %v %v", err, s2.Warnings())
	}
	if _, m, ok, _ := s2.Lookup(dk); !ok || !m.Device || m.Name != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", m)
	}
}
