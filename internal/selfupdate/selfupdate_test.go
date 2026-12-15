package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func shaOf(b []byte) string {
	h := sha256.Sum256(b)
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
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestEligible(t *testing.T) {
	t.Setenv("TUNN_SYNC", "1")
	cache := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(cache); err == nil {
		cache = resolved
	}
	bin := filepath.Join(cache, BinaryName())
	if err := os.WriteFile(bin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	if Eligible(cache, func() (string, error) { return filepath.Join(cache, "other"), nil }) {
		t.Error("binary outside <cache>/tunn must not be eligible")
	}
	if !Eligible(cache, func() (string, error) { return bin, nil }) {
		t.Error("<cache>/tunn real file must be eligible")
	}
	if Eligible(cache, func() (string, error) { return "", errors.New("boom") }) {
		t.Error("execPath error must not be eligible")
	}

	t.Setenv("TUNN_SYNC", "0")
	if Eligible(cache, func() (string, error) { return bin, nil }) {
		t.Error("TUNN_SYNC=0 must disable eligibility")
	}
	t.Setenv("TUNN_SYNC", "")

	linkCache := t.TempDir()
	target := filepath.Join(linkCache, "real")
	if err := os.WriteFile(target, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkBin := filepath.Join(linkCache, BinaryName())
	if err := os.Symlink(target, linkBin); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if Eligible(linkCache, func() (string, error) { return linkBin, nil }) {
		t.Error("symlinked <cache>/tunn must not be eligible")
	}
}

func TestPreflight(t *testing.T) {
	// Keep sequential: writes and directly execs temp scripts, which can hit
	// Linux ETXTBSY (golang/go#22315) if a sibling parallel test forks concurrently.
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX #!/bin/sh scripts; Windows preflight is exercised via live tunn.exe")
	}
	dir := t.TempDir()
	okBin := filepath.Join(dir, "ok")
	if err := os.WriteFile(okBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Preflight(context.Background(), okBin); err != nil {
		t.Fatalf("Preflight(ok) = %v, want nil", err)
	}

	failBin := filepath.Join(dir, "fail")
	if err := os.WriteFile(failBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Preflight(context.Background(), failBin); err == nil {
		t.Error("Preflight(fail) = nil, want error")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Preflight(ctx, okBin); err == nil {
		t.Error("Preflight(cancelled) = nil, want error")
	}
}

func TestReplaceFileFallbackAndRestore(t *testing.T) {
	t.Parallel()
	fallbackErrs := []syscall.Errno{syscall.EPERM, syscall.EBUSY, syscall.ETXTBSY}
	if runtime.GOOS == "windows" {
		fallbackErrs = []syscall.Errno{syscall.EPERM, syscall.EACCES}
	}
	for _, fallbackErr := range fallbackErrs {
		t.Run("fallback on "+fallbackErr.Error(), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "tunn.dl.1234")
			dst := filepath.Join(dir, "tunn")
			if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
				t.Fatal(err)
			}

			var calls int
			rename := func(oldpath, newpath string) error {
				calls++
				if newpath == dst {
					if _, err := os.Stat(dst); err == nil {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fallbackErr}
					}
				}
				return os.Rename(oldpath, newpath)
			}

			if err := ReplaceFileWith(src, dst, rename); err != nil {
				t.Fatalf("ReplaceFileWith: %v", err)
			}
			if calls != 3 {
				t.Errorf("rename calls = %d, want 3", calls)
			}
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatalf("read dst: %v", err)
			}
			if string(got) != "new-binary" {
				t.Errorf("dst = %q, want %q", got, "new-binary")
			}
			if _, err := os.Stat(dst + ".old"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("dst.old left behind: %v", err)
			}
		})
	}

	t.Run("retry failure restores old binary", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "tunn.dl.4321")
		dst := filepath.Join(dir, "tunn")
		if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		rename := func(oldpath, newpath string) error {
			if oldpath == src {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
			}
			return os.Rename(oldpath, newpath)
		}

		err := ReplaceFileWith(src, dst, rename)
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("err = %v, want EPERM", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read dst: %v", err)
		}
		if string(got) != "old-binary" {
			t.Errorf("dst = %q, want %q", got, "old-binary")
		}
		if _, err := os.Stat(dst + ".old"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dst.old left behind: %v", err)
		}
	})

	t.Run("non-fallback error leaves dst untouched", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "tunn.dl.5678")
		dst := filepath.Join(dir, "tunn")
		if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		rename := func(string, string) error {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		}
		if err := ReplaceFileWith(src, dst, rename); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("err = %v, want EXDEV", err)
		}
		got, _ := os.ReadFile(dst)
		if string(got) != "old-binary" {
			t.Errorf("dst = %q, want %q", got, "old-binary")
		}
	})
}

