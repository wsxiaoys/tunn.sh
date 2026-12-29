//go:build windows

package atomicfile

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func isSharingOrLockErr(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

func fileAttrs(path string) (uint32, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.GetFileAttributes(p)
}

// clearReadOnlyIfRegular clears FILE_ATTRIBUTE_READONLY on dst only when dst
// exists and is a regular file (neither a directory nor a symlink/reparse
// point). It returns true if FILE_ATTRIBUTE_READONLY was cleared.
func clearReadOnlyIfRegular(dst string) bool {
	p, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return false
	}
	if attrs&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return false
	}
	if attrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return false
	}
	return windows.SetFileAttributes(p, attrs&^windows.FILE_ATTRIBUTE_READONLY) == nil
}

// isTransientRenameErr reports whether err from os.Rename(src, dst) is a
// strictly transient Windows sharing/AV lock error worth retrying:
//   - ERROR_SHARING_VIOLATION or ERROR_LOCK_VIOLATION: always transient.
//   - ERROR_ACCESS_DENIED: transient only when dst exists and is a regular
//     non-read-only file (neither a directory nor a symlink/reparse point).
func isTransientRenameErr(dst string, err error) bool {
	if isSharingOrLockErr(err) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	attrs, aerr := fileAttrs(dst)
	if aerr != nil {
		return false
	}
	if attrs&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_READONLY) != 0 {
		return false
	}
	return true
}

func renameFile(src, dst string, managed bool) error {
	clearedReadOnly := false
	return retryWithBackoff(
		func() error {
			err := os.Rename(src, dst)
			if err != nil && managed && !clearedReadOnly && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				if clearReadOnlyIfRegular(dst) {
					clearedReadOnly = true
					return os.Rename(src, dst)
				}
			}
			return err
		},
		func(err error) bool {
			return isTransientRenameErr(dst, err)
		},
	)
}

func readFile(path string) ([]byte, error) {
	var data []byte
	err := retryWithBackoff(
		func() error {
			var rerr error
			data, rerr = os.ReadFile(path)
			return rerr
		},
		isSharingOrLockErr,
	)
	if err != nil {
		return nil, err
	}
	return data, nil
}
