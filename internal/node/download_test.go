package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"tunn.sh/internal/updatesig"
)

// stageDownload writes a payload and a stand-in `ssh` that cats it to stdout,
// returning a Config whose CacheDir is seeded with an existing $cache/tunn so a
// test can prove a rejected update leaves it untouched.
func stageDownload(t *testing.T, body string) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\ncat "+shQuote(payload)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Config{Server: "tunn.sh", SSH: []string{ssh}, CacheDir: dir}, bin
}

// withTrustedKeys pins the embedded trust anchor for a test and restores it.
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

// shaOf is the hex sha256 of a payload's bytes.
func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// signB64 signs a claim the way a release does and returns the base64 sig.
func signB64(t *testing.T, priv ed25519.PrivateKey, platform, sha string, version uint64) string {
	t.Helper()
	sig, err := updatesig.Sign(priv, platform, sha, version)
	if err != nil {
		t.Fatal(err)
	}
	return sig.Sig
}

// With trusted keys configured, an unsigned, badly-signed or downgraded update
// is refused and the existing $cache/tunn is left untouched.
func TestDownloadSelfVerifiesSignature(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	body := "#!/bin/sh\nexit 0\n"
	pub, priv := testKeypair(t)
	_, otherPriv := testKeypair(t)
	sha := shaOf(body)

	cases := []struct {
		name    string
		sig     string
		version uint64
		runVer  uint64
		wantErr bool
	}{
		{"valid signed update", signB64(t, priv, platform, sha, 10), 10, 5, false},
		{"unsigned update", "", 10, 5, true},
		{"signature from an untrusted key", signB64(t, otherPriv, platform, sha, 10), 10, 5, true},
		{"signature over a different sha", signB64(t, priv, platform, shaOf("other"), 10), 10, 5, true},
		{"downgrade below the running version", signB64(t, priv, platform, sha, 3), 3, 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTrustedKeys(t, &pub, tc.runVer)
			cfg, bin := stageDownload(t, body)
			err := downloadSelf(context.Background(), cfg, sha, tc.version, tc.sig)
			if tc.wantErr && err == nil {
				t.Fatal("downloadSelf accepted an update it should reject")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadSelf = %v, want nil", err)
			}
			got, readErr := os.ReadFile(bin)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.wantErr {
				if string(got) != "OLD-CACHE-BINARY" {
					t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
				}
				assertNoTempLeft(t, cfg.CacheDir)
			} else if string(got) != body {
				t.Errorf("$cache/tunn = %q, want the downloaded payload", got)
			}
		})
	}
}

// With no trusted keys (dev/local), an unsigned update still applies — the
// pre-flight check alone gates it.
func TestDownloadSelfUnsignedDevBuild(t *testing.T) {
	withTrustedKeys(t, nil, 0)
	body := "#!/bin/sh\nexit 0\n"
	cfg, bin := stageDownload(t, body)
	if err := downloadSelf(context.Background(), cfg, shaOf(body), 0, ""); err != nil {
		t.Fatalf("downloadSelf(unsigned, no keys) = %v, want nil", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != body {
		t.Errorf("$cache/tunn = %q, want the payload", got)
	}
}

// The `tmp version` pre-flight check runs the real downloaded binary: a binary
// that exits non-zero, or is not executable at all, is rejected before the
// rename, leaving the existing $cache/tunn untouched. A working binary passes.
func TestDownloadSelfPreflight(t *testing.T) {
	withTrustedKeys(t, nil, 0) // unsigned; exercise the pre-flight in isolation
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
			cfg, bin := stageDownload(t, tc.body)
			err := downloadSelf(context.Background(), cfg, shaOf(tc.body), 0, "")
			if tc.wantErr && err == nil {
				t.Fatal("downloadSelf accepted a binary that fails the pre-flight check")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadSelf = %v, want nil", err)
			}
			got, _ := os.ReadFile(bin)
			if tc.wantErr {
				if string(got) != "OLD-CACHE-BINARY" {
					t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
				}
				assertNoTempLeft(t, cfg.CacheDir)
			} else if string(got) != tc.body {
				t.Errorf("$cache/tunn = %q, want the payload", got)
			}
		})
	}
}

// The pre-flight seam lets a test stage a non-runnable binary when only the
// other guards are under test.
func TestPreflightCheckSeam(t *testing.T) {
	saved := preflightCheck
	t.Cleanup(func() { preflightCheck = saved })
	called := false
	preflightCheck = func(context.Context, string) error { called = true; return nil }
	cfg, _ := stageDownload(t, "not runnable\n")
	if err := downloadSelf(context.Background(), cfg, shaOf("not runnable\n"), 0, ""); err != nil {
		t.Fatalf("downloadSelf with a pre-flight seam = %v, want nil", err)
	}
	if !called {
		t.Error("downloadSelf did not invoke the pre-flight seam")
	}
}

func assertNoTempLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "tunn.dl.") {
			t.Errorf("a rejected download left a temp file behind: %s", e.Name())
		}
	}
}
