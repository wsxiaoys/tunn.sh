package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
)

// TestSSH443PreservesClientIP verifies end-to-end through server.Server
// (Web -> edgehttp.serveSSH -> server.HandleConn -> SSH server) that a :443
// client's sess.RemoteAddr() preserves the real client IP (not 127.0.0.1),
// so node PublicIP and Peer Relay affinity reflect the real client IP.
func TestSSH443PreservesClientIP(t *testing.T) {
	t.Parallel()

	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: filepath.Join(t.TempDir(), "host_key"),
		WebAddr:     "127.0.0.1:0",
		WebIPHeader: "X-Real-IP",
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := gossh.NewSignerFromKey(adminPriv)
	if err != nil {
		t.Fatal(err)
	}
	adminKey := store.KeyString(adminSigner.PublicKey())
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, err := gossh.NewSignerFromKey(nodePriv)
	if err != nil {
		t.Fatal(err)
	}
	wsNodeKey := store.KeyString(nodeSigner.PublicKey())
	remoteNodeKey := testKey(t)
	targetNodeKey := testKey(t)
	for _, n := range []struct{ key, name string }{
		{wsNodeKey, "ws-node"},
		{remoteNodeKey, "remote-node"},
		{targetNodeKey, "target-node"},
	} {
		if _, err := s.Mesh.AddMember(room.ID, n.key, n.name, store.Access{Node: true}); err != nil {
			t.Fatal(err)
		}
	}

	// Register a remote relay node with a direct public candidate at 198.51.100.1.
	connectNodeHello(t, s, remoteNodeKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []proto.Candidate{
			{Type: "host", Host: "198.51.100.1", Port: 40000},
			{Type: "srflx", Host: "198.51.100.1", Port: 40000},
		},
	})

	const wantIP = "203.0.113.77"
	// Wrap s.Web.Handler to simulate a trusted reverse proxy injecting X-Real-IP.
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Real-IP", wantIP)
		s.Web.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(webSrv.Close)

	wsAddr := strings.TrimPrefix(webSrv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsConn, err := ssh443.DialWS(ctx, wsAddr, nodeSigner)
	if err != nil {
		t.Fatalf("ssh443.DialWS: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.Close() })

	cc, chans, reqs, err := gossh.NewClientConn(wsConn, wsAddr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(nodeSigner)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("ssh.NewClientConn over :443: %v", err)
	}
	cl := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = cl.Close() })

	ch, chReqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	go gossh.DiscardRequests(chReqs)
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem}))
	if err != nil || !ok {
		t.Fatalf("subsystem request = (%v, %v), want (true, nil)", ok, err)
	}

	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	ysess, err := yamux.Client(ch, ycfg)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	t.Cleanup(func() { _ = ysess.Close() })

	ctrlStream, err := ysess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	ctrl := proto.NewConn(ctrlStream)
	if err := ctrl.Send(proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		// Give ws-node a direct public candidate at a different IP so it is an
		// eligible relay for target-node, while its observed PublicIP (from
		// sess.RemoteAddr()) is the ONLY signal matching callerIP=wantIP.
		Candidates: []proto.Candidate{
			{Type: "host", Host: "198.51.100.55", Port: 40000},
			{Type: "srflx", Host: "198.51.100.55", Port: 40000},
		},
	}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}

	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	// A caller at wantIP (203.0.113.77) must rank ws-node first due to shared
	// PublicIP affinity — proving sess.RemoteAddr() preserved wantIP, not 127.0.0.1.
	picked := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, wantIP, nil, 2)
	if len(picked) == 0 || picked[0].Name != "ws-node" {
		t.Fatalf("PickRelays(callerIP=%s) = %+v, want ws-node first (co-located PublicIP)", wantIP, picked)
	}

	// Contrast: a caller at 198.51.100.1 ranks remote-node first.
	pickedOther := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, "198.51.100.1", nil, 2)
	if len(pickedOther) == 0 || pickedOther[0].Name != "remote-node" {
		t.Fatalf("PickRelays(callerIP=198.51.100.1) = %+v, want remote-node first", pickedOther)
	}
}
