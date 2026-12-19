package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	if !ok || res.Room.ID != room.ID || !res.IsDevice() || res.Device.Kind != KindSSH || res.IsNode() || res.Name() != "workstation-a" {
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
	if _, err := s.AddDevice(room.ID, newKey(t), "x", ""); !errors.Is(err, ErrNoAccess) {
		t.Errorf("AddDevice(empty kind): %v, want %v", err, ErrNoAccess)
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

// A node's free-text note round-trips through the room file and is capped.
func TestSetNote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, _ := Open(dir)
	room, _ := s.CreateRoom(newKey(t))
	box := newKey(t)
	s.AddNode(room.ID, box, "gpu")

	n, err := s.SetNodeNote(room.ID, "gpu", "  gpu:   training\n")
	if err != nil || n.Note != "gpu: training" {
		t.Fatalf("SetNodeNote: %+v %v", n, err)
	}
	if res, ok, _ := s.Lookup(box); !ok || !res.IsNode() || res.Node.Note != "gpu: training" {
		t.Fatalf("lookup note: %+v", res)
	}
	if _, err := s.SetNodeNote(room.ID, "nope", "x"); !errors.Is(err, ErrNoMember) {
		t.Fatalf("missing node: %v", err)
	}
	// Persisted and reloaded.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := s2.Lookup(box); !ok || !res.IsNode() || res.Node.Note != "gpu: training" {
		t.Fatalf("reloaded note: %+v", res)
	}
	// Long notes are capped at MaxNote runes, not bytes.
	n, _ = s.SetNodeNote(room.ID, "gpu", strings.Repeat("é", MaxNote+10))
	if got := []rune(n.Note); len(got) != MaxNote {
		t.Fatalf("capped note has %d runes", len(got))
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
	s.AddNode(room.ID, b, "zeta")
	s.AddDevice(room.ID, a, "alpha", KindSSH)
	s.AddNode(room.ID, a, "alpha")
	room, _, _ = s.Room(room.ID)
	if got := room.DeviceKeys(); len(got) != 2 {
		t.Fatalf("DeviceKeys = %v", got)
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
	if err != nil || d.Name != "laptop" || d.Kind != KindSSH || d.Key != owner {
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

// Devices with unknown kind are skipped with a warning on load, and rooms with
// no KindSSH device warn on load.
func TestInvalidEntriesWarn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	k1, k2 := newKey(t), newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("old-room-01")), []byte(`{"id":"old-room-01","devices":[
		{"name":"box","key":"`+k1+`","kind":"bogus"}],"nodes":[
		{"name":"gpu","key":"`+k2+`"}]}`), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Lookup(k1); ok {
		t.Error("invalid-kind device loaded")
	}
	if res, ok, _ := s.Lookup(k2); !ok || !res.IsNode() {
		t.Errorf("valid node: %+v", res)
	}
	if len(s.Warnings()) != 2 || !strings.Contains(s.Warnings()[0], `"box"`) || !strings.Contains(s.Warnings()[1], "no device") {
		t.Errorf("warnings = %q", s.Warnings())
	}

	// A room with only a paired app key (no ssh device) also warns on load.
	dirApp := t.TempDir()
	ak := newKey(t)
	os.WriteFile(filepath.Join(dirApp, RoomFile("app-only-01")), []byte(`{"id":"app-only-01","devices":[
		{"name":"iphone","key":"`+ak+`","kind":"app"}]}`), 0o600)
	sApp, err := Open(dirApp)
	if err != nil {
		t.Fatal(err)
	}
	if len(sApp.Warnings()) != 1 || !strings.Contains(sApp.Warnings()[0], "no device") {
		t.Errorf("app-only room warnings = %q", sApp.Warnings())
	}
}

// A paired app device is not a node, persists, and is named after its label.
func TestDevices(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, _ := Open(dir)
	room, _ := s.CreateRoom(newKey(t))
	dk := newKey(t)
	d, err := s.AddDevice(room.ID, dk, "Chrome macOS", KindApp)
	if err != nil || d.Name != "chrome-macos" || d.Kind != KindApp || d.Label() != "app" {
		t.Fatalf("add device: %+v %v", d, err)
	}
	// Same key again is a no-op; another browser with the same label is renamed.
	if again, err := s.AddDevice(room.ID, dk, "x", KindApp); err != nil || again.Name != "chrome-macos" {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	if d2, _ := s.AddDevice(room.ID, newKey(t), "chrome-macos", KindApp); d2.Name != "chrome-macos-1" {
		t.Fatalf("second device: %+v", d2)
	}
	// An app cannot be added or enrolled as a node.
	if _, err := s.AddNode(room.ID, dk, ""); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("AddNode(app) = %v, want ErrNoAccess", err)
	}
	if _, err := s.EnrollNode(room.ID, dk, EnrollNodeOptions{}); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("EnrollNode(app) = %v, want ErrNoAccess", err)
	}
	if d, err := s.RenameDevice(room.ID, "chrome-macos", "laptop-chrome"); err != nil || d.Kind != KindApp || d.Name != "laptop-chrome" {
		t.Fatalf("rename: %+v %v", d, err)
	}
	r, _, _ := s.Room(room.ID)
	if len(r.Devices) != 3 || len(r.Nodes) != 0 || len(r.DeviceKeys()) != 3 {
		t.Fatalf("room: %+v", r)
	}
	s2, err := Open(dir)
	if err != nil || len(s2.Warnings()) != 0 {
		t.Fatalf("reopen: %v %v", err, s2.Warnings())
	}
	if res, ok, _ := s2.Lookup(dk); !ok || !res.IsApp() || res.Name() != "laptop-chrome" {
		t.Fatalf("reloaded: %+v", res)
	}
}

// A room must always keep at least one KindSSH device: paired KindApp keys are
// access-only and cannot substitute for the last SSH admin key on remove,
// whereas removing a KindApp key while a KindSSH key remains is allowed.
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
	adminName := room.Devices[0].Name
	if _, err := s.AddDevice(room.ID, newKey(t), "iphone", KindApp); err != nil {
		t.Fatal(err)
	}

	// Removing the last KindSSH key fails even though a KindApp key exists.
	if _, err := s.RemoveDevice(room.ID, adminName); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveDevice(last ssh with app present) = %v, want ErrLastDevice", err)
	}

	// Removing the KindApp key while a KindSSH key remains succeeds.
	if _, err := s.RemoveDevice(room.ID, "iphone"); err != nil {
		t.Fatalf("RemoveDevice(app) = %v, want nil", err)
	}

	// Adding a second KindSSH key allows removing the first.
	if _, err := s.AddDevice(room.ID, newKey(t), "backup-ssh", KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveDevice(room.ID, adminName); err != nil {
		t.Fatalf("RemoveDevice(first ssh with second ssh present) = %v, want nil", err)
	}
	if _, err := s.RemoveDevice(room.ID, "backup-ssh"); !errors.Is(err, ErrLastDevice) {
		t.Fatalf("RemoveDevice(remaining last ssh) = %v, want ErrLastDevice", err)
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
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	local := s.(*Local)
	admin, dual := newKey(t), newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDevice(room.ID, dual, "workstation", KindSSH); err != nil {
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
	local.mu.Lock()
	gotOwner := local.byKey[dual]
	local.mu.Unlock()
	if gotOwner != room.ID {
		t.Fatalf("byKey[dual] = %q, want %q", gotOwner, room.ID)
	}

	// Remove from Nodes: now in neither list, so key is released.
	if _, err := s.RemoveNode(room.ID, "workstation"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if _, ok, err := s.Lookup(dual); err != nil || ok {
		t.Fatalf("Lookup after RemoveNode = (%v, %v), want (false, nil)", ok, err)
	}
	local.mu.Lock()
	_, stillIndexed := local.byKey[dual]
	local.mu.Unlock()
	if stillIndexed {
		t.Fatal("byKey still holds dual key after removal from both lists")
	}
}

func TestAddAppDeviceOnNodeOnlyKeyRejected(t *testing.T) {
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

	if _, err := s.AddDevice(room.ID, nodeKey, "phone", KindApp); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("AddDevice(node-only key, KindApp) = %v, want ErrNoAccess", err)
	}

	r, ok, err := s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room(%q) = (%v, %v)", room.ID, ok, err)
	}
	if len(r.Devices) != 1 || len(r.Nodes) != 1 {
		t.Fatalf("room after rejected AddDevice: %d devices, %d nodes, want 1 and 1", len(r.Devices), len(r.Nodes))
	}
	if _, hasDev := r.DeviceByKey(nodeKey); hasDev {
		t.Fatal("nodeKey unexpectedly present in Devices after rejected KindApp add")
	}

	if _, err := s.AddDevice(room.ID, nodeKey, "", KindSSH); err != nil {
		t.Fatalf("AddDevice(node-only key, KindSSH) = %v, want nil", err)
	}
	r, ok, err = s.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room(%q) = (%v, %v)", room.ID, ok, err)
	}
	if len(r.Devices) != 2 || len(r.Nodes) != 1 {
		t.Fatalf("room after KindSSH AddDevice: %d devices, %d nodes, want 2 and 1", len(r.Devices), len(r.Nodes))
	}
	res, ok, err := s.Lookup(nodeKey)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Kind != KindSSH {
		t.Fatalf("Lookup(nodeKey) = (%+v, %v, %v), want IsDevice && IsNode && KindSSH", res, ok, err)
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
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	local := s.(*Local)
	existing, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}

	// Exhausted against an active room ID.
	attempts := 0
	local.roomIDGen = func() string {
		attempts++
		return existing.ID
	}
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
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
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
}

