package ssh443_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/server"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
)

// TestECDSAP384ServerWebSocketAuth verifies end-to-end :443 authentication
// against a real server.New instance (s.Web.Handler + s.SSH) using an
// ecdsa-sha2-nistp384 key discovered from ~/.ssh/id_ecdsa.
func TestECDSAP384ServerWebSocketAuth(t *testing.T) {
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

	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if got := p384Signer.PublicKey().Type(); got != gossh.KeyAlgoECDSA384 {
		t.Fatalf("signer type = %q, want %q", got, gossh.KeyAlgoECDSA384)
	}

	room, err := s.Mesh.Store.CreateRoom(store.KeyString(p384Signer.PublicKey()))
	if err != nil {
		t.Fatalf("CreateRoom(P-384): %v", err)
	}

	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ecdsa"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(webSrv.URL, "http")
	wsConn, err := ssh443.DialWithOptions(ctx, wsURL, ssh443.DialOptions{
		Relay: "tunn.sh",
		SignerOptions: &ssh443.CallerSignerOptions{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return nil, errors.New("ssh unavailable")
			},
			DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
				return nil, errors.New("no agent")
			},
		},
	})
	if err != nil {
		t.Fatalf("ssh443.DialWithOptions(P-384): %v", err)
	}

	webAddr := strings.TrimPrefix(webSrv.URL, "http://")
	cc, chans, reqs, err := gossh.NewClientConn(wsConn, webAddr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(p384Signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = wsConn.Close()
		t.Fatalf("gossh.NewClientConn over :443 (P-384): %v", err)
	}
	wsClient := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = wsClient.Close() })

	infoOut, infoErr, infoCode := runSSHCommand(t, wsClient, "info --json")
	if infoCode != 0 {
		t.Fatalf(":443 P-384 info --json exit = %d, want 0 (stderr=%q)", infoCode, infoErr)
	}
	if !strings.Contains(infoOut, room.ID) {
		t.Fatalf(":443 P-384 info --json stdout = %q, want room ID %q", infoOut, room.ID)
	}
}
