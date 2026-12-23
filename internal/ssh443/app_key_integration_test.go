package ssh443_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/server"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
)

func newTestSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runSSHCommand(t *testing.T, client *gossh.Client, cmd string) (stdout, stderr string, exitCode int) {
	t.Helper()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("NewSession(%q): %v", cmd, err)
	}
	defer sess.Close()
	var outBuf, errBuf bytes.Buffer
	sess.Stdout = &outBuf
	sess.Stderr = &errBuf
	err = sess.Run(cmd)
	if err != nil {
		var exitErr *gossh.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitStatus()
		} else {
			t.Fatalf("Run(%q): %v", cmd, err)
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

// TestDeviceKeyOver443 verifies that an enrolled device key can dial the
// relay's :443 WebSocket endpoint directly and run SSH commands identically to
// TCP :22.
func TestDeviceKeyOver443(t *testing.T) {
	t.Parallel()

	s, err := server.New(server.Config{
		Addr:        "",
		WebAddr:     "127.0.0.1:0",
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	webSrv := httptest.NewServer(s.Web.Handler)
	t.Cleanup(webSrv.Close)

	adminKey := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminKey.PublicKey()))
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	devKey := newTestSigner(t)
	if _, err := s.Mesh.EnrollDevice(room.ID, store.KeyString(devKey.PublicKey()), "app-ios"); err != nil {
		t.Fatalf("EnrollDevice: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = s.SSH.Serve(ln) }()

	clientCfg := func() *gossh.ClientConfig {
		return &gossh.ClientConfig{
			User:            "tunn",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(devKey)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		}
	}

	// Baseline over TCP :22.
	tcpClient, err := gossh.Dial("tcp", ln.Addr().String(), clientCfg())
	if err != nil {
		t.Fatalf("TCP SSH dial: %v", err)
	}
	t.Cleanup(func() { _ = tcpClient.Close() })

	tcpOut, tcpStderr, tcpCode := runSSHCommand(t, tcpClient, "info --json")
	if tcpCode != 0 {
		t.Fatalf("TCP info --json exit = %d, want 0 (stderr=%q)", tcpCode, tcpStderr)
	}
	if !strings.Contains(tcpOut, room.ID) {
		t.Fatalf("TCP info --json stdout = %q, want room ID %q", tcpOut, room.ID)
	}

	// Over :443 ONLY: upgrade succeeds and returns identical info output.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	webAddr := strings.TrimPrefix(webSrv.URL, "http://")
	wsConn, err := ssh443.DialWS(ctx, webAddr, devKey)
	if err != nil {
		t.Fatalf("ssh443.DialWS: %v", err)
	}
	cc, chans, reqs, err := gossh.NewClientConn(wsConn, webAddr, clientCfg())
	if err != nil {
		_ = wsConn.Close()
		t.Fatalf("gossh.NewClientConn over :443: %v", err)
	}
	wsClient := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = wsClient.Close() })

	infoOut, infoErr, infoCode := runSSHCommand(t, wsClient, "info --json")
	if infoCode != 0 {
		t.Fatalf(":443 info --json exit = %d, want 0 (stderr=%q)", infoCode, infoErr)
	}
	if !strings.Contains(infoOut, room.ID) {
		t.Fatalf(":443 info --json stdout = %q, want room ID %q", infoOut, room.ID)
	}
}
