package mesh

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

func newKey(t *testing.T) string {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	return store.KeyString(pk)
}

type fixture struct {
	m                    *Mesh
	room                 string
	admin, mac, gpu, cpu string // admin: device; mac, gpu, cpu: nodes
}

func newFixture(t *testing.T) fixture {
	st, _ := store.Open("")
	f := fixture{m: New(st), admin: newKey(t), mac: newKey(t), gpu: newKey(t), cpu: newKey(t)}
	r, err := st.CreateRoom(f.admin)
	if err != nil {
		t.Fatal(err)
	}
	f.room = r.ID
	f.m.AddNode(f.room, f.mac, "mac")
	f.m.AddNode(f.room, f.gpu, "gpu")
	f.m.AddNode(f.room, f.cpu, "cpu")
	return f
}

// fakeNode connects a node over an in-memory pipe and returns its control
// connection after the welcome.
type fakeNode struct {
	sess *yamux.Session
	ctrl *proto.Conn
	w    proto.Msg
	done chan error
}

func connectNode(t *testing.T, m *Mesh, key string) *fakeNode {
	t.Helper()
	return connectHello(t, m, key, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", Shell: "herdr",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}})
}

// connectHello is connectNode with the node's hello.
func connectHello(t *testing.T, m *Mesh, key string, hello proto.Msg) *fakeNode {
	t.Helper()
	return connectHelloIP(t, m, key, hello, "")
}

// connectHelloIP is connectHello with the node's observed TCP source IP, the
// value that becomes its lease PublicIP.
func connectHelloIP(t *testing.T, m *Mesh, key string, hello proto.Msg, publicIP string) *fakeNode {
	t.Helper()
	a, b := net.Pipe()
	n := &fakeNode{done: make(chan error, 1)}
	go func() { n.done <- m.Serve(a, key, publicIP) }()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	n.sess, n.ctrl = sess, proto.NewConn(st)
	if err := n.ctrl.Send(hello); err != nil {
		t.Fatal(err)
	}
	n.w, err = n.ctrl.Recv()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	return n
}

func waitOnline(t *testing.T, m *Mesh, room string, want int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("online count %d", want), func() bool {
		return len(m.Online(room)) == want
	})
}

func canonicalKeyOrToken(s string) string {
	fields := strings.Fields(s)
	if len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return s
}

func sameKeys(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	normGot := make([]string, len(got))
	for i, g := range got {
		normGot[i] = canonicalKeyOrToken(g)
	}
	for _, w := range want {
		if !slices.Contains(normGot, canonicalKeyOrToken(w)) {
			return false
		}
	}
	return true
}

func TestCallerKeysIdentityComments(t *testing.T) {
	t.Parallel()
	kDev := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDeviceOnlyKey"
	kNode := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINodeOnlyKey"
	kBoth := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBothDeviceNodeKey"
	kSpecial := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISpecialDeviceKey"
	kTarget := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITargetNodeKey"
	kRestricted := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRestrictedNodeKey"

	room := store.Room{
		ID: "test-room",
		Devices: []store.Device{
			{Name: "tablet-1", Key: kDev},
			{Name: "laptop-1", Key: kBoth},
			{Name: "work phone & pad (2)", Key: kSpecial},
		},
		Nodes: []store.Node{
			{Name: "node-a", Key: kNode},
			{Name: "node-both", Key: kBoth},
			{Name: "node-target", Key: kTarget},
			{Name: "node-restricted", Key: kRestricted, Restricted: true},
		},
	}

	got := CallerKeys(room, store.Node{Name: "node-target", Key: kTarget})
	want := []string{
		proto.FormatAuthorizedKey(kDev, proto.PeerIdentity{Device: "tablet-1"}),
		proto.FormatAuthorizedKey(kBoth, proto.PeerIdentity{Node: "node-both", Device: "laptop-1"}),
		proto.FormatAuthorizedKey(kSpecial, proto.PeerIdentity{Device: "work phone & pad (2)"}),
		proto.FormatAuthorizedKey(kNode, proto.PeerIdentity{Node: "node-a"}),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CallerKeys() =\n%q\nwant:\n%q", got, want)
	}

	// When the target node's own key is also enrolled as a device, keep only
	// its device identity and do not merge the target's own node name.
	selfDevRoom := store.Room{
		ID: "test-room",
		Devices: []store.Device{
			{Name: "self-laptop", Key: kTarget},
		},
		Nodes: []store.Node{
			{Name: "node-target", Key: kTarget},
			{Name: "node-a", Key: kNode},
		},
	}
	gotSelf := CallerKeys(selfDevRoom, store.Node{Name: "node-target", Key: kTarget})
	wantSelf := []string{
		proto.FormatAuthorizedKey(kTarget, proto.PeerIdentity{Device: "self-laptop"}),
		proto.FormatAuthorizedKey(kNode, proto.PeerIdentity{Node: "node-a"}),
	}
	if !slices.Equal(gotSelf, wantSelf) {
		t.Fatalf("CallerKeys(self-enrolled-device) =\n%q\nwant:\n%q", gotSelf, wantSelf)
	}
}

func TestAllowed(t *testing.T) {
	t.Parallel()
	dev := &store.Device{Key: "a"}
	node := &store.Node{Key: "n"}
	peer := &store.Node{Key: "p2"}
	bothDev := &store.Device{Key: "b"}
	bothNode := &store.Node{Key: "b"}
	app := &store.Device{Key: "p"}
	for _, c := range []struct {
		name   string
		dev    *store.Device
		nd     *store.Node
		target store.Node
		want   bool
	}{
		{"dev->node", dev, nil, *node, true},
		{"dev->peer", dev, nil, *peer, true},
		{"app->node", app, nil, *node, true},
		{"app->peer", app, nil, *peer, true},
		{"both->node", bothDev, bothNode, *node, true},
		{"both->both", bothDev, bothNode, *bothNode, true},
		{"node->peer", nil, node, *peer, true},
		{"peer->node", nil, peer, *node, true},
		{"node->both", nil, node, *bothNode, true},
		{"node->node", nil, node, *node, false},
		{"peer->peer", nil, peer, *peer, false}, // not itself
	} {
		if got := Allowed(c.dev, c.nd, c.target); got != c.want {
			t.Errorf("Allowed(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestWelcomeCarriesRoom(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gpu := connectNode(t, f.m, f.gpu)
	if gpu.w.Room != f.room {
		t.Fatalf("welcome room = %q, want %q", gpu.w.Room, f.room)
	}
}

func TestWelcomeCarriesClientBuild(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.m.ClientSum = func(platform string) (string, bool) {
		if platform == "linux/amd64" {
			return "deadbeef", true
		}
		return "", false
	}
	if got := connectNode(t, f.m, f.mac).w.Build; got != "deadbeef" {
		t.Fatalf("welcome build = %q, want deadbeef", got)
	}
}

func TestWelcomeAndCallerKeys(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gpu := connectNode(t, f.m, f.gpu)
	if gpu.w.Type != proto.TypeWelcome || gpu.w.Name != "gpu" {
		t.Fatalf("welcome: %+v", gpu.w)
	}
	if !sameKeys(gpu.w.AuthorizedKeys, f.admin, f.mac, f.cpu) { // device + other nodes
		t.Fatalf("gpu caller keys: %v", gpu.w.AuthorizedKeys)
	}
	mac := connectNode(t, f.m, f.mac)
	if !sameKeys(mac.w.AuthorizedKeys, f.admin, f.gpu, f.cpu) {
		t.Fatalf("mac welcome: %+v", mac.w)
	}
	waitOnline(t, f.m, f.room, 2)
	if on := f.m.Online(f.room); on[0].Name != "gpu" || on[0].Shell != "herdr" || on[1].Name != "mac" {
		t.Fatalf("online: %+v", on)
	}

	// A new device key is pushed to online nodes.
	f.m.AddDevice(f.room, newKey(t), "phone")
	msg, err := mac.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 4 { // 2 devices + gpu + cpu
		t.Fatalf("keys push: %+v %v", msg, err)
	}
	gpu.ctrl.Recv()
}

func TestNodeResolvableOnWelcome(t *testing.T) {
	t.Parallel()
	hello := proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	}
	for i := range 64 {
		f := newFixture(t)
		n := connectHello(t, f.m, f.gpu, hello)
		if n.w.Type != proto.TypeWelcome {
			t.Fatalf("iter %d: welcome type = %v, want %v", i, n.w.Type, proto.TypeWelcome)
		}
		if _, err := f.m.Resolve(f.admin, "gpu.tunn"); err != nil {
			t.Fatalf("iter %d: Resolve immediately after welcome: %v", i, err)
		}
		_ = n.sess.Close()
		<-n.done
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if n := connectNode(t, f.m, newKey(t)); n.w.Type != proto.TypeError {
		t.Fatalf("stranger: %+v", n.w)
	}
	if n := connectNode(t, f.m, f.admin); n.w.Type != proto.TypeError {
		t.Fatalf("device key as node: %+v", n.w)
	}
}

func TestRevokeKicksNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	if err := f.m.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	msg, err := n.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeError || msg.Error != ErrMemberRevoke.Error() {
		t.Fatalf("revoke: %+v %v", msg, err)
	}
	select {
	case <-n.done:
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel not closed after revoke")
	}
	waitOnline(t, f.m, f.room, 0)
}

func TestReplace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	connectNode(t, f.m, f.gpu)
	msg, _ := old.ctrl.Recv()
	if msg.Type != proto.TypeError {
		t.Fatalf("old node: %+v", msg)
	}
	select {
	case <-old.done:
	case <-time.After(2 * time.Second):
		t.Fatal("old tunnel did not finish after replacement")
	}
	waitOnline(t, f.m, f.room, 1)
}

func TestResolvePermissions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	connectNode(t, f.m, f.mac)
	connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 2)
	stranger := newKey(t)
	for _, c := range []struct {
		caller, target string
		want           error // nil = allowed
	}{
		{f.admin, "mac.tunn", nil},
		{f.admin, "GPU.TUNN", nil}, // case-insensitive
		{f.mac, "gpu.tunn", nil},
		{f.cpu, "gpu.tunn", nil}, // offline caller doesn't matter
		{f.gpu, "mac.tunn", nil},
		{f.gpu, "gpu.tunn", ErrDenied}, // not itself
		{f.mac, "cpu.tunn", ErrOffline},
		{f.mac, "nope.tunn", ErrDenied}, // nodes can't probe names
		{stranger, "gpu.tunn", ErrDenied},
		{f.admin, "cpu.tunn", ErrOffline},
		// A bare name is the documented `-J` form (ssh -J tunn.sh <name>);
		// only a name ValidName rejects is refused.
		{f.admin, "mac", nil},
		{f.admin, "GPU", nil}, // case-insensitive
		{f.admin, "nope", ErrUnknownNode},
		{f.admin, "nope.tunn", ErrUnknownNode},
		// Legacy plus-prefixed forms and malformed .tunn targets are rejected.
		{f.admin, "tunn.sh+mac", ErrBadTarget},
		{f.admin, "tunn.sh+gpu", ErrBadTarget},
		{f.admin, "node+mac", ErrBadTarget},
		{f.admin, "node+gpu", ErrBadTarget},
		{f.admin, ".tunn", ErrBadTarget},
		{f.admin, "a.b.tunn", ErrBadTarget},
		{f.admin, "gpu.tunn.tunn", ErrBadTarget},
		{f.admin, "agent+mac", ErrBadTarget},
		{f.admin, "box+gpu", ErrBadTarget},
		{f.admin, "example.com", ErrBadTarget},
	} {
		_, err := f.m.Resolve(c.caller, c.target)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("Resolve(%s): %v, want %v", c.target, err, c.want)
		}
	}
}

