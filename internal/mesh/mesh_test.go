package mesh

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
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
	admin, mac, gpu, cpu string // mac: node; gpu: reachable node; cpu: node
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
	f.m.AddMember(f.room, f.gpu, "gpu", store.Access{Node: true, Reachable: true})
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
		Streams: []string{proto.StreamSSH, proto.StreamWeb}})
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
	deadline := time.Now().Add(2 * time.Second)
	for len(m.Online(room)) != want {
		if time.Now().After(deadline) {
			t.Fatalf("online = %d, want %d", len(m.Online(room)), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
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
	dev := store.Member{Key: "a", Access: store.Access{Kind: store.KindSSH}}
	node := store.Member{Key: "n", Access: store.Access{Node: true}}
	reach := store.Member{Key: "r", Access: store.Access{Node: true, Reachable: true}}
	both := store.Member{Key: "b", Access: store.Access{Kind: store.KindSSH, Node: true}}
	app := store.Member{Key: "p", Access: store.Access{Kind: store.KindApp}}
	for _, c := range []struct {
		caller, target store.Member
		want           bool
	}{
		{dev, node, true}, {dev, reach, true}, {app, node, true}, {app, reach, true},
		{both, node, true}, {both, both, true},
		{node, reach, true}, {reach, reach, false}, // not itself
		{node, node, false}, {reach, node, false}, {node, both, false},
	} {
		if got := Allowed(c.caller, c.target); got != c.want {
			t.Errorf("Allowed(%s → %s) = %v", c.caller.Key, c.target.Key, got)
		}
	}
}

func TestWelcomeCarriesSkill(t *testing.T) {
	f := newFixture(t)
	gpu := connectNode(t, f.m, f.gpu)
	if want := skill.Markdown(f.room); gpu.w.Skill != want {
		t.Fatalf("welcome skill:\n%q\nwant:\n%q", gpu.w.Skill, want)
	}
}

func TestWelcomeCarriesClientBuild(t *testing.T) {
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
	f := newFixture(t)
	gpu := connectNode(t, f.m, f.gpu)
	if gpu.w.Type != proto.TypeWelcome || gpu.w.Name != "gpu" || !gpu.w.Reachable {
		t.Fatalf("welcome: %+v", gpu.w)
	}
	if !sameKeys(gpu.w.AuthorizedKeys, f.admin, f.mac, f.cpu) { // device + other nodes
		t.Fatalf("reachable caller keys: %v", gpu.w.AuthorizedKeys)
	}
	mac := connectNode(t, f.m, f.mac)
	if mac.w.Reachable || !sameKeys(mac.w.AuthorizedKeys, f.admin) {
		t.Fatalf("mac welcome: %+v", mac.w)
	}
	waitOnline(t, f.m, f.room, 2)
	if on := f.m.Online(f.room); on[0].Name != "gpu" || on[0].Shell != "herdr" || on[1].Name != "mac" {
		t.Fatalf("online: %+v", on)
	}

	// A new device key is pushed to online nodes.
	f.m.AddMember(f.room, newKey(t), "phone", store.Access{Kind: store.KindSSH})
	msg, err := mac.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 2 {
		t.Fatalf("keys push: %+v %v", msg, err)
	}
	gpu.ctrl.Recv()

	// Toggling reachable pushes immediately, without a reconnect.
	if _, err := f.m.SetReachable(f.room, "mac", true); err != nil {
		t.Fatal(err)
	}
	msg, err = mac.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 4 { // 2 devices + gpu + cpu
		t.Fatalf("reachable push: %+v %v", msg, err)
	}
}

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	if n := connectNode(t, f.m, newKey(t)); n.w.Type != proto.TypeError {
		t.Fatalf("stranger: %+v", n.w)
	}
	if n := connectNode(t, f.m, f.admin); n.w.Type != proto.TypeError {
		t.Fatalf("admin-only key as node: %+v", n.w)
	}
}

func TestRevokeKicksNode(t *testing.T) {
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
	f := newFixture(t)
	old := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	connectNode(t, f.m, f.gpu)
	msg, _ := old.ctrl.Recv()
	if msg.Type != proto.TypeError {
		t.Fatalf("old node: %+v", msg)
	}
	time.Sleep(300 * time.Millisecond)
	waitOnline(t, f.m, f.room, 1)
}

func TestResolvePermissions(t *testing.T) {
	f := newFixture(t)
	connectNode(t, f.m, f.mac)
	connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 2)
	stranger := newKey(t)
	for _, c := range []struct {
		caller, target string
		want           error // nil = allowed
	}{
		{f.admin, "tunn.sh+mac", nil},
		{f.admin, "tunn.sh+GPU", nil}, // case-insensitive
		{f.admin, "node+mac", nil},    // the silent -J form
		{f.mac, "node+gpu", nil},
		{f.gpu, "node+mac", ErrDenied},
		{f.mac, "tunn.sh+gpu", nil}, // reachable
		{f.cpu, "tunn.sh+gpu", nil}, // offline caller doesn't matter
		{f.gpu, "tunn.sh+mac", ErrDenied},
		{f.gpu, "tunn.sh+gpu", ErrDenied}, // not itself
		{f.mac, "tunn.sh+cpu", ErrDenied},
		{f.mac, "tunn.sh+nope", ErrDenied}, // nodes can't probe names
		{stranger, "tunn.sh+gpu", ErrDenied},
		{f.admin, "tunn.sh+cpu", ErrOffline},
		// A bare name is the documented `-J` form (ssh -J tunn.sh <name>);
		// only a name ValidName rejects is refused.
		{f.admin, "mac", nil},
		{f.admin, "GPU", nil}, // case-insensitive
		{f.admin, "nope", ErrUnknownNode},
		{f.admin, "tunn.sh+nope", ErrUnknownNode},
		{f.admin, "node+nope", ErrUnknownNode},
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
	f := newFixture(t)
	for _, c := range []struct {
		target string
		want   string // substring the error must contain
		absent string // substring the error must NOT contain
	}{
		{"gpux", `did you mean "gpu"?`, ""},         // one edit away
		{"ma", `did you mean "mac"?`, ""},           // unambiguous prefix
		{"tunn.sh+macc", `did you mean "mac"?`, ""}, // through the short form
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
	f := newFixture(t)
	n := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	node, err := f.m.Resolve(f.mac, "tunn.sh+gpu")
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
	go st.Relay(a, nil)
	b.Write([]byte("hello"))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(b, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	b.Close()
	time.Sleep(100 * time.Millisecond)
	info := f.m.Online(f.room)[0]
	if info.BytesIn != 5 || info.BytesOut != 5 {
		t.Fatalf("bytes in/out = %d/%d", info.BytesIn, info.BytesOut)
	}
}

// Granting a node key device access or renaming it keeps its tunnel; dropping the
// node side asks it to leave.
func TestUpdateMember(t *testing.T) {
	f := newFixture(t)
	n := connectNode(t, f.m, f.cpu)
	waitOnline(t, f.m, f.room, 1)
	if _, err := f.m.UpdateMember(f.room, "cpu", "cpu-1", store.Access{Kind: store.KindSSH, Node: true}); err != nil {
		t.Fatal(err)
	}
	msg, err := n.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 2 { // the two admins (itself included)
		t.Fatalf("expected a keys push, got %+v %v", msg, err)
	}
	if on := f.m.Online(f.room); len(on) != 1 || on[0].Name != "cpu-1" {
		t.Fatalf("renamed node: %+v", on)
	}
	if _, err := f.m.Resolve(f.admin, "tunn.sh+cpu-1"); err != nil {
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
	if !mem.Node || mem.Kind != store.KindSSH || !mem.Reachable {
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
	f := newFixture(t)
	mem, err := f.m.Enroll(f.room, newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if !mem.Node || !mem.Reachable || mem.Kind != "" {
		t.Fatalf("fresh enroll: %+v", mem)
	}
}

// A node's name is derived once from its key comment when the key is added;
// connecting never renames it.
func TestConnectKeepsName(t *testing.T) {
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

// Paired browsers reach every node (their keys are pushed to nodes), and
// revoking one closes its relay sockets.
func TestDevices(t *testing.T) {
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
	if err != nil || msg.Type != proto.TypeKeys || !sameKeys(msg.AuthorizedKeys, f.admin, dev) {
		t.Fatalf("keys push: %+v %v", msg, err)
	}
	if _, err := f.m.Resolve(dev, "tunn.sh+mac"); err != nil {
		t.Fatalf("device resolve: %v", err)
	}
	room, _, _ := f.m.Store.Room(f.room)
	d, _ := room.MemberByKey(dev)
	if got := Reachable(room, d); len(got) != 3 {
		t.Fatalf("device reaches %d nodes", len(got))
	}

	closed := make(chan struct{})
	detach := f.m.AttachDevice(dev, func() { close(closed) })
	if on, _ := f.m.DeviceSeen(dev); !on {
		t.Fatal("not connected")
	}
	if err := f.m.RemoveMember(f.room, "chrome"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("revoked device socket not closed")
	}
	detach()
	if on, _ := f.m.DeviceSeen(dev); on {
		t.Fatal("still connected after detach")
	}
}

// SSH presence: a member is "connected" while it has any open SSH
// connection (the TUI's devices tab), and remembered after the last one
// closes.
func TestSSHPresence(t *testing.T) {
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
	f := newFixture(t)
	connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH},
		Candidates: []proto.Candidate{
			{Type: "host", Host: "192.168.1.20", Port: 2222},
			{Type: "host", Host: "127.0.0.1", Port: 2222},
		}})
	waitOnline(t, f.m, f.room, 1)
	tg, err := f.m.Resolve(f.admin, "tunn.sh+gpu")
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
	f := newFixture(t)
	n := connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams:    []string{proto.StreamSSH, proto.StreamPunch},
		Candidates: []proto.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}}})
	waitOnline(t, f.m, f.room, 1)
	tg, err := f.m.Resolve(f.admin, "tunn.sh+gpu")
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
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := tg.Candidates(); len(got) == len(want) && got[0] == want[0] && got[1] == want[1] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("candidates after refresh = %+v; want %+v", tg.Candidates(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A node's advertised uploads root rides its hello into the NodeInfo the room
// snapshot serves, so a browser or phone learns where uploads land.
func TestUploadsAdvertisedInNodeInfo(t *testing.T) {
	f := newFixture(t)
	connectHello(t, f.m, f.gpu, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Uploads: "/x/uploads"})
	waitOnline(t, f.m, f.room, 1)
	if on := f.m.Online(f.room); len(on) != 1 || on[0].Uploads != "/x/uploads" {
		t.Fatalf("uploads advertisement = %+v, want /x/uploads", on)
	}
}

// An uploads root that is not absolute is dropped rather than propagated.
func TestCleanUploads(t *testing.T) {
	for in, want := range map[string]string{
		"/x/uploads":    "/x/uploads",
		"relative/path": "",
		"":              "",
	} {
		if got := cleanUploads(in); got != want {
			t.Errorf("cleanUploads(%q) = %q, want %q", in, got, want)
		}
	}
}
