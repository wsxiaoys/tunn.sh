package mesh

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func newKey(t *testing.T) string {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	return store.KeyString(pk)
}

type fixture struct {
	m                       *Mesh
	room                    string
	admin, agent, box, box2 string
}

func newFixture(t *testing.T) fixture {
	st, _ := store.Open("")
	f := fixture{m: New(st), admin: newKey(t), agent: newKey(t), box: newKey(t), box2: newKey(t)}
	r, err := st.CreateRoom(f.admin)
	if err != nil {
		t.Fatal(err)
	}
	f.room = r.ID
	f.m.AddMember(f.room, f.agent, "mac", []string{"agent"})
	f.m.AddMember(f.room, f.box, "gpu", []string{"box"})
	f.m.AddMember(f.room, f.box2, "cpu", []string{"box"})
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
	a, b := net.Pipe()
	n := &fakeNode{done: make(chan error, 1)}
	go func() { n.done <- m.Serve(a, key) }()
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
	if err := n.ctrl.Send(proto.Msg{Type: proto.TypeHello, Labels: []string{"test"}}); err != nil {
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

func TestWelcomeAndCallerKeys(t *testing.T) {
	f := newFixture(t)
	box := connectNode(t, f.m, f.box)
	if box.w.Type != proto.TypeWelcome || box.w.Role != proto.RoleBox || box.w.Name != "gpu" {
		t.Fatalf("welcome: %+v", box.w)
	}
	if len(box.w.AuthorizedKeys) != 2 { // admin + agent
		t.Fatalf("box caller keys: %v", box.w.AuthorizedKeys)
	}
	agent := connectNode(t, f.m, f.agent)
	if agent.w.Role != proto.RoleAgent || len(agent.w.AuthorizedKeys) != 1 || agent.w.AuthorizedKeys[0] != f.admin {
		t.Fatalf("agent welcome: %+v", agent.w)
	}
	waitOnline(t, f.m, f.room, 2)

	// A new admin key is pushed to online nodes.
	f.m.AddMember(f.room, newKey(t), "phone", []string{"admin"})
	msg, err := agent.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 2 {
		t.Fatalf("keys push: %+v %v", msg, err)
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
	n := connectNode(t, f.m, f.box)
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
	old := connectNode(t, f.m, f.box)
	waitOnline(t, f.m, f.room, 1)
	connectNode(t, f.m, f.box)
	msg, _ := old.ctrl.Recv()
	if msg.Type != proto.TypeError {
		t.Fatalf("old node: %+v", msg)
	}
	time.Sleep(300 * time.Millisecond)
	waitOnline(t, f.m, f.room, 1)
}

func TestResolvePermissions(t *testing.T) {
	f := newFixture(t)
	connectNode(t, f.m, f.box)
	connectNode(t, f.m, f.box2)
	connectNode(t, f.m, f.agent)
	waitOnline(t, f.m, f.room, 3)
	stranger := newKey(t)
	for _, c := range []struct {
		caller, target string
		want           error // nil = allowed
	}{
		{f.admin, "agent", nil},
		{f.admin, "agent+mac", nil},
		{f.admin, "box+gpu", nil},
		{f.agent, "box+gpu", nil},
		{f.agent, "agent", ErrDenied},
		{f.box, "box+cpu", ErrDenied},
		{f.box, "agent", ErrDenied},
		{stranger, "box+gpu", ErrDenied},
		{f.admin, "box+nope", ErrOffline},
		{f.admin, "box+mac", ErrOffline}, // mac is an agent, not a box
		{f.admin, "box", ErrBadTarget},
		{f.admin, "example.com", ErrBadTarget},
	} {
		_, err := f.m.Resolve(c.caller, c.target)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("Resolve(%s): %v, want %v", c.target, err, c.want)
		}
	}
}

func TestRelayCountsBytes(t *testing.T) {
	f := newFixture(t)
	n := connectNode(t, f.m, f.box)
	waitOnline(t, f.m, f.room, 1)
	node, err := f.m.Resolve(f.agent, "box+gpu")
	if err != nil {
		t.Fatal(err)
	}
	// Node side: echo one stream.
	go func() {
		st, err := n.sess.AcceptStream()
		if err != nil {
			return
		}
		io.Copy(st, st)
		st.Close()
	}()
	a, b := net.Pipe()
	go f.m.Relay(node, a, nil)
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

// Granting a node key admin keeps its tunnel; changing the role it serves
// asks it to reconnect.
func TestUpdateMemberRoles(t *testing.T) {
	f := newFixture(t)
	n := connectNode(t, f.m, f.box)
	waitOnline(t, f.m, f.room, 1)
	if _, err := f.m.UpdateMember(f.room, "gpu", "gpu", []string{"admin", "box"}); err != nil {
		t.Fatal(err)
	}
	msg, err := n.ctrl.Recv()
	if err != nil || msg.Type != proto.TypeKeys || len(msg.AuthorizedKeys) != 3 {
		t.Fatalf("expected a keys push, got %+v %v", msg, err)
	}
	if _, err := f.m.UpdateMember(f.room, "gpu", "gpu", []string{"agent"}); err != nil {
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
