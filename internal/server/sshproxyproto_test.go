package server

import (
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

func startSSHProxyTestServer(t *testing.T, proxyProto bool) (*Server, string, <-chan string) {
	t.Helper()
	if proxyProto {
		prev := proxyproto.DefaultPolicy
		t.Cleanup(func() { proxyproto.DefaultPolicy = prev })
	}
	s, err := New(Config{
		HostKeyPath:      filepath.Join(t.TempDir(), "host_ed25519"),
		Public:           "tunn.sh",
		SSHProxyProtocol: proxyProto,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	seenIPs := make(chan string, 8)
	orig := s.SSH.Handler
	s.SSH.Handler = func(sess ssh.Session) {
		seenIPs <- clientIP(sess.RemoteAddr())
		orig(sess)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.Close()
		t.Fatalf("net.Listen: %v", err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return s, ln.Addr().String(), seenIPs
}

func dialSSHWithPrefix(t *testing.T, addr, prefix string, signer gossh.Signer) (*gossh.Client, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if prefix != "" {
		if _, err := io.WriteString(conn, prefix); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	cc, chans, reqs, err := gossh.NewClientConn(conn, addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = cc.Close()
		return nil, err
	}
	return gossh.NewClient(cc, chans, reqs), nil
}

func runInfoSession(t *testing.T, cl *gossh.Client) {
	t.Helper()
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()
	if _, err := sess.CombinedOutput("info"); err != nil {
		t.Fatalf("run info: %v", err)
	}
}

func waitSeenIP(t *testing.T, seenIPs <-chan string) string {
	t.Helper()
	select {
	case ip := <-seenIPs:
		return ip
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for observed session RemoteAddr IP")
		return ""
	}
}

// TestSSHProxyProtocolPreservesClientIP verifies that with SSHProxyProtocol
// enabled, a PROXY-header-prefixed SSH connection preserves the real client IP
// in sess.RemoteAddr() (for both node PublicIP / Peer Relay affinity and normal
// sessions), while a plain headerless SSH connection still succeeds and reports
// the raw socket peer IP (127.0.0.1).
func TestSSHProxyProtocolPreservesClientIP(t *testing.T) {
	s, addr, seenIPs := startSSHProxyTestServer(t, true)

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, proxyNodeKey := mintSigner(t)
	remoteNodeKey := testKey(t)
	targetNodeKey := testKey(t)
	for _, n := range []struct{ key, name string }{
		{proxyNodeKey, "proxy-node"},
		{remoteNodeKey, "remote-node"},
		{targetNodeKey, "target-node"},
	} {
		if _, err := s.Mesh.AddNode(room.ID, n.key, n.name); err != nil {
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

	const (
		wantIP      = "203.0.113.77"
		proxyHeader = "PROXY TCP4 203.0.113.77 198.51.100.9 51000 2222\r\n"
	)

	// 1. Node connecting with a PROXY v1 header gets wantIP as its PublicIP.
	nodeCl, err := dialSSHWithPrefix(t, addr, proxyHeader, nodeSigner)
	if err != nil {
		t.Fatalf("dialSSHWithPrefix (node): %v", err)
	}
	t.Cleanup(func() { _ = nodeCl.Close() })

	ch, chReqs, err := nodeCl.OpenChannel("session", nil)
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
		// Give proxy-node a direct public candidate at a different IP so it is
		// an eligible relay for target-node, while its observed PublicIP (from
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

	// A caller at wantIP (203.0.113.77) must rank proxy-node first due to shared
	// PublicIP affinity — proving sess.RemoteAddr() preserved wantIP, not 127.0.0.1.
	picked := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, wantIP, nil, 2)
	if len(picked) == 0 || picked[0].Name != "proxy-node" {
		t.Fatalf("PickRelays(callerIP=%s) = %+v, want proxy-node first (co-located PublicIP)", wantIP, picked)
	}
	pickedOther := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, "198.51.100.1", nil, 2)
	if len(pickedOther) == 0 || pickedOther[0].Name != "remote-node" {
		t.Fatalf("PickRelays(callerIP=198.51.100.1) = %+v, want remote-node first", pickedOther)
	}

	// 2. Normal SSH session with a PROXY v1 header sees wantIP, not 127.0.0.1.
	proxiedCl, err := dialSSHWithPrefix(t, addr, proxyHeader, adminSigner)
	if err != nil {
		t.Fatalf("dialSSHWithPrefix (session): %v", err)
	}
	runInfoSession(t, proxiedCl)
	_ = proxiedCl.Close()
	if got := waitSeenIP(t, seenIPs); got != wantIP {
		t.Fatalf("proxied session clientIP = %q, want %q", got, wantIP)
	}

	// 3. With the flag ON, a plain headerless SSH connection must still complete
	// the handshake and report 127.0.0.1 (optional-header behaviour via proxyproto.USE).
	plainCl, err := dialSSHWithPrefix(t, addr, "", adminSigner)
	if err != nil {
		t.Fatalf("plain headerless SSH dial with SSHProxyProtocol=true: %v", err)
	}
	runInfoSession(t, plainCl)
	_ = plainCl.Close()
	if got := waitSeenIP(t, seenIPs); got != "127.0.0.1" {
		t.Fatalf("headerless session clientIP = %q, want 127.0.0.1", got)
	}
}

// TestSSHProxyProtocolOff verifies that with SSHProxyProtocol disabled (default),
// plain headerless SSH connections work as before (reporting 127.0.0.1) and a
// PROXY-header-prefixed connection cannot spoof RemoteAddr (either rejected, or
// ignored as an RFC 4253 pre-banner line while still reporting 127.0.0.1).
func TestSSHProxyProtocolOff(t *testing.T) {
	s, addr, seenIPs := startSSHProxyTestServer(t, false)

	adminSigner, adminKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(adminKey); err != nil {
		t.Fatal(err)
	}

	plainCl, err := dialSSHWithPrefix(t, addr, "", adminSigner)
	if err != nil {
		t.Fatalf("plain headerless SSH dial with SSHProxyProtocol=false: %v", err)
	}
	runInfoSession(t, plainCl)
	_ = plainCl.Close()
	if got := waitSeenIP(t, seenIPs); got != "127.0.0.1" {
		t.Fatalf("headerless session clientIP = %q, want 127.0.0.1", got)
	}

	const proxyHeader = "PROXY TCP4 203.0.113.77 198.51.100.9 51000 2222\r\n"
	cl, err := dialSSHWithPrefix(t, addr, proxyHeader, adminSigner)
	if err == nil {
		// RFC 4253 §4.2 allows ASCII lines before the SSH-2.0 banner, so
		// golang.org/x/crypto/ssh may skip a PROXY v1 line; verify the header
		// was NOT honoured and RemoteAddr remained the raw socket peer.
		runInfoSession(t, cl)
		_ = cl.Close()
		if got := waitSeenIP(t, seenIPs); got != "127.0.0.1" {
			t.Fatalf("PROXY-prefixed session with SSHProxyProtocol=false reported clientIP = %q, want 127.0.0.1", got)
		}
	}
}
