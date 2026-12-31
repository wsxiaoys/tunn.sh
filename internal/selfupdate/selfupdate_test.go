package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/flock"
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

func withAllowedURLPrefix(t *testing.T, prefix string) {
	t.Helper()
	old := AllowedURLPrefix
	AllowedURLPrefix = prefix
	t.Cleanup(func() { AllowedURLPrefix = old })
}

func withReleasePubKeys(t *testing.T, keys string) {
	t.Helper()
	old := ReleasePubKeys
	ReleasePubKeys = keys
	t.Cleanup(func() { ReleasePubKeys = old })
}

func TestDownloadRemovesTempOnReplaceFailure(t *testing.T) {
	// Keep sequential: Download writes and directly execs a temp binary (ETXTBSY).
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/cat and #!/bin/sh preflight payload")
	}
	withAllowedURLPrefix(t, "")
	withReleasePubKeys(t, "")
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\nexit 0\n")

	err := Download(context.Background(), DownloadConfig{
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		},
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
	withAllowedURLPrefix(t, "")
	withReleasePubKeys(t, "")
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\nexit 0\n")

	// Checksum mismatch removes temp file, leaves OLD untouched, and includes got/want prefixes.
	gotSHA := shaOf(payload)
	err := Download(context.Background(), DownloadConfig{
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		},
		CacheDir: dir,
		WantSHA:  "deadbeef",
	})
	if err == nil {
		t.Fatal("Download accepted mismatched checksum")
	}
	for _, wantSub := range []string{
		"checksum mismatch for tunn client",
		"got " + gotSHA[:12] + "…",
		"want deadbeef…",
	} {
		if !strings.Contains(err.Error(), wantSub) {
			t.Errorf("Download mismatch err = %q, want substring %q", err.Error(), wantSub)
		}
	}
	assertNoTempLeft(t, dir)
	if got, _ := os.ReadFile(bin); string(got) != "OLD" {
		t.Errorf("bin = %q, want OLD", got)
	}

	// Matching checksum replaces bin.
	if err := Download(context.Background(), DownloadConfig{
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		},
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
	withAllowedURLPrefix(t, "")
	withReleasePubKeys(t, "")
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
	if err := Download(context.Background(), DownloadConfig{
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		},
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
	withAllowedURLPrefix(t, "")
	withReleasePubKeys(t, "")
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
		badWant := strings.Repeat("0", 64)
		err := Download(context.Background(), DownloadConfig{
			URL:      srv.URL + "/ok",
			CacheDir: dir,
			WantSHA:  badWant,
		})
		if err == nil {
			t.Fatal("Download(mismatch) err = nil, want checksum mismatch")
		}
		for _, wantSub := range []string{
			"checksum mismatch for tunn client",
			"got " + wantSHA[:12] + "…",
			"want " + badWant[:12] + "…",
		} {
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("Download(mismatch) err = %q, want substring %q", err.Error(), wantSub)
			}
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

func TestDefaultAllowedURLPrefix(t *testing.T) {
	if AllowedURLPrefix != DefaultAllowedURLPrefix {
		t.Fatalf("AllowedURLPrefix = %q, want %q", AllowedURLPrefix, DefaultAllowedURLPrefix)
	}
	if DefaultAllowedURLPrefix != "https://github.com/wsxiaoys/tunn.sh/releases/download/" {
		t.Fatalf("DefaultAllowedURLPrefix = %q, unexpected value", DefaultAllowedURLPrefix)
	}
}

func TestValidateDownloadURL(t *testing.T) {
	t.Parallel()
	prefix := DefaultAllowedURLPrefix

	valid := []string{
		prefix + "v1.2.3/tunn-linux-amd64",
		prefix + "prod/tunn-darwin-arm64",
		prefix + "v0.1.0-rc1/tunn-windows-amd64.exe",
		"HTTPS://GITHUB.COM/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64",
	}
	for _, u := range valid {
		if err := ValidateDownloadURL(u, prefix); err != nil {
			t.Errorf("ValidateDownloadURL(%q) = %v, want nil", u, err)
		}
	}

	invalid := []struct {
		name string
		url  string
	}{
		{"empty", ""},
		{"file_scheme", "file:///etc/passwd"},
		{"http_downgrade", "http://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"untrusted_host", "https://evil.example.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"spoofed_host", "https://github.com.evil.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"other_github_repo", "https://github.com/evil/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"userinfo", "https://user@github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"userinfo_host_trick", "https://github.com@evil.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"query_string", prefix + "prod/tunn-linux-amd64?foo=bar"},
		{"empty_query", prefix + "prod/tunn-linux-amd64?"},
		{"fragment", prefix + "prod/tunn-linux-amd64#frag"},
		{"bare_fragment", prefix + "prod/tunn-linux-amd64#"},
		{"prefix_only", prefix},
		{"prefix_without_trailing_slash", strings.TrimSuffix(prefix, "/")},
		{"dot_segment_only", prefix + "."},
		{"dot_segment_nested", prefix + "./tunn-linux-amd64"},
		{"dot_segment_mid", prefix + "prod/./tunn-linux-amd64"},
		{"empty_segment_root", prefix + "/"},
		{"empty_segment_double_slash", prefix + "prod//tunn-linux-amd64"},
		{"trailing_slash_dir", prefix + "prod/"},
		{"explicit_port_mismatch", "https://github.com:443/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"},
		{"space_in_path", prefix + "prod/tunn linux"},
		{"control_char", prefix + "prod/tunn\n"},
		{"dotdot_traversal", prefix + "../../../evil/repo/releases/download/v1/tunn"},
		{"dotdot_trailing", prefix + "prod/.."},
		{"encoded_dotdot_lower", prefix + "%2e%2e/evil/tunn"},
		{"encoded_dotdot_upper", prefix + "%2E%2E/evil/tunn"},
		{"encoded_slash_lower", prefix + "prod%2fevil"},
		{"encoded_slash_upper", prefix + "prod%2Fevil"},
		{"encoded_backslash_lower", prefix + "prod%5cevil"},
		{"encoded_backslash_upper", prefix + "prod%5Cevil"},
		{"raw_backslash", prefix + `prod\evil`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateDownloadURL(tc.url, prefix); err == nil {
				t.Errorf("ValidateDownloadURL(%q) = nil, want error", tc.url)
			}
		})
	}

	t.Run("prefix_without_trailing_slash_boundary", func(t *testing.T) {
		noSlash := "https://releases.example.com/bin"
		if err := ValidateDownloadURL("https://releases.example.com/bin/tunn", noSlash); err != nil {
			t.Errorf("ValidateDownloadURL valid under no-slash prefix: %v", err)
		}
		if err := ValidateDownloadURL("https://releases.example.com/bin-evil/tunn", noSlash); err == nil {
			t.Error("ValidateDownloadURL accepted sibling path bin-evil under no-slash prefix")
		}
	})

	t.Run("whitespace_prefix_fails_closed", func(t *testing.T) {
		if err := ValidateDownloadURL(prefix+"prod/tunn-linux-amd64", "   "); err == nil {
			t.Error("ValidateDownloadURL with whitespace-only prefix = nil, want error")
		}
	})
}

func TestDownloadRefusesUntrustedAndFallbackWhenPinned(t *testing.T) {
	// Ensure AllowedURLPrefix is at its pinned default.
	if AllowedURLPrefix != DefaultAllowedURLPrefix {
		t.Fatalf("AllowedURLPrefix = %q, want %q", AllowedURLPrefix, DefaultAllowedURLPrefix)
	}

	var httpHits int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits++
		_, _ = w.Write([]byte("evil"))
	}))
	defer ts.Close()

	var preflightCalls int
	preflight := func(context.Context, string) error {
		preflightCalls++
		return nil
	}

	cases := []struct {
		name string
		cfg  DownloadConfig
	}{
		{
			name: "untrusted_http_server",
			cfg: DownloadConfig{
				URL:       ts.URL + "/tunn-linux-amd64",
				WantSHA:   shaOf([]byte("evil")),
				Preflight: preflight,
			},
		},
		{
			name: "spoofed_host",
			cfg: DownloadConfig{
				URL:       "https://github.com.evil.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64",
				WantSHA:   shaOf([]byte("evil")),
				Preflight: preflight,
			},
		},
		{
			name: "other_github_repo",
			cfg: DownloadConfig{
				URL:       "https://github.com/evil/tunn.sh/releases/download/prod/tunn-linux-amd64",
				WantSHA:   shaOf([]byte("evil")),
				Preflight: preflight,
			},
		},
		{
			name: "http_downgrade",
			cfg: DownloadConfig{
				URL:       "http://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64",
				WantSHA:   shaOf([]byte("evil")),
				Preflight: preflight,
			},
		},
		{
			name: "path_traversal",
			cfg: DownloadConfig{
				URL:       DefaultAllowedURLPrefix + "../../../evil/tunn.sh/releases/download/v1/tunn",
				WantSHA:   shaOf([]byte("evil")),
				Preflight: preflight,
			},
		},
		{
			name: "stream_fallback_refused",
			cfg: DownloadConfig{
				DownloadStream: func(context.Context) (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader("should-not-run\n")), nil
				},
				WantSHA:   shaOf([]byte("should-not-run\n")),
				Preflight: preflight,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := tc.cfg
			cfg.CacheDir = dir
			if err := Download(context.Background(), cfg); err == nil {
				t.Fatalf("Download(%s) = nil, want error", tc.name)
			}
			assertNoTempLeft(t, dir)
		})
	}
	if httpHits != 0 {
		t.Errorf("untrusted HTTP server received %d requests, want 0", httpHits)
	}
	if preflightCalls != 0 {
		t.Errorf("Preflight ran %d times on rejected downloads, want 0", preflightCalls)
	}
}

