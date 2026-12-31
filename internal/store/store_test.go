package store

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

func newECDSAKey(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return KeyString(pk)
}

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
	res, ok, _ := s.Lookup(owner)
	if !ok || res.Room.ID != room.ID || !res.IsDevice() || res.IsNode() || res.Name() != "workstation-a" {
		t.Fatalf("creator: %+v", res)
	}
	if _, err := s.CreateRoom(owner); !errors.Is(err, ErrRoomCreated) {
		t.Fatalf("second CreateRoom: %v", err)
	}
	if _, err := s.AddNode(room.ID, box+" me@box-1", "box-1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key, name string
		want      error
	}{
		{box, "other", ErrKeyTaken},
		{newKey(t), "box-1", ErrNameTaken},
		{newKey(t), "Bad Name", ErrBadName},
		{newKey(t), "a.b", ErrBadName},
		{newKey(t), "a_b", ErrBadName},
		{newKey(t), "trailing-", ErrBadName},
	} {
		if _, err := s.AddNode(room.ID, c.key, c.name); !errors.Is(err, c.want) {
			t.Errorf("AddNode(%s): %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := s.AddDevice(room.ID, newKey(t), "Bad Name"); !errors.Is(err, ErrBadName) {
		t.Errorf("AddDevice(bad name): %v, want %v", err, ErrBadName)
	}
	if _, err := s.AddDevice(room.ID, newKey(t), "box-1"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("AddDevice(taken name): %v, want %v", err, ErrNameTaken)
	}
	if _, err := s.AddNode(room.ID, "not a key", "y"); err == nil {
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
	res, ok, _ = s2.Lookup(box)
	if !ok || res.Room.ID != room.ID || res.Name() != "box-1" || !res.IsNode() || res.IsDevice() {
		t.Fatalf("reload lookup: %v %+v", ok, res)
	}

	if _, err := s2.RemoveDevice(room.ID, "workstation-a"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("removing last device: %v", err)
	}
	if _, err := s2.RemoveNode(room.ID, "box-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s2.Lookup(box); ok {
		t.Fatal("revoked key still found")
	}
	if _, err := s2.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.CloseRoom(room.ID); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("closing twice: %v", err)
	}
	rawClosed, err := os.ReadFile(filepath.Join(dir, RoomFile(room.ID)))
	if err != nil {
		t.Fatalf("tombstone file missing: %v", err)
	}
	var tomb Room
	if err := json.Unmarshal(rawClosed, &tomb); err != nil {
		t.Fatalf("unmarshal tombstone: %v", err)
	}
	if tomb.ClosedAt == nil || len(tomb.Devices) != 0 || len(tomb.Nodes) != 0 {
		t.Fatalf("unexpected tombstone contents: %+v", tomb)
	}
	if _, ok, _ := s2.Room(room.ID); ok {
		t.Fatal("closed room still found via Room")
	}
	if _, ok, _ := s2.Lookup(owner); ok {
		t.Fatal("closed room's key still found")
	}
	if _, err := s2.CreateRoom(owner); err != nil { // a freed key can start over
		t.Fatal(err)
	}
}

func TestSetNodeRestricted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	box := newKey(t)
	if _, err := s.AddNode(room.ID, box, "sandbox"); err != nil {
		t.Fatal(err)
	}
	r0, _, _ := s.Room(room.ID)
	if r0.Nodes[0].Restricted {
		t.Fatal("new node should default to Restricted=false")
	}

	// Re-setting false -> false is a no-op and does not advance Rev.
	if n, err := s.SetNodeRestricted(room.ID, "sandbox", false); err != nil || n.Restricted {
		t.Fatalf("SetNodeRestricted(false): %+v %v", n, err)
	}
	r1, _, _ := s.Room(room.ID)
	if r1.Rev != r0.Rev {
		t.Fatalf("no-op SetNodeRestricted(false) advanced Rev %d -> %d", r0.Rev, r1.Rev)
	}

	// Flipping false -> true advances Rev and persists across reload.
	if n, err := s.SetNodeRestricted(room.ID, "sandbox", true); err != nil || !n.Restricted {
		t.Fatalf("SetNodeRestricted(true): %+v %v", n, err)
	}
	r2, _, _ := s.Room(room.ID)
	if r2.Rev != r0.Rev+1 {
		t.Fatalf("flip to true Rev = %d, want %d", r2.Rev, r0.Rev+1)
	}

	// Re-setting true -> true is a no-op and does not advance Rev.
	if n, err := s.SetNodeRestricted(room.ID, "sandbox", true); err != nil || !n.Restricted {
		t.Fatalf("repeat SetNodeRestricted(true): %+v %v", n, err)
	}
	r3, _, _ := s.Room(room.ID)
	if r3.Rev != r2.Rev {
		t.Fatalf("no-op SetNodeRestricted(true) advanced Rev %d -> %d", r2.Rev, r3.Rev)
	}

	// Persisted and reloaded.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := s2.Lookup(box); !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("reloaded restricted flag: %+v", res)
	}

	// Flipping true -> false advances Rev.
	if n, err := s.SetNodeRestricted(room.ID, "sandbox", false); err != nil || n.Restricted {
		t.Fatalf("SetNodeRestricted(false): %+v %v", n, err)
	}
	r4, _, _ := s.Room(room.ID)
	if r4.Rev != r2.Rev+1 {
		t.Fatalf("flip to false Rev = %d, want %d", r4.Rev, r2.Rev+1)
	}

	if _, err := s.SetNodeRestricted(room.ID, "nope", true); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing node: %v", err)
	}
	if _, err := s.SetNodeRestricted("no-such-room", "sandbox", true); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing room: %v", err)
	}
}

func TestSetNodeHostKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	box := newKey(t)
	if _, err := s.AddNode(room.ID, box, "sandbox"); err != nil {
		t.Fatal(err)
	}
	r0, _, _ := s.Room(room.ID)
	if r0.Nodes[0].HostKey != "" {
		t.Fatalf("new node HostKey = %q, want empty", r0.Nodes[0].HostKey)
	}

	const hostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISandboxHostKey"
	if n, err := s.SetNodeHostKey(room.ID, box, "  "+hostKey+"\n"); err != nil || n.HostKey != hostKey {
		t.Fatalf("SetNodeHostKey: (%+v, %v), want HostKey=%q", n, err, hostKey)
	}
	r1, _, _ := s.Room(room.ID)
	if r1.Rev != r0.Rev+1 {
		t.Fatalf("SetNodeHostKey Rev = %d, want %d", r1.Rev, r0.Rev+1)
	}

	// Re-setting the unchanged host key is a no-op: neither Rev nor the room
	// file on disk is updated.
	roomPath := filepath.Join(dir, RoomFile(room.ID))
	sentinel := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(roomPath, sentinel, sentinel); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SetNodeHostKey(room.ID, box, hostKey); err != nil || n.HostKey != hostKey {
		t.Fatalf("repeat SetNodeHostKey: (%+v, %v)", n, err)
	}
	r2, _, _ := s.Room(room.ID)
	if r2.Rev != r1.Rev {
		t.Fatalf("no-op SetNodeHostKey advanced Rev %d -> %d", r1.Rev, r2.Rev)
	}
	info, err := os.Stat(roomPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(sentinel) {
		t.Fatalf("no-op SetNodeHostKey rewrote %s (modtime %v != %v)", roomPath, info.ModTime(), sentinel)
	}

	// Persisted host key round-trips through reload.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := s2.Lookup(box); !ok || !res.IsNode() || res.Node.HostKey != hostKey {
		t.Fatalf("reloaded node HostKey = %+v, want %q", res.Node, hostKey)
	}

	if _, err := s.SetNodeHostKey(room.ID, newKey(t), hostKey); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing node: %v", err)
	}
	if _, err := s.SetNodeHostKey("no-such-room", box, hostKey); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing room: %v", err)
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

func openLocal(t *testing.T, dir string) Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNodes(t *testing.T) { testNodes(t, memStore(t)) }

func testNodes(t *testing.T, s Store) {
	owner, a, b := newKey(t), newKey(t), newKey(t)
	room, _ := s.CreateRoom(owner)
	s.AddNode(room.ID, b, "zeta")
	s.AddDevice(room.ID, a, "alpha")
	s.AddNode(room.ID, a, "alpha")
	room, _, _ = s.Room(room.ID)
	if _, okOwner := room.DeviceByKey(owner); len(room.Devices) != 2 || !okOwner {
		t.Fatalf("Devices = %+v", room.Devices)
	}
	if _, okA := room.DeviceByKey(a); !okA {
		t.Fatalf("Devices = %+v, missing %s", room.Devices, a)
	}
	if n := room.Nodes; len(n) != 2 || n[0].Name != "alpha" || n[1].Name != "zeta" {
		t.Fatalf("Nodes = %+v", n)
	}
}

// Renaming a dual-role key updates both its Device and Node entries together.
func TestRenameDualRole(t *testing.T) { testRenameDualRole(t, memStore(t)) }

func testRenameDualRole(t *testing.T, s Store) {
	owner, box := newKey(t), newKey(t)
	room, _ := s.CreateRoom(owner)
	self := room.Devices[0].Name
	s.AddNode(room.ID, box, "gpu")

	if _, err := s.AddNode(room.ID, owner, ""); err != nil {
		t.Fatalf("AddNode(owner): %v", err)
	}
	d, err := s.RenameDevice(room.ID, self, "laptop")
	if err != nil || d.Name != "laptop" || d.Key != owner {
		t.Fatalf("RenameDevice: %+v %v", d, err)
	}
	res, ok, _ := s.Lookup(owner)
	if !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "laptop" || res.Node.Name != "laptop" {
		t.Fatalf("lookup after RenameDevice: %+v", res)
	}
	if _, err := s.RemoveDevice(room.ID, "laptop"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("dropping last device: %v", err)
	}
	if _, err := s.RenameDevice(room.ID, "laptop", "gpu"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := s.UpdateNode(room.ID, "nope", "x"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing node: %v", err)
	}
	if _, err := s.UpdateNode(room.ID, "laptop", "workstation"); err != nil {
		t.Fatalf("UpdateNode: %v", err)
	}
	res, ok, _ = s.Lookup(owner)
	if !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "workstation" || res.Node.Name != "workstation" {
		t.Fatalf("lookup after UpdateNode: %+v", res)
	}
}

func TestDerivedNames(t *testing.T) { testDerivedNames(t, memStore(t)) }

func testDerivedNames(t *testing.T, s Store) {
	owner := newKey(t)
	room, _ := s.CreateRoom(owner) // no comment: fallback
	if n := room.Devices[0].Name; !strings.HasPrefix(n, "device-") || len(n) != len("device-")+4 {
		t.Fatalf("fallback device name %q", n)
	}
	k1, k2, k3, k4 := newKey(t), newKey(t), newKey(t), newKey(t)
	for i, c := range []struct{ key, want string }{
		{k1 + " me@box", "box"},
		{k2 + " other@box.lan", "box-1"},
		{k3 + " box", "box-2"},
	} {
		n, err := s.AddNode(room.ID, c.key, "")
		if err != nil || n.Name != c.want {
			t.Fatalf("%d: %+v %v, want %q", i, n, err, c.want)
		}
	}
	n, _ := s.AddNode(room.ID, k4, "")
	if !strings.HasPrefix(n.Name, "node-") {
		t.Fatalf("fallback node name %q", n.Name)
	}

	// The derived name is the name; only a human rename changes it.
	if n, err := s.UpdateNode(room.ID, "box", "mine"); err != nil || n.Name != "mine" {
		t.Fatalf("rename: %+v %v", n, err)
	}

	// Suffixes trim the base to fit 32.
	long := strings.Repeat("x", 32)
	r := Room{Nodes: []Node{{Name: long, Key: "a"}}}
	if got := UniqueName(r, long, ""); got != strings.Repeat("x", 30)+"-1" {
		t.Fatalf("UniqueName long = %q", got)
	}
}

// Legacy "kind" JSON fields on devices are ignored on load with no warning,
// and rooms with no devices warn on load.
func TestLegacyKindAndNoDeviceWarn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	k1, k2 := newKey(t), newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("empty-dev-01")), []byte(`{"id":"empty-dev-01","devices":[],"nodes":[
		{"name":"gpu","key":"`+k2+`"}]}`), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := s.Lookup(k2); !ok || !res.IsNode() {
		t.Errorf("valid node: %+v", res)
	}
	if len(s.Warnings()) != 1 || !strings.Contains(s.Warnings()[0], "no device") {
		t.Errorf("warnings = %q", s.Warnings())
	}

	// A room with only a formerly-"app" device loads cleanly with no warning
	// and is not reported as device-less.
	dirApp := t.TempDir()
	os.WriteFile(filepath.Join(dirApp, RoomFile("app-only-01")), []byte(`{"id":"app-only-01","devices":[
		{"name":"iphone","key":"`+k1+`","kind":"app"}]}`), 0o600)
	sApp, err := Open(dirApp)
	if err != nil {
		t.Fatal(err)
	}
	if len(sApp.Warnings()) != 0 {
		t.Errorf("legacy kind:app room warnings = %q, want none", sApp.Warnings())
	}
	if res, ok, _ := sApp.Lookup(k1); !ok || !res.IsDevice() || res.Name() != "iphone" {
		t.Errorf("legacy kind:app lookup = (%+v, %v), want device iphone", res, ok)
	}
}

