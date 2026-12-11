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
	sshDevice = Access{Kind: KindSSH}
)

func TestRoomLifecycle(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	owner, box := newKey(t), newKey(t)

	room, err := s.CreateRoom(owner + " dev@Workstation-A.local")
	if err != nil {
		t.Fatal(err)
	}
	r, m, _, _ := s.Lookup(owner)
	if r.ID != room.ID || m.Kind != KindSSH || m.Node || m.Name != "workstation-a" {
		t.Fatalf("creator: %+v", m)
	}
	if _, err := s.CreateRoom(owner); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddMember(room.ID, box+" me@box-1", "box-1", nodeOnly); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key, name string
		a         Access
		want      error
	}{
		{box, "other", nodeOnly, ErrKeyTaken},
		{newKey(t), "box-1", nodeOnly, ErrNameTaken},
		{newKey(t), "Bad Name", nodeOnly, ErrBadName},
		{newKey(t), "a.b", nodeOnly, ErrBadName},
		{newKey(t), "a_b", nodeOnly, ErrBadName},
		{newKey(t), "trailing-", nodeOnly, ErrBadName},
		{newKey(t), "x", Access{}, ErrNoAccess},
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
	if !ok || r.ID != room.ID || m.Name != "box-1" || !m.Node || m.Kind != "" {
		t.Fatalf("reload lookup: %v %+v %+v", ok, r, m)
	}

	if _, err := s2.RemoveMember(room.ID, "workstation-a"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("removing last device: %v", err)
	}
	if _, err := s2.RemoveMember(room.ID, "box-1"); err != nil {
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
	if _, _, ok, _ := s2.Lookup(owner); ok {
		t.Fatal("closed room's key still found")
	}
	if _, err := s2.CreateRoom(owner); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

// A node's free-text note round-trips through the room file and is capped.
func TestSetNote(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	owner, a, b := newKey(t), newKey(t), newKey(t)
	room, _ := s.CreateRoom(owner)
	s.AddMember(room.ID, b, "zeta", nodeOnly)
	s.AddMember(room.ID, a, "alpha", Access{Kind: KindSSH, Node: true})
	room, _, _ = s.Room(room.ID)
	if got := room.DeviceKeys(); len(got) != 2 {
		t.Fatalf("DeviceKeys = %v", got)
	}
	if n := room.Nodes(); len(n) != 2 || n[0].Name != "alpha" || n[1].Name != "zeta" {
		t.Fatalf("Nodes = %+v", n)
	}
}

// Node and device are independent: either can change without the other.
func TestUpdateMember(t *testing.T) { testUpdateMember(t, memStore(t)) }

func testUpdateMember(t *testing.T, s Store) {
	owner, box := newKey(t), newKey(t)
	room, _ := s.CreateRoom(owner)
	self := room.Members[0].Name
	s.AddMember(room.ID, box, "gpu", nodeOnly)

	m, err := s.UpdateMember(room.ID, self, "laptop", Access{Kind: KindSSH, Node: true})
	if err != nil || m.Name != "laptop" || !m.Node || m.Kind != KindSSH || m.Key != owner {
		t.Fatalf("update: %+v %v", m, err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", nodeOnly); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("dropping last device: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "laptop", Access{}); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("no access at all: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "laptop", "gpu", Access{Kind: KindSSH, Node: true}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := s.UpdateMember(room.ID, "nope", "x", nodeOnly); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing member: %v", err)
	}
	if _, _, ok, _ := s.Lookup(owner); !ok {
		t.Fatal("key index lost after update")
	}
}

func TestDerivedNames(t *testing.T) { testDerivedNames(t, memStore(t)) }

func testDerivedNames(t *testing.T, s Store) {
	owner := newKey(t)
	room, _ := s.CreateRoom(owner) // no comment: fallback
	if n := room.Members[0].Name; !strings.HasPrefix(n, "device-") || len(n) != len("device-")+4 {
		t.Fatalf("fallback device name %q", n)
	}
	k1, k2, k3, k4 := newKey(t), newKey(t), newKey(t), newKey(t)
	for i, c := range []struct{ key, want string }{
		{k1 + " me@box", "box"},
		{k2 + " other@box.lan", "box-1"},
		{k3 + " box", "box-2"},
	} {
		m, err := s.AddMember(room.ID, c.key, "", nodeOnly)
		if err != nil || m.Name != c.want {
			t.Fatalf("%d: %+v %v, want %q", i, m, err, c.want)
		}
	}
	m, _ := s.AddMember(room.ID, k4, "", nodeOnly)
	if !strings.HasPrefix(m.Name, "node-") {
		t.Fatalf("fallback node name %q", m.Name)
	}

	// The derived name is the name; only a human rename changes it.
	if m, err := s.UpdateMember(room.ID, "box", "mine", nodeOnly); err != nil || m.Name != "mine" {
		t.Fatalf("rename: %+v %v", m, err)
	}

	// Suffixes trim the base to fit 32.
	long := strings.Repeat("x", 32)
	r := Room{Members: []Member{{Name: long, Key: "a"}}}
	if got := UniqueName(r, long, ""); got != strings.Repeat("x", 30)+"-1" {
		t.Fatalf("UniqueName long = %q", got)
	}
}

// Members with neither node nor device (e.g. the legacy {"role": "box"}
// format) are skipped with a warning rather than migrated.
func TestInvalidMembersWarn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	k1, k2 := newKey(t), newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("old-room-01")), []byte(`{"id":"old-room-01","members":[
		{"name":"box","key":"`+k1+`","role":"agent"},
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
	if len(s.Warnings()) != 2 || !strings.Contains(s.Warnings()[0], `"box"`) || !strings.Contains(s.Warnings()[1], "no device") {
		t.Errorf("warnings = %q", s.Warnings())
	}

	// A room with only a paired app key (no ssh device) also warns on load.
	dirApp := t.TempDir()
	ak := newKey(t)
	os.WriteFile(filepath.Join(dirApp, RoomFile("app-only-01")), []byte(`{"id":"app-only-01","members":[
		{"name":"iphone","key":"`+ak+`","kind":"app"}]}`), 0o600)
	sApp, err := Open(dirApp)
	if err != nil {
		t.Fatal(err)
	}
	if len(sApp.Warnings()) != 1 || !strings.Contains(sApp.Warnings()[0], "no device") {
		t.Errorf("app-only room warnings = %q", sApp.Warnings())
	}
}

// A device (a paired app) is not a node, persists, and is named after its
// label.
func TestDevices(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, _ := Open(dir)
	room, _ := s.CreateRoom(newKey(t))
	dk := newKey(t)
	m, err := s.AddDevice(room.ID, dk, "Chrome macOS")
	if err != nil || m.Name != "chrome-macos" || m.Kind != KindApp || m.Node || m.Label() != "app" {
		t.Fatalf("add device: %+v %v", m, err)
	}
	// Same key again is a no-op; another browser with the same label is renamed.
	if again, err := s.AddDevice(room.ID, dk, "x"); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	if m2, _ := s.AddDevice(room.ID, newKey(t), "chrome-macos"); m2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v", m2)
	}
	// An app excludes the other flags.
	if m, _ := s.UpdateMember(room.ID, "chrome-macos", "laptop-chrome", Access{Kind: KindApp, Node: true}); m.Kind != KindApp || m.Node {
		t.Fatalf("update: %+v", m)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices()) != 3 || len(r.Nodes()) != 0 || len(r.DeviceKeys()) != 3 {
		t.Fatalf("room: %+v", r)
	}
	s2, err := Open(dir)
	if err != nil || len(s2.Warnings()) != 0 {
		t.Fatalf("reopen: %v %v", err, s2.Warnings())
	}
	if _, m, ok, _ := s2.Lookup(dk); !ok || m.Kind != KindApp || m.Name != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", m)
	}
}

// A room must always keep at least one KindSSH device: paired KindApp keys are
// access-only and cannot substitute for the last SSH admin key on remove or
// demote, whereas removing a KindApp key while a KindSSH key remains is allowed.
func TestLastSSHDeviceProtectedWithAppPresent(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	adminName := room.Members[0].Name
	if _, err := s.AddDevice(room.ID, newKey(t), "iphone"); err != nil {
		t.Fatal(err)
	}

	// Removing the last KindSSH key fails even though a KindApp key exists.
	if _, err := s.RemoveMember(room.ID, adminName); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveMember(last ssh with app present) = %v, want ErrLastDevice", err)
	}
	// Demoting the last KindSSH key to node-only fails.
	if _, err := s.UpdateMember(room.ID, adminName, adminName, Access{Node: true}); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("UpdateMember(last ssh -> node-only) = %v, want ErrLastDevice", err)
	}
	// Demoting the last KindSSH key to KindApp also fails.
	if _, err := s.UpdateMember(room.ID, adminName, adminName, Access{Kind: KindApp}); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("UpdateMember(last ssh -> app) = %v, want ErrLastDevice", err)
	}

	// Removing the KindApp key while a KindSSH key remains succeeds.
	if _, err := s.RemoveMember(room.ID, "iphone"); err != nil {
		t.Fatalf("RemoveMember(app) = %v, want nil", err)
	}

	// Adding a second KindSSH key allows removing or demoting the first.
	if _, err := s.AddMember(room.ID, newKey(t), "backup-ssh", Access{Kind: KindSSH}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateMember(room.ID, adminName, adminName, Access{Kind: KindApp}); err != nil {
		t.Fatalf("UpdateMember(ssh -> app with second ssh present) = %v, want nil", err)
	}
	if _, err := s.RemoveMember(room.ID, "backup-ssh"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveMember(remaining last ssh) = %v, want ErrLastDevice", err)
	}
}
