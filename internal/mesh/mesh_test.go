package mesh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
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
	f.m.AddMember(f.room, f.mac, "mac", store.Access{Node: true})
	f.m.AddMember(f.room, f.gpu, "gpu", store.Access{Node: true})
	f.m.AddMember(f.room, f.cpu, "cpu", store.Access{Node: true})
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

func sameKeys(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			return false
		}
	}
	return true
}

func TestAllowed(t *testing.T) {
	t.Parallel()
	dev := store.Member{Key: "a", Access: store.Access{Kind: store.KindSSH}}
	node := store.Member{Key: "n", Access: store.Access{Node: true}}
	peer := store.Member{Key: "p2", Access: store.Access{Node: true}}
	both := store.Member{Key: "b", Access: store.Access{Kind: store.KindSSH, Node: true}}
	app := store.Member{Key: "p", Access: store.Access{Kind: store.KindApp}}
	for _, c := range []struct {
		caller, target store.Member
		want           bool
	}{
		{dev, node, true}, {dev, peer, true}, {app, node, true}, {app, peer, true},
		{both, node, true}, {both, both, true},
		{node, peer, true}, {peer, node, true}, {node, both, true},
		{node, node, false}, {peer, peer, false}, // not itself
	} {
		if got := Allowed(c.caller, c.target); got != c.want {
			t.Errorf("Allowed(%s → %s) = %v", c.caller.Key, c.target.Key, got)
		}
	}
}