// An enrolled device is not a node by default, persists, normalizes its label,
// suffixes on collision, and can also be added/enrolled as a node.
func TestDevices(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testDevices(t, openLocal(t, dir), func() Store { return openLocal(t, dir) })
}

func testDevices(t *testing.T, s Store, reopen func() Store) {
	t.Helper()
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	dk := newKey(t)
	d, err := s.EnrollDevice(room.ID, dk, "Chrome macOS")
	if err != nil || d.Name != "chrome-macos" || d.Label() != "device" {
		t.Fatalf("enroll device: %+v %v", d, err)
	}
	// Same key again is a no-op; another device with the same label is suffixed.
	if again, err := s.EnrollDevice(room.ID, dk, "x"); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-enroll: %+v %v", again, err)
	}
	if d2, err := s.EnrollDevice(room.ID, newKey(t), "chrome-macos"); err != nil || d2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v %v", d2, err)
	}
	if d3, err := s.EnrollDevice(room.ID, newKey(t), "!!"); err != nil || d3.Name != "device" {
		t.Fatalf("default-named device: %+v %v", d3, err)
	}
	// A key of another room is taken; explicit AddDevice on an existing device is ErrKeyTaken.
	other, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollDevice(other.ID, dk, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("device of another room: %v", err)
	}
	if _, err := s.AddDevice(room.ID, room.Devices[0].Key, "x"); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("existing device key via AddDevice: %v", err)
	}
	if r, _, _ := s.Room(room.ID); len(r.Devices) != 4 || len(r.Nodes) != 0 {
		t.Fatalf("room before AddNode: %+v", r)
	}
	// An enrolled device can also be added as a node (dual presence).
	if n, err := s.AddNode(room.ID, dk, ""); err != nil || n.Name != "chrome-macos" {
		t.Fatalf("AddNode(enrolled device) = (%+v, %v), want chrome-macos", n, err)
	}
	if d, err := s.RenameDevice(room.ID, "chrome-macos", "laptop-chrome"); err != nil || d.Name != "laptop-chrome" {
		t.Fatalf("rename: %+v %v", d, err)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices) != 4 || len(r.Nodes) != 1 {
		t.Fatalf("room: %+v", r)
	}
	s2 := reopen()
	if len(s2.Warnings()) != 0 {
		t.Fatalf("warnings: %v", s2.Warnings())
	}
	if res, ok, _ := s2.Lookup(dk); !ok || !res.IsDevice() || !res.IsNode() || res.Name() != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", res)
	}
}

// A room must always keep at least one device (whether added explicitly or
// enrolled): removing the first device succeeds once a second device exists,
// and removing the remaining last device returns ErrLastDevice.
func TestLastDeviceProtected(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	adminName := room.Devices[0].Name
	if _, err := s.RemoveDevice(room.ID, adminName); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveDevice(sole device) = %v, want ErrLastDevice", err)
	}

	if _, err := s.EnrollDevice(room.ID, newKey(t), "iphone"); err != nil {
		t.Fatal(err)
	}
	// With an enrolled device present, removing the original device succeeds.
	if _, err := s.RemoveDevice(room.ID, adminName); err != nil {
		t.Fatalf("RemoveDevice(first device with enrolled device present) = %v, want nil", err)
	}
	// The remaining enrolled device is now the last device and cannot be removed.
	if _, err := s.RemoveDevice(room.ID, "iphone"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveDevice(remaining last device) = %v, want ErrLastDevice", err)
	}

	// Adding another explicit device allows removing the enrolled one.
	if _, err := s.AddDevice(room.ID, newKey(t), "backup"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveDevice(room.ID, "iphone"); err != nil {
		t.Fatalf("RemoveDevice(enrolled with backup present) = %v, want nil", err)
	}
	if _, err := s.RemoveDevice(room.ID, "backup"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveDevice(remaining backup) = %v, want ErrLastDevice", err)
	}
}

// Room JSON carries "devices" and "nodes" and no "members".
func TestRoomJSONSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	owner, box := newKey(t), newKey(t)
	room, err := s.CreateRoom(owner + " me@laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNode(room.ID, box, "gpu"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, RoomFile(room.ID)))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal persisted room: %v", err)
	}
	if _, hasMembers := fields["members"]; hasMembers {
		t.Fatalf("persisted room JSON must not contain \"members\": %s", raw)
	}
	if _, hasDevices := fields["devices"]; !hasDevices {
		t.Fatalf("persisted room JSON missing \"devices\": %s", raw)
	}
	if _, hasNodes := fields["nodes"]; !hasNodes {
		t.Fatalf("persisted room JSON missing \"nodes\": %s", raw)
	}
}

// Dual-presence key index: a key present in both Devices and Nodes stays
// indexed until removed from both lists.
func TestDualPresenceKeyIndex(t *testing.T) {
	t.Parallel()
	s := memStore(t)
	local := s.(*Local)
	testDualPresenceKeyIndex(t, s, func(key string) (string, bool) {
		local.mu.Lock()
		defer local.mu.Unlock()
		id, ok := local.byKey[key]
		return id, ok
	})
}

func testDualPresenceKeyIndex(t *testing.T, s Store, keyOwner func(key string) (roomID string, indexed bool)) {
	t.Helper()
	admin, dual := newKey(t), newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDevice(room.ID, dual, "workstation"); err != nil {
		t.Fatalf("AddDevice: %v", err)
	}
	if _, err := s.AddNode(room.ID, dual, ""); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	res, ok, err := s.Lookup(dual)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "workstation" || res.Node.Name != "workstation" {
		t.Fatalf("Lookup(dual) = (%+v, %v, %v)", res, ok, err)
	}

	// Remove from Devices: still a Node, so key remains indexed.
	if _, err := s.RemoveDevice(room.ID, "workstation"); err != nil {
		t.Fatalf("RemoveDevice: %v", err)
	}
	res, ok, err = s.Lookup(dual)
	if err != nil || !ok || res.IsDevice() || !res.IsNode() {
		t.Fatalf("Lookup after RemoveDevice = (%+v, %v, %v)", res, ok, err)
	}
	if gotOwner, indexed := keyOwner(dual); !indexed || gotOwner != room.ID {
		t.Fatalf("keyOwner(dual) after RemoveDevice = (%q, %v), want (%q, true)", gotOwner, indexed, room.ID)
	}

	// Remove from Nodes: now in neither list, so key is released.
	if _, err := s.RemoveNode(room.ID, "workstation"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if _, ok, err := s.Lookup(dual); err != nil || ok {
		t.Fatalf("Lookup after RemoveNode = (%v, %v), want (false, nil)", ok, err)
	}
	if gotOwner, stillIndexed := keyOwner(dual); stillIndexed {
		t.Fatalf("key index still holds dual key (%q) after removal from both lists", gotOwner)
	}
}

func TestAddDeviceOnNodeOnlyKeyAllowed(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	admin, nodeKey := newKey(t), newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNode(room.ID, nodeKey, "box"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	if _, err := s.AddDevice(room.ID, nodeKey, ""); err != nil {
		t.Fatalf("AddDevice(node-only key) = %v, want nil", err)
	}
	r, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room(%q) = (%v, %v)", room.ID, ok, err)
	}
	if len(r.Devices) != 2 || len(r.Nodes) != 1 {
		t.Fatalf("room after AddDevice: %d devices, %d nodes, want 2 and 1", len(r.Devices), len(r.Nodes))
	}
	res, ok, err := s.Lookup(nodeKey)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "box" {
		t.Fatalf("Lookup(nodeKey) = (%+v, %v, %v), want IsDevice && IsNode named box", res, ok, err)
	}
}

func TestRoomIDWordlistsAndFormat(t *testing.T) {
	t.Parallel()
	wordRE := regexp.MustCompile(`^[a-z]{3,8}$`)

	checkList := func(name string, words []string, required []string) {
		t.Helper()
		if len(words) != 128 {
			t.Fatalf("%s has %d words, want 128", name, len(words))
		}
		seen := make(map[string]struct{}, len(words))
		for _, w := range words {
			if !wordRE.MatchString(w) {
				t.Errorf("%s contains invalid word %q (want ^[a-z]{3,8}$)", name, w)
			}
			if _, dup := seen[w]; dup {
				t.Errorf("%s contains duplicate word %q", name, w)
			}
			seen[w] = struct{}{}
		}
		for _, req := range required {
			if _, ok := seen[req]; !ok {
				t.Errorf("%s missing legacy word %q", name, req)
			}
		}
	}

	checkList("adjectives", adjectives, []string{
		"amber", "brisk", "calm", "dusky", "eager", "fuzzy", "gentle", "hazy",
		"icy", "jolly", "keen", "lucky", "misty", "nimble", "olive", "plucky",
		"quiet", "rusty", "sunny", "tidy", "witty",
	})
	checkList("animals", animals, []string{
		"otter", "badger", "crane", "dingo", "egret", "ferret", "gecko", "heron",
		"ibis", "koala", "lemur", "marmot", "newt", "ocelot", "panda", "quokka",
		"raven", "stoat", "tapir", "walrus", "yak",
	})

	if len(roomIDBase32) != 32 {
		t.Fatalf("roomIDBase32 len = %d, want 32", len(roomIDBase32))
	}
	for _, forbidden := range "ilou" {
		if strings.ContainsRune(roomIDBase32, forbidden) {
			t.Errorf("roomIDBase32 must exclude %q", forbidden)
		}
	}

	// roomIDRE accepts both legacy 2-digit IDs and new 6-char base32 IDs.
	for _, id := range []string{"hazy-gecko-59", "hazy-gecko-7k3m9p"} {
		if !roomIDRE.MatchString(id) {
			t.Errorf("roomIDRE rejected %q", id)
		}
	}

	newIDRE := regexp.MustCompile(`^[a-z]{3,8}-[a-z]{3,8}-[0-9a-hjkmnp-tv-z]{6}$`)
	for range 200 {
		id := randomRoomID()
		if !roomIDRE.MatchString(id) {
			t.Fatalf("randomRoomID %q does not match roomIDRE", id)
		}
		if !newIDRE.MatchString(id) {
			t.Fatalf("randomRoomID %q does not match <adj>-<animal>-<6 base32>", id)
		}
		parts := strings.Split(id, "-")
		if !slices.Contains(adjectives, parts[0]) {
			t.Fatalf("randomRoomID %q: unknown adjective %q", id, parts[0])
		}
		if !slices.Contains(animals, parts[1]) {
			t.Fatalf("randomRoomID %q: unknown animal %q", id, parts[1])
		}
	}
}

func TestLocalCloseRoomTombstoneAndReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	local := s.(*Local)
	owner := newKey(t)
	room, err := s.CreateRoom(owner)
	if err != nil {
		t.Fatal(err)
	}
	closedID := room.ID

	if _, err := s.CloseRoom(closedID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseRoom(closedID); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("second CloseRoom = %v, want ErrNoRoom", err)
	}
	if _, ok, err := s.Room(closedID); err != nil || ok {
		t.Fatalf("Room(closed) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := s.Lookup(owner); err != nil || ok {
		t.Fatalf("Lookup(owner) = (%v, %v), want (false, nil)", ok, err)
	}

	// CreateRoom must skip the closed ID and use the next free candidate.
	freshID := "calm-otter-234567"
	calls := 0
	local.roomIDGen = func() string {
		calls++
		if calls == 1 {
			return closedID
		}
		return freshID
	}
	next, err := s.CreateRoom(owner)
	if err != nil {
		t.Fatalf("CreateRoom after close: %v", err)
	}
	if next.ID != freshID {
		t.Fatalf("CreateRoom reused or picked wrong ID: got %q, want %q", next.ID, freshID)
	}
	if calls != 2 {
		t.Fatalf("roomIDGen called %d times, want 2", calls)
	}

	// Reload from disk: tombstone persists with no warnings, room stays absent,
	// and CreateRoom still refuses to reuse closedID.
	reloaded, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Warnings()) != 0 {
		t.Fatalf("reload warnings = %q, want none", reloaded.Warnings())
	}
	if _, ok, err := reloaded.Room(closedID); err != nil || ok {
		t.Fatalf("reloaded Room(closed) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := reloaded.CloseRoom(closedID); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("reloaded CloseRoom(closed) = %v, want ErrNoRoom", err)
	}
	reloadedLocal := reloaded.(*Local)
	freshID2 := "brisk-heron-345678"
	calls = 0
	reloadedLocal.roomIDGen = func() string {
		calls++
		if calls == 1 {
			return closedID
		}
		return freshID2
	}
	r2, err := reloaded.CreateRoom(newKey(t))
	if err != nil {
		t.Fatalf("reloaded CreateRoom: %v", err)
	}
	if r2.ID != freshID2 {
		t.Fatalf("reloaded CreateRoom got %q, want %q", r2.ID, freshID2)
	}
}

func TestLocalCreateRoomBoundedRetries(t *testing.T) {
	t.Parallel()
	s := memStore(t)
	local := s.(*Local)
	testCreateRoomBoundedRetries(t, s, func(fn func() string) { local.roomIDGen = fn })
}

func testCreateRoomBoundedRetries(t *testing.T, s Store, setGen func(func() string)) {
	t.Helper()
	existing, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Exhausted against an active room ID.
	attempts := 0
	setGen(func() string {
		attempts++
		return existing.ID
	})
	if _, err := s.CreateRoom(newKey(t)); err == nil {
		t.Fatal("CreateRoom succeeded despite always colliding with active room")
	}
	if attempts != maxRoomIDAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxRoomIDAttempts)
	}

	// Exhausted against a tombstoned room ID.
	if _, err := s.CloseRoom(existing.ID); err != nil {
		t.Fatal(err)
	}
	attempts = 0
	if _, err := s.CreateRoom(newKey(t)); err == nil {
		t.Fatal("CreateRoom succeeded despite always colliding with closed room")
	}
	if attempts != maxRoomIDAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, maxRoomIDAttempts)
	}
}

