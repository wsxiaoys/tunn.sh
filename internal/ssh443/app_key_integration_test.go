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

// TestPairedAppKeyOver443 verifies that a paired app key (store.KindApp) can
// dial the relay's :443 WebSocket endpoint directly, and that non-appCommands
// commands are refused inside the SSH session identically to TCP :22 while
// allowed appCommands succeed.
func TestPairedAppKeyOver443(t *testing.T) {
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
	appKey := newTestSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, store.KeyString(appKey.PublicKey()), "app-ios", store.KindApp); err != nil {
		t.Fatalf("AddDevice: %v", err)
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
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(appKey)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		}
	}

	// Baseline over TCP :22: non-appCommands command is refused by refusedApp.
	tcpClient, err := gossh.Dial("tcp", ln.Addr().String(), clientCfg())
	if err != nil {
		t.Fatalf("TCP SSH dial: %v", err)
	}
	t.Cleanup(func() { _ = tcpClient.Close() })

	_, tcpStderr, tcpCode := runSSHCommand(t, tcpClient, "connect")
	if tcpCode != 1 {
		t.Fatalf("TCP connect exit = %d, want 1 (stderr=%q)", tcpCode, tcpStderr)
	}
	wantRefusal := `this key is a paired app (app-ios); it may not run "connect"`
	if !strings.Contains(tcpStderr, wantRefusal) {
		t.Fatalf("TCP connect stderr = %q, want substring %q", tcpStderr, wantRefusal)
	}

	// Over :443 ONLY: upgrade succeeds and the same command is refused identically.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	webAddr := strings.TrimPrefix(webSrv.URL, "http://")
	wsConn, err := ssh443.DialWS(ctx, webAddr, appKey)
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

	_, wsStderr, wsCode := runSSHCommand(t, wsClient, "connect")
	if wsCode != tcpCode {
		t.Fatalf(":443 connect exit = %d, want %d (same as TCP)", wsCode, tcpCode)
	}
	if wsStderr != tcpStderr {
		t.Fatalf(":443 connect stderr = %q, want %q (same as TCP)", wsStderr, tcpStderr)
	}

	// An allowed appCommands command succeeds over the same :443 connection.
	infoOut, infoErr, infoCode := runSSHCommand(t, wsClient, "info --json")
	if infoCode != 0 {
		t.Fatalf(":443 info --json exit = %d, want 0 (stderr=%q)", infoCode, infoErr)
	}
	if !strings.Contains(infoOut, room.ID) {
		t.Fatalf(":443 info --json stdout = %q, want room ID %q", infoOut, room.ID)
	}
}
