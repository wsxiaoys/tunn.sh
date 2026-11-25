package node

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/webproto"
)

func testUploads(t *testing.T) (*uploads, string) {
	dir := t.TempDir()
	u := newUploads()
	u.dir = func() (string, error) { return dir, nil }
	u.now = func() time.Time { return time.Date(2026, 11, 26, 1, 2, 3, 0, time.UTC) }
	return u, dir
}

func TestUploadSaves(t *testing.T) {
	u, dir := testUploads(t)
	data := bytes.Repeat([]byte("x"), 40_000)
	if typ, _ := u.handle(webproto.FrameFileStart, webproto.EncodeFileStart(1, uint64(len(data)), "My Photo (1).JPG")); typ != 0 {
		t.Fatal("start should not answer")
	}
	for i := 0; i < len(data); i += webproto.MaxData - 4 {
		end := min(i+webproto.MaxData-4, len(data))
		if typ, _ := u.handle(webproto.FrameFileData, webproto.EncodeFileMsg(1, data[i:end])); typ != 0 {
			t.Fatal("data should not answer")
		}
	}
	typ, p := u.handle(webproto.FrameFileEnd, webproto.EncodeFileMsg(1, nil))
	id, path, _ := webproto.DecodeFileMsg(p)
	if typ != webproto.FrameFileDone || id != 1 {
		t.Fatalf("end: frame %d %q", typ, p)
	}
	if filepath.Dir(string(path)) != dir || !strings.HasPrefix(filepath.Base(string(path)), "20261126-010203-") ||
		!strings.HasSuffix(string(path), "-My_Photo__1_.JPG") {
		t.Fatalf("path %q", path)
	}
	got, err := os.ReadFile(string(path))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("saved %d bytes, %v", len(got), err)
	}
	if fi, _ := os.Stat(string(path)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestUploadRefuses(t *testing.T) {
	u, dir := testUploads(t)
	fail := func(typ byte, p []byte) string {
		t.Helper()
		rt, rp := u.handle(typ, p)
		if rt != webproto.FrameFileFail {
			t.Fatalf("want a failure, got frame %d", rt)
		}
		_, msg, _ := webproto.DecodeFileMsg(rp)
		return string(msg)
	}
	if m := fail(webproto.FrameFileStart, webproto.EncodeFileStart(1, webproto.MaxFile+1, "big")); !strings.Contains(m, "too large") {
		t.Fatal(m)
	}
	// More than announced, or less: the partial file is removed.
	u.handle(webproto.FrameFileStart, webproto.EncodeFileStart(2, 3, "a"))
	fail(webproto.FrameFileData, webproto.EncodeFileMsg(2, []byte("abcd")))
	u.handle(webproto.FrameFileStart, webproto.EncodeFileStart(3, 3, "b"))
	u.handle(webproto.FrameFileData, webproto.EncodeFileMsg(3, []byte("ab")))
	fail(webproto.FrameFileEnd, webproto.EncodeFileMsg(3, nil))
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("left %d partial files", len(es))
	}
	// Unknown ids are ignored; an ended terminal removes what's in flight.
	if rt, _ := u.handle(webproto.FrameFileData, webproto.EncodeFileMsg(9, []byte("x"))); rt != 0 {
		t.Fatal("unknown id answered")
	}
	u.handle(webproto.FrameFileStart, webproto.EncodeFileStart(4, 10, "c"))
	u.close()
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatal("close left a partial file")
	}
}

func TestUploadSweepsOld(t *testing.T) {
	u, dir := testUploads(t)
	old := filepath.Join(dir, "old.png")
	_ = os.WriteFile(old, []byte("x"), 0o600)
	_ = os.Chtimes(old, u.now().Add(-8*24*time.Hour), u.now().Add(-8*24*time.Hour))
	fresh := filepath.Join(dir, "fresh.png")
	_ = os.WriteFile(fresh, []byte("x"), 0o600)
	_ = os.Chtimes(fresh, u.now().Add(-time.Hour), u.now().Add(-time.Hour))
	u.handle(webproto.FrameFileStart, webproto.EncodeFileStart(1, 0, "n"))
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old upload kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("fresh upload swept")
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"photo.jpg":                       "photo.jpg",
		"../../etc/passwd":                "passwd",
		`C:\Users\me\a b.png`:             "a_b.png",
		"..":                              "file",
		".bashrc":                         "bashrc",
		"图片.png":                          "__.png",
		strings.Repeat("a", 200) + ".png": strings.Repeat("a", maxUploadName-4) + ".png",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}