func TestDownloadRemovesTempOnReplaceFailure(t *testing.T) {
	// Keep sequential: Download writes and directly execs a temp binary (ETXTBSY).
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/cat and #!/bin/sh preflight payload")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\nexit 0\n")
	payloadPath := filepath.Join(dir, "payload")
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	err := Download(context.Background(), DownloadConfig{
		Command:  []string{"/bin/cat", payloadPath},
		CacheDir: dir,
		WantSHA:  shaOf(payload),
		Replace: func(src, dst string) error {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EPERM}
		},
	})
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("Download err = %v, want EPERM", err)
	}
	assertNoTempLeft(t, dir)
	got, _ := os.ReadFile(bin)
	if string(got) != "OLD" {
		t.Errorf("bin = %q, want OLD untouched", got)
	}
}

func TestDownloadSuccessAndMismatch(t *testing.T) {
	// Keep sequential: Download writes and directly execs a temp binary (ETXTBSY).
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/cat and #!/bin/sh preflight payload")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\nexit 0\n")
	payloadPath := filepath.Join(dir, "payload")
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// Checksum mismatch removes temp file and leaves OLD untouched.
	if err := Download(context.Background(), DownloadConfig{
		Command:  []string{"/bin/cat", payloadPath},
		CacheDir: dir,
		WantSHA:  "deadbeef",
	}); err == nil {
		t.Fatal("Download accepted mismatched checksum")
	}
	assertNoTempLeft(t, dir)
	if got, _ := os.ReadFile(bin); string(got) != "OLD" {
		t.Errorf("bin = %q, want OLD", got)
	}

	// Matching checksum replaces bin.
	if err := Download(context.Background(), DownloadConfig{
		Command:  []string{"/bin/cat", payloadPath},
		CacheDir: dir,
		WantSHA:  shaOf(payload),
	}); err != nil {
		t.Fatalf("Download = %v, want nil", err)
	}
	assertNoTempLeft(t, dir)
	if got, _ := os.ReadFile(bin); string(got) != string(payload) {
		t.Errorf("bin = %q, want payload", got)
	}
}

func TestReplaceFileWithStaleOld(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "tunn.dl.9999")
	dst := filepath.Join(dir, "tunn")
	bak := dst + ".old"
	if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte("stale-old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate Windows-style rename that refuses to overwrite an existing target.
	rename := func(oldpath, newpath string) error {
		if _, err := os.Stat(newpath); err == nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
		}
		return os.Rename(oldpath, newpath)
	}
	if err := ReplaceFileWith(src, dst, rename); err != nil {
		t.Fatalf("ReplaceFileWith with stale .old: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Errorf("dst = %q, want %q", got, "new-binary")
	}
	if _, err := os.Stat(bak); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bak still exists: %v", err)
	}
}

func TestDownloadCleansStaleOld(t *testing.T) {
	// Keep sequential: Download writes and directly execs a temp binary (ETXTBSY).
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/cat and #!/bin/sh preflight payload")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, BinaryName())
	bak := bin + ".old"
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bak, []byte("STALE"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\nexit 0\n")
	payloadPath := filepath.Join(dir, "payload")
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Download(context.Background(), DownloadConfig{
		Command:  []string{"/bin/cat", payloadPath},
		CacheDir: dir,
		WantSHA:  shaOf(payload),
	}); err != nil {
		t.Fatalf("Download = %v, want nil", err)
	}
	if _, err := os.Stat(bak); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale %s was not cleaned up: %v", bak, err)
	}
}

