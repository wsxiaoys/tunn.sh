package dialbridge

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestLiveDial is an opt-in end-to-end check against a real tunn.sh relay: it
// starts the proxy, connects one SSH session through it to a real room node,
// and runs a command. Set TUNN_LIVE=1 to run it; TUNN_LIVE_KEY / TUNN_LIVE_RELAY
// / TUNN_LIVE_NODE override the defaults (the caller's enrolled key, `tunn.sh`,
// `tinybox`).
func TestLiveDial(t *testing.T) {
	if os.Getenv("TUNN_LIVE") == "" {
		t.Skip("set TUNN_LIVE=1 to run the live dial test")
	}
	keyPath := envOr("TUNN_LIVE_KEY", filepath.Join(os.Getenv("HOME"), ".ssh", "id_rsa"))
	relay := envOr("TUNN_LIVE_RELAY", "tunn.sh")
	node := envOr("TUNN_LIVE_NODE", "tinybox")

	pem, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key %s: %v", keyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}

	proxy, err := Start(Config{
		Relay: relay, User: os.Getenv("USER"), Target: relay + "+" + node, Port: "22",
		Signer: signer,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	conn, err := net.DialTimeout("tcp", proxy.Addr(), 20*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(25 * time.Second))

	// A full SSH handshake over the loopback socket proves the whole path: the
	// Go dial engine reached the node's inner sshd (relay signaling → LAN/WAN
	// direct or relay) and the session runs over it.
	cconn, chans, reqs, err := ssh.NewClientConn(conn, proxy.Addr(), &ssh.ClientConfig{
		User:            os.Getenv("USER"),
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("inner ssh handshake through dial: %v", err)
	}
	cl := ssh.NewClient(cconn, chans, reqs)
	defer cl.Close()
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer sess.Close()
	out, err := sess.Output("echo tunn-dial-ok; hostname")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := strings.TrimSpace(string(out))
	t.Logf("node %s said: %s", node, got)
	if !strings.Contains(got, "tunn-dial-ok") {
		t.Fatalf("output = %q, want tunn-dial-ok", got)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