func TestLocalEnrollNodeAtRevRestricted(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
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
	if !nd.Restricted {
		t.Fatalf("returned node Restricted = false, want true")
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
	if !nd2.Restricted {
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
	if un.Restricted {
		t.Fatalf("EnrollNode Restricted = true, want false")
	}
	rBefore, _, _ = s.Room(room.ID)
	un2, err := s.EnrollNode(room.ID, kUnrestricted, EnrollNodeOptions{Restricted: true})
	if err != nil {
		t.Fatalf("re-enroll kUnrestricted(true): %v", err)
	}
	if un2.Restricted {
		t.Fatalf("re-enroll kUnrestricted(true) changed Restricted to true, want preserved false")
	}
	rAfter, _, _ = s.Room(room.ID)
	if rAfter.Rev != rBefore.Rev {
		t.Fatalf("idempotent re-enroll advanced Rev %d -> %d", rBefore.Rev, rAfter.Rev)
	}
	if res, ok, err := s.Lookup(kUnrestricted); err != nil || !ok || !res.IsNode() || res.Node.Restricted {
		t.Fatalf("Lookup(kUnrestricted) = (%+v, ok=%v, err=%v), want Restricted=false", res, ok, err)
	}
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
	if err != nil || n1.Name != "rig-1" {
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
	if err != nil || n1Again.Name != "rig-1" {
		t.Fatalf("re-enroll existing node = (%+v, %v), want idempotent rig-1", n1Again, err)
	}
}

func TestLocalTicketDoorSuffixAndUpstream(t *testing.T) {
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

	k1 := newKey(t)
	n1, err := s.EnrollNode(room.ID, k1, EnrollNodeOptions{
		ExpectedRev:   room.Rev,
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatalf("first ticket enroll: %v", err)
	}
	if n1.Name != "sb-a1b2" || !n1.Restricted || n1.Upstream != "now" {
		t.Fatalf("n1 = %+v, want name=sb-a1b2 restricted=true upstream=now", n1)
	}

	// Ticket door suffixes on name clash with another key.
	k2 := newKey(t)
	n2, err := s.EnrollNode(room.ID, k2, EnrollNodeOptions{
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatalf("second ticket enroll: %v", err)
	}
	if n2.Name != "sb-a1b2-1" || !n2.Restricted || n2.Upstream != "now" {
		t.Fatalf("n2 = %+v, want name=sb-a1b2-1 restricted=true upstream=now", n2)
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
	if n1Again.Name != "sb-a1b2" || n1Again.Upstream != "now" {
		t.Fatalf("re-enroll k1 = %+v, want preserved name=sb-a1b2 upstream=now", n1Again)
	}

	// Non-ticket door (SuffixOnClash=false) still rejects a taken name with ErrNameTaken.
	if _, err := s.EnrollNode(room.ID, newKey(t), EnrollNodeOptions{Name: "sb-a1b2"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("EnrollNode(taken) = %v, want ErrNameTaken", err)
	}

	// Reload from disk preserves Upstream.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	res, ok, err := s2.Lookup(k1)
	if err != nil || !ok || !res.IsNode() || res.Node.Upstream != "now" {
		t.Fatalf("reloaded Lookup(k1) = (%+v, ok=%v, err=%v), want upstream=now", res, ok, err)
	}
}