// An admin who mistypes a node name gets an actionable unknown-node error, with
// a fuzzy suggestion when one node is a plausible typo, and a hint to list nodes
// otherwise. Malformed syntax stays ErrBadTarget.
func TestResolveUnknownNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []struct {
		target string
		want   string // substring the error must contain
		absent string // substring the error must NOT contain
	}{
		{"gpux", `did you mean "gpu"?`, ""},      // one edit away
		{"ma", `did you mean "mac"?`, ""},        // unambiguous prefix
		{"macc.tunn", `did you mean "mac"?`, ""}, // through the .tunn form
		{"zzzzzz", "run 'ssh tunn.sh info' to list nodes", "did you mean"},
	} {
		_, err := f.m.Resolve(f.admin, c.target)
		if !errors.Is(err, ErrUnknownNode) {
			t.Errorf("Resolve(%q) = %v, want ErrUnknownNode", c.target, err)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("Resolve(%q) = %q, want substring %q", c.target, err, c.want)
		}
		if c.absent != "" && strings.Contains(err.Error(), c.absent) {
			t.Errorf("Resolve(%q) = %q, must not contain %q", c.target, err, c.absent)
		}
	}

	// Malformed target syntax is not an unknown node.
	if _, err := f.m.Resolve(f.admin, "bad name!"); !errors.Is(err, ErrBadTarget) {
		t.Errorf("Resolve(bad name!) = %v, want ErrBadTarget", err)
	}
}

// A non-admin node probing names is denied, and the error must not leak any room
// node name — not even as a fuzzy suggestion.
func TestResolveUnknownNodeNoLeak(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, target := range []string{"gpux", "ma", "zzzzzz", "nope"} {
		_, err := f.m.Resolve(f.mac, target)
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("Resolve(%q) = %v, want ErrDenied", target, err)
		}
		for _, name := range []string{"mac", "gpu", "cpu", "did you mean"} {
			if strings.Contains(err.Error(), name) {
				t.Errorf("Resolve(%q) leaked %q in %q", target, name, err)
			}
		}
	}
}

func TestRelayCountsBytes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	node, err := f.m.Resolve(f.mac, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	// Node side: echo one stream.
	go func() {
		st, err := n.sess.AcceptStream()
		if err != nil {
			return
		}
		if h, err := proto.ReadStreamHeader(st); err != nil || h.Kind != proto.StreamSSH {
			st.Close()
			return
		}
		io.Copy(st, st)
		st.Close()
	}()
	st, err := f.m.Open(context.Background(), node, proto.StreamSSH)
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		st.Relay(a, nil)
	}()
	b.Write([]byte("hello"))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(b, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	b.Close()
	select {
	case <-relayDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not finish after close")
	}
	info := f.m.Online(f.room)[0]
	if info.BytesIn != 5 || info.BytesOut != 5 {
		t.Fatalf("bytes in/out = %d/%d", info.BytesIn, info.BytesOut)
	}
}

// Granting a node key device access or renaming it keeps its tunnel; dropping the
// node side asks it to leave.
func TestUpdateNodeAndDualRole(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectNode(t, f.m, f.cpu)
	waitOnline(t, f.m, f.room, 1)
	if _, err := f.m.AddDevice(f.room, f.cpu, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.UpdateNode(f.room, "cpu", "cpu-1"); err != nil {
		t.Fatal(err)
	}
	msg, err := n.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 4 { // admin + itself (now device) + mac + gpu
		t.Fatalf("expected a keys push, got %+v %v", msg, err)
	}
	if on := f.m.Online(f.room); len(on) != 1 || on[0].Name != "cpu-1" {
		t.Fatalf("renamed node: %+v", on)
	}
	if _, err := f.m.Resolve(f.admin, "cpu-1.tunn"); err != nil {
		t.Fatalf("resolve renamed: %v", err)
	}
	if err := f.m.RemoveNode(f.room, "cpu-1"); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := n.ctrl.Recv()
		if err != nil {
			t.Fatalf("no kick: %v", err)
		}
		if msg.Type == proto.TypeError {
			break
		}
	}
}

// A key already in the room — a device key, typically — is upgraded to
// a node in place: same name, admin device kept.
func TestEnrollExistingDeviceBecomesNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	room, _, _ := f.m.Store.Room(f.room)
	before, ok := room.DeviceByKey(f.admin)
	if !ok {
		t.Fatal("fixture has no admin device")
	}

	nd, err := f.m.EnrollNode(f.room, f.admin, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if nd.Name != before.Name || nd.Key != f.admin {
		t.Fatalf("enroll must keep the key's identity: %+v", nd)
	}
	room, _, _ = f.m.Store.Room(f.room)
	if len(room.Devices) != 1 || len(room.Nodes) != 4 {
		t.Fatalf("enroll room lists: devices=%d nodes=%d", len(room.Devices), len(room.Nodes))
	}
	if res, ok, _ := f.m.Store.Lookup(f.admin); !ok || res.Room.ID != f.room || !res.IsNode() || !res.IsDevice() {
		t.Fatalf("stored lookup: %+v ok %v", res, ok)
	}
}

// A key that belongs to another room cannot be enrolled: one key, one room.
func TestEnrollKeyOfAnotherRoom(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	other := newKey(t)
	if _, err := f.m.Store.CreateRoom(other); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EnrollNode(f.room, other, store.EnrollNodeOptions{}); !errors.Is(err, store.ErrKeyTaken) {
		t.Fatalf("cross-room enroll: %v", err)
	}
}

// A fresh key still becomes a node-only entry.
func TestEnrollFreshKeyIsNodeOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	k := newKey(t)
	nd, err := f.m.EnrollNode(f.room, k, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, _ := f.m.Store.Lookup(nd.Key); !ok || !res.IsNode() || res.IsDevice() {
		t.Fatalf("fresh enroll: %+v", res)
	}
}

// A node's name is derived once from its key comment when the key is added;
// connecting never renames it.
func TestConnectKeepsName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	k := newKey(t)
	line := k + " dev@Box-1.local"
	norm, err := store.NormalizeKey(line)
	if err != nil {
		t.Fatal(err)
	}
	nd, err := f.m.AddNode(f.room, line, "")
	if err != nil {
		t.Fatal(err)
	}
	if nd.Name != "box-1" {
		t.Fatalf("derived name: %+v", nd)
	}
	n := connectNode(t, f.m, norm)
	if n.w.Name != "box-1" {
		t.Fatalf("welcome name %q, want box-1", n.w.Name)
	}
	room, _, _ := f.m.Store.Room(f.room)
	if nd, ok := room.Node("box-1"); !ok {
		t.Fatalf("node after connect: %+v", nd)
	}
}

// Paired browsers reach every node (their keys are pushed to nodes).
func TestDevices(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectNode(t, f.m, f.mac)
	waitOnline(t, f.m, f.room, 1)
	dev := newKey(t)
	w := f.m.Watch()
	if _, err := f.m.EnrollDevice(f.room, dev, "chrome"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("Watch not woken")
	}
	msg, err := n.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || !sameKeys(msg.AuthorizedKeys, f.admin, f.gpu, f.cpu, dev) {
		t.Fatalf("keys push: %+v %v", msg, err)
	}
	if _, err := f.m.Resolve(dev, "mac.tunn"); err != nil {
		t.Fatalf("device resolve: %v", err)
	}
	res, _, _ := f.m.Store.Lookup(dev)
	if got := Reachable(res.Room, res); len(got) != 3 {
		t.Fatalf("device reaches %d nodes", len(got))
	}
}

// SSH presence: a member is "connected" while it has any open SSH
// connection (the TUI's devices tab), and remembered after the last one
// closes.
func TestSSHPresence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a := f.m.AttachSSH(f.admin)
	b := f.m.AttachSSH(f.admin)
	if on, _ := f.m.SSHSeen(f.admin); !on {
		t.Fatal("not connected with an open connection")
	}
	a()
	if on, _ := f.m.SSHSeen(f.admin); !on {
		t.Fatal("not connected with one connection still open")
	}
	b()
	on, last := f.m.SSHSeen(f.admin)
	if on {
		t.Fatal("still connected after the last detach")
	}
	if last.IsZero() {
		t.Fatal("last-seen not recorded on detach")
	}
}

func TestSSHSeenLRUEviction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.m.maxSeen = 3

	// Insert k1, k2, k3 (oldest -> newest: k1, k2, k3).
	f.m.AttachSSH("k1")()
	f.m.AttachSSH("k2")()
	f.m.AttachSSH("k3")()

	// Touch k1 so k2 becomes the least-recently-used key.
	f.m.AttachSSH("k1")()

	// Insert k4: k2 must be evicted, while k1, k3, k4 stay.
	f.m.AttachSSH("k4")()

	if _, last := f.m.SSHSeen("k2"); !last.IsZero() {
		t.Fatalf("k2 should have been evicted, got last=%v", last)
	}
	for _, k := range []string{"k1", "k3", "k4"} {
		if on, last := f.m.SSHSeen(k); on || last.IsZero() {
			t.Fatalf("SSHSeen(%s) = (%v, %v), want (false, non-zero)", k, on, last)
		}
	}

	// Strictly bounded under many insertions.
	for i := 0; i < 20; i++ {
		f.m.AttachSSH(fmt.Sprintf("extra-%d", i))()
		f.m.mu.Lock()
		nMap, nList := len(f.m.seen), f.m.seenLRU.Len()
		f.m.mu.Unlock()
		if nMap > 3 || nList > 3 || nMap != nList {
			t.Fatalf("after extra-%d: len(seen)=%d, seenLRU.Len()=%d, want <= 3 and equal", i, nMap, nList)
		}
	}
}