func TestWelcomeCarriesSkill(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gpu := connectNode(t, f.m, f.gpu)
	if want := skill.Markdown(f.room); gpu.w.Skill != want {
		t.Fatalf("welcome skill:\n%q\nwant:\n%q", gpu.w.Skill, want)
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
	f.m.AddMember(f.room, newKey(t), "phone", store.Access{Kind: store.KindSSH})
	msg, err := mac.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 4 { // 2 devices + gpu + cpu
		t.Fatalf("keys push: %+v %v", msg, err)
	}
	gpu.ctrl.Recv()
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
	if err := f.m.RemoveMember(f.room, "gpu"); err != nil {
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
	st, err := f.m.Open(node, proto.StreamSSH)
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
func TestUpdateMember(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := connectNode(t, f.m, f.cpu)
	waitOnline(t, f.m, f.room, 1)
	if _, err := f.m.UpdateMember(f.room, "cpu", "cpu-1", store.Access{Kind: store.KindSSH, Node: true}); err != nil {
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
	if _, err := f.m.UpdateMember(f.room, "cpu-1", "cpu-1", store.Access{Kind: store.KindSSH}); err != nil {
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
// a node in place: same member, same name, admin kept.
func TestEnrollExistingDeviceBecomesNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	room, _, _ := f.m.Store.Room(f.room)
	before, ok := room.MemberByKey(f.admin)
	if !ok {
		t.Fatal("fixture has no admin member")
	}

	mem, err := f.m.Enroll(f.room, f.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !mem.Node || mem.Kind != store.KindSSH {
		t.Fatalf("enrolled admin: %+v", mem)
	}
	if mem.Name != before.Name || mem.Key != f.admin {
		t.Fatalf("enroll must keep the member's identity: %+v", mem)
	}
	room, _, _ = f.m.Store.Room(f.room)
	if len(room.Members) != 4 {
		t.Fatalf("enroll must not add a member: %+v", room.Members)
	}
	if r, m, ok, _ := f.m.Store.Lookup(f.admin); !ok || r.ID != f.room || !m.Node || m.Kind != store.KindSSH {
		t.Fatalf("stored member: room %s member %+v ok %v", r.ID, m, ok)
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
	if _, err := f.m.Enroll(f.room, other); !errors.Is(err, store.ErrKeyTaken) {
		t.Fatalf("cross-room enroll: %v", err)
	}
}

// A fresh key still becomes a node-only member.
func TestEnrollFreshKeyIsNodeOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	mem, err := f.m.Enroll(f.room, newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if !mem.Node || mem.Kind != "" {
		t.Fatalf("fresh enroll: %+v", mem)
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
	mem, err := f.m.AddMember(f.room, line, "", store.Access{Node: true})
	if err != nil {
		t.Fatal(err)
	}
	if mem.Name != "box-1" {
		t.Fatalf("derived name: %+v", mem)
	}
	n := connectNode(t, f.m, norm)
	if n.w.Name != "box-1" {
		t.Fatalf("welcome name %q, want box-1", n.w.Name)
	}
	room, _, _ := f.m.Store.Room(f.room)
	if m, ok := room.Member("box-1"); !ok {
		t.Fatalf("member after connect: %+v", m)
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
	if _, err := f.m.AddDevice(f.room, dev, "chrome"); err != nil {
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
	room, _, _ := f.m.Store.Room(f.room)
	d, _ := room.MemberByKey(dev)
	if got := Reachable(room, d); len(got) != 3 {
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

// cleanCandidates keeps only usable candidates: a peer-dialable IP, a real
// port, a known type ("host" or "srflx"), and no loopback/link-local/
// unspecified/multicast/CGNAT address. A "srflx" candidate must also be
// globally routable, so a private (RFC 1918) or ULA address is dropped; only a
// "host" candidate may be a LAN address.
func TestCleanCandidates(t *testing.T) {
	t.Parallel()
	got := cleanCandidates([]proto.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 2222},        // kept: LAN host
		{Type: "host", Host: "10.0.0.5", Port: 2222},            // kept: LAN host
		{Type: "host", Host: "fd00::1", Port: 2222},             // kept: ULA host
		{Type: "host", Host: "100.128.0.1", Port: 2222},         // kept (just past CGNAT)
		{Type: "host", Host: "::ffff:192.168.1.20", Port: 2222}, // kept, unmapped to a dup
		{Type: "srflx", Host: "203.0.113.7", Port: 2222},        // kept: public srflx
		{Type: "srflx", Host: "198.51.100.9", Port: 40000},      // kept: public srflx
		{Type: "srflx", Host: "192.168.1.20", Port: 2222},       // dropped: private srflx
		{Type: "srflx", Host: "10.0.0.5", Port: 2222},           // dropped: private srflx
		{Type: "srflx", Host: "fd00::1", Port: 2222},            // dropped: ULA srflx
		{Type: "srflx", Host: "100.64.0.1", Port: 2222},         // dropped: CGNAT
		{Type: "relay", Host: "203.0.113.7", Port: 2222},        // dropped: unknown type
		{Type: "host", Host: "127.0.0.1", Port: 2222},           // dropped: loopback
		{Type: "host", Host: "::1", Port: 2222},                 // dropped: loopback v6
		{Type: "host", Host: "169.254.1.1", Port: 2222},         // dropped: link-local
		{Type: "host", Host: "fe80::1", Port: 2222},             // dropped: link-local v6
		{Type: "host", Host: "0.0.0.0", Port: 2222},             // dropped: unspecified
		{Type: "host", Host: "224.0.0.1", Port: 2222},           // dropped: multicast
		{Type: "host", Host: "100.64.0.1", Port: 2222},          // dropped: CGNAT
		{Type: "host", Host: "100.127.255.1", Port: 2222},       // dropped: CGNAT ceiling
		{Type: "host", Host: "not-an-ip", Port: 2222},           // dropped: bad host
		{Type: "host", Host: "192.168.1.20", Port: 0},           // dropped: port
		{Type: "host", Host: "192.168.1.20", Port: 70000},       // dropped: port
		{Type: "host", Host: "192.168.1.20", Port: 2222},        // dropped: duplicate
	})
	want := []proto.Candidate{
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
	var in []proto.Candidate
	for i := 0; i < maxCandidates+8; i++ {
		in = append(in, proto.Candidate{Type: "host", Host: "10.1." + itoa(i/256) + "." + itoa(i%256), Port: 2222})
	}
	if got := cleanCandidates(in); len(got) != maxCandidates {
		t.Fatalf("cleanCandidates kept %d, want the cap %d", len(got), maxCandidates)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// A resolving caller reads the node's sanitized candidates off the live Node.
func TestResolveReadsNodeCandidates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH},
		Candidates: []proto.Candidate{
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
		Candidates: []proto.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}}})
	waitOnline(t, f.m, f.room, 1)
	tg, err := f.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node == nil {
		t.Fatalf("resolve: %+v, %v", tg, err)
	}
	if got := tg.Candidates(); len(got) != 1 || got[0].Type != "host" {
		t.Fatalf("initial candidates = %+v", got)
	}
	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeCandidates, Candidates: []proto.Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
		{Type: "host", Host: "192.168.1.20", Port: 2222},
		{Type: "srflx", Host: "192.168.1.20", Port: 40000}, // private srflx: dropped
	}}); err != nil {
		t.Fatal(err)
	}
	want := []proto.Candidate{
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
		Source:  proto.ClientSourceManaged,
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
// capped, Source is an allowlist, and a report that is empty after cleaning
// collapses to nil (so the lease omits "client" rather than emitting {}).
func TestCleanClientBuild(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("f", 70)
	cases := []struct {
		name string
		in   *proto.ClientBuild
		want *proto.ClientBuild
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty_struct", in: &proto.ClientBuild{}, want: nil},
		{name: "bogus_source_only", in: &proto.ClientBuild{Source: "root"}, want: nil},
		{
			name: "valid_managed_kept_verbatim",
			in:   &proto.ClientBuild{Version: "v1.2.3", Commit: "c3ce62f339ca", SHA256: strings.Repeat("a", 64), Source: proto.ClientSourceManaged},
			want: &proto.ClientBuild{Version: "v1.2.3", Commit: "c3ce62f339ca", SHA256: strings.Repeat("a", 64), Source: proto.ClientSourceManaged},
		},
		{
			name: "ansi_and_control_bytes_stripped_caps_applied_foreign_source_dropped",
			in: &proto.ClientBuild{
				Version: "v1.2.3\x1b[31mRED\x07",
				Commit:  long,
				SHA256:  "  bad sha  ",
				Source:  "MANAGED",
			},
			want: &proto.ClientBuild{Version: "v1.2.331mRED", Commit: long[:64], SHA256: "badsha"},
		},
		{
			name: "everything_invalid_collapses_to_nil",
			in:   &proto.ClientBuild{Version: "\x1b[\x07", Commit: "\x00", Source: "nope"},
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