func TestReplaceFileSamePIDUniqueBackupNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, BinaryName())
	if err := os.WriteFile(dst, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}

	var backups []string
	var mu sync.Mutex
	busyErr := syscall.EPERM
	rename := func(oldpath, newpath string) error {
		if oldpath != dst && newpath == dst {
			if _, err := os.Stat(dst); err == nil {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: busyErr}
			}
		}
		if oldpath == dst && strings.HasPrefix(filepath.Base(newpath), BinaryName()+".old.") {
			mu.Lock()
			backups = append(backups, newpath)
			mu.Unlock()
		}
		return os.Rename(oldpath, newpath)
	}

	// Two consecutive same-PID fallback swaps must generate distinct
	// <dst>.old.<pid>.<hex> backup names.
	for i, body := range []string{"v2", "v3"} {
		src := filepath.Join(dir, "tunn.dl."+strconv.Itoa(i))
		if err := os.WriteFile(src, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ReplaceFileWith(src, dst, rename); err != nil {
			t.Fatalf("swap %d failed: %v", i, err)
		}
	}
	if len(backups) != 2 {
		t.Fatalf("recorded %d backups, want 2: %v", len(backups), backups)
	}
	if backups[0] == backups[1] {
		t.Fatalf("same-PID replacements collided on backup name %q", backups[0])
	}
	wantPrefix := dst + ".old." + strconv.Itoa(os.Getpid()) + "."
	for _, b := range backups {
		if !strings.HasPrefix(b, wantPrefix) || len(b) <= len(wantPrefix) {
			t.Errorf("backup %q does not match %q<hex>", b, wantPrefix)
		}
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "v3" {
		t.Fatalf("final dst = %q (err=%v), want v3", got, err)
	}
}

func TestReplaceFileConcurrentLockProtectsRollbackBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, BinaryName())
	if err := os.WriteFile(dst, []byte("v1-orig"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcA := filepath.Join(dir, "tunn.dl.a")
	srcB := filepath.Join(dir, "tunn.dl.b")
	if err := os.WriteFile(srcA, []byte("v2-fail"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcB, []byte("v2-ok"), 0o755); err != nil {
		t.Fatal(err)
	}

	movedAside := make(chan string, 1)
	releaseA := make(chan struct{})
	renameA := func(oldpath, newpath string) error {
		if oldpath == srcA && newpath == dst {
			if _, err := os.Stat(dst); err == nil {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
			}
			// Wait while holding .update.lock with active rollback backup on disk,
			// then fail so ReplaceFileWith must roll back bak -> dst.
			<-releaseA
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
		}
		if oldpath == dst && strings.HasPrefix(filepath.Base(newpath), BinaryName()+".old.") {
			if err := os.Rename(oldpath, newpath); err != nil {
				return err
			}
			movedAside <- newpath
			return nil
		}
		return os.Rename(oldpath, newpath)
	}

	errA := make(chan error, 1)
	go func() {
		errA <- ReplaceFileWith(srcA, dst, renameA)
	}()

	bakPath := <-movedAside

	// While Worker A holds .update.lock mid-swap, CleanupStaleBackups must NOT
	// delete Worker A's active rollback backup.
	CleanupStaleBackups(dir)
	if _, err := os.Stat(bakPath); err != nil {
		t.Fatalf("CleanupStaleBackups deleted active rollback backup %s mid-swap: %v", bakPath, err)
	}

	// Start concurrent Worker B: it must block on .update.lock until Worker A
	// finishes rolling back dst and releases the lock.
	bEntered := make(chan struct{}, 1)
	errB := make(chan error, 1)
	go func() {
		errB <- ReplaceFileWith(srcB, dst, func(oldpath, newpath string) error {
			select {
			case bEntered <- struct{}{}:
			default:
			}
			return os.Rename(oldpath, newpath)
		})
	}()

	select {
	case <-bEntered:
		t.Fatal("Worker B entered rename while Worker A still held .update.lock")
	case <-time.After(50 * time.Millisecond):
	}

	// Release Worker A: it fails srcA->dst and restores bakPath->dst cleanly.
	close(releaseA)
	if err := <-errA; !errors.Is(err, syscall.EPERM) {
		t.Fatalf("Worker A err = %v, want EPERM", err)
	}
	if err := <-errB; err != nil {
		t.Fatalf("Worker B err = %v, want nil", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "v2-ok" {
		t.Fatalf("final dst = %q (err=%v), want v2-ok", got, err)
	}
}

func TestCleanupStaleBackups(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, BinaryName())
	keep := filepath.Join(dir, "unrelated.dat")
	stale1 := dst + ".old"
	stale2 := dst + ".old.12345.aabbccddeeff"
	for _, f := range []string{dst, keep, stale1, stale2} {
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// While .update.lock is held, CleanupStaleBackups skips without blocking.
	guard, err := flock.Lock(updateLockPath(dst), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	CleanupStaleBackups(dir)
	for _, f := range []string{stale1, stale2} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("CleanupStaleBackups deleted %s while .update.lock was held", f)
		}
	}
	_ = guard.Release()

	// Once unlocked, CleanupStaleBackups deletes stale backups and keeps live files.
	CleanupStaleBackups(dir)
	for _, f := range []string{stale1, stale2} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("stale backup %s remained after CleanupStaleBackups: %v", f, err)
		}
	}
	for _, f := range []string{dst, keep} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("live file %s was unexpectedly removed: %v", f, err)
		}
	}
}