func TestSSHSeenEvictsDisconnectedBeforeConnected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.m.maxSeen = 3

	// k1 is oldest and stays connected; k2 is newer and disconnected; k3 stays connected.
	d1 := f.m.AttachSSH("k1")
	f.m.AttachSSH("k2")()
	d3 := f.m.AttachSSH("k3")

	// Inserting k4 must prefer evicting disconnected k2 over older connected k1.
	d4 := f.m.AttachSSH("k4")
	if _, last := f.m.SSHSeen("k2"); !last.IsZero() {
		t.Fatalf("disconnected k2 should have been evicted before connected k1, got last=%v", last)
	}
	for _, k := range []string{"k1", "k3", "k4"} {
		if on, last := f.m.SSHSeen(k); !on || last.IsZero() {
			t.Fatalf("SSHSeen(%s) = (%v, %v), want (true, non-zero)", k, on, last)
		}
	}

	// When all entries are connected, cap is still strictly enforced by evicting
	// the oldest connected entry (k1).
	d5 := f.m.AttachSSH("k5")
	f.m.mu.Lock()
	nMap, nList := len(f.m.seen), f.m.seenLRU.Len()
	f.m.mu.Unlock()
	if nMap != 3 || nList != 3 {
		t.Fatalf("len(seen)=%d, seenLRU.Len()=%d, want 3", nMap, nList)
	}
	if on, last := f.m.SSHSeen("k1"); !on || !last.IsZero() {
		t.Fatalf("SSHSeen(k1) = (%v, %v), want (true, zero) after fallback eviction", on, last)
	}
	for _, k := range []string{"k3", "k4", "k5"} {
		if on, last := f.m.SSHSeen(k); !on || last.IsZero() {
			t.Fatalf("SSHSeen(%s) = (%v, %v), want (true, non-zero)", k, on, last)
		}
	}

	d1()
	d3()
	d4()
	d5()
}

func TestDropSeenWhileConnectedDoesNotResurrect(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	detach := f.m.AttachSSH(f.admin)
	if on, last := f.m.SSHSeen(f.admin); !on || last.IsZero() {
		t.Fatalf("SSHSeen(admin) = (%v, %v), want (true, non-zero)", on, last)
	}

	f.m.dropSeen(f.admin)
	if on, last := f.m.SSHSeen(f.admin); !on || !last.IsZero() {
		t.Fatalf("after dropSeen while connected: SSHSeen(admin) = (%v, %v), want (true, zero)", on, last)
	}

	detach()
	if on, last := f.m.SSHSeen(f.admin); on || !last.IsZero() {
		t.Fatalf("after detach: SSHSeen(admin) = (%v, %v), want (false, zero)", on, last)
	}
	f.m.mu.Lock()
	nMap, nList := len(f.m.seen), f.m.seenLRU.Len()
	f.m.mu.Unlock()
	if nMap != 0 || nList != 0 {
		t.Fatalf("len(seen)=%d, seenLRU.Len()=%d, want 0", nMap, nList)
	}
}

// cleanCandidates keeps only usable candidates: a peer-dialable IP, a real
// port, a known type ("host" or "srflx"), and no loopback/link-local/
// unspecified/multicast/CGNAT address. A "srflx" candidate must also be
// globally routable, so a private (RFC 1918) or ULA address is dropped; only a
// "host" candidate may be a LAN address.
func TestCleanCandidates(t *testing.T) {
	t.Parallel()
	got := cleanCandidates([]link.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 2222},            // kept: LAN host
		{Type: "host", Host: "10.0.0.5", Port: 2222},                // kept: LAN host
		{Type: "host", Host: "fd00::1", Port: 2222},                 // kept: ULA host
		{Type: "host", Host: "100.128.0.1", Port: 2222},             // kept (just past CGNAT)
		{Type: "host", Host: "::ffff:192.168.1.20", Port: 2222},     // kept, unmapped to a dup
		{Type: "srflx", Host: "203.0.113.7", Port: 2222},            // kept: public srflx
		{Type: "srflx", Host: "198.51.100.9", Port: 40000},          // kept: public srflx
		{Type: "srflx", Host: "192.168.1.20", Port: 2222},           // dropped: private srflx
		{Type: "srflx", Host: "10.0.0.5", Port: 2222},               // dropped: private srflx
		{Type: "srflx", Host: "fd00::1", Port: 2222},                // dropped: ULA srflx
		{Type: "srflx", Host: "100.64.0.1", Port: 2222},             // dropped: CGNAT
		{Type: "relay", Host: "203.0.113.7", Port: 2222},            // dropped: unknown type
		{Type: "host", Host: "127.0.0.1", Port: 2222},               // dropped: loopback
		{Type: "host", Host: "::1", Port: 2222},                     // dropped: loopback v6
		{Type: "host", Host: "169.254.1.1", Port: 2222},             // dropped: link-local
		{Type: "host", Host: "fe80::1", Port: 2222},                 // dropped: link-local v6
		{Type: "host", Host: "0.0.0.0", Port: 2222},                 // dropped: unspecified
		{Type: "host", Host: "224.0.0.1", Port: 2222},               // dropped: multicast
		{Type: "host", Host: "100.64.0.1", Port: 2222},              // dropped: CGNAT
		{Type: "host", Host: "100.127.255.1", Port: 2222},           // dropped: CGNAT ceiling
		{Type: "host", Host: "198.18.0.1", Port: 2222},              // dropped: RFC 2544 Fake-IP/benchmarking
		{Type: "srflx", Host: "198.18.0.1", Port: 2222},             // dropped: RFC 2544 srflx
		{Type: "host", Host: "198.19.255.254", Port: 2222},          // dropped: RFC 2544 ceiling
		{Type: "srflx", Host: "::ffff:198.18.0.1", Port: 2222},      // dropped: 4-in-6 RFC 2544
		{Type: "host", Host: "2001:db8::1%eth0", Port: 2222},        // dropped: zoned global IPv6
		{Type: "srflx", Host: "2001:db8::1%eth0", Port: 2222},       // dropped: zoned global IPv6 srflx
		{Type: "host", Host: "fd00::1%eth0", Port: 2222},            // dropped: zoned ULA IPv6
		{Type: "host", Host: "::ffff:203.0.113.7%eth0", Port: 2222}, // dropped: zoned 4-in-6
		{Type: "host", Host: "not-an-ip", Port: 2222},               // dropped: bad host
		{Type: "host", Host: "192.168.1.20", Port: 0},               // dropped: port
		{Type: "host", Host: "192.168.1.20", Port: 70000},           // dropped: port
		{Type: "host", Host: "192.168.1.20", Port: 2222},            // dropped: duplicate
	})
	want := []link.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 2222},
		{Type: "host", Host: "10.0.0.5", Port: 2222},
		{Type: "host", Host: "fd00::1", Port: 2222},
		{Type: "host", Host: "100.128.0.1", Port: 2222},
		{Type: "srflx", Host: "203.0.113.7", Port: 2222},
		{Type: "srflx", Host: "198.51.100.9", Port: 40000},
	}
	if len(got) != len(want) {
		t.Fatalf("cleanCandidates = %+v; want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cleanCandidates[%d] = %+v; want %+v", i, got[i], want[i])
		}
	}
}

// The candidate count is capped, so a node cannot bloat the lease or a
// resolve response.
func TestCleanCandidatesCaps(t *testing.T) {
	t.Parallel()
	var in []link.Candidate
	for i := 0; i < maxCandidates+8; i++ {
		in = append(in, link.Candidate{Type: "host", Host: "10.1." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256), Port: 2222})
	}
	if got := cleanCandidates(in); len(got) != maxCandidates {
		t.Fatalf("cleanCandidates kept %d, want the cap %d", len(got), maxCandidates)
	}
}

// A resolving caller reads the node's sanitized candidates off the live Node.
func TestResolveReadsNodeCandidates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH},
		Candidates: []link.Candidate{
			{Type: "host", Host: "192.168.1.20", Port: 2222},
			{Type: "host", Host: "127.0.0.1", Port: 2222},
		}})
	waitOnline(t, f.m, f.room, 1)
	tg, err := f.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	if tg.node == nil {
		t.Fatal("expected a local target")
	}
	got := tg.Candidates()
	if len(got) != 1 || got[0].Host != "192.168.1.20" || got[0].Port != 2222 {
		t.Fatalf("candidates = %+v", got)
	}
}

// A live "candidates" control message replaces a node's candidates on the live
// Node, so a resolving caller sees the new set without the node reconnecting.
func TestCandidatesRefreshUpdatesNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams:    []string{proto.StreamSSH, proto.StreamPunch},
		Candidates: []link.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}}})
	waitOnline(t, f.m, f.room, 1)
	tg, err := f.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node == nil {
		t.Fatalf("resolve: %+v, %v", tg, err)
	}
	if got := tg.Candidates(); len(got) != 1 || got[0].Type != "host" {
		t.Fatalf("initial candidates = %+v", got)
	}
	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeCandidates, Candidates: []link.Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
		{Type: "host", Host: "192.168.1.20", Port: 2222},
		{Type: "srflx", Host: "192.168.1.20", Port: 40000}, // private srflx: dropped
	}}); err != nil {
		t.Fatal(err)
	}
	want := []link.Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
		{Type: "host", Host: "192.168.1.20", Port: 2222},
	}
	waitFor(t, fmt.Sprintf("candidates after refresh = %+v", want), func() bool {
		got := tg.Candidates()
		return len(got) == len(want) && got[0] == want[0] && got[1] == want[1]
	})
}

func TestShortAgo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		d    time.Duration
		want string
	}{
		{time.Second, "1s"},
		{30 * time.Second, "30s"},
		{59 * time.Second, "59s"},
		{time.Minute, "1m"},
		{10 * time.Minute, "10m"},
		{10*time.Minute + 45*time.Second, "10m"},
		{59*time.Minute + 59*time.Second, "59m"},
		{time.Hour, "1h"},
		{2*time.Hour + 5*time.Minute, "2h5m"},
		{2*time.Hour + 5*time.Minute + 30*time.Second, "2h5m"},
		{24 * time.Hour, "1d"},
		{26 * time.Hour, "1d2h"},
		{26*time.Hour + 45*time.Minute, "1d2h"},
		{48 * time.Hour, "2d"},
	}
	for _, tc := range cases {
		if got := shortAgo(tc.d); got != tc.want {
			t.Errorf("shortAgo(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestResolveOfflineDuration(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Known last-seen renders the offline duration and still wraps ErrOffline.
	f.m.nodes.(*localDirectory).seenAt[f.gpu] = time.Now().Add(-10 * time.Minute)
	_, err := f.m.Resolve(f.admin, "gpu.tunn")
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("Resolve(gpu.tunn) err = %v; want ErrOffline", err)
	}
	if !strings.Contains(err.Error(), "node is offline for 10m") {
		t.Fatalf("Resolve(gpu.tunn) err = %q; want substring %q", err.Error(), "node is offline for 10m")
	}
	if err.Error() == "gpu.tunn: node is offline" {
		t.Fatalf("Resolve(gpu.tunn) err = %q; must include offline duration", err.Error())
	}

	// Unknown last-seen falls back to the bare offline message (no " for " suffix).
	_, err = f.m.Resolve(f.admin, "cpu.tunn")
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("Resolve(cpu.tunn) err = %v; want ErrOffline", err)
	}
	if err.Error() != "cpu.tunn: node is offline" {
		t.Fatalf("Resolve(cpu.tunn) err = %q; want %q", err.Error(), "cpu.tunn: node is offline")
	}
	if strings.Contains(err.Error(), " for ") {
		t.Fatalf("Resolve(cpu.tunn) err = %q; unexpected ' for ' suffix", err.Error())
	}

	// Clean disconnect records last-seen.
	n := connectNode(t, f.m, f.mac)
	waitOnline(t, f.m, f.room, 1)
	_ = n.sess.Close()
	waitOnline(t, f.m, f.room, 0)
	if since, ok := f.m.nodes.lastSeen(f.mac); !ok || time.Since(since) > 10*time.Second {
		t.Fatalf("lastSeen(mac) = (%v, %v); want recent timestamp", since, ok)
	}
}