func TestLocalEnrollNodeAtRev(t *testing.T) {
	t.Parallel()
	testEnrollNodeAtRev(t, memStore(t))
}

func testEnrollNodeAtRev(t *testing.T, s Store) string {
	t.Helper()
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if room.Rev == 0 {
		t.Fatalf("new room Rev = 0, want > 0")
	}

	k1 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{ExpectedRev: room.Rev}); err != nil {
		t.Fatalf("EnrollNode(matching rev %d): %v", room.Rev, err)
	}

	// Replaying the same expectedRev must fail with ErrRevMismatch.
	k2 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{ExpectedRev: room.Rev}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("EnrollNode(replayed rev %d) = %v, want ErrRevMismatch", room.Rev, err)
	}
	if _, ok, err := s.Lookup(k2); err != nil || ok {
		t.Fatalf("replayed key Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}

	// expectedRev == 0 allows multiple enrollments regardless of current Rev.
	if _, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{}); err != nil {
		t.Fatalf("EnrollNode(rev=0, k2): %v", err)
	}
	k3 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k3, EnrollNodeOptions{}); err != nil {
		t.Fatalf("EnrollNode(rev=0, k3): %v", err)
	}
	r, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room: ok=%v err=%v", ok, err)
	}
	if len(r.Nodes) != 3 {
		t.Fatalf("room nodes = %d, want 3", len(r.Nodes))
	}
	for _, n := range r.Nodes {
		if n.Restricted {
			t.Fatalf("EnrollNode node %q has Restricted=true, want false", n.Name)
		}
	}
	return room.ID
}

func TestLocalEnrollNodeAtRevRestricted(t *testing.T) {
	t.Parallel()
	testEnrollNodeAtRevRestricted(t, memStore(t))
}

func testEnrollNodeAtRevRestricted(t *testing.T, s Store) string {
	t.Helper()
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Newly enrolled restricted node has Restricted=true.
	kRestricted := newKey(t)
	nd, err := s.EnrollNode(room.ID, kRestricted, EnrollNodeOptions{ExpectedRev: room.Rev, Restricted: true})
	if err != nil {
		t.Fatalf("EnrollNode(restricted=true): %v", err)
	}
	if !nd.Node.Restricted || nd.RotatedFrom != "" {
		t.Fatalf("returned EnrollNodeResult = %+v, want Restricted=true RotatedFrom=\"\"", nd)
	}
	if res, ok, err := s.Lookup(kRestricted); err != nil || !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("Lookup(kRestricted) = (%+v, ok=%v, err=%v), want Restricted=true", res, ok, err)
	}

	// Idempotent re-enroll with restricted=false preserves prior Restricted=true and does not advance Rev.
	rBefore, _, _ := s.Room(room.ID)
	nd2, err := s.EnrollNode(room.ID, kRestricted, EnrollNodeOptions{})
	if err != nil {
		t.Fatalf("re-enroll kRestricted(false): %v", err)
	}
	if !nd2.Node.Restricted {
		t.Fatalf("re-enroll kRestricted(false) changed Restricted to false, want preserved true")
	}
	rAfter, _, _ := s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev {
		t.Fatalf("idempotent re-enroll advanced Rev %d -> %d", rBefore.Rev, rAfter.Rev)
	}

	// Default EnrollNode creates an unrestricted node; re-enrolling with restricted=true preserves false.
	kUnrestricted := newKey(t)
	un, err := s.EnrollNode(room.ID, kUnrestricted, EnrollNodeOptions{})
	if err != nil {
		t.Fatalf("EnrollNode: %v", err)
	}
	if un.Node.Restricted {
		t.Fatalf("EnrollNode Restricted = true, want false")
	}
	rBefore, _, _ = s.Room(room.ID)
	un2, err := s.EnrollNode(room.ID, kUnrestricted, EnrollNodeOptions{Restricted: true})
	if err != nil {
		t.Fatalf("re-enroll kUnrestricted(true): %v", err)
	}
	if un2.Node.Restricted {
		t.Fatalf("re-enroll kUnrestricted(true) changed Restricted to true, want preserved false")
	}
	rAfter, _, _ = s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev {
		t.Fatalf("idempotent re-enroll advanced Rev %d -> %d", rBefore.Rev, rAfter.Rev)
	}
	if res, ok, err := s.Lookup(kUnrestricted); err != nil || !ok || !res.IsNode() || res.Node.Restricted {
		t.Fatalf("Lookup(kUnrestricted) = (%+v, ok=%v, err=%v), want Restricted=false", res, ok, err)
	}
	return room.ID
}

func TestLocalEnrollNodeNamed(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	k1 := newKey(t)
	n1, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{ExpectedRev: room.Rev, Name: "rig-1"})
	if err != nil || n1.Node.Name != "rig-1" {
		t.Fatalf("EnrollNode(named) = (%+v, %v), want rig-1", n1, err)
	}

	// Bad name fails with ErrBadName.
	if _, err := s.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "bad_name"}); !errors.Is(err, ErrBadName) {
		t.Fatalf("EnrollNode(bad_name) = %v, want ErrBadName", err)
	}

	// Duplicate name fails with ErrNameTaken (never suffixes with -1).
	k2 := newKey(t)
	if _, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{Name: "rig-1"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("EnrollNode(taken) = %v, want ErrNameTaken", err)
	}
	if _, ok, err := s.Lookup(k2); err != nil || ok {
		t.Fatalf("conflicting key Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}

	// Re-enrolling an already-enrolled key is an idempotent no-op (does not rename).
	n1Again, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{Name: "rig-other"})
	if err != nil || n1Again.Node.Name != "rig-1" {
		t.Fatalf("re-enroll existing node = (%+v, %v), want idempotent rig-1", n1Again, err)
	}
}

func TestLocalEnrollDoorSuffixAndUpstream(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testEnrollDoorSuffixAndUpstream(t, openLocal(t, dir), func() Store { return openLocal(t, dir) })
}

func testEnrollDoorSuffixAndUpstream(t *testing.T, s Store, reopen func() Store) {
	t.Helper()
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	k1 := newKey(t)
	n1, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		ExpectedRev:   room.Rev,
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatalf("first enroll: %v", err)
	}
	if n1.Node.Name != "sb-a1b2" || !n1.Node.Restricted || n1.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("n1 = %+v, want name=sb-a1b2 restricted=true upstream=now/sb-a1b2", n1)
	}

	// Enroll door suffixes on name clash with another key, preserving the
	// pre-suffix requested name in Upstream.
	k2 := newKey(t)
	n2, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatalf("second enroll: %v", err)
	}
	if n2.Node.Name != "sb-a1b2-1" || !n2.Node.Restricted || n2.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("n2 = %+v, want name=sb-a1b2-1 restricted=true upstream=now/sb-a1b2", n2)
	}

	// Enrolling with empty Name formats Upstream with the derived final name.
	k3 := newKey(t)
	n3, err := s.EnrollNode(room.ID, k3, EnrollNodeOptions{
		Restricted: true,
		Upstream:   "now",
	})
	if err != nil {
		t.Fatalf("derived-name enroll: %v", err)
	}
	if wantUp := "now/" + n3.Node.Name; n3.Node.Upstream != wantUp {
		t.Fatalf("n3.Node.Upstream = %q, want %q", n3.Node.Upstream, wantUp)
	}

	// Pre-formatted Upstream containing "/" is kept as-is.
	k4 := newKey(t)
	n4, err := s.EnrollNode(room.ID, k4, EnrollNodeOptions{
		Name:     "box-4",
		Upstream: "now/custom-handle",
	})
	if err != nil {
		t.Fatalf("pre-formatted upstream enroll: %v", err)
	}
	if n4.Node.Upstream != "now/custom-handle" {
		t.Fatalf("n4.Node.Upstream = %q, want %q", n4.Node.Upstream, "now/custom-handle")
	}

	// Reconnect of existing key is an idempotent no-op and preserves name & upstream.
	n1Again, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "other",
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatalf("re-enroll k1: %v", err)
	}
	if n1Again.Node.Name != "sb-a1b2" || n1Again.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("re-enroll k1 = %+v, want preserved name=sb-a1b2 upstream=now/sb-a1b2", n1Again)
	}

	// Strict door (SuffixOnClash=false) still rejects a taken name with ErrNameTaken.
	if _, err := s.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "sb-a1b2"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("EnrollNode(taken) = %v, want ErrNameTaken", err)
	}

	// Renaming a node via UpdateNode preserves Upstream unchanged.
	renamed, err := s.UpdateNode(room.ID, "sb-a1b2", "my-box")
	if err != nil {
		t.Fatalf("UpdateNode: %v", err)
	}
	if renamed.Name != "my-box" || renamed.Upstream != "now/sb-a1b2" {
		t.Fatalf("renamed = %+v, want name=my-box upstream=now/sb-a1b2", renamed)
	}

	// Reload preserves Upstream across rename.
	s2 := reopen()
	res, ok, err := s2.Lookup(k1)
	if err != nil || !ok || !res.IsNode() || res.Node.Name != "my-box" || res.Node.Upstream != "now/sb-a1b2" {
		t.Fatalf("reloaded Lookup(k1) = (%+v, ok=%v, err=%v), want name=my-box upstream=now/sb-a1b2", res, ok, err)
	}
}

func TestNodeUpstreamTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		node         Node
		wantUpstream string
		wantTarget   string
	}{
		{
			name:         "empty",
			node:         Node{Name: "worker"},
			wantUpstream: "",
			wantTarget:   "",
		},
		{
			name:         "legacy_without_slash",
			node:         Node{Name: "sb-a1b2", Upstream: "now"},
			wantUpstream: "now",
			wantTarget:   "sb-a1b2",
		},
		{
			name:         "formatted_handle",
			node:         Node{Name: "sb-a1b2", Upstream: "now/sb-a1b2"},
			wantUpstream: "now",
			wantTarget:   "sb-a1b2",
		},
		{
			name:         "renamed_node",
			node:         Node{Name: "my-box", Upstream: "now/sb-a1b2"},
			wantUpstream: "now",
			wantTarget:   "sb-a1b2",
		},
		{
			name:         "trailing_slash_fallback",
			node:         Node{Name: "my-box", Upstream: "now/"},
			wantUpstream: "now",
			wantTarget:   "my-box",
		},
		{
			name:         "target_with_slash",
			node:         Node{Name: "my-box", Upstream: "now/team/sb-a1b2"},
			wantUpstream: "now",
			wantTarget:   "team/sb-a1b2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotUp, gotTarget := tc.node.UpstreamTarget()
			if gotUp != tc.wantUpstream || gotTarget != tc.wantTarget {
				t.Fatalf("(%+v).UpstreamTarget() = (%q, %q), want (%q, %q)", tc.node, gotUp, gotTarget, tc.wantUpstream, tc.wantTarget)
			}
		})
	}
}

func TestAtomicMutationsRevAndSemantics(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}

	// CreateRoomWithName sets the device name atomically at Rev == 1.
	room, err := s.CreateRoomWithName(newKey(t), "macbook")
	if err != nil {
		t.Fatalf("CreateRoomWithName: %v", err)
	}
	if room.Rev != 1 {
		t.Fatalf("CreateRoomWithName Rev = %d, want 1", room.Rev)
	}
	if len(room.Devices) != 1 || room.Devices[0].Name != "macbook" {
		t.Fatalf("CreateRoomWithName Devices = %+v, want [macbook]", room.Devices)
	}
	if _, err := s.CreateRoomWithName(newKey(t), "BAD_NAME"); !errors.Is(err, ErrBadName) {
		t.Fatalf("CreateRoomWithName(bad name) = %v, want ErrBadName", err)
	}

	// AddNodeWithOptions sets name and restricted in a single Rev bump.
	k1 := newKey(t)
	nd, err := s.AddNodeWithOptions(room.ID, k1, AddNodeOptions{
		Name:       "gpu-1",
		Restricted: true,
	})
	if err != nil {
		t.Fatalf("AddNodeWithOptions: %v", err)
	}
	if nd.Name != "gpu-1" || !nd.Restricted {
		t.Fatalf("AddNodeWithOptions node = %+v", nd)
	}
	r, _, _ := s.Room(room.ID)
	if r.Rev != 2 {
		t.Fatalf("Rev after AddNodeWithOptions = %d, want 2", r.Rev)
	}

	// Duplicate key still returns ErrKeyTaken (never idempotent like EnrollNode).
	if _, err := s.AddNodeWithOptions(room.ID, k1, AddNodeOptions{Name: "gpu-dup"}); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddNodeWithOptions(dup key) = %v, want ErrKeyTaken", err)
	}

	// EditNode applies rename + restricted in a single Rev bump.
	newName := "gpu-prod"
	unrestricted := false
	editRes, err := s.EditNode(room.ID, "gpu-1", EditNodeOptions{
		NewName:    &newName,
		Restricted: &unrestricted,
	})
	if err != nil {
		t.Fatalf("EditNode: %v", err)
	}
	if !editRes.Renamed || !editRes.RestrictedChanged {
		t.Fatalf("EditNode flags = %+v, want all true", editRes)
	}
	if editRes.Node.Name != "gpu-prod" || editRes.Node.Restricted {
		t.Fatalf("EditNode node = %+v", editRes.Node)
	}
	r, _, _ = s.Room(room.ID)
	if r.Rev != 3 {
		t.Fatalf("Rev after combined EditNode = %d, want 3", r.Rev)
	}

	// True no-op EditNode does not bump Rev.
	noopRes, err := s.EditNode(room.ID, "gpu-prod", EditNodeOptions{
		NewName:    &newName,
		Restricted: &unrestricted,
	})
	if err != nil || noopRes.Changed() {
		t.Fatalf("EditNode(no-op) = (%+v, %v), want Changed=false", noopRes, err)
	}
	r, _, _ = s.Room(room.ID)
	if r.Rev != 3 {
		t.Fatalf("Rev after no-op EditNode = %d, want 3", r.Rev)
	}

	// Failed EditNode (bad name) leaves restricted untouched (no partial update).
	badName := "BAD_NAME"
	restricted := true
	if _, err := s.EditNode(room.ID, "gpu-prod", EditNodeOptions{
		NewName:    &badName,
		Restricted: &restricted,
	}); !errors.Is(err, ErrBadName) {
		t.Fatalf("EditNode(bad name) = %v, want ErrBadName", err)
	}
	r, _, _ = s.Room(room.ID)
	gotNode, _ := r.Node("gpu-prod")
	if r.Rev != 3 || gotNode.Restricted {
		t.Fatalf("failed EditNode partially mutated room: rev=%d node=%+v", r.Rev, gotNode)
	}
}

func TestLocalRotateNodeKey(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testRotateNodeKey(t, s)
}

func TestLocalEnrollNodeHostKey(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testEnrollNodeHostKey(t, s)
}

func testRotateNodeKey(t *testing.T, s Store) {
	t.Helper()
	adminKey := newKey(t)
	room, err := s.CreateRoomWithName(adminKey, "macbook")
	if err != nil {
		t.Fatal(err)
	}
	otherRoomKey := newKey(t)
	otherRoom, err := s.CreateRoom(otherRoomKey)
	if err != nil {
		t.Fatal(err)
	}
	_ = otherRoom

	// 1. Dual Device+Node key rotated to a fresh Ed25519 host key:
	//    preserves metadata & Devices, keeps oldKey indexed for Device, claims newKey.
	origRes, err := s.EnrollNode(room.ID, adminKey, EnrollNodeOptions{
		Name:       "macbook",
		Restricted: true,
		Upstream:   "now/sb-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	origHostKey := newKey(t)
	origNode, err := s.SetNodeHostKey(room.ID, adminKey, origHostKey)
	_ = origRes
	if err != nil {
		t.Fatal(err)
	}
	rBefore, _, _ := s.Room(room.ID)

	// No-op rotation (same key with comment/whitespace) does not bump Rev.
	noop, err := s.RotateNodeKey(room.ID, adminKey+" old@host", " "+adminKey+" same@host\n")
	if err != nil || noop.Key != adminKey {
		t.Fatalf("no-op RotateNodeKey = (%+v, %v)", noop, err)
	}
	if rNoop, _, _ := s.Room(room.ID); rNoop.Rev != rBefore.Rev {
		t.Fatalf("no-op RotateNodeKey bumped Rev %d -> %d", rBefore.Rev, rNoop.Rev)
	}

	// Rotate dual key -> origHostKey (preserving existing HostKey and all fields).
	rot1, err := s.RotateNodeKey(room.ID, adminKey, origHostKey)
	if err != nil {
		t.Fatalf("RotateNodeKey(dual): %v", err)
	}
	if rot1.Key != origHostKey || rot1.Name != origNode.Name || rot1.HostKey != origHostKey ||
		!rot1.Restricted || rot1.Upstream != origNode.Upstream || !rot1.Added.Equal(origNode.Added) {
		t.Fatalf("rotated dual node = %+v, want preserved fields from %+v", rot1, origNode)
	}
	rAfter1, _, _ := s.Room(room.ID)
	if rAfter1.Rev != rBefore.Rev+1 {
		t.Fatalf("Rev = %d, want %d", rAfter1.Rev, rBefore.Rev+1)
	}
	if len(rAfter1.Devices) != 1 || rAfter1.Devices[0].Key != adminKey || rAfter1.Devices[0].Name != "macbook" {
		t.Fatalf("Room.Devices mutated: %+v", rAfter1.Devices)
	}
	if lr, ok, err := s.Lookup(adminKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("Lookup(old dual key) = (%+v, %v, %v), want Device-only", lr, ok, err)
	}
	if lr, ok, err := s.Lookup(origHostKey); err != nil || !ok || lr.IsDevice() || !lr.IsNode() || lr.Node.Name != "macbook" {
		t.Fatalf("Lookup(new node key) = (%+v, %v, %v), want Node-only macbook", lr, ok, err)
	}

	// 2. Non-Ed25519 rotation (e.g. ecdsa-sha2-nistp256, proving algorithm-agnosticism
	//    and that newKey != HostKey is allowed and never overwrites non-empty HostKey).
	ecKey := newECDSAKey(t)
	rotEC, err := s.RotateNodeKey(room.ID, origHostKey, ecKey)
	if err != nil {
		t.Fatalf("RotateNodeKey(ecdsa): %v", err)
	}
	if rotEC.Key != ecKey || rotEC.HostKey != origHostKey {
		t.Fatalf("ecdsa rotation = %+v, want Key=%q HostKey=%q", rotEC, ecKey, origHostKey)
	}
	// Previous node-only key origHostKey is no longer indexed.
	if lr, ok, err := s.Lookup(origHostKey); err != nil || ok {
		t.Fatalf("Lookup(released node key) = (%+v, %v, %v), want not found", lr, ok, err)
	}
	if lr, ok, err := s.Lookup(ecKey); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != origHostKey {
		t.Fatalf("Lookup(ecdsa key) = (%+v, %v, %v)", lr, ok, err)
	}

	// 3. Backfill HostKey ONLY when HostKey == "" and newKey is ssh-ed25519.
	nodeNoHK := newKey(t)
	if _, err := s.AddNode(room.ID, nodeNoHK, "worker"); err != nil {
		t.Fatal(err)
	}
	// Rotating empty HostKey to ECDSA leaves HostKey empty.
	ecKey2 := newECDSAKey(t)
	w1, err := s.RotateNodeKey(room.ID, nodeNoHK, ecKey2)
	if err != nil || w1.Key != ecKey2 || w1.HostKey != "" {
		t.Fatalf("RotateNodeKey(empty HostKey -> ecdsa) = (%+v, %v), want empty HostKey", w1, err)
	}
	// Rotating empty HostKey to Ed25519 backfills HostKey = newKey.
	edKey2 := newKey(t)
	w2, err := s.RotateNodeKey(room.ID, ecKey2, edKey2)
	if err != nil || w2.Key != edKey2 || w2.HostKey != edKey2 {
		t.Fatalf("RotateNodeKey(empty HostKey -> ed25519) = (%+v, %v), want HostKey=%q", w2, err, edKey2)
	}
	// Rotating non-empty HostKey to another Ed25519 preserves original HostKey.
	edKey3 := newKey(t)
	w3, err := s.RotateNodeKey(room.ID, edKey2, edKey3)
	if err != nil || w3.Key != edKey3 || w3.HostKey != edKey2 {
		t.Fatalf("RotateNodeKey(non-empty HostKey -> ed25519) = (%+v, %v), want preserved HostKey=%q", w3, err, edKey2)
	}

	// 4. Error cases: ErrNoRoom, ErrNoMember, ErrKeyTaken (other room / sibling node), invalid keys.
	if _, err := s.RotateNodeKey("no-such-room", edKey3, newKey(t)); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("missing room: %v, want ErrNoRoom", err)
	}
	if _, err := s.RotateNodeKey(room.ID, adminKey, newKey(t)); !errors.Is(err, ErrNoMember) {
		t.Fatalf("device-only key: %v, want ErrNoMember", err)
	}
	if _, err := s.RotateNodeKey(room.ID, newKey(t), newKey(t)); !errors.Is(err, ErrNoMember) {
		t.Fatalf("unknown old key: %v, want ErrNoMember", err)
	}
	if _, err := s.RotateNodeKey(room.ID, edKey3, otherRoomKey); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("other room key: %v, want ErrKeyTaken", err)
	}
	if _, err := s.RotateNodeKey(room.ID, edKey3, ecKey); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("sibling node key: %v, want ErrKeyTaken", err)
	}
	if _, err := s.RotateNodeKey(room.ID, "not-a-key", newKey(t)); err == nil {
		t.Fatal("invalid old key accepted")
	}
	if _, err := s.RotateNodeKey(room.ID, edKey3, "not-a-key"); err == nil {
		t.Fatal("invalid new key accepted")
	}
}

