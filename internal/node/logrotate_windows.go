//go:build windows

package node

import (
	"errors"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func isWinSharingOrAccessErr(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case windows.ERROR_SHARING_VIOLATION,
			windows.ERROR_LOCK_VIOLATION,
			windows.ERROR_ACCESS_DENIED:
			return true
		}
	}
	return errors.Is(err, os.ErrPermission)
}

func isWinDirectory(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func clearWinReadOnly(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 || attrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return false
	}
	return windows.SetFileAttributes(p, attrs&^windows.FILE_ATTRIBUTE_READONLY) == nil
}

func overwriteFileFrom(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// replaceBackupFile atomically replaces dst with the completed temp file
// tmpPath on Windows. If dst is marked read-only (and is not a directory),
// FILE_ATTRIBUTE_READONLY is cleared before retrying rename. If a reader such
// as `tunn logs` holds dst via Go's os.Open (FILE_SHARE_READ|FILE_SHARE_WRITE
// without FILE_SHARE_DELETE), it falls back to overwriting dst in place from
// the already-complete tmpPath; a strict FILE_SHARE_READ-only lock still fails
// before truncating dst.
func replaceBackupFile(tmpPath, dst string) error {
	err := os.Rename(tmpPath, dst)
	if err == nil {
		return nil
	}
	if isWinDirectory(dst) {
		return err
	}
	if clearWinReadOnly(dst) {
		if err = os.Rename(tmpPath, dst); err == nil {
			return nil
		}
	}
	if !isWinSharingOrAccessErr(err) {
		return err
	}
	if err := overwriteFileFrom(tmpPath, dst); err != nil {
		return err
	}
	_ = os.Remove(tmpPath)
	return nil
}

// rotateLogFile moves src to dst for RotateLogIfNeeded on Windows. When
// os.Rename fails with a sharing/access violation because a reader (such as
// `tunn logs -f`) holds src or dst via os.Open (without FILE_SHARE_DELETE),
// it falls back to copyFile + os.Truncate(src, 0).
func rotateLogFile(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if isWinDirectory(dst) || !isWinSharingOrAccessErr(err) {
		return err
	}
	if copyErr := copyFile(src, dst); copyErr != nil {
		return copyErr
	}
	return os.Truncate(src, 0)
}