// A hello carrying Client lands it in the node's lease JSON (and NodeInfo),
// while an old-style hello with no Client omits the key from the lease JSON
// while still receiving the welcome's Build. The build the fleet SERVES is NOT
// recorded in the lease — it is a fleet constant for a (release, platform) that
// the edge rendering info looks up in its own clientSet — so no client_served
// key exists at all.
func TestClientBuildLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const servedSHA = "deadbeef1234567890abcdef"
	f.m.ClientSum = func(platform string) (string, bool) {
		if platform == "linux/amd64" {
			return servedSHA, true
		}
		return "", false
	}

	wantClient := &proto.ClientBuild{
		Version: "v1.2.3",
		Commit:  "9bc0aad12083",
		SHA256:  servedSHA,
	}
	mac := connectHello(t, f.m, f.mac, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
		Client:   wantClient,
	})
	gpu := connectHello(t, f.m, f.gpu, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if mac.w.Build != servedSHA || gpu.w.Build != servedSHA {
		t.Fatalf("welcome builds = (%q, %q), want %q on both", mac.w.Build, gpu.w.Build, servedSHA)
	}
	waitOnline(t, f.m, f.room, 2)

	dir := &redisDirectory{edgeID: "e1", region: "sjc"}

	// Populated hello -> raw lease JSON has "client", and NO key that copies the
	// served build (the verdict is rendered, never stored).
	macNode := f.m.node(f.room, f.mac)
	if macNode == nil {
		t.Fatal("mac node missing from mesh")
	}
	macRaw := dir.leaseJSON(macNode, "0001")
	var macFields map[string]any
	if err := json.Unmarshal(macRaw, &macFields); err != nil {
		t.Fatalf("unmarshal mac lease JSON: %v\n%s", err, macRaw)
	}
	if _, ok := macFields["client"]; !ok {
		t.Fatalf("mac lease JSON missing client key: %s", macRaw)
	}
	if _, ok := macFields["client_served"]; ok {
		t.Fatalf("mac lease JSON must not carry client_served: %s", macRaw)
	}
	var macLease nodeLease
	if err := json.Unmarshal(macRaw, &macLease); err != nil {
		t.Fatalf("unmarshal mac nodeLease: %v", err)
	}
	if macLease.Client == nil || *macLease.Client != *wantClient {
		t.Fatalf("macLease.Client = %+v, want %+v", macLease.Client, wantClient)
	}
	macInfo := macLease.info(f.mac, "mac")
	if macInfo.Client == nil || *macInfo.Client != *wantClient {
		t.Fatalf("macLease.info() = %+v, want Client=%+v", macInfo, wantClient)
	}

	// Old-style hello (no Client) -> raw lease JSON omits "client" (and there is
	// no served key to omit).
	gpuNode := f.m.node(f.room, f.gpu)
	if gpuNode == nil {
		t.Fatal("gpu node missing from mesh")
	}
	gpuRaw := dir.leaseJSON(gpuNode, "0002")
	var gpuFields map[string]any
	if err := json.Unmarshal(gpuRaw, &gpuFields); err != nil {
		t.Fatalf("unmarshal gpu lease JSON: %v\n%s", err, gpuRaw)
	}
	if _, ok := gpuFields["client"]; ok {
		t.Fatalf("legacy hello lease JSON must omit client key: %s", gpuRaw)
	}
	if _, ok := gpuFields["client_served"]; ok {
		t.Fatalf("no lease may carry client_served: %s", gpuRaw)
	}
}

// TestCleanClientBuild pins the hello sanitizer. A node's reported build is
// untrusted input, so: control and ANSI bytes are stripped, every field is
// capped, and a report that is empty after cleaning collapses to nil (so the
// lease omits "client" rather than emitting {}).
func TestCleanClientBuild(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("f", 70)
	cases := []struct {
		name string
		in   *proto.ClientBuild
		want *proto.ClientBuild
	}{
		{name: "nil", in: nil, want: nil},
		{name: "all_empty_collapses_to_nil", in: &proto.ClientBuild{}, want: nil},
		{
			name: "valid_kept_verbatim",
			in:   &proto.ClientBuild{Version: "v1.2.3", Commit: "c3ce62f339ca", SHA256: strings.Repeat("a", 64)},
			want: &proto.ClientBuild{Version: "v1.2.3", Commit: "c3ce62f339ca", SHA256: strings.Repeat("a", 64)},
		},
		{
			name: "ansi_and_control_bytes_stripped_caps_applied",
			in: &proto.ClientBuild{
				Version: "v1.2.3\x1b[31mRED\x07",
				Commit:  long,
				SHA256:  "  bad sha  ",
			},
			want: &proto.ClientBuild{Version: "v1.2.331mRED", Commit: long[:64], SHA256: "badsha"},
		},
		{
			name: "everything_invalid_collapses_to_nil",
			in:   &proto.ClientBuild{Version: "\x1b[\x07", Commit: "\x00"},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanClientBuild(tc.in)
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("cleanClientBuild(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Fatalf("cleanClientBuild(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestNodeRestricted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := f.m.SetNodeRestricted(f.room, "cpu", true); err != nil {
		t.Fatal(err)
	}

	// Bring gpu and cpu online.
	gpuNode := connectNode(t, f.m, f.gpu)
	cpuNode := connectNode(t, f.m, f.cpu)
	waitOnline(t, f.m, f.room, 2)

	// CallerKeys for gpu excludes restricted cpu, keeps admin device and unrestricted mac.
	if !sameKeys(gpuNode.w.AuthorizedKeys, f.admin, f.mac) {
		t.Fatalf("gpu welcome AuthorizedKeys = %v, want [admin mac]", gpuNode.w.AuthorizedKeys)
	}
	// CallerKeys for restricted cpu still accepts admin, mac, and gpu (inbound allowed).
	if !sameKeys(cpuNode.w.AuthorizedKeys, f.admin, f.mac, f.gpu) {
		t.Fatalf("cpu welcome AuthorizedKeys = %v, want [admin mac gpu]", cpuNode.w.AuthorizedKeys)
	}

	// Restricted cpu cannot dial peer gpu: error wraps ErrDenied and names node is restricted.
	if _, err := f.m.Resolve(f.cpu, "gpu"); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "node is restricted") {
		t.Fatalf("restricted Resolve(cpu -> gpu) = %v, want ErrDenied containing 'node is restricted'", err)
	}
	// Anti-oracle: an existing peer and a nonexistent name must yield byte-identical
	// ErrRestricted errors so a restricted node cannot enumerate peer names.
	_, errA := f.m.Resolve(f.cpu, "gpu")
	_, errB := f.m.Resolve(f.cpu, "nope123")
	if errA == nil || errB == nil {
		t.Fatalf("restricted Resolve(gpu/nope123) = (%v, %v), want both non-nil", errA, errB)
	}
	if !errors.Is(errA, ErrDenied) || !errors.Is(errB, ErrDenied) {
		t.Fatalf("restricted Resolve(gpu/nope123) = (%v, %v), want both wrapping ErrDenied", errA, errB)
	}
	if errA.Error() != errB.Error() || errA.Error() != ErrRestricted.Error() {
		t.Fatalf("restricted Resolve oracle leak: existing=%q nonexistent=%q want=%q", errA.Error(), errB.Error(), ErrRestricted.Error())
	}
	// Self-dial stays a plain denial (not ErrRestricted).
	if _, err := f.m.Resolve(f.cpu, "cpu"); !errors.Is(err, ErrDenied) || strings.Contains(err.Error(), "node is restricted") {
		t.Fatalf("restricted Resolve(cpu -> cpu) = %v, want plain ErrDenied without 'node is restricted'", err)
	}
	// Devices and unrestricted nodes can still dial restricted cpu.
	if _, err := f.m.Resolve(f.admin, "cpu"); err != nil {
		t.Fatalf("admin -> restricted cpu: %v", err)
	}
	if _, err := f.m.Resolve(f.gpu, "cpu"); err != nil {
		t.Fatalf("unrestricted gpu -> restricted cpu: %v", err)
	}

	// Dual-key (Device + Restricted Node) keeps full device access.
	if _, err := f.m.AddDevice(f.room, f.cpu, "cpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Resolve(f.cpu, "gpu"); err != nil {
		t.Fatalf("dual-key restricted node -> gpu: %v", err)
	}
}

func TestNodeRestrictedLivePush(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	gpuNode := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)

	// Initially gpu accepts admin, mac, and cpu.
	if !sameKeys(gpuNode.w.AuthorizedKeys, f.admin, f.mac, f.cpu) {
		t.Fatalf("initial gpu AuthorizedKeys = %v, want [admin mac cpu]", gpuNode.w.AuthorizedKeys)
	}

	// Restricting cpu pushes refreshed TypeKeys to online gpu excluding cpu.
	if _, err := f.m.SetNodeRestricted(f.room, "cpu", true); err != nil {
		t.Fatal(err)
	}
	msg, err := recvCtrl(t, gpuNode.ctrl, "keys after restricting cpu")
	if err != nil || msg.Type != proto.TypeKeys {
		t.Fatalf("after restrict: msg=(%+v, %v), want TypeKeys", msg, err)
	}
	if !sameKeys(msg.AuthorizedKeys, f.admin, f.mac) {
		t.Fatalf("after restrict AuthorizedKeys = %v, want [admin mac]", msg.AuthorizedKeys)
	}

	// Unrestricting cpu pushes refreshed TypeKeys to online gpu restoring cpu.
	if _, err := f.m.SetNodeRestricted(f.room, "cpu", false); err != nil {
		t.Fatal(err)
	}
	msg, err = recvCtrl(t, gpuNode.ctrl, "keys after unrestricting cpu")
	if err != nil || msg.Type != proto.TypeKeys {
		t.Fatalf("after unrestrict: msg=(%+v, %v), want TypeKeys", msg, err)
	}
	if !sameKeys(msg.AuthorizedKeys, f.admin, f.mac, f.cpu) {
		t.Fatalf("after unrestrict AuthorizedKeys = %v, want [admin mac cpu]", msg.AuthorizedKeys)
	}
}

func TestWelcomeDownloadURL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.m.ClientSum = func(platform string) (string, bool) {
		if platform == "linux/amd64" {
			return strings.Repeat("a", 64), true
		}
		return "", false
	}
	f.m.ClientDownloadURL = func(platform string) string {
		if platform == "linux/amd64" {
			return "https://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"
		}
		return ""
	}
	nd := connectNode(t, f.m, f.gpu)
	if nd.w.Build != strings.Repeat("a", 64) {
		t.Fatalf("welcome Build = %q", nd.w.Build)
	}
	wantURL := "https://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"
	if nd.w.DownloadURL != wantURL {
		t.Fatalf("welcome DownloadURL = %q, want %q", nd.w.DownloadURL, wantURL)
	}

	// Unknown platform -> empty Build and empty DownloadURL.
	nd2 := connectHello(t, f.m, f.cpu, proto.Msg{Type: proto.TypeHello, Platform: "plan9/mips"})
	if nd2.w.Build != "" || nd2.w.DownloadURL != "" {
		t.Fatalf("unknown platform welcome = (%q, %q), want empty", nd2.w.Build, nd2.w.DownloadURL)
	}
}

func TestHelloPersistsHostKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const hostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKey"

	// Connecting with HostKey persists it on the node record.
	nd := connectHello(t, f.m, f.gpu, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		HostKey:  hostKey,
		Streams:  []string{proto.StreamSSH},
	})
	res, ok, err := f.m.Store.Lookup(f.gpu)
	if err != nil || !ok || !res.IsNode() {
		t.Fatalf("Lookup(gpu) = (%+v, %v, %v)", res, ok, err)
	}
	if res.Node.HostKey != hostKey {
		t.Fatalf("persisted HostKey = %q, want %q", res.Node.HostKey, hostKey)
	}
	revAfterFirst := res.Room.Rev
	nd.sess.Close()
	<-nd.done

	// Reconnecting with the same HostKey does not advance Room.Rev.
	nd2 := connectHello(t, f.m, f.gpu, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		HostKey:  hostKey,
		Streams:  []string{proto.StreamSSH},
	})
	res2, _, _ := f.m.Store.Lookup(f.gpu)
	if res2.Room.Rev != revAfterFirst {
		t.Fatalf("unchanged HostKey reconnect advanced Rev %d -> %d", revAfterFirst, res2.Room.Rev)
	}
	nd2.sess.Close()
	<-nd2.done

	// Reconnecting with an empty HostKey does not clear the persisted HostKey.
	nd3 := connectHello(t, f.m, f.gpu, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	res3, _, _ := f.m.Store.Lookup(f.gpu)
	if res3.Node.HostKey != hostKey {
		t.Fatalf("empty HostKey hello clobbered persisted HostKey: got %q, want %q", res3.Node.HostKey, hostKey)
	}
	nd3.sess.Close()
	<-nd3.done
}