func testEnrollNodeHostKey(t *testing.T, s Store) {
	t.Helper()
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	k1 := newKey(t)
	n1, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		ExpectedRev: room.Rev,
		Name:        "host-node",
		HostKey:     "  " + k1 + "\n",
		Restricted:  true,
	})
	if err != nil || n1.Node.HostKey != k1 || n1.Node.Name != "host-node" || !n1.Node.Restricted || n1.RotatedFrom != "" {
		t.Fatalf("EnrollNode(HostKey) = (%+v, %v)", n1, err)
	}
	r1, _, _ := s.Room(room.ID)
	if r1.Rev != room.Rev+1 {
		t.Fatalf("Rev after EnrollNode(HostKey) = %d, want %d", r1.Rev, room.Rev+1)
	}
	// Re-enrolling with a different HostKey must NOT overwrite existing non-empty HostKey or bump Rev.
	otherHK := newKey(t)
	n1Again, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{HostKey: otherHK})
	if err != nil || n1Again.Node.HostKey != k1 || n1Again.RotatedFrom != "" {
		t.Fatalf("re-enroll overwrote HostKey: (%+v, %v)", n1Again, err)
	}
	if r2, _, _ := s.Room(room.ID); r2.Rev != r1.Rev {
		t.Fatalf("re-enroll no-op bumped Rev %d -> %d", r1.Rev, r2.Rev)
	}

	// Existing node with empty HostKey gets backfilled on EnrollNode with HostKey.
	k2 := newKey(t)
	if n2, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{Name: "legacy-node"}); err != nil || n2.Node.HostKey != "" {
		t.Fatalf("EnrollNode(no HostKey) = (%+v, %v)", n2, err)
	}
	r3, _, _ := s.Room(room.ID)
	n2Fill, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{HostKey: k2})
	if err != nil || n2Fill.Node.HostKey != k2 || n2Fill.RotatedFrom != "" {
		t.Fatalf("EnrollNode(backfill HostKey) = (%+v, %v)", n2Fill, err)
	}
	if r4, _, _ := s.Room(room.ID); r4.Rev != r3.Rev+1 {
		t.Fatalf("backfill Rev = %d, want %d", r4.Rev, r3.Rev+1)
	}
}

func TestLocalEnrollNodeRotateMatchingHostKey(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testEnrollNodeRotateMatchingHostKey(t, s)
}

