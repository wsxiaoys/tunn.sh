package dial

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// stageBinary writes a payload and a stand-in `ssh` that cats it, returning the
// ssh argv, a cache dir seeded with an existing $cache/tunn, and the binary path.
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
func TestDownloadBinaryPreflight(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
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
			sshCmd, dir, bin := stageBinary(t, []byte(tc.body))
			err := downloadBinary(context.Background(), sshCmd, "tunn.sh", platform, dir, shaOf([]byte(tc.body)))
			if tc.wantErr && err == nil {
				t.Fatal("downloadBinary accepted a binary that fails the pre-flight check")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadBinary = %v, want nil", err)
			}
			got, _ := os.ReadFile(bin)
			if tc.wantErr {
				if string(got) != "OLD-CACHE-BINARY" {
					t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
				}
				assertNoTempLeft(t, dir)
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
	sshCmd, dir, _ := stageBinary(t, []byte("not runnable\n"))
	platform := runtime.GOOS + "/" + runtime.GOARCH
	if err := downloadBinary(context.Background(), sshCmd, "tunn.sh", platform, dir, shaOf([]byte("not runnable\n"))); err != nil {
		t.Fatalf("downloadBinary with a pre-flight seam = %v, want nil", err)
	}
	if !called {
		t.Error("downloadBinary did not invoke the pre-flight seam")
	}
}