func TestServeHandshakeTimeout(t *testing.T) {
	// Not t.Parallel(): overrides package-level handshakeTimeout.
	orig := handshakeTimeout
	handshakeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = orig })

	f := newFixture(t)

	t.Run("stalled_accept_stream", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		// Client establishes yamux but never opens a control stream.
		cliSess, err := yamux.Client(c1, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer cliSess.Close()

		errCh := make(chan error, 1)
		go func() {
			errCh <- f.m.Serve(c2, f.gpu, "")
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("Serve returned nil for stalled AcceptStream, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not time out on stalled AcceptStream")
		}
	})

	t.Run("stalled_hello_recv", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		cliSess, err := yamux.Client(c1, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer cliSess.Close()

		errCh := make(chan error, 1)
		go func() {
			errCh <- f.m.Serve(c2, f.gpu, "")
		}()

		// Client opens the control stream but never sends hello.
		st, err := cliSess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("Serve returned nil for stalled hello, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not time out on stalled hello")
		}
	})
}

func TestEditNodeSyncKeysPolicy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gpuNode := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)

	ctrlCh := make(chan proto.Msg, 4)
	go func() {
		for {
			msg, err := gpuNode.ctrl.Recv()
			if err != nil {
				return
			}
			ctrlCh <- msg
		}
	}()

	// True no-op must NOT push TypeKeys or bump Rev.
	roomBefore, _, _ := f.m.Store.Room(f.room)
	sameName := "cpu"
	res, err := f.m.EditNode(f.room, "cpu", store.EditNodeOptions{NewName: &sameName})
	if err != nil || res.Changed() {
		t.Fatalf("EditNode(no-op) = (%+v, %v), want Changed=false", res, err)
	}
	roomAfter, _, _ := f.m.Store.Room(f.room)
	if roomAfter.Rev != roomBefore.Rev {
		t.Fatalf("no-op EditNode bumped Rev %d -> %d", roomBefore.Rev, roomAfter.Rev)
	}
	select {
	case msg := <-ctrlCh:
		t.Fatalf("no-op EditNode pushed unexpected control message: %+v", msg)
	case <-time.After(80 * time.Millisecond):
	}

	// Restricted toggle DOES push TypeKeys.
	restricted := true
	res, err = f.m.EditNode(f.room, "cpu", store.EditNodeOptions{Restricted: &restricted})
	if err != nil || !res.RestrictedChanged {
		t.Fatalf("EditNode(restricted) = (%+v, %v)", res, err)
	}
	select {
	case msg := <-ctrlCh:
		if msg.Type != proto.TypeKeys || !sameKeys(msg.AuthorizedKeys, f.admin, f.mac) {
			t.Fatalf("after restrict EditNode: got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EditNode(restricted) did not push TypeKeys")
	}
}

// ── Local bus & directory tests (folded from events_test.go, directory_test.go) ──

// A channel taken from watch is closed by the next publish (take-then-read),
// and the generation advances once per publish.
func TestLocalBusWatch(t *testing.T) {
	t.Parallel()
	var b localBus
	gen := b.generation()
	ch := b.watch()
	if b.watch() != ch {
		t.Fatal("watch before a change returned a different channel")
	}
	select {
	case <-ch:
		t.Fatal("watch channel closed before any change")
	default:
	}
	b.publishAll()
	select {
	case <-ch:
	default:
		t.Fatal("publish did not close the watch channel")
	}
	if b.generation() != gen+1 {
		t.Fatalf("generation %d, want %d", b.generation(), gen+1)
	}
	if next := b.watch(); next == ch {
		t.Fatal("watch after a change returned the closed channel")
	}
}

// A newer node replaces an older one under the same key, and the older one's
// late unregister leaves the newer one in place.
func TestLocalDirectoryReplaceAndStaleRemove(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory(true)
	a := &Node{Room: "r", Key: "k"}
	b := &Node{Room: "r", Key: "k"}
	if old := d.put(a); old != nil {
		t.Fatalf("first put replaced %v", old)
	}
	if old := d.put(b); old != a {
		t.Fatalf("second put replaced %v, want the first node", old)
	}
	d.remove(a) // stale: a was replaced
	if got := d.get("r", "k"); got != b {
		t.Fatalf("after stale remove: %v, want the newer node", got)
	}
	d.remove(b)
	if got := d.get("r", "k"); got != nil {
		t.Fatalf("after remove: %v, want offline", got)
	}
	if got := d.inRoom("r"); len(got) != 0 {
		t.Fatalf("empty room lists %v", got)
	}
}

func TestLocalDirectoryInRoom(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory(true)
	d.put(&Node{Room: "r", Key: "a"})
	d.put(&Node{Room: "r", Key: "b"})
	d.put(&Node{Room: "other", Key: "c"})
	if got := d.inRoom("r"); len(got) != 2 {
		t.Fatalf("inRoom(r) = %d nodes, want 2", len(got))
	}
	if d.get("r", "c") != nil {
		t.Fatal("node of another room found in r")
	}
}

func TestLocalDirectoryRegistration(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory(true)
	if reg, ok := d.registration("r", "k"); ok || reg != "" {
		t.Fatalf("offline registration = (%q, %v), want (\"\", false)", reg, ok)
	}
	a := &Node{Room: "r", Key: "k"}
	d.put(a)
	reg1, ok := d.registration("r", "k")
	if !ok || reg1 == "" {
		t.Fatalf("first registration = (%q, %v), want non-empty, true", reg1, ok)
	}
	if reg, ok := d.registration("other", "k"); ok || reg != "" {
		t.Fatalf("wrong room registration = (%q, %v), want (\"\", false)", reg, ok)
	}
	b := &Node{Room: "r", Key: "k"}
	d.put(b)
	reg2, ok := d.registration("r", "k")
	if !ok || reg2 == "" || reg2 == reg1 {
		t.Fatalf("replaced registration = (%q, %v), want distinct from %q", reg2, ok, reg1)
	}
	d.remove(a) // stale remove must not clear b's registration
	if reg, ok := d.registration("r", "k"); !ok || reg != reg2 {
		t.Fatalf("after stale remove = (%q, %v), want (%q, true)", reg, ok, reg2)
	}
	d.remove(b)
	if reg, ok := d.registration("r", "k"); ok || reg != "" {
		t.Fatalf("after remove = (%q, %v), want (\"\", false)", reg, ok)
	}
}

func newSignerAndKey(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(signer.PublicKey())
}

func newECDSASignerAndKey(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(signer.PublicKey())
}

func signRotateKey(t *testing.T, signer gossh.Signer, roomID, oldKey, newKey, challenge string) string {
	t.Helper()
	tr := proto.RotateKeyTranscript(roomID, oldKey, newKey, challenge)
	sig, err := signer.Sign(rand.Reader, tr)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(gossh.Marshal(sig))
}

func recvUntilType(t *testing.T, ctrl *proto.Conn, wantType string) proto.Msg {
	t.Helper()
	for range 8 {
		m, err := ctrl.Recv()
		if err != nil {
			t.Fatalf("ctrl.Recv waiting for %s: %v", wantType, err)
		}
		if m.Type == wantType {
			return m
		}
	}
	t.Fatalf("did not receive %s", wantType)
	return proto.Msg{}
}

