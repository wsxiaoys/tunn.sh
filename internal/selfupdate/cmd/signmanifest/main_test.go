package main

import (
	"bytes"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestSignAndVerifyRoundTrip(t *testing.T) {
	t.Parallel()

	priv, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("GenerateCompositeKey: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test-release-sign")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}

	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "release.key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(tmp, "release.pub")
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}

	distDir := filepath.Join(tmp, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rc := range releaseClients {
		if err := os.WriteFile(filepath.Join(distDir, rc.filename), []byte("binary-"+rc.platform), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	outPath := filepath.Join(distDir, "manifest.json")
	var stderr bytes.Buffer
	if err := run([]string{
		"--key", keyPath,
		"--release-ts", "1767150000",
		"--dir", distDir,
		"--out", outPath,
	}, &stderr); err != nil {
		t.Fatalf("sign failed: %v (stderr=%s)", err, stderr.String())
	}

	// Verify with matching pubkey + on-disk binaries succeeds.
	if err := run([]string{
		"--verify", outPath,
		"--dir", distDir,
		"--pubkeys", pubPath,
	}, &stderr); err != nil {
		t.Fatalf("verify failed: %v", err)
	}

	// Verify against DefaultReleasePubKeys fails for ephemeral key.
	if err := run([]string{
		"--verify", outPath,
		"--dir", distDir,
	}, &stderr); err == nil {
		t.Fatal("verify unexpectedly passed against DefaultReleasePubKeys with ephemeral key")
	}

	// Mutating a binary on disk causes --verify --dir to fail.
	if err := os.WriteFile(filepath.Join(distDir, "tunn-darwin-arm64"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{
		"--verify", outPath,
		"--dir", distDir,
		"--pubkeys", pubPath,
	}, &stderr); err == nil {
		t.Fatal("verify unexpectedly passed after tampering with tunn-darwin-arm64")
	}

	// Missing binary causes signing to fail.
	if err := os.Remove(filepath.Join(distDir, "tunn-windows-arm64.exe")); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{
		"--key", keyPath,
		"--release-ts", "1767150000",
		"--dir", distDir,
		"--out", outPath,
	}, &stderr); err == nil {
		t.Fatal("sign unexpectedly succeeded with missing client binary")
	}
}
