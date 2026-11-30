package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"tunn.sh/internal/updatesig"
)

// stageBinary writes a payload and a stand-in `ssh` that cats it, returning the
// ssh argv and a cache dir seeded with an existing $cache/tunn.
func stageBinary(t *testing.T, body []byte) ([]string, string, string) {
	t.Helper()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, body, 0o755); err != nil {
		t.Fatal(err)
	}
	ssh := writeSyncSSH(t, dir, "cat "+shQuote(payload))
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{ssh}, dir, bin
}

func withTrustedKeys(t *testing.T, pub *ed25519.PublicKey, version uint64) {
	t.Helper()
	savedKeys, savedVer := updatesig.TrustedPubKeys, updatesig.BuildVersion
	updatesig.TrustedPubKeys = ""
	if pub != nil {
		updatesig.TrustedPubKeys = base64.StdEncoding.EncodeToString(*pub)
	}
	updatesig.BuildVersion = strconv.FormatUint(version, 10)
	t.Cleanup(func() { updatesig.TrustedPubKeys, updatesig.BuildVersion = savedKeys, savedVer })
}

func testKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func signB64(t *testing.T, priv ed25519.PrivateKey, platform string, sha []byte, version uint64) string {
	t.Helper()
	sig, err := updatesig.Sign(priv, platform, shaOf(sha), version)
	if err != nil {
		t.Fatal(err)
	}
	return sig.Sig
}

// With trusted keys configured, an unsigned, badly-signed or downgraded update
// is refused and the existing $cache/tunn is left untouched.
func TestDownloadBinaryVerifiesSignature(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	body := []byte("#!/bin/sh\nexit 0\n")
	pub, priv := testKeypair(t)
	_, otherPriv := testKeypair(t)

	cases := []struct {
		name    string
		sig     string
		version uint64
		runVer  uint64
		wantErr bool
	}{
		{"valid signed update", signB64(t, priv, platform, body, 10), 10, 5, false},
		{"unsigned update", "", 10, 5, true},
		{"signature from an untrusted key", signB64(t, otherPriv, platform, body, 10), 10, 5, true},
		{"downgrade below the running version", signB64(t, priv, platform, body, 3), 3, 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTrustedKeys(t, &pub, tc.runVer)
			sshCmd, dir, bin := stageBinary(t, body)
			err := downloadBinary(context.Background(), sshCmd, "tunn.sh", platform, dir, shaOf(body), tc.version, tc.sig)
			if tc.wantErr && err == nil {
				t.Fatal("downloadBinary accepted an update it should reject")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadBinary = %v, want nil", err)
			}
			got, _ := os.ReadFile(bin)
			if tc.wantErr && string(got) != "OLD-CACHE-BINARY" {
				t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
			}
			if !tc.wantErr && string(got) != string(body) {
				t.Errorf("$cache/tunn = %q, want the downloaded payload", got)
			}
		})
	}
}

// The `tmp version` pre-flight check runs the real downloaded binary: a binary
// that exits non-zero, or is not executable at all, is rejected before the
// rename, leaving the existing $cache/tunn untouched.
func TestDownloadBinaryPreflight(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	withTrustedKeys(t, nil, 0) // unsigned: exercise the pre-flight in isolation
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"working binary", "#!/bin/sh\nexit 0\n", false},
		{"non-zero exit", "#!/bin/sh\nexit 1\n", true},
		{"unexecutable (not a program)", "this is not an executable\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sshCmd, dir, bin := stageBinary(t, []byte(tc.body))
			err := downloadBinary(context.Background(), sshCmd, "tunn.sh", platform, dir, shaOf([]byte(tc.body)), 0, "")
			if tc.wantErr && err == nil {
				t.Fatal("downloadBinary accepted a binary that fails the pre-flight check")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadBinary = %v, want nil", err)
			}
			got, _ := os.ReadFile(bin)
			if tc.wantErr && string(got) != "OLD-CACHE-BINARY" {
				t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
			}
			if !tc.wantErr && string(got) != tc.body {
				t.Errorf("$cache/tunn = %q, want the payload", got)
			}
		})
	}
}