func TestRotateKeyProtocol(t *testing.T) {
	t.Parallel()

	t.Run("success_node_only_and_peer_key_refresh", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		// Peer gpu is online so we can observe TypeKeys refresh on rotation.
		gpu := connectNode(t, f.m, f.gpu)
		mac := connectNode(t, f.m, f.mac)
		if mac.w.RotateChallenge == "" {
			t.Fatal("TypeWelcome missing RotateChallenge")
		}
		if mac.w.NodeKey != f.mac {
			t.Fatalf("TypeWelcome NodeKey = %q, want %q", mac.w.NodeKey, f.mac)
		}

		// Verify legacy node with HostKey != Key connects cleanly.
		newSigner, newKey := newSignerAndKey(t)
		if _, err := f.m.Store.SetNodeHostKey(f.room, f.mac, newKey); err != nil {
			t.Fatal(err)
		}

		sig := signRotateKey(t, newSigner, f.room, mac.w.NodeKey, newKey, mac.w.RotateChallenge)
		if err := mac.ctrl.Send(proto.Msg{
			Type:      proto.TypeRotateKey,
			NewKey:    newKey,
			Challenge: mac.w.RotateChallenge,
			Sig:       sig,
		}); err != nil {
			t.Fatal(err)
		}
		ack := recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if !ack.OK || ack.Error != "" || ack.IsDevice || ack.Restricted || ack.NodeName != "mac" {
			t.Fatalf("RotateKeyAck = %+v, want OK=true IsDevice=false Restricted=false NodeName=mac", ack)
		}

		// Peer gpu immediately receives updated TypeKeys containing newKey and NOT old f.mac.
		keysMsg := recvUntilType(t, gpu.ctrl, proto.TypeKeys)
		if !sameKeys(keysMsg.AuthorizedKeys, f.admin, newKey, f.cpu) {
			t.Fatalf("peer gpu AuthorizedKeys = %v, want [admin, newKey, cpu]", keysMsg.AuthorizedKeys)
		}

		// Replaying the same challenge on the same connection is rejected.
		if err := mac.ctrl.Send(proto.Msg{
			Type:      proto.TypeRotateKey,
			NewKey:    newKey,
			Challenge: mac.w.RotateChallenge,
			Sig:       sig,
		}); err != nil {
			t.Fatal(err)
		}
		replayAck := recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if replayAck.OK || replayAck.Error == "" {
			t.Fatalf("replayed RotateKeyAck = %+v, want OK=false with error", replayAck)
		}

		// Reconnecting with newKey succeeds cleanly (and legacy oldKey is rejected).
		_ = mac.sess.Close()
		<-mac.done
		macNew := connectNode(t, f.m, newKey)
		if macNew.w.Type != proto.TypeWelcome || macNew.w.Name != "mac" || macNew.w.NodeKey != newKey {
			t.Fatalf("reconnect with newKey welcome = %+v, want NodeKey=%q", macNew.w, newKey)
		}
		if macNew.w.RotateChallenge == "" || macNew.w.RotateChallenge == mac.w.RotateChallenge {
			t.Fatalf("expected fresh per-connection RotateChallenge, got %q", macNew.w.RotateChallenge)
		}
	})

	t.Run("dual_device_restricted_and_ecdsa_algorithm_agnostic", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		// Enroll admin (Device) also as a Restricted node.
		if _, err := f.m.EnrollNode(f.room, f.admin, store.EnrollNodeOptions{Name: "macbook", Restricted: true}); err != nil {
			t.Fatal(err)
		}
		gpu := connectNode(t, f.m, f.gpu)
		devNode := connectNode(t, f.m, f.admin)
		if devNode.w.NodeKey != f.admin {
			t.Fatalf("dual TypeWelcome NodeKey = %q, want %q", devNode.w.NodeKey, f.admin)
		}

		// Rotate to an ECDSA key (non-Ed25519) to verify algorithm-agnostic verification.
		ecSigner, ecKey := newECDSASignerAndKey(t)
		sig := signRotateKey(t, ecSigner, f.room, f.admin, ecKey, devNode.w.RotateChallenge)
		if err := devNode.ctrl.Send(proto.Msg{
			Type:      proto.TypeRotateKey,
			NewKey:    ecKey,
			Challenge: devNode.w.RotateChallenge,
			Sig:       sig,
		}); err != nil {
			t.Fatal(err)
		}
		ack := recvUntilType(t, devNode.ctrl, proto.TypeRotateKeyAck)
		if !ack.OK || !ack.IsDevice || !ack.Restricted || ack.NodeName != "macbook" {
			t.Fatalf("dual RotateKeyAck = %+v, want OK=true IsDevice=true Restricted=true NodeName=macbook", ack)
		}

		// Peer gpu still authorizes f.admin (it remains a Device) and does NOT add restricted ecKey.
		keysMsg := recvUntilType(t, gpu.ctrl, proto.TypeKeys)
		if !sameKeys(keysMsg.AuthorizedKeys, f.admin, f.mac, f.cpu) {
			t.Fatalf("peer gpu AuthorizedKeys = %v, want [admin, mac, cpu]", keysMsg.AuthorizedKeys)
		}
	})

	t.Run("rejects_bad_sig_wrong_challenge_cross_session_replay_and_taken_key", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		mac := connectNode(t, f.m, f.mac)
		chal1 := mac.w.RotateChallenge

		newSigner, newKey := newSignerAndKey(t)
		wrongSigner, _ := newSignerAndKey(t)

		// 1. Wrong challenge.
		badChalSig := signRotateKey(t, newSigner, f.room, f.mac, newKey, "wrong-challenge")
		_ = mac.ctrl.Send(proto.Msg{Type: proto.TypeRotateKey, NewKey: newKey, Challenge: "wrong-challenge", Sig: badChalSig})
		ack := recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if ack.OK || !strings.Contains(ack.Error, "challenge") {
			t.Fatalf("wrong challenge ack = %+v", ack)
		}

		// 2. Invalid signature (signed by wrong private key).
		badSig := signRotateKey(t, wrongSigner, f.room, f.mac, newKey, chal1)
		_ = mac.ctrl.Send(proto.Msg{Type: proto.TypeRotateKey, NewKey: newKey, Challenge: chal1, Sig: badSig})
		ack = recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if ack.OK || !strings.Contains(ack.Error, "signature") {
			t.Fatalf("wrong sig ack = %+v", ack)
		}

		// 3. Taken key (f.gpu is already a node in the room) — returns clean error without closing session.
		gpuSigner, gpuKey := newSignerAndKey(t)
		if _, err := f.m.AddNode(f.room, gpuKey, "taken-peer"); err != nil {
			t.Fatal(err)
		}
		takenSig := signRotateKey(t, gpuSigner, f.room, f.mac, gpuKey, chal1)
		_ = mac.ctrl.Send(proto.Msg{Type: proto.TypeRotateKey, NewKey: gpuKey, Challenge: chal1, Sig: takenSig})
		ack = recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if ack.OK || !strings.Contains(ack.Error, store.ErrKeyTaken.Error()) {
			t.Fatalf("taken key ack = %+v, want ErrKeyTaken", ack)
		}

		// Session must still be alive after rejected attempts; disconnect and reconnect to test cross-session replay.
		validSigForSession1 := signRotateKey(t, newSigner, f.room, f.mac, newKey, chal1)
		_ = mac.sess.Close()
		<-mac.done

		// 4. Cross-session replay: session 1's challenge+sig fails on session 2.
		mac2 := connectNode(t, f.m, f.mac)
		_ = mac2.ctrl.Send(proto.Msg{Type: proto.TypeRotateKey, NewKey: newKey, Challenge: chal1, Sig: validSigForSession1})
		ack = recvUntilType(t, mac2.ctrl, proto.TypeRotateKeyAck)
		if ack.OK || !strings.Contains(ack.Error, "challenge") {
			t.Fatalf("cross-session replay ack = %+v", ack)
		}
		// Key was never rotated.
		if lr, ok, err := f.m.Store.Lookup(f.mac); err != nil || !ok || !lr.IsNode() {
			t.Fatalf("original key unexpectedly mutated: (%+v, %v, %v)", lr, ok, err)
		}
	})
}

func TestTypeWelcomeAndTypeKeysIncludeSelfRestrictedAndSelfIsDevice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Add a dual Device+Node key (admin key also enrolled as a restricted node).
	if _, err := f.m.AddNodeWithOptions(f.room, f.admin, store.AddNodeOptions{Name: "laptop", Restricted: true}); err != nil {
		t.Fatal(err)
	}

	laptop := connectNode(t, f.m, f.admin)
	gpu := connectNode(t, f.m, f.gpu)

	if laptop.w.SelfRestricted == nil || !*laptop.w.SelfRestricted || laptop.w.SelfIsDevice == nil || !*laptop.w.SelfIsDevice {
		t.Fatalf("laptop welcome = (SelfRestricted=%v, SelfIsDevice=%v), want (true, true)",
			laptop.w.SelfRestricted, laptop.w.SelfIsDevice)
	}
	if gpu.w.SelfRestricted == nil || *gpu.w.SelfRestricted || gpu.w.SelfIsDevice == nil || *gpu.w.SelfIsDevice {
		t.Fatalf("gpu welcome = (SelfRestricted=%v, SelfIsDevice=%v), want (false, false)",
			gpu.w.SelfRestricted, gpu.w.SelfIsDevice)
	}

	// Unrestrict laptop: both laptop and gpu receive TypeKeys with accurate self flags.
	if _, err := f.m.SetNodeRestricted(f.room, "laptop", false); err != nil {
		t.Fatal(err)
	}
	lapMsg := recvUntilType(t, laptop.ctrl, proto.TypeKeys)
	if lapMsg.SelfRestricted == nil || *lapMsg.SelfRestricted || lapMsg.SelfIsDevice == nil || !*lapMsg.SelfIsDevice {
		t.Fatalf("laptop after unrestrict = (SelfRestricted=%v, SelfIsDevice=%v), want (false, true)",
			lapMsg.SelfRestricted, lapMsg.SelfIsDevice)
	}
	gpuMsg := recvUntilType(t, gpu.ctrl, proto.TypeKeys)
	if gpuMsg.SelfRestricted == nil || *gpuMsg.SelfRestricted || gpuMsg.SelfIsDevice == nil || *gpuMsg.SelfIsDevice {
		t.Fatalf("gpu after laptop unrestrict = (SelfRestricted=%v, SelfIsDevice=%v), want (false, false)",
			gpuMsg.SelfRestricted, gpuMsg.SelfIsDevice)
	}

	// Restrict gpu via EditNode: gpu immediately receives TypeKeys with SelfRestricted=true.
	restr := true
	if _, err := f.m.EditNode(f.room, "gpu", store.EditNodeOptions{Restricted: &restr}); err != nil {
		t.Fatal(err)
	}
	gpuMsg = recvUntilType(t, gpu.ctrl, proto.TypeKeys)
	if gpuMsg.SelfRestricted == nil || !*gpuMsg.SelfRestricted || gpuMsg.SelfIsDevice == nil || *gpuMsg.SelfIsDevice {
		t.Fatalf("gpu after EditNode restrict = (SelfRestricted=%v, SelfIsDevice=%v), want (true, false)",
			gpuMsg.SelfRestricted, gpuMsg.SelfIsDevice)
	}
	_ = recvUntilType(t, laptop.ctrl, proto.TypeKeys)

	// Promote gpu to a Device too: gpu receives TypeKeys with SelfIsDevice=true.
	if _, err := f.m.AddDevice(f.room, f.gpu, "gpu"); err != nil {
		t.Fatal(err)
	}
	gpuMsg = recvUntilType(t, gpu.ctrl, proto.TypeKeys)
	if gpuMsg.SelfRestricted == nil || !*gpuMsg.SelfRestricted || gpuMsg.SelfIsDevice == nil || !*gpuMsg.SelfIsDevice {
		t.Fatalf("gpu after AddDevice = (SelfRestricted=%v, SelfIsDevice=%v), want (true, true)",
			gpuMsg.SelfRestricted, gpuMsg.SelfIsDevice)
	}
}

