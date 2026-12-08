package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if err := os.WriteFile(ssh, []byte("cat "+shQuote(payload)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Config{Server: "tunn.sh", SSH: []string{"/bin/sh", ssh}, CacheDir: dir}, bin
}

// shaOf is the hex sha256 of a payload's bytes.
func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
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

// The `tmp version` pre-flight check runs the real downloaded binary: a binary
// that exits non-zero, is not executable at all, or hangs past the deadline is
// rejected before the rename, leaving the existing $cache/tunn untouched. A
// working binary passes.
func TestDownloadSelfPreflight(t *testing.T) {
	// Keep sequential: selfupdate.Download writes and directly execs a fresh
	// temp binary, which can hit Linux ETXTBSY (golang/go#22315) if a sibling
	// parallel test forks concurrently while the file is open for writing.
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"working binary", "#!/bin/sh\nexit 0\n", false},
		{"non-zero exit", "#!/bin/sh\nexit 1\n", true},
		{"not a program", "this is not an executable\n", true},
		{"hangs past the deadline", "#!/bin/sh\nexec sleep 30\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, bin := stageDownload(t, tc.body)
			err := downloadSelf(context.Background(), cfg, shaOf(tc.body))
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

