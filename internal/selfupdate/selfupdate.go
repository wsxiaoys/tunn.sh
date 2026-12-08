// Package selfupdate implements the shared binary self-update primitives used
// by both the node daemon (internal/node) and the caller-side background sync
// (internal/dial).
package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"tunn.sh/internal/env"
)

// PreflightTimeout bounds the `tmp version` smoke check.
const PreflightTimeout = 5 * time.Second

// BinaryName returns the platform-appropriate tunn executable filename
// ("tunn.exe" on Windows, "tunn" elsewhere).
func BinaryName() string {
	return BinaryNameFor(runtime.GOOS)
}

// BinaryNameFor returns the tunn executable filename for goos.
func BinaryNameFor(goos string) string {
	if goos == "windows" {
		return "tunn.exe"
	}
	return "tunn"
}

func tempPatternFor(goos string) string {
	if goos == "windows" {
		return "tunn.dl.*.exe"
	}
	return "tunn.dl.*"
}

// Eligible reports whether the running executable is the update-managed binary
// at <cache>/tunn: the resolved executable path equals it and the entry is not
// a symlink. A dev, test or package-managed binary is therefore never clobbered.
// TUNN_SYNC=false disables self-updates entirely.
//
// execPath is optional; when nil it defaults to os.Executable.
func Eligible(cache string, execPath func() (string, error)) bool {
	if !env.Bool("TUNN_SYNC", true) {
		return false
	}
	if execPath == nil {
		execPath = os.Executable
	}
	exe, err := execPath()
	if err != nil {
		return false
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	bin := filepath.Join(cache, BinaryName())
	fi, err := os.Lstat(bin)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	resolvedBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return false
	}
	return sameBinaryPath(runtime.GOOS, exe, resolvedBin)
}

func sameBinaryPath(goos, a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// FileSHA256 returns the hex-encoded SHA-256 digest of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Preflight runs the freshly downloaded binary with `version` and requires a
// zero exit within PreflightTimeout, so a corrupt or foreign binary never
// replaces a working <cache>/tunn.
func Preflight(ctx context.Context, path string) error {
	cctx, cancel := context.WithTimeout(ctx, PreflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, path, "version")
	cmd.Env = env.SubprocessEnv()
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}
	return nil
}

// ReplaceFile atomically renames src over dst. On macOS, renaming over the
// running binary can fail with EPERM (and on some systems EBUSY/ETXTBSY); in
// that case it moves dst aside, renames src into place and drops the
// moved-aside file. If the retry rename fails the old file is restored so the
// installation never loses its only binary. Any other error is returned
// unchanged without touching dst.
func ReplaceFile(src, dst string) error {
	return ReplaceFileWith(src, dst, os.Rename)
}

// ReplaceFileWith is ReplaceFile with a caller-supplied rename function (for
// tests). When rename is nil it defaults to os.Rename.
func ReplaceFileWith(src, dst string, rename func(oldpath, newpath string) error) error {
	if rename == nil {
		rename = os.Rename
	}
	err := rename(src, dst)
	if err == nil {
		return nil
	}
	if !isBusyRenameErr(err) {
		return err
	}
	// Move the existing binary aside, install the new one, then drop the old.
	// Remove any stale .old file first so it cannot block moving dst aside
	// (common on Windows when a previous upgrade could not delete the running
	// binary). If the move-aside fails (e.g. dst does not exist) there is
	// nothing to restore, so surface the original rename error.
	bak := dst + ".old"
	_ = os.Remove(bak)
	if rerr := rename(dst, bak); rerr != nil {
		return err
	}
	if rerr := rename(src, dst); rerr != nil {
		if restoreErr := rename(bak, dst); restoreErr != nil {
			return fmt.Errorf("%w (restoring old client failed: %v)", err, restoreErr)
		}
		return err
	}
	_ = os.Remove(bak)
	return nil
}

// DownloadConfig configures one binary download and atomic replacement.
type DownloadConfig struct {
	// Command is the full argv used to stream the binary to stdout.
	Command []string
	// CacheDir holds both the temporary download file and the final "tunn" binary.
	CacheDir string
	// WantSHA is the expected hex-encoded SHA-256 digest of the downloaded binary.
	WantSHA string
	// Preflight verifies the downloaded binary before replacement. Defaults to Preflight.
	Preflight func(ctx context.Context, path string) error
	// Replace installs the verified temp file over dst. Defaults to ReplaceFile.
	Replace func(src, dst string) error
}

// Download runs cfg.Command streaming its stdout into a unique temp file in
// cfg.CacheDir, verifies its sha256 equals cfg.WantSHA, chmods it 0755, runs
// the pre-flight check, and only then replaces <CacheDir>/tunn. On any failure
// it removes the temp file and leaves any existing binary untouched.
func Download(ctx context.Context, cfg DownloadConfig) error {
	if len(cfg.Command) == 0 {
		return errors.New("selfupdate: empty download command")
	}
	preflight := cfg.Preflight
	if preflight == nil {
		preflight = Preflight
	}
	replace := cfg.Replace
	if replace == nil {
		replace = ReplaceFile
	}

	dst := filepath.Join(cfg.CacheDir, BinaryName())
	_ = os.Remove(dst + ".old")

	cmd := exec.CommandContext(ctx, cfg.Command[0], cfg.Command[1:]...)
	cmd.Env = env.SubprocessEnv()
	f, err := os.CreateTemp(cfg.CacheDir, tempPatternFor(runtime.GOOS))
	if err != nil {
		return err
	}
	tmp := f.Name()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = f, &stderr
	runErr := cmd.Run()
	if cerr := f.Close(); runErr == nil {
		runErr = cerr
	}
	if runErr != nil {
		os.Remove(tmp)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", runErr, msg)
		}
		return runErr
	}
	got, err := FileSHA256(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got != cfg.WantSHA {
		os.Remove(tmp)
		return errors.New("checksum mismatch for tunn client")
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := preflight(ctx, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := replace(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