func TestEnrollNodeRotateMatchingHostKey(t *testing.T) {
	t.Parallel()

	t.Run("online_node_only_kicked_note_migrated_and_peers_synced", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		peer := connectNode(t, f.m, f.gpu)

		legacyKey := newKey(t)
		hostKey := newKey(t)
		if _, err := f.m.EnrollNode(f.room, legacyKey, store.EnrollNodeOptions{
			Name:       "workstation-a",
			HostKey:    hostKey,
			Restricted: false,
		}); err != nil {
			t.Fatal(err)
		}
		// Record SSHSeen on legacyKey and connect it online with a Note.
		detach := f.m.AttachSSH(legacyKey)
		detach()
		legacySess := connectHello(t, f.m, legacyKey, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "primary dev box",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		// Drain peer's initial TypeKeys from enrolling legacyKey.
		_ = recvUntilType(t, peer.ctrl, proto.TypeKeys)

		rBefore, _, _ := f.m.Store.Room(f.room)
		nd, err := f.m.EnrollNode(f.room, hostKey, store.EnrollNodeOptions{
			ExpectedRev:           rBefore.Rev,
			HostKey:               hostKey,
			Restricted:            true, // must preserve existing Restricted=false
			SuffixOnClash:         true,
			RotateMatchingHostKey: true,
		})
		if err != nil {
			t.Fatalf("Mesh.EnrollNode(rotate): %v", err)
		}
		if nd.Key != hostKey || nd.Name != "workstation-a" || nd.Restricted || nd.HostKey != hostKey {
			t.Fatalf("rotated node = %+v, want workstation-a key=hostKey restricted=false", nd)
		}

		// Old live tunnel is kicked with ErrMemberRevoke.
		kickMsg := recvUntilType(t, legacySess.ctrl, proto.TypeError)
		if kickMsg.Error != ErrMemberRevoke.Error() {
			t.Fatalf("old tunnel kick = %q, want %q", kickMsg.Error, ErrMemberRevoke.Error())
		}

		// Cached note migrated from legacyKey to hostKey.
		notes := f.m.LastNotes([]string{legacyKey, hostKey})
		if notes[hostKey] != "primary dev box" || notes[legacyKey] != "" {
			t.Fatalf("LastNotes = %+v, want hostKey=%q legacyKey=\"\"", notes, "primary dev box")
		}

		// Old node-only key's SSHSeen was dropped.
		if on, last := f.m.SSHSeen(legacyKey); on || !last.IsZero() {
			t.Fatalf("SSHSeen(legacyKey) = (%v, %v), want (false, zero)", on, last)
		}

		// Peer receives updated TypeKeys containing hostKey and NOT legacyKey.
		keysMsg := recvUntilType(t, peer.ctrl, proto.TypeKeys)
		if !sameKeys(keysMsg.AuthorizedKeys, f.admin, f.mac, f.cpu, hostKey) {
			t.Fatalf("peer AuthorizedKeys = %v, want [admin, mac, cpu, hostKey]", keysMsg.AuthorizedKeys)
		}
	})

	t.Run("dual_device_online_kicked_with_no_longer_node_and_preserves_device_seen", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		peer := connectNode(t, f.m, f.gpu)

		hostKey := newKey(t)
		if _, err := f.m.EnrollNode(f.room, f.admin, store.EnrollNodeOptions{
			Name:       "workstation-b",
			HostKey:    hostKey,
			Restricted: true,
		}); err != nil {
			t.Fatal(err)
		}
		detach := f.m.AttachSSH(f.admin)
		detach()
		dualSess := connectHello(t, f.m, f.admin, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "darwin/arm64",
			Shell:    "herdr",
			Note:     "dual role laptop",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		_ = recvUntilType(t, peer.ctrl, proto.TypeKeys)

		rBefore, _, _ := f.m.Store.Room(f.room)
		nd, err := f.m.EnrollNode(f.room, hostKey, store.EnrollNodeOptions{
			ExpectedRev:           rBefore.Rev,
			HostKey:               hostKey,
			Restricted:            false, // must preserve Restricted=true
			RotateMatchingHostKey: true,
		})
		if err != nil {
			t.Fatalf("Mesh.EnrollNode(rotate dual): %v", err)
		}
		if nd.Key != hostKey || nd.Name != "workstation-b" || !nd.Restricted {
			t.Fatalf("rotated dual node = %+v", nd)
		}

		// Old live tunnel is kicked with ErrNoLongerNode (still a Device).
		kickMsg := recvUntilType(t, dualSess.ctrl, proto.TypeError)
		if kickMsg.Error != ErrNoLongerNode.Error() {
			t.Fatalf("dual tunnel kick = %q, want %q", kickMsg.Error, ErrNoLongerNode.Error())
		}
		// Note migrated to hostKey.
		if got := f.m.LastNotes([]string{hostKey})[hostKey]; got != "dual role laptop" {
			t.Fatalf("LastNotes(hostKey) = %q, want %q", got, "dual role laptop")
		}
		// Device SSHSeen is preserved for f.admin.
		if _, last := f.m.SSHSeen(f.admin); last.IsZero() {
			t.Fatalf("SSHSeen(admin) was unexpectedly dropped")
		}
		// Peer still authorizes f.admin (Device) and does NOT add restricted hostKey.
		keysMsg := recvUntilType(t, peer.ctrl, proto.TypeKeys)
		if !sameKeys(keysMsg.AuthorizedKeys, f.admin, f.mac, f.cpu) {
			t.Fatalf("peer AuthorizedKeys = %v, want [admin, mac, cpu]", keysMsg.AuthorizedKeys)
		}
	})

	t.Run("offline_node_note_preserved_across_rotation", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		legacyKey := newKey(t)
		hostKey := newKey(t)
		if _, err := f.m.EnrollNode(f.room, legacyKey, store.EnrollNodeOptions{
			Name:    "offline-box",
			HostKey: hostKey,
		}); err != nil {
			t.Fatal(err)
		}
		sess := connectHello(t, f.m, legacyKey, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "offline cached note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		_ = sess.sess.Close()
		<-sess.done

		if got := f.m.LastNotes([]string{legacyKey})[legacyKey]; got != "offline cached note" {
			t.Fatalf("pre-rotate LastNotes = %q", got)
		}
		nd, err := f.m.EnrollNode(f.room, hostKey, store.EnrollNodeOptions{
			HostKey:               hostKey,
			Restricted:            true,
			RotateMatchingHostKey: true,
		})
		if err != nil || nd.Name != "offline-box" || nd.Restricted {
			t.Fatalf("EnrollNode(rotate offline) = (%+v, %v)", nd, err)
		}
		notes := f.m.LastNotes([]string{legacyKey, hostKey})
		if notes[hostKey] != "offline cached note" || notes[legacyKey] != "" {
			t.Fatalf("post-rotate LastNotes = %+v", notes)
		}
	})
}

func TestRotateNodeKeyNoteMigration(t *testing.T) {
	t.Parallel()

	t.Run("offline_rotate_migrates_cached_note_and_deletes_old", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		newKey := newKey(t)

		sess := connectHello(t, f.m, f.mac, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "offline rotate cached note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		_ = sess.sess.Close()
		<-sess.done

		if got := f.m.LastNotes([]string{f.mac})[f.mac]; got != "offline rotate cached note" {
			t.Fatalf("pre-rotate LastNotes = %q, want %q", got, "offline rotate cached note")
		}

		nd, err := f.m.RotateNodeKey(f.room, f.mac, newKey)
		if err != nil || nd.Key != newKey {
			t.Fatalf("RotateNodeKey = (%+v, %v), want key=%q", nd, err, newKey)
		}
		notes := f.m.LastNotes([]string{f.mac, newKey})
		if notes[newKey] != "offline rotate cached note" || notes[f.mac] != "" {
			t.Fatalf("post-rotate LastNotes = %+v, want newKey=%q oldKey=\"\"", notes, "offline rotate cached note")
		}
	})

	t.Run("online_api_rotate_falls_back_to_live_node_note", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		newKey := newKey(t)

		_ = connectHello(t, f.m, f.mac, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "live api rotate note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})

		nd, err := f.m.RotateNodeKey(f.room, f.mac, newKey)
		if err != nil || nd.Key != newKey {
			t.Fatalf("RotateNodeKey = (%+v, %v), want key=%q", nd, err, newKey)
		}
		notes := f.m.LastNotes([]string{f.mac, newKey})
		if notes[newKey] != "live api rotate note" || notes[f.mac] != "" {
			t.Fatalf("post-rotate LastNotes = %+v, want newKey=%q oldKey=\"\"", notes, "live api rotate note")
		}
	})

	t.Run("online_type_rotate_key_migrates_live_note_and_deletes_old", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		newSigner, newKey := newSignerAndKey(t)

		mac := connectHello(t, f.m, f.mac, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Shell:    "herdr",
			Note:     "online protocol rotate note",
			Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		})
		sig := signRotateKey(t, newSigner, f.room, mac.w.NodeKey, newKey, mac.w.RotateChallenge)
		if err := mac.ctrl.Send(proto.Msg{
			Type:      proto.TypeRotateKey,
			NewKey:    newKey,
			Challenge: mac.w.RotateChallenge,
			Sig:       sig,
		}); err != nil {
			t.Fatal(err)
		}
		ack := recvUntilType(t, mac.ctrl, proto.TypeRotateKeyAck)
		if !ack.OK {
			t.Fatalf("RotateKeyAck = %+v, want OK=true", ack)
		}

		notes := f.m.LastNotes([]string{f.mac, newKey})
		if notes[newKey] != "online protocol rotate note" || notes[f.mac] != "" {
			t.Fatalf("post-rotate LastNotes = %+v, want newKey=%q oldKey=\"\"", notes, "online protocol rotate note")
		}

		_ = mac.sess.Close()
		<-mac.done
		notesAfterClose := f.m.LastNotes([]string{f.mac, newKey})
		if notesAfterClose[newKey] != "online protocol rotate note" || notesAfterClose[f.mac] != "" {
			t.Fatalf("post-close LastNotes = %+v, want newKey=%q oldKey=\"\"", notesAfterClose, "online protocol rotate note")
		}
	})
}