func testEnrollNodeRotateMatchingHostKey(t *testing.T, s Store) {
	t.Helper()
	adminKey := newKey(t)
	room, err := s.CreateRoomWithName(adminKey, "admin-dev")
	if err != nil {
		t.Fatal(err)
	}
	otherRoomAdmin := newKey(t)
	otherRoom, err := s.CreateRoomWithName(otherRoomAdmin, "other-dev")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Node-only legacy node with HostKey == hostKeyA rotated in-place:
	//    preserves Name, HostKey, Restricted=false, Upstream, Added; releases oldKey.
	oldNodeKey := newKey(t)
	hostKeyA := newKey(t)
	origRes, err := s.EnrollNode(room.ID, oldNodeKey, EnrollNodeOptions{
		Name:       "workstation-a",
		HostKey:    hostKeyA,
		Restricted: false,
		Upstream:   "now/ws-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	origNode := origRes.Node
	rBefore, _, _ := s.Room(room.ID)

	// Stale ExpectedRev fails before matching/rotating.
	if _, err := s.EnrollNode(room.ID, hostKeyA, EnrollNodeOptions{
		ExpectedRev:           rBefore.Rev - 1,
		HostKey:               hostKeyA,
		Restricted:            true,
		RotateMatchingHostKey: true,
	}); !errors.Is(err, ErrRevMismatch) {
		t.Fatalf("stale ExpectedRev = %v, want ErrRevMismatch", err)
	}

	// Rotate in-place (passing Restricted: true must preserve existing Restricted: false).
	rotRes, err := s.EnrollNode(room.ID, hostKeyA, EnrollNodeOptions{
		ExpectedRev:           rBefore.Rev,
		HostKey:               "  " + hostKeyA + " host@workstation-a\n",
		Restricted:            true,
		SuffixOnClash:         true,
		RotateMatchingHostKey: true,
	})
	if err != nil {
		t.Fatalf("EnrollNode(rotate node-only): %v", err)
	}
	if rotRes.RotatedFrom != oldNodeKey {
		t.Fatalf("RotatedFrom = %q, want %q", rotRes.RotatedFrom, oldNodeKey)
	}
	if rotRes.Node.Key != hostKeyA || rotRes.Node.Name != "workstation-a" || rotRes.Node.HostKey != hostKeyA ||
		rotRes.Node.Restricted || rotRes.Node.Upstream != "now/ws-a" || !rotRes.Node.Added.Equal(origNode.Added) {
		t.Fatalf("rotated node = %+v, want preserved fields from %+v", rotRes.Node, origNode)
	}
	rAfter, _, _ := s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev+1 || len(rAfter.Nodes) != 1 {
		t.Fatalf("after rotate: rev=%d (want %d) nodes=%d (want 1)", rAfter.Rev, rBefore.Rev+1, len(rAfter.Nodes))
	}
	if lr, ok, err := s.Lookup(oldNodeKey); err != nil || ok {
		t.Fatalf("Lookup(old node-only key) = (%+v, %v, %v), want miss", lr, ok, err)
	}
	if lr, ok, err := s.Lookup(hostKeyA); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "workstation-a" {
		t.Fatalf("Lookup(rotated hostKeyA) = (%+v, %v, %v)", lr, ok, err)
	}

	// 2. Dual Device+Node legacy node rotated in-place with explicit Name rename:
	//    preserves Device entry & old dual key index, renames atomically, rejects taken name atomically.
	dualKey := newKey(t)
	if _, err := s.AddDevice(room.ID, dualKey, "workstation-b"); err != nil {
		t.Fatal(err)
	}
	hostKeyB := newKey(t)
	if _, err := s.EnrollNode(room.ID, dualKey, EnrollNodeOptions{
		Name:       "workstation-b",
		HostKey:    hostKeyB,
		Restricted: true,
	}); err != nil {
		t.Fatal(err)
	}
	rBeforeDual, _, _ := s.Room(room.ID)

	// Conflicting --name fails with ErrNameTaken without rotating or bumping Rev.
	if _, err := s.EnrollNode(room.ID, hostKeyB, EnrollNodeOptions{
		ExpectedRev:           rBeforeDual.Rev,
		Name:                  "workstation-a",
		HostKey:               hostKeyB,
		Restricted:            false,
		SuffixOnClash:         true,
		RotateMatchingHostKey: true,
	}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rotate with clashing name = %v, want ErrNameTaken", err)
	}
	if rUnchanged, _, _ := s.Room(room.ID); rUnchanged.Rev != rBeforeDual.Rev {
		t.Fatalf("clashing rename bumped Rev %d -> %d", rBeforeDual.Rev, rUnchanged.Rev)
	}
	if lr, ok, _ := s.Lookup(hostKeyB); ok {
		t.Fatalf("clashing rename rotated hostKeyB unexpectedly: %+v", lr)
	}

	// Valid --name atomically rotates & renames in a single Rev bump while preserving Device entry.
	rotDual, err := s.EnrollNode(room.ID, hostKeyB, EnrollNodeOptions{
		ExpectedRev:           rBeforeDual.Rev,
		Name:                  "workstation-b-new",
		HostKey:               hostKeyB,
		Restricted:            false, // must preserve existing Restricted: true
		SuffixOnClash:         true,
		RotateMatchingHostKey: true,
	})
	if err != nil {
		t.Fatalf("EnrollNode(rotate dual + rename): %v", err)
	}
	if rotDual.RotatedFrom != dualKey || rotDual.Node.Name != "workstation-b-new" || !rotDual.Node.Restricted || rotDual.Node.HostKey != hostKeyB {
		t.Fatalf("rotDual = %+v, want RotatedFrom=dualKey Name=workstation-b-new Restricted=true", rotDual)
	}
	rAfterDual, _, _ := s.Room(room.ID)
	if rAfterDual.Rev != rBeforeDual.Rev+1 {
		t.Fatalf("dual rotate+rename Rev = %d, want %d", rAfterDual.Rev, rBeforeDual.Rev+1)
	}
	if lr, ok, err := s.Lookup(dualKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() || lr.Device.Name != "workstation-b" {
		t.Fatalf("Lookup(dualKey) = (%+v, %v, %v), want Device-only workstation-b", lr, ok, err)
	}
	if lr, ok, err := s.Lookup(hostKeyB); err != nil || !ok || lr.IsDevice() || !lr.IsNode() || lr.Node.Name != "workstation-b-new" {
		t.Fatalf("Lookup(hostKeyB) = (%+v, %v, %v), want Node-only workstation-b-new", lr, ok, err)
	}

	// 3. Multiple historical nodes sharing the same HostKey:
	//    returns ErrAmbiguousHostKey deterministically without mutating or bumping Rev.
	sharedHK := newKey(t)
	dupKey1, dupKey2 := newKey(t), newKey(t)
	if _, err := s.EnrollNode(room.ID, dupKey1, EnrollNodeOptions{Name: "dup-1", HostKey: sharedHK}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollNode(room.ID, dupKey2, EnrollNodeOptions{Name: "dup-2", HostKey: sharedHK}); err != nil {
		t.Fatal(err)
	}
	rBeforeAmb, _, _ := s.Room(room.ID)
	if _, err := s.EnrollNode(room.ID, sharedHK, EnrollNodeOptions{
		ExpectedRev:           rBeforeAmb.Rev,
		HostKey:               sharedHK,
		Restricted:            true,
		RotateMatchingHostKey: true,
	}); !errors.Is(err, ErrAmbiguousHostKey) {
		t.Fatalf("ambiguous HostKey = %v, want ErrAmbiguousHostKey", err)
	}
	if rAfterAmb, _, _ := s.Room(room.ID); rAfterAmb.Rev != rBeforeAmb.Rev || len(rAfterAmb.Nodes) != len(rBeforeAmb.Nodes) {
		t.Fatalf("ambiguous HostKey mutated room: rev %d->%d nodes %d->%d", rBeforeAmb.Rev, rAfterAmb.Rev, len(rBeforeAmb.Nodes), len(rAfterAmb.Nodes))
	}

	// If one of the duplicate-HostKey nodes ALREADY uses sharedHK as its auth key,
	// exact Node.Key idempotent lookup takes precedence over HostKey ambiguity.
	if _, err := s.EnrollNode(room.ID, sharedHK, EnrollNodeOptions{Name: "dup-live", HostKey: sharedHK}); err != nil {
		t.Fatal(err)
	}
	idemRes, err := s.EnrollNode(room.ID, sharedHK, EnrollNodeOptions{
		HostKey:               sharedHK,
		Restricted:            true,
		RotateMatchingHostKey: true,
	})
	if err != nil || idemRes.Node.Name != "dup-live" || idemRes.RotatedFrom != "" {
		t.Fatalf("exact Node.Key precedence = (%+v, %v), want dup-live RotatedFrom=\"\"", idemRes, err)
	}

	// 4. Cross-room isolation & ErrKeyTaken:
	//    (a) HostKey matching a node in otherRoom must NOT rotate or affect otherRoom.
	otherLegacyKey := newKey(t)
	crossHK := newKey(t)
	if _, err := s.EnrollNode(otherRoom.ID, otherLegacyKey, EnrollNodeOptions{Name: "other-box", HostKey: crossHK}); err != nil {
		t.Fatal(err)
	}
	freshCross, err := s.EnrollNode(room.ID, crossHK, EnrollNodeOptions{
		Name:                  "fresh-box",
		HostKey:               crossHK,
		Restricted:            true,
		RotateMatchingHostKey: true,
	})
	if err != nil || freshCross.RotatedFrom != "" || freshCross.Node.Name != "fresh-box" || !freshCross.Node.Restricted {
		t.Fatalf("cross-room fresh enroll = (%+v, %v)", freshCross, err)
	}
	if lr, ok, err := s.Lookup(otherLegacyKey); err != nil || !ok || lr.Room.ID != otherRoom.ID || lr.Node.Name != "other-box" {
		t.Fatalf("otherRoom node unexpectedly mutated: (%+v, %v, %v)", lr, ok, err)
	}

	//    (b) Key already belonging to otherRoom fails with ErrKeyTaken even if room has a node with matching HostKey.
	takenKey := newKey(t)
	if _, err := s.EnrollNode(otherRoom.ID, takenKey, EnrollNodeOptions{Name: "taken-elsewhere"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "same-hk-here", HostKey: takenKey}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollNode(room.ID, takenKey, EnrollNodeOptions{
		HostKey:               takenKey,
		Restricted:            true,
		RotateMatchingHostKey: true,
	}); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("other-room key with matching HostKey = %v, want ErrKeyTaken", err)
	}

	// 5. Default RotateMatchingHostKey=false does NOT rotate an existing HostKey node.
	noRotLegacy := newKey(t)
	noRotHK := newKey(t)
	if _, err := s.EnrollNode(room.ID, noRotLegacy, EnrollNodeOptions{Name: "keep-separate", HostKey: noRotHK}); err != nil {
		t.Fatal(err)
	}
	sepRes, err := s.EnrollNode(room.ID, noRotHK, EnrollNodeOptions{
		Name:       "new-separate",
		HostKey:    noRotHK,
		Restricted: true,
	})
	if err != nil || sepRes.RotatedFrom != "" || sepRes.Node.Name != "new-separate" {
		t.Fatalf("RotateMatchingHostKey=false = (%+v, %v)", sepRes, err)
	}
	if lr, ok, err := s.Lookup(noRotLegacy); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "keep-separate" {
		t.Fatalf("legacy node unexpectedly rotated when flag=false: (%+v, %v, %v)", lr, ok, err)
	}
}

func TestNodeExpiresAtCloneAndJSON(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	future := now.Add(time.Hour)
	past := now.Add(-time.Second)

	// Expired edge cases.
	if (Node{}).Expired(now) {
		t.Fatal("persistent node reported expired")
	}
	if (Node{ExpiresAt: &future}).Expired(now) {
		t.Fatal("future node reported expired")
	}
	if !(Node{ExpiresAt: &now}).Expired(now) {
		t.Fatal("node at exact ExpiresAt not reported expired")
	}
	if !(Node{ExpiresAt: &past}).Expired(now) {
		t.Fatal("past node not reported expired")
	}

	// Persistent nodes omit expires_at in JSON; ephemeral nodes include it.
	persJSON, err := json.Marshal(Node{Name: "perm", Key: "k1", Added: now})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(persJSON), "expires_at") {
		t.Fatalf("persistent node JSON should omit expires_at: %s", persJSON)
	}
	ephJSON, err := json.Marshal(Node{Name: "eph", Key: "k2", Added: now, ExpiresAt: &future})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ephJSON), `"expires_at"`) {
		t.Fatalf("ephemeral node JSON missing expires_at: %s", ephJSON)
	}

	// Room.clone() deep-copies Node.ExpiresAt.
	orig := Room{
		ID:    "r1",
		Nodes: []Node{{Name: "eph", Key: "k2", ExpiresAt: &future}},
	}
	cloned := orig.clone()
	*cloned.Nodes[0].ExpiresAt = past
	if !orig.Nodes[0].ExpiresAt.Equal(future) {
		t.Fatalf("Room.clone() aliased Node.ExpiresAt: orig=%v", orig.Nodes[0].ExpiresAt)
	}
}

func TestLocalNodeExpiryFilterReEnrollRollbackAndPrune(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		loc := s.(*Local)

		admin := newKey(t)
		dualKey := newKey(t)
		permKey := newKey(t)
		ephKey := newKey(t)

		room, err := s.CreateRoom(admin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddDevice(room.ID, dualKey, "laptop"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddNode(room.ID, permKey, "perm"); err != nil {
			t.Fatal(err)
		}

		past := time.Now().UTC().Add(-time.Minute)
		future := time.Now().UTC().Add(time.Hour)

		// Enroll ephemeral node (already past ExpiresAt) and dual-role expired node.
		_, err = s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
			Name:      "ci-eph",
			ExpiresAt: &past,
		})
		if err != nil {
			t.Fatalf("EnrollNode(eph): %v", err)
		}
		// Note: second EnrollNode prunes earlier expired nodes, so test read-time filtering
		// on ephKey first before mutating again.
		if res, ok, err := s.Lookup(ephKey); err != nil || ok {
			t.Fatalf("Lookup(expired ephKey) = (%+v, %v, %v), want miss", res, ok, err)
		}
		rSnap, ok, err := s.Room(room.ID)
		if err != nil || !ok {
			t.Fatalf("Room: (%v, %v)", ok, err)
		}
		if _, found := rSnap.Node("ci-eph"); found {
			t.Fatalf("Room snapshot still exposed expired node: %+v", rSnap.Nodes)
		}
		if res, ok, err := s.Lookup(admin); err != nil || !ok {
			t.Fatalf("Lookup(admin): (%+v, %v, %v)", res, ok, err)
		} else if _, found := res.Room.Node("ci-eph"); found {
			t.Fatalf("Lookup(admin).Room still exposed expired node: %+v", res.Room.Nodes)
		}

		// Local.mutateLocal rollback: failing fn after pruneExpiredNodes MUST leave
		// s.rooms[roomID], s.byKey, and disk consistent.
		loc.mu.Lock()
		revBeforeFail := loc.rooms[room.ID].Rev
		rawNodesBeforeFail := len(loc.rooms[room.ID].Nodes)
		loc.mu.Unlock()
		if _, err := s.AddNode(room.ID, newKey(t), "perm"); !errors.Is(err, ErrNameTaken) {
			t.Fatalf("AddNode(duplicate name) = %v, want ErrNameTaken", err)
		}
		loc.mu.Lock()
		rawAfterFail := loc.rooms[room.ID]
		if rawAfterFail.Rev != revBeforeFail || len(rawAfterFail.Nodes) != rawNodesBeforeFail {
			loc.mu.Unlock()
			t.Fatalf("mutateLocal rollback failed: rev=%d (want %d), rawNodes=%d (want %d)",
				rawAfterFail.Rev, revBeforeFail, len(rawAfterFail.Nodes), rawNodesBeforeFail)
		}
		if loc.byKey[ephKey] != room.ID {
			loc.mu.Unlock()
			t.Fatalf("mutateLocal rollback corrupted byKey[ephKey] = %q", loc.byKey[ephKey])
		}
		loc.mu.Unlock()

		// Same-room re-enroll of expired ephKey keeps its key index intact.
		reEnrolled, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
			Name:      "ci-eph",
			ExpiresAt: &future,
		})
		if err != nil {
			t.Fatalf("same-room re-enroll expired ephKey: %v", err)
		}
		if reEnrolled.Node.ExpiresAt == nil || !reEnrolled.Node.ExpiresAt.Equal(future) {
			t.Fatalf("re-enrolled ExpiresAt = %v, want %v", reEnrolled.Node.ExpiresAt, future)
		}
		if res, ok, err := s.Lookup(ephKey); err != nil || !ok || !res.IsNode() || res.Node.Name != "ci-eph" {
			t.Fatalf("Lookup(re-enrolled ephKey) = (%+v, %v, %v)", res, ok, err)
		}
		// Same-room re-enroll updating ExpiresAt on a live node updates TTL.
		longer := future.Add(time.Hour)
		updated, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
			Name:      "ci-eph",
			ExpiresAt: &longer,
		})
		if err != nil || updated.Node.ExpiresAt == nil || !updated.Node.ExpiresAt.Equal(longer) {
			t.Fatalf("update live ExpiresAt = (%+v, %v)", updated, err)
		}

		// Test PruneExpiredNodes with both a non-device expired node and a dual-role expired node.
		shortTTL := time.Now().UTC().Add(40 * time.Millisecond)
		if _, err := s.EnrollNode(room.ID, ephKey, EnrollNodeOptions{
			Name:      "ci-eph",
			ExpiresAt: &shortTTL,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnrollNode(room.ID, dualKey, EnrollNodeOptions{
			Name:      "laptop",
			ExpiresAt: &shortTTL,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)

		// Dual-role lookup before prune: returns Device with Node == nil.
		dualRes, dualOK, err := s.Lookup(dualKey)
		if err != nil || !dualOK || !dualRes.IsDevice() || dualRes.IsNode() {
			t.Fatalf("Lookup(dual expired node) = (%+v, %v, %v), want Device-only", dualRes, dualOK, err)
		}

		rPrePrune, _, _ := s.Room(room.ID)
		pruned, err := s.PruneExpiredNodes(room.ID)
		if err != nil {
			t.Fatalf("PruneExpiredNodes: %v", err)
		}
		if len(pruned) != 2 {
			t.Fatalf("PruneExpiredNodes len = %d, want 2: %+v", len(pruned), pruned)
		}
		rPostPrune, _, _ := s.Room(room.ID)
		if rPostPrune.Rev != rPrePrune.Rev+1 {
			t.Fatalf("PruneExpiredNodes Rev = %d, want %d", rPostPrune.Rev, rPrePrune.Rev+1)
		}
		// Non-device key released from s.byKey; dual-role key preserved.
		loc.mu.Lock()
		if _, stillIndexed := loc.byKey[ephKey]; stillIndexed {
			loc.mu.Unlock()
			t.Fatalf("non-device expired key still in byKey after prune")
		}
		if loc.byKey[dualKey] != room.ID {
			loc.mu.Unlock()
			t.Fatalf("dual-role key missing from byKey after prune")
		}
		loc.mu.Unlock()

		// Idempotent: second PruneExpiredNodes prunes nothing and does not bump Rev.
		pruned2, err := s.PruneExpiredNodes(room.ID)
		if err != nil || len(pruned2) != 0 {
			t.Fatalf("second PruneExpiredNodes = (%+v, %v), want empty", pruned2, err)
		}
		rPostPrune2, _, _ := s.Room(room.ID)
		if rPostPrune2.Rev != rPostPrune.Rev {
			t.Fatalf("second PruneExpiredNodes bumped Rev from %d to %d", rPostPrune.Rev, rPostPrune2.Rev)
		}
		if _, err := s.PruneExpiredNodes("no-such-room"); !errors.Is(err, ErrNoRoom) {
			t.Fatalf("PruneExpiredNodes(missing) = %v, want ErrNoRoom", err)
		}
	})
}

