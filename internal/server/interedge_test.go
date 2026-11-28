package server

import (
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// freeEdgeAddr is a loopback HOST:PORT nothing listens on.
func freeEdgeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// newRedisServer builds a server on mr with inter-edge address edgeAddr.
func newRedisServer(t *testing.T, mr *miniredis.Miniredis, edgeAddr string) *Server {
	t.Helper()
	return newRedisServerIn(t, mr, edgeAddr, "")
}

// newRedisServerIn is newRedisServer for an edge in region ("" = none).
func newRedisServerIn(t *testing.T, mr *miniredis.Miniredis, edgeAddr, region string) *Server {
	t.Helper()
	s, err := New(Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: edgeAddr, EdgeRegion: region,
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s.InterEdge != nil {
			s.InterEdge.Close()
			s.Peers.Close()
		}
	})
	return s
}

// fakeNodeHostKey is the host key a fake node announces in its hello.
const fakeNodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeNodeHostKey"

// connectFakeNode runs a node tunnel for key on s's mesh over an in-memory
// pipe and waits for the welcome. It returns the node's tunnel session.
func connectFakeNode(t *testing.T, s *Server, key string) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	go s.Mesh.Serve(a, key)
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
	if err := ctrl.Send(proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey,
		Streams: []string{proto.StreamSSH}}); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type == proto.TypeError {
		t.Fatalf("welcome: %+v, %v", w, err)
	}
	return sess
}

// leaseIn reads node key's lease JSON from mr, waiting until it exists.
func leaseIn(t *testing.T, mr *miniredis.Miniredis, key string) map[string]any {
	t.Helper()
	var raw string
	waitFor(t, "node lease", func() bool { raw, _ = mr.Get("tunn:node:" + key); return raw != "" })
	var l map[string]any
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// The real inter-edge transport between two server instances (PLAN-M11
// M11.3): A listens on its --edge-addr and advertises exactly that address
// in its node's lease; B dials the advertised address through its pool,
// completes the hello and learns A's edge id, and a second use reuses the
// pooled session, which then carries B's splice to A's node.
func TestInterEdgeTwoServers(t *testing.T) {
	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)
	a, b := newRedisServer(t, mr, addrA), newRedisServer(t, mr, addrB)
	if a.InterEdge.Addr().String() != addrA || b.InterEdge.Addr().String() != addrB {
		t.Fatalf("bound %s, %s; want %s, %s", a.InterEdge.Addr(), b.InterEdge.Addr(), addrA, addrB)
	}

	admin, gpu := testKey(t), testKey(t)
	room, err := a.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mesh.AddMember(room.ID, gpu, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, a, gpu)
	lease := leaseIn(t, mr, gpu)
	edgeA, _ := lease["edge_id"].(string)
	if lease["edge_addr"] != addrA || edgeA == "" || !strings.Contains(a.Live, edgeA) {
		t.Fatalf("lease %v; want edge %s at exactly %s", lease, a.Live, addrA)
	}
	waitFor(t, "A's advertised address", func() bool { v, _ := mr.Get("tunn:edge:" + edgeA); return v == addrA })

	s1, err := b.Peers.Session(addrA)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Edge != edgeA {
		t.Fatalf("peer edge = %q; want A's %q", s1.Edge, edgeA)
	}
	if _, err := s1.Ping(); err != nil {
		t.Fatalf("ping A over the inter-edge session: %v", err)
	}
	s2, err := b.Peers.Session(addrA)
	if err != nil {
		t.Fatal(err)
	}
	if s2 != s1 || a.InterEdge.Accepted() != 1 {
		t.Fatalf("second use: same session %v, A accepted %d; want the pooled session and 1", s2 == s1, a.InterEdge.Accepted())
	}

	// B splices to A's node: the stream is A's listener's first (M11.4).
	tg, err := b.Mesh.Resolve(admin, mesh.ShortPrefix+"gpu")
	if err != nil {
		t.Fatalf("B resolves A's node: %v", err)
	}
	st, err := b.Mesh.Open(tg, proto.StreamSSH)
	if err != nil {
		t.Fatalf("B opens A's node: %v", err)
	}
	st.Close()
	if n := a.InterEdge.Streams(); n != 1 {
		t.Fatalf("A's listener served %d splices; want 1", n)
	}
}

// Without --edge-addr there is no listener, no peer pool and no advertised
// address: the lease names the edge only, and tunn:edge:<id> is absent.
func TestNoEdgeAddrNoListener(t *testing.T) {
	mr := miniredis.RunT(t)
	s := newRedisServer(t, mr, "")
	if s.InterEdge != nil || s.Peers != nil {
		t.Fatal("inter-edge listener or pool without --edge-addr")
	}
	admin, gpu := testKey(t), testKey(t)
	room, err := s.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddMember(room.ID, gpu, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, s, gpu)
	lease := leaseIn(t, mr, gpu)
	if _, ok := lease["edge_addr"]; ok {
		t.Fatalf("lease %v advertises an address", lease)
	}
	for _, k := range mr.Keys() {
		if strings.HasPrefix(k, "tunn:edge:") && !strings.HasSuffix(k, ":nodes") {
			t.Fatalf("%s written without --edge-addr", k)
		}
	}
}

// A wildcard inter-edge address stops startup: the listener is
// unauthenticated by design (M11-D2), so it binds only a given address.
func TestEdgeAddrWildcardRefused(t *testing.T) {
	mr := miniredis.RunT(t)
	for _, addr := range []string{"0.0.0.0:7443", "[::]:7443", ":7443"} {
		_, err := New(Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: addr,
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
		if err == nil || !strings.Contains(err.Error(), "wildcard") {
			t.Errorf("EdgeAddr %q: err = %v; want a wildcard refusal", addr, err)
		}
	}
}

// --edge-addr with the local store stops startup: with no shared directory
// there is no peer, so the address would fail silently.
func TestEdgeAddrNeedsRedis(t *testing.T) {
	_, err := New(Config{RoomsDir: t.TempDir(), EdgeAddr: freeEdgeAddr(t), Public: "tunn.sh"})
	if err == nil || !strings.Contains(err.Error(), "TUNN_REDIS_URL") {
		t.Fatalf("EdgeAddr with the local store: err = %v; want refused", err)
	}
}

// auto with the local store stops startup too (M11-D24, M11-D26), before
// any interface is read.
func TestEdgeAddrAutoNeedsRedis(t *testing.T) {
	_, err := New(Config{RoomsDir: t.TempDir(), EdgeAddr: "auto", Public: "tunn.sh"})
	if err == nil || !strings.Contains(err.Error(), "TUNN_REDIS_URL") {
		t.Fatalf("EdgeAddr auto with the local store: err = %v; want refused", err)
	}
}