type staticExpiredAuthStore struct {
	store.Store
	room store.Room
	node store.Node
}

func (s *staticExpiredAuthStore) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	if key == s.node.Key {
		n := s.node
		return store.LookupResult{Room: s.room, Node: &n}, true, nil
	}
	return s.Store.Lookup(key)
}

func TestMeshNodeExpiryServeTimerAndPrune(t *testing.T) {
	t.Parallel()

	t.Run("already_expired_at_authoritative_check_returns_ErrNodeExpired", func(t *testing.T) {
		t.Parallel()
		st, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		admin, nodeKey := newKey(t), newKey(t)
		room, err := st.CreateRoom(admin)
		if err != nil {
			t.Fatal(err)
		}
		future := time.Now().UTC().Add(time.Minute)
		enr, err := st.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
			Name:      "ci-past",
			ExpiresAt: &future,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate clock crossing ExpiresAt right as lookupAuthoritative returns.
		past := time.Now().UTC().Add(-time.Second)
		expNode := enr.Node
		expNode.ExpiresAt = &past
		rSnap, _, _ := st.Room(room.ID)
		wrap := &staticExpiredAuthStore{Store: st, room: rSnap, node: expNode}
		m := New(wrap)

		a, b := net.Pipe()
		done := make(chan error, 1)
		go func() { done <- m.Serve(a, nodeKey, "") }()
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		sess, err := yamux.Client(b, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		stream, err := sess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ctrl := proto.NewConn(stream)
		if err := ctrl.Send(proto.Msg{
			Type: proto.TypeHello, Version: proto.Version,
			Platform: "linux/amd64", Streams: []string{proto.StreamSSH},
		}); err != nil {
			t.Fatal(err)
		}
		msg, err := ctrl.Recv()
		if err != nil || msg.Type != proto.TypeError || msg.Error != ErrNodeExpired.Error() {
			t.Fatalf("ctrl.Recv = (%+v, %v), want TypeError(%q)", msg, err, ErrNodeExpired.Error())
		}
		select {
		case serr := <-done:
			if !errors.Is(serr, ErrNodeExpired) {
				t.Fatalf("Serve err = %v, want ErrNodeExpired", serr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not return")
		}
	})

	// Note: yamux uses a package-global timerPool (sync.Pool of *time.Timer), so
	// subtests creating yamux sessions cannot run inside testing/synctest without
	// poisoning non-bubble yamux callers (see ratelimit_test.go). Use a CI-safe
	// expiry margin over the in-memory net.Pipe handshake instead.
	t.Run("live_expiry_timer_kicks_and_prunes_with_syncKeys_and_changed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		peer := connectNode(t, f.m, f.gpu)

		roomChanges := make(chan string, 16)
		f.m.OnRoomChanged(func(roomID string) {
			select {
			case roomChanges <- roomID:
			default:
			}
		})

		ephKey := newKey(t)
		exp := time.Now().UTC().Add(500 * time.Millisecond)
		if _, err := f.m.EnrollNode(f.room, ephKey, store.EnrollNodeOptions{
			Name:      "ci-job",
			ExpiresAt: &exp,
		}); err != nil {
			t.Fatal(err)
		}
		// Drain peer's TypeKeys + roomChanged from EnrollNode.
		kPre := recvUntilType(t, peer.ctrl, proto.TypeKeys)
		if !sameKeys(kPre.AuthorizedKeys, f.admin, f.mac, f.cpu, ephKey) {
			t.Fatalf("peer pre-expiry AuthorizedKeys = %v, want ephKey included", kPre.AuthorizedKeys)
		}
		for len(roomChanges) > 0 {
			<-roomChanges
		}

		detach := f.m.AttachSSH(ephKey)
		detach()
		ephSess := connectHello(t, f.m, ephKey, proto.Msg{
			Type: proto.TypeHello, Platform: "linux/amd64", Shell: "herdr",
			Note:    "ephemeral ci box",
			Streams: []string{proto.StreamSSH},
		})
		if ephSess.w.Type != proto.TypeWelcome {
			t.Fatalf("eph welcome = %+v", ephSess.w)
		}

		// Wait for expiry timer to kick ephSess with ErrNodeExpired.
		kickMsg := recvUntilType(t, ephSess.ctrl, proto.TypeError)
		if kickMsg.Error != ErrNodeExpired.Error() {
			t.Fatalf("kick error = %q, want %q", kickMsg.Error, ErrNodeExpired.Error())
		}
		select {
		case <-ephSess.done:
		case <-time.After(5 * time.Second):
			t.Fatal("expired node Serve did not exit")
		}

		// Peer receives refreshed TypeKeys excluding ephKey.
		kPost := recvUntilType(t, peer.ctrl, proto.TypeKeys)
		if !sameKeys(kPost.AuthorizedKeys, f.admin, f.mac, f.cpu) {
			t.Fatalf("peer post-expiry AuthorizedKeys = %v, want [admin, mac, cpu]", kPost.AuthorizedKeys)
		}

		// OnRoomChanged fired from PruneExpiredNodes.
		select {
		case id := <-roomChanges:
			if id != f.room {
				t.Fatalf("roomChanged = %q, want %q", id, f.room)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("OnRoomChanged did not fire after expiry prune")
		}

		// Cached note and SSHSeen cleared for non-device expired node.
		waitFor(t, "note and seen dropped", func() bool {
			_, last := f.m.SSHSeen(ephKey)
			return f.m.LastNotes([]string{ephKey})[ephKey] == "" && last.IsZero()
		})
		if _, err := f.m.Resolve(f.admin, "ci-job"); !errors.Is(err, ErrUnknownNode) {
			t.Fatalf("Resolve(expired ci-job) = %v, want ErrUnknownNode", err)
		}
	})

	t.Run("read_time_resolve_callerkeys_reachable_and_dual_prune", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			f := newFixture(t)
			past := time.Now().UTC().Add(-time.Second)

			// CallerKeys and Reachable ignore expired nodes even on a raw Room value.
			expNode := store.Node{Name: "old-ci", Key: newKey(t), ExpiresAt: &past}
			rRaw := store.Room{
				ID:      f.room,
				Devices: []store.Device{{Name: "admin", Key: f.admin}},
				Nodes:   []store.Node{{Name: "gpu", Key: f.gpu}, expNode},
			}
			if keys := CallerKeys(rRaw, store.Node{Name: "gpu", Key: f.gpu}); !sameKeys(keys, f.admin) {
				t.Fatalf("CallerKeys included expired node: %v", keys)
			}
			if reach := Reachable(rRaw, store.LookupResult{Device: &rRaw.Devices[0]}); len(reach) != 1 || reach[0].Name != "gpu" {
				t.Fatalf("Reachable included expired node: %+v", reach)
			}

			// Dual-role device+expired-node preserves SSHSeen on Mesh.PruneExpiredNodes.
			detach := f.m.AttachSSH(f.admin)
			detach()
			shortTTL := time.Now().UTC().Add(30 * time.Millisecond)
			if _, err := f.m.EnrollNode(f.room, f.admin, store.EnrollNodeOptions{
				Name:      "admin-node",
				ExpiresAt: &shortTTL,
			}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if _, err := f.m.Resolve(f.admin, "admin-node"); !errors.Is(err, ErrUnknownNode) {
				t.Fatalf("Resolve(expired admin-node) = %v, want ErrUnknownNode", err)
			}
			pruned, err := f.m.PruneExpiredNodes(f.room)
			if err != nil || len(pruned) != 1 || pruned[0].Key != f.admin {
				t.Fatalf("Mesh.PruneExpiredNodes = (%+v, %v)", pruned, err)
			}
			if _, last := f.m.SSHSeen(f.admin); last.IsZero() {
				t.Fatal("dual-role device SSHSeen was dropped by PruneExpiredNodes")
			}
		})
	})
}

func TestMeshAddRemoveOIDCRuleNotifiesWatchers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	changes := make(chan string, 8)
	f.m.OnRoomChanged(func(roomID string) { changes <- roomID })

	added, err := f.m.AddOIDCRule(f.room, store.OIDCRule{
		Name:   "gh-actions",
		Issuer: "https://token.actions.githubusercontent.com",
		Claims: map[string]string{"repository": "org/repo"},
	})
	if err != nil || added.Name != "gh-actions" {
		t.Fatalf("Mesh.AddOIDCRule = (%+v, %v)", added, err)
	}
	select {
	case id := <-changes:
		if id != f.room {
			t.Fatalf("changed room = %q, want %q", id, f.room)
		}
	case <-time.After(time.Second):
		t.Fatal("AddOIDCRule did not trigger OnRoomChanged")
	}

	removed, err := f.m.RemoveOIDCRule(f.room, "gh-actions")
	if err != nil || removed.Name != "gh-actions" {
		t.Fatalf("Mesh.RemoveOIDCRule = (%+v, %v)", removed, err)
	}
	select {
	case id := <-changes:
		if id != f.room {
			t.Fatalf("changed room = %q, want %q", id, f.room)
		}
	case <-time.After(time.Second):
		t.Fatal("RemoveOIDCRule did not trigger OnRoomChanged")
	}
}

type testStaleAuthStore struct {
	store.Store
	stale store.LookupResult
}

func (s *testStaleAuthStore) Lookup(string) (store.LookupResult, bool, error) {
	return s.stale, true, nil
}

func (s *testStaleAuthStore) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	return s.Store.Lookup(key)
}

func TestMeshLookupAuthoritative(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminKey := newKey(t)
	backupKey := newKey(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddDevice(room.ID, backupKey, "backup"); err != nil {
		t.Fatal(err)
	}
	preRevoke, ok, err := st.Lookup(adminKey)
	if err != nil || !ok {
		t.Fatalf("pre-revoke lookup: ok=%v err=%v", ok, err)
	}
	if _, err := st.RemoveDevice(room.ID, room.Devices[0].Name); err != nil {
		t.Fatal(err)
	}

	// Store implementing LookupAuthoritative bypasses stale Lookup cache.
	cachedMesh := New(&testStaleAuthStore{Store: st, stale: preRevoke})
	if _, ok, err := cachedMesh.Store.Lookup(adminKey); err != nil || !ok {
		t.Fatalf("sanity check stale Lookup: ok=%v err=%v", ok, err)
	}
	if _, ok, err := cachedMesh.LookupAuthoritative(adminKey); err != nil || ok {
		t.Fatalf("LookupAuthoritative with stale cache: ok=%v err=%v; want false, nil", ok, err)
	}

	// Plain store falls back to Store.Lookup.
	plainMesh := New(st)
	res, ok, err := plainMesh.LookupAuthoritative(backupKey)
	if err != nil || !ok || !res.IsDevice() {
		t.Fatalf("plain LookupAuthoritative(backup): ok=%v isDev=%v err=%v", ok, res.IsDevice(), err)
	}
}
