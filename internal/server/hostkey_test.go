package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

// An inline host key (TUNN_HOST_KEY) must boot a server with no key file on
// disk, presenting exactly the supplied key.
func TestHostKeyFromPEM(t *testing.T) {
	t.Parallel()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKeyPEM := pem.EncodeToMemory(block)
	want, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	s, err := New(Config{RoomsDir: dir, HostKeyPEM: hostKeyPEM, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.SSH.HostSigners) != 1 {
		t.Fatalf("HostSigners = %d; want 1", len(s.SSH.HostSigners))
	}
	got := s.SSH.HostSigners[0].PublicKey()
	if !bytes.Equal(got.Marshal(), want.PublicKey().Marshal()) {
		t.Fatalf("host key = %s; want %s", gossh.FingerprintSHA256(got), gossh.FingerprintSHA256(want.PublicKey()))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "host_ed25519") {
			t.Fatalf("inline key wrote a key file: %s", e.Name())
		}
	}
}

// A path and inline text are two sources for one identity: refuse rather than
// pick one silently.
func TestHostKeyBothSourcesRejected(t *testing.T) {
	t.Parallel()
	_, err := New(Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		HostKeyPEM:  []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"),
		Public:      "tunn.sh",
	})
	if err == nil || !strings.Contains(err.Error(), "HostKeyPath") {
		t.Fatalf("HostKeyPath + HostKeyPEM: err = %v; want an error naming the conflict", err)
	}
}