func TestLocalForeignExpiredNodePruneOnCreateAndCrossRoomMutations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		loc := s.(*Local)

		adminA := newKey(t)
		adminB := newKey(t)
		roomA, err := s.CreateRoom(adminA)
		if err != nil {
			t.Fatal(err)
		}
		roomB, err := s.CreateRoom(adminB)
		if err != nil {
			t.Fatal(err)
		}
		// Existing node in room B used for RotateNodeKey and name-collision rollback tests.
		rotOldKey := newKey(t)
		if _, err := s.AddNode(roomB.ID, rotOldKey, "box-b"); err != nil {
			t.Fatal(err)
		}

		// Keys to enroll in room A as ephemeral nodes that will expire together.
		kCreate := newKey(t)
		kAddNode := newKey(t)
		kAddNodeOpts := newKey(t)
		kEnrollNode := newKey(t)
		kAddDev := newKey(t)
		kEnrollDev := newKey(t)
		kRotate := newKey(t)
		kRollback := newKey(t)
		kDual := newKey(t)
		kLive := newKey(t)

		if _, err := s.AddDevice(roomA.ID, kDual, "dual-dev"); err != nil {
			t.Fatal(err)
		}

		shortTTL := time.Now().UTC().Add(40 * time.Millisecond)
		longTTL := time.Now().UTC().Add(time.Hour)
		for _, tc := range []struct {
			key  string
			name string
			exp  *time.Time
		}{
			{kCreate, "eph-create", &shortTTL},
			{kAddNode, "eph-addnode", &shortTTL},
			{kAddNodeOpts, "eph-addnode-opts", &shortTTL},
			{kEnrollNode, "eph-enrollnode", &shortTTL},
			{kAddDev, "eph-adddev", &shortTTL},
			{kEnrollDev, "eph-enrolldev", &shortTTL},
			{kRotate, "eph-rotate", &shortTTL},
			{kDual, "dual-dev", &shortTTL},
			{kLive, "live-node", &longTTL},
		} {
			if _, err := s.EnrollNode(roomA.ID, tc.key, EnrollNodeOptions{
				Name:      tc.name,
				ExpiresAt: tc.exp,
			}); err != nil {
				t.Fatalf("EnrollNode(%s): %v", tc.name, err)
			}
		}
		time.Sleep(60 * time.Millisecond)

		// 1. Dual-role key (device + expired node in room A) MUST still fail with ErrRoomCreated / ErrKeyTaken.
		rABefore, _, _ := s.Room(roomA.ID)
		if _, err := s.CreateRoomWithName(kDual, "steal-dual"); !errors.Is(err, ErrRoomCreated) {
			t.Fatalf("CreateRoomWithName(dual) = %v, want ErrRoomCreated", err)
		}
		if _, err := s.AddNode(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("AddNode(dual) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.EnrollNode(roomB.ID, kDual, EnrollNodeOptions{Name: "steal-dual"}); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("EnrollNode(dual) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.AddDevice(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("AddDevice(dual) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.EnrollDevice(roomB.ID, kDual, "steal-dual"); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("EnrollDevice(dual) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.RotateNodeKey(roomB.ID, rotOldKey, kDual); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("RotateNodeKey(dual) = %v, want ErrKeyTaken", err)
		}
		if res, ok, err := s.Lookup(kDual); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsDevice() {
			t.Fatalf("Lookup(dual) after blocked steals = (%+v, %v, %v)", res, ok, err)
		}
		rAAfterDual, _, _ := s.Room(roomA.ID)
		if rAAfterDual.Rev != rABefore.Rev {
			t.Fatalf("dual-role collisions mutated room A rev from %d to %d", rABefore.Rev, rAAfterDual.Rev)
		}

		// 2. Live (non-expired) node in room A MUST still fail with ErrRoomCreated / ErrKeyTaken.
		if _, err := s.CreateRoomWithName(kLive, "steal-live"); !errors.Is(err, ErrRoomCreated) {
			t.Fatalf("CreateRoomWithName(live) = %v, want ErrRoomCreated", err)
		}
		if _, err := s.AddNode(roomB.ID, kLive, "steal-live"); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("AddNode(live) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.EnrollNode(roomB.ID, kLive, EnrollNodeOptions{Name: "steal-live"}); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("EnrollNode(live) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.AddDevice(roomB.ID, kLive, "steal-live"); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("AddDevice(live) = %v, want ErrKeyTaken", err)
		}
		if _, err := s.RotateNodeKey(roomB.ID, rotOldKey, kLive); !errors.Is(err, ErrKeyTaken) {
			t.Fatalf("RotateNodeKey(live) = %v, want ErrKeyTaken", err)
		}

		// 3. Rollback discipline: target mutation error MUST NOT prune room A.
		loc.mu.Lock()
		roomARevPreErr := loc.rooms[roomA.ID].Rev
		loc.mu.Unlock()
		if _, err := s.AddNode(roomB.ID, kAddNode, "box-b"); !errors.Is(err, ErrNameTaken) {
			t.Fatalf("AddNode(name clash) = %v, want ErrNameTaken", err)
		}
		if _, err := s.EnrollNode(roomB.ID, kAddNode, EnrollNodeOptions{ExpectedRev: 999, Name: "ok-name"}); !errors.Is(err, ErrRevMismatch) {
			t.Fatalf("EnrollNode(rev mismatch) = %v, want ErrRevMismatch", err)
		}
		if _, err := s.RotateNodeKey(roomB.ID, newKey(t), kAddNode); !errors.Is(err, ErrNoMember) {
			t.Fatalf("RotateNodeKey(missing old) = %v, want ErrNoMember", err)
		}
		loc.mu.Lock()
		if loc.rooms[roomA.ID].Rev != roomARevPreErr || loc.byKey[kAddNode] != roomA.ID {
			loc.mu.Unlock()
			t.Fatalf("failed room B mutation modified room A: rev=%d (want %d), owner=%q",
				loc.rooms[roomA.ID].Rev, roomARevPreErr, loc.byKey[kAddNode])
		}
		loc.mu.Unlock()

		// 4. CreateRoomWithName on expired ephemeral node in room A succeeds and prunes room A.
		roomC, err := s.CreateRoomWithName(kCreate, "fresh-dev")
		if err != nil {
			t.Fatalf("CreateRoomWithName(expired) = %v", err)
		}
		if roomC.Rev != 1 {
			t.Fatalf("roomC.Rev = %d, want 1", roomC.Rev)
		}
		if res, ok, err := s.Lookup(kCreate); err != nil || !ok || res.Room.ID != roomC.ID || !res.IsDevice() || res.Device.Name != "fresh-dev" {
			t.Fatalf("Lookup(kCreate) = (%+v, %v, %v)", res, ok, err)
		}
		rAAfterCreate, _, _ := s.Room(roomA.ID)
		if rAAfterCreate.Rev != roomARevPreErr+1 {
			t.Fatalf("roomA.Rev after CreateRoomWithName = %d, want %d", rAAfterCreate.Rev, roomARevPreErr+1)
		}
		// Dual-role device key and live node in room A remain intact.
		if res, ok, err := s.Lookup(kDual); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsDevice() || res.IsNode() {
			t.Fatalf("Lookup(kDual) after room A prune = (%+v, %v, %v)", res, ok, err)
		}
		if res, ok, err := s.Lookup(kLive); err != nil || !ok || res.Room.ID != roomA.ID || !res.IsNode() {
			t.Fatalf("Lookup(kLive) after room A prune = (%+v, %v, %v)", res, ok, err)
		}

		// 5. Re-enroll separate expired ephemeral nodes into room A for each cross-room mutation path
		// so each path exercises its own cold-collision foreign prune independently.
		enrollExpiredInA := func(key, name string) uint64 {
			t.Helper()
			exp := time.Now().UTC().Add(20 * time.Millisecond)
			if _, err := s.EnrollNode(roomA.ID, key, EnrollNodeOptions{
				Name:      name,
				ExpiresAt: &exp,
			}); err != nil {
				t.Fatalf("enrollExpiredInA(%s): %v", name, err)
			}
			rA, _, _ := s.Room(roomA.ID)
			time.Sleep(30 * time.Millisecond)
			return rA.Rev
		}

		// AddNode
		revA := enrollExpiredInA(kAddNode, "eph-addnode")
		if _, err := s.AddNode(roomB.ID, kAddNode, "moved-addnode"); err != nil {
			t.Fatalf("AddNode(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kAddNode); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() {
			t.Fatalf("Lookup(kAddNode) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after AddNode = %d, want %d", rA.Rev, revA+1)
		}

		// AddNodeWithOptions
		revA = enrollExpiredInA(kAddNodeOpts, "eph-addnode-opts")
		if _, err := s.AddNodeWithOptions(roomB.ID, kAddNodeOpts, AddNodeOptions{Name: "moved-opts", Restricted: true}); err != nil {
			t.Fatalf("AddNodeWithOptions(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kAddNodeOpts); err != nil || !ok || res.Room.ID != roomB.ID || !res.Node.Restricted {
			t.Fatalf("Lookup(kAddNodeOpts) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after AddNodeWithOptions = %d, want %d", rA.Rev, revA+1)
		}

		// EnrollNode (with ExpectedRev)
		revA = enrollExpiredInA(kEnrollNode, "eph-enrollnode")
		rBSnap, _, _ := s.Room(roomB.ID)
		if _, err := s.EnrollNode(roomB.ID, kEnrollNode, EnrollNodeOptions{Name: "moved-enrollnode", ExpectedRev: rBSnap.Rev}); err != nil {
			t.Fatalf("EnrollNode(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kEnrollNode); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() {
			t.Fatalf("Lookup(kEnrollNode) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after EnrollNode = %d, want %d", rA.Rev, revA+1)
		}

		// AddDevice
		revA = enrollExpiredInA(kAddDev, "eph-adddev")
		if _, err := s.AddDevice(roomB.ID, kAddDev, "moved-adddev"); err != nil {
			t.Fatalf("AddDevice(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kAddDev); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsDevice() {
			t.Fatalf("Lookup(kAddDev) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after AddDevice = %d, want %d", rA.Rev, revA+1)
		}

		// EnrollDevice
		revA = enrollExpiredInA(kEnrollDev, "eph-enrolldev")
		if _, err := s.EnrollDevice(roomB.ID, kEnrollDev, "moved-enrolldev"); err != nil {
			t.Fatalf("EnrollDevice(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kEnrollDev); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsDevice() {
			t.Fatalf("Lookup(kEnrollDev) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after EnrollDevice = %d, want %d", rA.Rev, revA+1)
		}

		// RotateNodeKey
		revA = enrollExpiredInA(kRotate, "eph-rotate")
		if _, err := s.RotateNodeKey(roomB.ID, rotOldKey, kRotate); err != nil {
			t.Fatalf("RotateNodeKey(expired foreign): %v", err)
		}
		if res, ok, err := s.Lookup(kRotate); err != nil || !ok || res.Room.ID != roomB.ID || !res.IsNode() || res.Node.Name != "box-b" {
			t.Fatalf("Lookup(kRotate) = (%+v, %v, %v)", res, ok, err)
		}
		if rA, _, _ := s.Room(roomA.ID); rA.Rev != revA+1 {
			t.Fatalf("roomA.Rev after RotateNodeKey = %d, want %d", rA.Rev, revA+1)
		}

		// 6. Reload from disk: all rooms and key indices must be cleanly persisted with no conflicts.
		reloaded, err := Open(dir)
		if err != nil {
			t.Fatalf("Open(dir) reload: %v", err)
		}
		for _, k := range []string{kAddNode, kAddNodeOpts, kEnrollNode, kAddDev, kEnrollDev, kRotate} {
			if res, ok, err := reloaded.Lookup(k); err != nil || !ok || res.Room.ID != roomB.ID {
				t.Fatalf("reloaded.Lookup = (%+v, %v, %v), want room %s", res, ok, err, roomB.ID)
			}
		}
		if res, ok, err := reloaded.Lookup(kCreate); err != nil || !ok || res.Room.ID != roomC.ID {
			t.Fatalf("reloaded.Lookup(kCreate) = (%+v, %v, %v), want room %s", res, ok, err, roomC.ID)
		}

		// 7. Disk save failure rollback: failing to save pruned room A MUST leave s.rooms[roomA]
		// and s.byKey completely untouched on both CreateRoomWithName and cross-room AddNode.
		revABeforeSaveFail := enrollExpiredInA(kRollback, "eph-rollback")
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		origDir := loc.dir
		loc.dir = blocker
		if _, err := s.CreateRoomWithName(kRollback, "should-fail"); err == nil {
			t.Fatal("CreateRoomWithName succeeded despite broken dir")
		}
		if _, err := s.AddNode(roomB.ID, kRollback, "should-fail"); err == nil {
			t.Fatal("AddNode succeeded despite broken dir")
		}
		loc.dir = origDir
		loc.mu.Lock()
		if loc.rooms[roomA.ID].Rev != revABeforeSaveFail {
			loc.mu.Unlock()
			t.Fatalf("save failure mutated roomA.Rev = %d, want %d", loc.rooms[roomA.ID].Rev, revABeforeSaveFail)
		}
		if _, found := loc.rooms[roomA.ID].NodeByKey(kRollback); !found {
			loc.mu.Unlock()
			t.Fatal("save failure removed kRollback from roomA.Nodes in memory")
		}
		if loc.byKey[kRollback] != roomA.ID {
			loc.mu.Unlock()
			t.Fatalf("save failure corrupted byKey[kRollback] = %q, want %q", loc.byKey[kRollback], roomA.ID)
		}
		loc.mu.Unlock()
	})
}

func TestDualRoleAtomicNameSyncAndSuffixOnClash(t *testing.T) {
	t.Parallel()
	t.Run("local", func(t *testing.T) {
		t.Parallel()
		testDualRoleAtomicNameSyncAndSuffixOnClash(t, memStore(t))
	})
	t.Run("redis", func(t *testing.T) {
		t.Parallel()
		_, s := newRedis(t)
		testDualRoleAtomicNameSyncAndSuffixOnClash(t, s)
	})
}

func testDualRoleAtomicNameSyncAndSuffixOnClash(t *testing.T, s Store) {
	t.Helper()
	owner, nodeA, nodeB, peer := newKey(t), newKey(t), newKey(t), newKey(t)
	room, err := s.CreateRoomWithName(owner, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNode(room.ID, peer, "taken"); err != nil {
		t.Fatal(err)
	}

	// 1. AddDevice on existing node key with explicit name atomically syncs both
	// Device and Node in a single revision bump; taken name returns ErrNameTaken
	// without mutating either entry.
	if _, err := s.AddNode(room.ID, nodeA, "gpu-old"); err != nil {
		t.Fatal(err)
	}
	rBefore, _, _ := s.Room(room.ID)
	if _, err := s.AddDevice(room.ID, nodeA, "taken"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("AddDevice(taken) = %v, want ErrNameTaken", err)
	}
	if rAfterErr, _, _ := s.Room(room.ID); rAfterErr.Rev != rBefore.Rev {
		t.Fatalf("Rev bumped on ErrNameTaken: %d -> %d", rBefore.Rev, rAfterErr.Rev)
	}
	dev, err := s.AddDevice(room.ID, nodeA, "laptop")
	if err != nil || dev.Name != "laptop" {
		t.Fatalf("AddDevice(explicit rename) = (%+v, %v)", dev, err)
	}
	rAfter, _, _ := s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev+1 {
		t.Fatalf("Rev after dual-role AddDevice = %d, want %d", rAfter.Rev, rBefore.Rev+1)
	}
	res, ok, err := s.Lookup(nodeA)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "laptop" || res.Node.Name != "laptop" {
		t.Fatalf("Lookup(nodeA) after AddDevice = (%+v, %v, %v), want both named laptop", res, ok, err)
	}

	// 2. EnrollDevice (suffixOnClash=true) on existing node key MUST reuse the
	// existing node name rather than overwriting it with "device" or a label.
	if _, err := s.AddNode(room.ID, nodeB, "workstation"); err != nil {
		t.Fatal(err)
	}
	enrolledDev, err := s.EnrollDevice(room.ID, nodeB, "")
	if err != nil || enrolledDev.Name != "workstation" {
		t.Fatalf("EnrollDevice(existing node, empty label) = (%+v, %v), want name=workstation", enrolledDev, err)
	}
	res, ok, err = s.Lookup(nodeB)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "workstation" || res.Node.Name != "workstation" {
		t.Fatalf("Lookup(nodeB) after EnrollDevice = (%+v, %v, %v), want both named workstation", res, ok, err)
	}

	// 3. AddNode on existing device key with explicit name atomically syncs both
	// Node and Device in one revision bump; taken name fails cleanly.
	rBefore, _, _ = s.Room(room.ID)
	if _, err := s.AddNode(room.ID, owner, "taken"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("AddNode(taken) = %v, want ErrNameTaken", err)
	}
	if rAfterErr, _, _ := s.Room(room.ID); rAfterErr.Rev != rBefore.Rev {
		t.Fatalf("Rev bumped on AddNode ErrNameTaken: %d -> %d", rBefore.Rev, rAfterErr.Rev)
	}
	nd, err := s.AddNode(room.ID, owner, "owner-box")
	if err != nil || nd.Name != "owner-box" {
		t.Fatalf("AddNode(explicit rename) = (%+v, %v)", nd, err)
	}
	rAfter, _, _ = s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev+1 {
		t.Fatalf("Rev after dual-role AddNode = %d, want %d", rAfter.Rev, rBefore.Rev+1)
	}
	res, ok, err = s.Lookup(owner)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "owner-box" || res.Node.Name != "owner-box" {
		t.Fatalf("Lookup(owner) after AddNode = (%+v, %v, %v), want both named owner-box", res, ok, err)
	}

	// 4. EnrollNode with SuffixOnClash=true on existing device key MUST reuse the
	// existing device name instead of overwriting it.
	devOnly := newKey(t)
	if _, err := s.AddDevice(room.ID, devOnly, "ipad-pro"); err != nil {
		t.Fatal(err)
	}
	enrRes, err := s.EnrollNode(room.ID, devOnly, EnrollNodeOptions{
		Name:          "different-label",
		SuffixOnClash: true,
	})
	if err != nil || enrRes.Node.Name != "ipad-pro" {
		t.Fatalf("EnrollNode(SuffixOnClash=true on existing device) = (%+v, %v), want name=ipad-pro", enrRes, err)
	}
	res, ok, err = s.Lookup(devOnly)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "ipad-pro" || res.Node.Name != "ipad-pro" {
		t.Fatalf("Lookup(devOnly) after EnrollNode = (%+v, %v, %v), want both named ipad-pro", res, ok, err)
	}
}

func TestRenameNoOpAndLegacySplitHealing(t *testing.T) {
	t.Parallel()
	checkNoOps := func(t *testing.T, s Store) {
		t.Helper()
		owner, box := newKey(t), newKey(t)
		room, err := s.CreateRoomWithName(owner, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddNode(room.ID, owner, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddNode(room.ID, box, "gpu"); err != nil {
			t.Fatal(err)
		}

		// Missing member with name == newName returns ErrNoMember.
		if _, err := s.RenameDevice(room.ID, "ghost", "ghost"); !errors.Is(err, ErrNoMember) {
			t.Fatalf("RenameDevice(missing, same) = %v, want ErrNoMember", err)
		}
		if _, err := s.UpdateNode(room.ID, "ghost", "ghost"); !errors.Is(err, ErrNoMember) {
			t.Fatalf("UpdateNode(missing, same) = %v, want ErrNoMember", err)
		}

		// Same-name rename on aligned dual-role and single-role entries is a no-op
		// that does not bump Room.Rev.
		rBefore, _, _ := s.Room(room.ID)
		if d, err := s.RenameDevice(room.ID, "admin", "admin"); err != nil || d.Name != "admin" {
			t.Fatalf("RenameDevice(no-op) = (%+v, %v)", d, err)
		}
		if n, err := s.UpdateNode(room.ID, "admin", "admin"); err != nil || n.Name != "admin" {
			t.Fatalf("UpdateNode(dual no-op) = (%+v, %v)", n, err)
		}
		if n, err := s.UpdateNode(room.ID, "gpu", "gpu"); err != nil || n.Name != "gpu" {
			t.Fatalf("UpdateNode(single no-op) = (%+v, %v)", n, err)
		}
		if rAfter, _, _ := s.Room(room.ID); rAfter.Rev != rBefore.Rev {
			t.Fatalf("Room.Rev bumped on no-op rename: %d -> %d", rBefore.Rev, rAfter.Rev)
		}
	}
	t.Run("local", func(t *testing.T) { t.Parallel(); checkNoOps(t, memStore(t)) })
	t.Run("redis", func(t *testing.T) { t.Parallel(); _, s := newRedis(t); checkNoOps(t, s) })

	// Legacy split room on disk (same key with Device.Name != Node.Name):
	// RenameDevice(room, devName, devName) and UpdateNode(room, nodeName, nodeName)
	// MUST heal the split and bump Room.Rev rather than treating it as a no-op.
	t.Run("legacy_split_healing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		k1, k2 := newKey(t), newKey(t)
		raw := `{"id":"split-room-01","rev":3,"devices":[{"name":"dev-a","key":"` + k1 + `"},{"name":"dev-b","key":"` + k2 + `"}],"nodes":[{"name":"node-a","key":"` + k1 + `"},{"name":"node-b","key":"` + k2 + `"}]}`
		if err := os.WriteFile(filepath.Join(dir, RoomFile("split-room-01")), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}

		// Heal k1 via RenameDevice(dev-a -> dev-a).
		if _, err := s.RenameDevice("split-room-01", "dev-a", "dev-a"); err != nil {
			t.Fatalf("RenameDevice heal: %v", err)
		}
		r, _, _ := s.Room("split-room-01")
		if r.Rev != 4 {
			t.Fatalf("Rev after RenameDevice heal = %d, want 4", r.Rev)
		}
		if res, ok, _ := s.Lookup(k1); !ok || res.Device.Name != "dev-a" || res.Node.Name != "dev-a" {
			t.Fatalf("k1 after RenameDevice heal = %+v", res)
		}

		// Heal k2 via UpdateNode(node-b -> node-b).
		if _, err := s.UpdateNode("split-room-01", "node-b", "node-b"); err != nil {
			t.Fatalf("UpdateNode heal: %v", err)
		}
		r, _, _ = s.Room("split-room-01")
		if r.Rev != 5 {
			t.Fatalf("Rev after UpdateNode heal = %d, want 5", r.Rev)
		}
		if res, ok, _ := s.Lookup(k2); !ok || res.Device.Name != "node-b" || res.Node.Name != "node-b" {
			t.Fatalf("k2 after UpdateNode heal = %+v", res)
		}
	})
}

func TestNodeMutationsCloneExpiresAt(t *testing.T) {
	t.Parallel()
	s := memStore(t)
	owner, k1, k2 := newKey(t), newKey(t), newKey(t)
	room, err := s.CreateRoomWithName(owner, "admin")
	if err != nil {
		t.Fatal(err)
	}
	origExp := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	poison := origExp.Add(48 * time.Hour)

	if _, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		Name:      "ephemeral",
		ExpiresAt: &origExp,
	}); err != nil {
		t.Fatal(err)
	}

	assertIntact := func(step string, got Node) {
		t.Helper()
		if got.ExpiresAt == nil || !got.ExpiresAt.Equal(origExp) {
			t.Fatalf("%s: returned ExpiresAt = %v, want %v", step, got.ExpiresAt, origExp)
		}
		*got.ExpiresAt = poison
		r, ok, err := s.Room(room.ID)
		if err != nil || !ok {
			t.Fatalf("%s: Room = (%v, %v)", step, ok, err)
		}
		stored, found := r.Node(got.Name)
		if !found || stored.ExpiresAt == nil || !stored.ExpiresAt.Equal(origExp) {
			t.Fatalf("%s: mutating returned ExpiresAt aliased stored node: got %v, want %v", step, stored.ExpiresAt, origExp)
		}
	}

	// UpdateNode (no-op and changed)
	n, err := s.UpdateNode(room.ID, "ephemeral", "ephemeral")
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("UpdateNode(no-op)", n)
	n, err = s.UpdateNode(room.ID, "ephemeral", "eph-1")
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("UpdateNode(changed)", n)

	// EditNode (no-op and changed)
	same := "eph-1"
	er, err := s.EditNode(room.ID, "eph-1", EditNodeOptions{NewName: &same})
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("EditNode(no-op)", er.Node)
	renamed := "eph-2"
	er, err = s.EditNode(room.ID, "eph-1", EditNodeOptions{NewName: &renamed})
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("EditNode(changed)", er.Node)

	// SetNodeRestricted (no-op and changed)
	n, err = s.SetNodeRestricted(room.ID, "eph-2", false)
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("SetNodeRestricted(no-op)", n)
	n, err = s.SetNodeRestricted(room.ID, "eph-2", true)
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("SetNodeRestricted(changed)", n)

	// SetNodeHostKey (no-op and changed)
	n, err = s.SetNodeHostKey(room.ID, k1, "")
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("SetNodeHostKey(no-op)", n)
	n, err = s.SetNodeHostKey(room.ID, k1, "ssh-ed25519 AAAA")
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("SetNodeHostKey(changed)", n)

	// RotateNodeKey (no-op and changed)
	n, err = s.RotateNodeKey(room.ID, k1, k1)
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("RotateNodeKey(no-op)", n)
	n, err = s.RotateNodeKey(room.ID, k1, k2)
	if err != nil {
		t.Fatal(err)
	}
	assertIntact("RotateNodeKey(changed)", n)
}