func TestDownloadStream(t *testing.T) {
	oldPrefix := AllowedURLPrefix
	AllowedURLPrefix = ""
	t.Cleanup(func() { AllowedURLPrefix = oldPrefix })

	t.Run("success_replaces_binary", func(t *testing.T) {
		withReleasePubKeys(t, "")
		dir := t.TempDir()
		dst := filepath.Join(dir, BinaryName())
		if err := os.WriteFile(dst, []byte("OLD"), 0o755); err != nil {
			t.Fatal(err)
		}
		body := []byte("NEW-INPROCESS-BINARY")
		sum := sha256.Sum256(body)
		wantSHA := hex.EncodeToString(sum[:])

		err := Download(context.Background(), DownloadConfig{
			CacheDir: dir,
			WantSHA:  wantSHA,
			DownloadStream: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			},
			Preflight: func(context.Context, string) error { return nil },
		})
		if err != nil {
			t.Fatalf("Download(DownloadStream) = %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("dst = %q (err=%v), want %q", got, err, body)
		}
	})

	t.Run("close_error_aborts_and_preserves_old_binary", func(t *testing.T) {
		withReleasePubKeys(t, "")
		dir := t.TempDir()
		dst := filepath.Join(dir, BinaryName())
		if err := os.WriteFile(dst, []byte("OLD"), 0o755); err != nil {
			t.Fatal(err)
		}
		body := []byte("PARTIAL")
		sum := sha256.Sum256(body)
		wantSHA := hex.EncodeToString(sum[:])

		err := Download(context.Background(), DownloadConfig{
			CacheDir: dir,
			WantSHA:  wantSHA,
			DownloadStream: func(context.Context) (io.ReadCloser, error) {
				return &errCloseReader{r: bytes.NewReader(body), err: errors.New("remote exit 1")}, nil
			},
			Preflight: func(context.Context, string) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "remote exit 1") {
			t.Fatalf("err = %v, want remote exit 1", err)
		}
		got, _ := os.ReadFile(dst)
		if string(got) != "OLD" {
			t.Fatalf("dst = %q, want OLD untouched", got)
		}
	})

	t.Run("allowed_prefix_refuses_download_stream_without_url", func(t *testing.T) {
		AllowedURLPrefix = DefaultAllowedURLPrefix
		t.Cleanup(func() { AllowedURLPrefix = "" })
		err := Download(context.Background(), DownloadConfig{
			CacheDir: t.TempDir(),
			WantSHA:  "deadbeef",
			DownloadStream: func(context.Context) (io.ReadCloser, error) {
				t.Fatal("DownloadStream must not be called when AllowedURLPrefix requires URL")
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "refusing download without URL") {
			t.Fatalf("err = %v, want refusing download without URL", err)
		}
	})

	t.Run("release_pubkeys_refuses_download_stream_without_url", func(t *testing.T) {
		withReleasePubKeys(t, DefaultReleasePubKeys)
		err := Download(context.Background(), DownloadConfig{
			CacheDir: t.TempDir(),
			WantSHA:  "deadbeef",
			DownloadStream: func(context.Context) (io.ReadCloser, error) {
				t.Fatal("DownloadStream must not be called when ReleasePubKeys requires manifest verification")
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "refusing unsigned download") {
			t.Fatalf("err = %v, want refusing unsigned download", err)
		}
	})
}

type errCloseReader struct {
	r   io.Reader
	err error
}

func (e *errCloseReader) Read(p []byte) (int, error) { return e.r.Read(p) }
func (e *errCloseReader) Close() error               { return e.err }