func TestSameBinaryPath(t *testing.T) {
	t.Parallel()
	if !sameBinaryPath("windows", `c:\Users\Dev\.cache\tunn.sh\TUNN.EXE`, `C:\Users\dev\.cache\tunn.sh\tunn.exe`) {
		t.Error("windows paths differing only in drive/filename casing should match")
	}
	if sameBinaryPath("windows", `C:\Users\dev\.cache\tunn.sh\tunn.exe`, `C:\Users\dev\other\tunn.exe`) {
		t.Error("distinct windows paths must not match")
	}
	if sameBinaryPath("linux", "/home/dev/.cache/tunn.sh/tunn", "/home/dev/.cache/tunn.sh/TUNN") {
		t.Error("linux paths differing in casing must not match")
	}
	if !sameBinaryPath("linux", "/home/dev/.cache/tunn.sh//tunn", "/home/dev/.cache/tunn.sh/tunn") {
		t.Error("equivalent cleaned linux paths should match")
	}
}

func TestDownloadHTTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX #!/bin/sh preflight payload")
	}
	payload := []byte("#!/bin/sh\nexit 0\n")
	wantSHA := shaOf(payload)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write(payload)
		case "/redirect":
			http.Redirect(w, r, srv.URL+"/ok", http.StatusFound)
		case "/notfound":
			http.NotFound(w, r)
		case "/big":
			_, _ = w.Write(make([]byte, 2048))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. 200 OK + SHA-256 + preflight + replace.
	t.Run("ok", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, BinaryName())
		if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/ok",
			CacheDir: dir,
			WantSHA:  wantSHA,
		}); err != nil {
			t.Fatalf("Download(ok) = %v", err)
		}
		got, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(payload) {
			t.Errorf("bin = %q, want %q", got, payload)
		}
		assertNoTempLeft(t, dir)
	})

	// 2. 302 redirect followed.
	t.Run("redirect", func(t *testing.T) {
		dir := t.TempDir()
		if err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/redirect",
			CacheDir: dir,
			WantSHA:  wantSHA,
		}); err != nil {
			t.Fatalf("Download(redirect) = %v", err)
		}
		assertNoTempLeft(t, dir)
	})

	// 3. HTTPS -> HTTP downgrade rejected.
	t.Run("https_downgrade_rejected", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, srv.URL+"/ok", http.StatusFound)
		}))
		defer tlsSrv.Close()
		client := defaultHTTPClient()
		client.Transport = tlsSrv.Client().Transport
		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:        tlsSrv.URL + "/down",
			HTTPClient: client,
			CacheDir:   dir,
			WantSHA:    wantSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "downgrade") {
			t.Fatalf("Download(https->http) err = %v, want downgrade error", err)
		}
		assertNoTempLeft(t, dir)
	})

	// 4. Non-200 status fails.
	t.Run("non_200", func(t *testing.T) {
		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/notfound",
			CacheDir: dir,
			WantSHA:  wantSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("Download(404) err = %v, want 404 error", err)
		}
		assertNoTempLeft(t, dir)
	})

	// 5. Checksum mismatch fails and leaves existing binary untouched.
	t.Run("checksum_mismatch", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, BinaryName())
		if err := os.WriteFile(bin, []byte("KEEP"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/ok",
			CacheDir: dir,
			WantSHA:  strings.Repeat("0", 64),
		})
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("Download(mismatch) err = %v, want checksum mismatch", err)
		}
		if got, _ := os.ReadFile(bin); string(got) != "KEEP" {
			t.Errorf("bin = %q, want KEEP", got)
		}
		assertNoTempLeft(t, dir)
	})

	// 6. Oversize download rejected.
	t.Run("oversize", func(t *testing.T) {
		oldLimit := maxDownloadBytes
		maxDownloadBytes = 1024
		t.Cleanup(func() { maxDownloadBytes = oldLimit })

		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/big",
			CacheDir: dir,
			WantSHA:  wantSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("Download(big) err = %v, want exceeds error", err)
		}
		assertNoTempLeft(t, dir)
	})

	// 7. Context cancellation.
	t.Run("cancelled", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := Download(ctx, DownloadConfig{
			URL:      srv.URL + "/ok",
			CacheDir: dir,
			WantSHA:  wantSHA,
		})
		if err == nil {
			t.Fatal("Download(cancelled) = nil, want error")
		}
		assertNoTempLeft(t, dir)
	})

	// 8. Invalid URL scheme rejected.
	t.Run("invalid_url", func(t *testing.T) {
		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:      "file:///etc/passwd",
			CacheDir: dir,
			WantSHA:  wantSHA,
		})
		if err == nil {
			t.Fatal("Download(file://) = nil, want error")
		}
		assertNoTempLeft(t, dir)
	})
}
