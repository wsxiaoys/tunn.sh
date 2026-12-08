package server

import (
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// connectNodeHello runs a node tunnel for key on s's mesh with the given hello
// and waits for the welcome. The node registers a moment after the welcome, so
// a caller that needs it online waits on Mesh.Online.
func connectNodeHello(t *testing.T, s *Server, key string, hello proto.Msg) {
	t.Helper()
	hello.Type = proto.TypeHello
	a, b := net.Pipe()
	go s.Mesh.Serve(a, key, "")
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(hello); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type == proto.TypeError {
		t.Fatalf("welcome: %+v, %v", w, err)
	}
}

// An authorized caller resolves a node's candidates as one JSON line, from
// either a bare name or the `.tunn` suffix, and a node reporting none prints
// an empty list (never null).
func TestCmdResolve(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	gpuKey, boxKey := testKey(t), testKey(t)
	if _, err := s.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddMember(room.ID, boxKey, "box", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectNodeHello(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH},
		HostKey:    "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests",
		Candidates: []proto.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}}})
	connectNodeHello(t, s, boxKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	sess := &keyedSession{pk: adminPK}
	if code := s.cmdResolve(sess, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdResolve gpu = %d, stderr %s", code, sess.err.String())
	}
	var out resolveOutput
	if err := json.Unmarshal([]byte(strings.TrimSpace(sess.out.String())), &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != "gpu" || out.HostKey != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests" ||
		len(out.Candidates) != 1 ||
		out.Candidates[0] != (proto.Candidate{Type: "host", Host: "192.168.1.20", Port: 2222}) {
		t.Fatalf("resolve gpu = %+v", out)
	}

	// The `.tunn` suffixed form answers the same.
	sess.out.Reset()
	if code := s.cmdResolve(sess, []string{"gpu.tunn"}); code != 0 {
		t.Fatalf("cmdResolve gpu.tunn = %d, stderr %s", code, sess.err.String())
	}
	if !strings.Contains(sess.out.String(), `"name":"gpu"`) || !strings.Contains(sess.out.String(), `192.168.1.20`) {
		t.Fatalf("suffixed resolve output = %s", sess.out.String())
	}

	// Legacy plus-prefixed forms are rejected.
	for _, bad := range []string{"tunn.sh+gpu", "node+gpu"} {
		sess.out.Reset()
		sess.err.Reset()
		if code := s.cmdResolve(sess, []string{bad}); code == 0 {
			t.Fatalf("cmdResolve %q succeeded unexpectedly: %s", bad, sess.out.String())
		}
	}

	// A node reporting no candidates prints an empty list, not null. Its
	// served stream kinds ride along (the diagnostic metadata `tunn ping` uses).
	sess.out.Reset()
	if code := s.cmdResolve(sess, []string{"box"}); code != 0 {
		t.Fatalf("cmdResolve box = %d, stderr %s", code, sess.err.String())
	}
	if got := strings.TrimSpace(sess.out.String()); got != `{"name":"box","candidates":[],"streams":["ssh"]}` {
		t.Fatalf("empty candidates output = %s", got)
	}
}

// A caller that may not reach the target — a node resolving itself, or a key
// in no room — is denied, on stderr and a non-zero exit.
func TestCmdResolveDenied(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	_, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	gpuPK, gpuKey := sessionKeyPair(t)
	if _, err := s.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectNodeHello(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	node := &keyedSession{pk: gpuPK}
	if code := s.cmdResolve(node, []string{"gpu"}); code == 0 {
		t.Fatal("resolve allowed a node to resolve itself")
	}
	if !strings.Contains(node.err.String(), mesh.ErrDenied.Error()) {
		t.Fatalf("denied stderr = %q", node.err.String())
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &keyedSession{pk: strangerPK}
	if code := s.cmdResolve(stranger, []string{"gpu"}); code == 0 {
		t.Fatal("resolve allowed a key in no room")
	}
}

// An offline target and an unknown name are errors on stderr with a non-zero
// exit — never an empty success.
func TestCmdResolveOffline(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	if _, err := s.Mesh.AddMember(room.ID, testKey(t), "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess := &keyedSession{pk: adminPK}
	if code := s.cmdResolve(sess, []string{"cpu"}); code == 0 {
		t.Fatal("resolve of an offline node succeeded")
	}
	if !strings.Contains(sess.err.String(), mesh.ErrOffline.Error()) {
		t.Fatalf("offline stderr = %q", sess.err.String())
	}

	sess.err.Reset()
	if code := s.cmdResolve(sess, []string{"nope"}); code == 0 {
		t.Fatal("resolve of an unknown node succeeded")
	}
	if !strings.Contains(sess.err.String(), mesh.ErrUnknownNode.Error()) {
		t.Fatalf("unknown stderr = %q", sess.err.String())
	}
}

// resolve with no target is a usage error.
func TestCmdResolveUsage(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	if code := s.cmdResolve(&keyedSession{}, nil); code != 2 {
		t.Fatalf("resolve with no args = %d, want 2", code)
	}
}
