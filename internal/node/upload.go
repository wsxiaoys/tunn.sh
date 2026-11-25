package node

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/webproto"
)

// Uploads from a web terminal land here, one file each, and are swept after
// uploadTTL: they are hand-offs (an image for an agent), not storage.
const (
	uploadTTL      = 7 * 24 * time.Hour
	maxUploads     = 4 // in flight per web terminal
	maxUploadName  = 80
	uploadDirPerms = 0o700
)

// uploadDir is where web uploads are saved: the user's cache directory.
func uploadDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "tunn", "uploads"), nil
}

// uploads tracks one web terminal's files in flight.
type uploads struct {
	dir   func() (string, error)
	now   func() time.Time
	files map[uint32]*upload
}

type upload struct {
	f    *os.File
	path string
	size uint64
	got  uint64
}

func newUploads() *uploads {
	return &uploads{dir: uploadDir, now: time.Now, files: map[uint32]*upload{}}
}

// handle takes one file frame and returns the reply frame to send, if any.
func (u *uploads) handle(typ byte, p []byte) (byte, []byte) {
	fail := func(id uint32, err error) (byte, []byte) {
		u.drop(id)
		return webproto.FrameFileFail, webproto.EncodeFileMsg(id, []byte(err.Error()))
	}
	switch typ {
	case webproto.FrameFileStart:
		id, size, name, err := webproto.DecodeFileStart(p)
		if err != nil {
			return 0, nil
		}
		if err := u.start(id, size, name); err != nil {
			return fail(id, err)
		}
	case webproto.FrameFileData:
		id, b, err := webproto.DecodeFileMsg(p)
		f := u.files[id]
		if err != nil || f == nil {
			return 0, nil
		}
		if f.got+uint64(len(b)) > f.size {
			return fail(id, errors.New("more data than announced"))
		}
		if _, err := f.f.Write(b); err != nil {
			return fail(id, err)
		}
		f.got += uint64(len(b))
	case webproto.FrameFileEnd:
		id, _, err := webproto.DecodeFileMsg(p)
		f := u.files[id]
		if err != nil || f == nil {
			return 0, nil
		}
		if f.got != f.size {
			return fail(id, fmt.Errorf("got %d of %d bytes", f.got, f.size))
		}
		if err := f.f.Close(); err != nil {
			return fail(id, err)
		}
		delete(u.files, id)
		return webproto.FrameFileDone, webproto.EncodeFileMsg(id, []byte(f.path))
	}
	return 0, nil
}

func (u *uploads) start(id uint32, size uint64, name string) error {
	if _, dup := u.files[id]; dup {
		return errors.New("duplicate upload id")
	}
	if len(u.files) >= maxUploads {
		return errors.New("too many uploads at once")
	}
	if size > webproto.MaxFile {
		return fmt.Errorf("file too large (max %d MiB)", webproto.MaxFile>>20)
	}
	dir, err := u.dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, uploadDirPerms); err != nil {
		return err
	}
	u.sweep(dir)
	var rnd [3]byte
	_, _ = rand.Read(rnd[:])
	path := filepath.Join(dir, u.now().Format("20060102-150405")+"-"+hex.EncodeToString(rnd[:])+"-"+safeName(name))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	u.files[id] = &upload{f: f, path: path, size: size}
	return nil
}

// drop abandons an upload and its partial file.
func (u *uploads) drop(id uint32) {
	if f := u.files[id]; f != nil {
		_ = f.f.Close()
		_ = os.Remove(f.path)
		delete(u.files, id)
	}
}

// close abandons every upload in flight (the terminal ended).
func (u *uploads) close() {
	for id := range u.files {
		u.drop(id)
	}
}

// sweep removes uploads older than uploadTTL.
func (u *uploads) sweep(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && e.Type().IsRegular() && u.now().Sub(info.ModTime()) > uploadTTL {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// safeName keeps a file name shell- and agent-friendly: letters, digits and
// ._- only (no spaces, no quoting needed), the extension kept.
func safeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := strings.TrimLeft(b.String(), ".")
	if len(s) > maxUploadName {
		ext := filepath.Ext(s)
		if len(ext) > 10 {
			ext = ""
		}
		s = s[:maxUploadName-len(ext)] + ext
	}
	if s == "" || s == "_" {
		s = "file"
	}
	return s
}
