package server

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"charm.land/ssh"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

func startSSHProxyTestServer(t *testing.T, proxyProto bool) (*Server, string, <-chan string) {
	t.Helper()
	s := newSSHTestServer(t, Config{SSHProxyProtocol: proxyProto})
	seenIPs := make(chan string, 8)
	orig := s.SSH.Handler
	s.SSH.Handler = func(sess ssh.Session) {
		seenIPs <- clientIP(sess.RemoteAddr())
		orig(sess)
	}
	return s, listenSSHTest(t, s, true).Addr().String(), seenIPs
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
	t.Parallel()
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
		Candidates: []link.Candidate{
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

	connectSSHNodeTunnel(t, nodeCl, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		// Give proxy-node a direct public candidate at a different IP so it is
		// an eligible relay for target-node, while its observed PublicIP (from
		// sess.RemoteAddr()) is the ONLY signal matching callerIP=wantIP.
		Candidates: []link.Candidate{
			{Type: "host", Host: "198.51.100.55", Port: 40000},
			{Type: "srflx", Host: "198.51.100.55", Port: 40000},
		},
	})

	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	// A caller at wantIP (203.0.113.77) must rank proxy-node first due to shared
	// PublicIP affinity — proving sess.RemoteAddr() preserved wantIP, not 127.0.0.1.
	picked := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, wantIP, nil, 2, nil)
	if len(picked) == 0 || picked[0].Name != "proxy-node" {
		t.Fatalf("PickRelays(callerIP=%s) = %+v, want proxy-node first (co-located PublicIP)", wantIP, picked)
	}
	pickedOther := s.Mesh.PickRelays(room.ID, adminKey, targetNodeKey, "198.51.100.1", nil, 2, nil)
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

	// 2b. Normal SSH session with a PROXY v2 header also preserves the real client IP.
	v2Hdr := proxyproto.HeaderProxyFromAddrs(2,
		&net.TCPAddr{IP: net.ParseIP("198.51.100.88"), Port: 52000},
		&net.TCPAddr{IP: net.ParseIP("198.51.100.9"), Port: 2222},
	)
	var v2Buf bytes.Buffer
	if _, err := v2Hdr.WriteTo(&v2Buf); err != nil {
		t.Fatalf("encode PROXY v2 header: %v", err)
	}
	v2Cl, err := dialSSHWithPrefix(t, addr, v2Buf.String(), adminSigner)
	if err != nil {
		t.Fatalf("dialSSHWithPrefix (v2 session): %v", err)
	}
	runInfoSession(t, v2Cl)
	_ = v2Cl.Close()
	if got := waitSeenIP(t, seenIPs); got != "198.51.100.88" {
		t.Fatalf("proxied v2 session clientIP = %q, want 198.51.100.88", got)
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
	t.Parallel()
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

// TestSSHProxyProtocolMalformedHeaderRejected verifies that a malformed PROXY
// header is rejected on a WrapSSHListener-wrapped SSH listener and increments
// the proxy_header rejection metric via ConnectionFailedCallback.
func TestSSHProxyProtocolMalformedHeaderRejected(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		MetricsAddr:      "127.0.0.1:0",
		SSHProxyProtocol: true,
	})
	addr := listenSSHTest(t, s, true).Addr().String()

	raw, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer raw.Close()

	if _, err := io.WriteString(raw, "PROXY GARBAGE\r\n"); err != nil {
		t.Fatalf("write malformed header: %v", err)
	}
	_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = raw.Read(make([]byte, 16))
	if err == nil {
		t.Fatalf("expected connection to be closed after malformed PROXY header")
	}

	waitFor(t, "proxy_header metric incremented", func() bool {
		return gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "proxy_header"}) >= 1
	})
}
