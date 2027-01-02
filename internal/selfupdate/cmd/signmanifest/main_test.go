package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/server"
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

func TestUnsignedManifest(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	distDir := filepath.Join(tmp, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantSums := make(map[string]string, len(releaseClients))
	for _, rc := range releaseClients {
		p := filepath.Join(distDir, rc.filename)
		if err := os.WriteFile(p, []byte("unsigned-binary-"+rc.platform), 0o755); err != nil {
			t.Fatal(err)
		}
		sum, err := selfupdate.FileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		wantSums[rc.platform] = sum
	}

	outPath := filepath.Join(distDir, "manifest.json")
	before := time.Now().Unix()
	var stderr bytes.Buffer
	if err := run([]string{
		"--unsigned",
		"--dir", distDir,
		"--out", outPath,
	}, &stderr); err != nil {
		t.Fatalf("unsigned generation failed: %v (stderr=%s)", err, stderr.String())
	}
	after := time.Now().Unix()

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var m selfupdate.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal unsigned manifest: %v", err)
	}
	if m.V != selfupdate.ManifestVersion {
		t.Fatalf("manifest v = %d, want %d", m.V, selfupdate.ManifestVersion)
	}
	if m.ReleaseTS < before || m.ReleaseTS > after {
		t.Fatalf("manifest release_ts = %d, want in [%d, %d]", m.ReleaseTS, before, after)
	}
	if m.Sig != "" {
		t.Fatalf("manifest sig = %q, want empty", m.Sig)
	}
	if len(m.Clients) != len(releaseClients) {
		t.Fatalf("manifest clients count = %d, want %d", len(m.Clients), len(releaseClients))
	}
	for platform, want := range wantSums {
		if got := m.Clients[platform]; got != want {
			t.Errorf("clients[%s] = %q, want %q", platform, got, want)
		}
	}

	// Fail-closed: selfupdate.ParseAndVerifyManifest and signmanifest --verify
	// must both reject the unsigned manifest.
	priv, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("GenerateCompositeKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	pubAuthorized := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	pubPath := filepath.Join(tmp, "release.pub")
	if err := os.WriteFile(pubPath, []byte(pubAuthorized), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := selfupdate.ParseAndVerifyManifest(raw, selfupdate.DefaultReleasePubKeys); err == nil {
		t.Fatal("ParseAndVerifyManifest unexpectedly accepted unsigned manifest against DefaultReleasePubKeys")
	}
	if _, err := selfupdate.ParseAndVerifyManifest(raw, pubAuthorized); err == nil {
		t.Fatal("ParseAndVerifyManifest unexpectedly accepted unsigned manifest against ephemeral pubkey")
	}
	if err := run([]string{"--verify", outPath, "--dir", distDir}, &stderr); err == nil {
		t.Fatal("signmanifest --verify unexpectedly accepted unsigned manifest")
	}
	if err := run([]string{"--verify", outPath, "--dir", distDir, "--pubkeys", pubPath}, &stderr); err == nil {
		t.Fatal("signmanifest --verify --pubkeys unexpectedly accepted unsigned manifest")
	}

	// Server clientset (parseManifestJSON) must accept the unsigned manifest cleanly
	// in manifest-only mode (the Dockerfile deployment layout).
	manifestOnlyDir := filepath.Join(tmp, "clients-only")
	if err := os.MkdirAll(manifestOnlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestOnlyDir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := server.New(server.Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		ClientsDir:  manifestOnlyDir,
	})
	if err != nil {
		t.Fatalf("server.New with unsigned manifest.json failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for platform, want := range wantSums {
		if got, ok := s.Mesh.ClientSum(platform); !ok || got != want {
			t.Errorf("server ClientSum(%s) = (%q, %v), want (%q, true)", platform, got, ok, want)
		}
	}
}

func TestUnsignedManifestPartialAndErrors(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()

	// Subset of client binaries succeeds and includes only present binaries.
	partialDir := filepath.Join(tmp, "partial")
	if err := os.MkdirAll(partialDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tunn-linux-amd64", "tunn-darwin-arm64"} {
		if err := os.WriteFile(filepath.Join(partialDir, name), []byte("stub-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	partialOut := filepath.Join(partialDir, "manifest.json")
	var stderr bytes.Buffer
	if err := run([]string{
		"--unsigned",
		"--release-ts", "1767150000",
		"--dir", partialDir,
		"--out", partialOut,
	}, &stderr); err != nil {
		t.Fatalf("unsigned partial generation failed: %v", err)
	}
	raw, err := os.ReadFile(partialOut)
	if err != nil {
		t.Fatal(err)
	}
	var m selfupdate.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.V != selfupdate.ManifestVersion || m.ReleaseTS != 1767150000 || m.Sig != "" || len(m.Clients) != 2 {
		t.Fatalf("unexpected partial manifest: %+v", m)
	}
	if _, ok := m.Clients["linux/amd64"]; !ok {
		t.Fatal("missing linux/amd64 in partial manifest")
	}
	if _, ok := m.Clients["darwin/arm64"]; !ok {
		t.Fatal("missing darwin/arm64 in partial manifest")
	}

	// Empty directory (no client binaries) fails.
	emptyDir := filepath.Join(tmp, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{
		"--unsigned",
		"--dir", emptyDir,
		"--out", filepath.Join(emptyDir, "manifest.json"),
	}, &stderr); err == nil {
		t.Fatal("expected error for --unsigned on directory with no client binaries")
	}

	// Mutual exclusion and invalid flag combinations must exit with an error.
	cases := []struct {
		name string
		args []string
	}{
		{
			name: "unsigned_with_key",
			args: []string{"--unsigned", "--key", "/tmp/k", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_with_empty_key",
			args: []string{"--unsigned", "--key=", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_with_verify",
			args: []string{"--unsigned", "--verify", partialOut, "--dir", partialDir},
		},
		{
			name: "unsigned_with_empty_verify",
			args: []string{"--unsigned", "--verify=", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_with_pubkeys",
			args: []string{"--unsigned", "--pubkeys", "/tmp/p", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_with_zero_release_ts",
			args: []string{"--unsigned", "--release-ts", "0", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_with_negative_release_ts",
			args: []string{"--unsigned", "--release-ts", "-1", "--dir", partialDir, "--out", partialOut},
		},
		{
			name: "unsigned_missing_dir",
			args: []string{"--unsigned", "--out", partialOut},
		},
		{
			name: "unsigned_missing_out",
			args: []string{"--unsigned", "--dir", partialDir},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var errBuf bytes.Buffer
			if err := run(tc.args, &errBuf); err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

func TestSignVerifyAndUnsignedUnifiedManifestWithExtensions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, rc := range releaseClients {
		if err := os.WriteFile(filepath.Join(dir, rc.filename), []byte("client-"+rc.platform), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"tunn-app-linux-amd64":       "app-linux",
		"tunn-app-windows-amd64.exe": "app-win",
		"tunn-my-ext-darwin-arm64":   "myext-darwin",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Unsigned unified manifest includes both clients and extensions.
	unsignedOut := filepath.Join(dir, "manifest-unsigned.json")
	var errBuf bytes.Buffer
	if err := run([]string{"--unsigned", "--release-ts", "1767350000", "--dir", dir, "--out", unsignedOut}, &errBuf); err != nil {
		t.Fatalf("signmanifest --unsigned: %v", err)
	}
	raw, err := os.ReadFile(unsignedOut)
	if err != nil {
		t.Fatal(err)
	}
	var um selfupdate.Manifest
	if err := json.Unmarshal(raw, &um); err != nil {
		t.Fatal(err)
	}
	if um.V != selfupdate.ManifestVersion || len(um.Clients) != len(releaseClients) || len(um.Extensions) != 2 {
		t.Fatalf("unsigned unified manifest = %+v", um)
	}
	if um.Extensions["app"]["linux/amd64"] == "" || um.Extensions["app"]["windows/amd64"] == "" || um.Extensions["my-ext"]["darwin/arm64"] == "" {
		t.Fatalf("unsigned unified manifest missing extension hashes: %+v", um.Extensions)
	}

	// Signed + verified unified manifest.
	keyPath, pubPath := writeTestSigningKey(t)
	signedOut := filepath.Join(dir, "manifest.json")
	if err := run([]string{"--key", keyPath, "--release-ts", "1767350001", "--dir", dir, "--out", signedOut}, &errBuf); err != nil {
		t.Fatalf("signmanifest sign: %v", err)
	}
	if err := run([]string{"--verify", signedOut, "--dir", dir, "--pubkeys", pubPath}, &errBuf); err != nil {
		t.Fatalf("signmanifest verify: %v", err)
	}

	// --ext flag must no longer exist.
	if err := run([]string{"--ext", "--dir", dir, "--out", signedOut}, &errBuf); err == nil {
		t.Fatal("expected --ext flag to be rejected")
	}

	// Adding an unlisted extension binary on disk must fail verify.
	extraPath := filepath.Join(dir, "tunn-extra-linux-amd64")
	if err := os.WriteFile(extraPath, []byte("extra-linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--verify", signedOut, "--dir", dir, "--pubkeys", pubPath}, &errBuf); err == nil {
		t.Fatal("expected verify failure when disk has unlisted extension binary")
	}
	if err := os.Remove(extraPath); err != nil {
		t.Fatal(err)
	}

	// Mutating an extension binary on disk must fail verify.
	if err := os.WriteFile(filepath.Join(dir, "tunn-app-linux-amd64"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--verify", signedOut, "--dir", dir, "--pubkeys", pubPath}, &errBuf); err == nil {
		t.Fatal("expected verify failure after tampering extension binary")
	}
}

func writeTestSigningKey(t *testing.T) (keyPath, pubPath string) {
	t.Helper()
	priv, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("GenerateCompositeKey: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test-ext-sign")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	tmp := t.TempDir()
	keyPath = filepath.Join(tmp, "release.key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pubPath = filepath.Join(tmp, "release.pub")
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	return keyPath, pubPath
}
