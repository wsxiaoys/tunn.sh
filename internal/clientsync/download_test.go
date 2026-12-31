package clientsync

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443/sshresolve"
)

// stageBinary starts an in-process SSH server that serves body for `download`,
// returning its dialFn, a cache dir seeded with an existing $cache/tunn, and
// the binary path.
func stageBinary(t *testing.T, body []byte) (sshresolve.RelayDialFunc, string, string) {
	t.Helper()
	dir := t.TempDir()
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		if strings.HasPrefix(cmd, "download ") {
			_, _ = stdout.Write(body)
			return 0
		}
		return 1
	})
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	return srv.dialFn(t), dir, bin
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
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX #!/bin/sh scripts; Windows preflight is exercised via selfupdate")
	}
	// Required when downloadURL is "": selfupdate.Download refuses stream
	// fallback while AllowedURLPrefix is non-empty.
	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})
	// Keep sequential: downloadBinary writes and directly execs a temp binary,
	// which can hit Linux ETXTBSY (golang/go#22315) under concurrent forks.
	platform := runtime.GOOS + "/" + runtime.GOARCH
	cases := []struct {
		name             string
		body             string
		wantErr          bool
		preflightTimeout time.Duration
	}{
		{"working binary", "#!/bin/sh\nexit 0\n", false, 0},
		{"non-zero exit", "#!/bin/sh\nexit 1\n", true, 0},
		{"not a program", "this is not an executable\n", true, 0},
		{"hangs past the deadline", "#!/bin/sh\nexec sleep 30\n", true, 250 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.preflightTimeout > 0 {
				orig := preflightCheck
				t.Cleanup(func() { preflightCheck = orig })
				preflightCheck = func(ctx context.Context, path string) error {
					pctx, cancel := context.WithTimeout(ctx, tc.preflightTimeout)
					defer cancel()
					return orig(pctx, path)
				}
			}
			dialFn, dir, bin := stageBinary(t, []byte(tc.body))
			opts := syncRelayDialOptions("tunn.sh", dir, []string{"ssh"})
			err := downloadBinary(context.Background(), opts, dialFn, platform, dir, shaOf([]byte(tc.body)), "", nil)
			if tc.wantErr {
				if err == nil {
					t.Fatal("downloadBinary accepted a binary that fails the pre-flight check")
				}
				if !strings.Contains(err.Error(), "pre-flight check failed") {
					t.Fatalf("downloadBinary err = %v, want pre-flight check failure", err)
				}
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

func TestDownloadBinaryHTTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX #!/bin/sh scripts")
	}
	body := []byte("#!/bin/sh\nexit 0\n")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer ts.Close()

	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ts.URL + "/"
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A failing dialFn proves downloadBinary uses HTTP when downloadURL is set.
	failDial := func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
		t.Fatal("dialRelay must not be called when downloadURL is set")
		return nil, false, nil
	}
	opts := syncRelayDialOptions("tunn.sh", dir, []string{"/nonexistent-ssh"})
	if err := downloadBinary(context.Background(), opts, failDial, runtime.GOOS+"/"+runtime.GOARCH, dir, shaOf(body), ts.URL+"/tunn", nil); err != nil {
		t.Fatalf("downloadBinary(HTTP) = %v, want nil", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("$cache/tunn = %q, want %q", got, body)
	}
}
