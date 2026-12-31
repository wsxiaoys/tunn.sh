// Package winacl enforces owner-only Windows NTFS discretionary access control
// lists (DACLs) on sensitive files and local AF_UNIX sockets, where Go's
// os.Chmod(0o600/0o700) is an NTFS ACL no-op. On non-Windows platforms all
// operations are no-ops.
package winacl

import (
	"errors"
	"os"
)

// ErrACLUnsupported is returned when the target filesystem does not support
// Windows NTFS DACLs (for example FAT32 or exFAT).
var ErrACLUnsupported = errors.New("filesystem does not support NTFS ACLs")

// MkdirAllOwnerOnly ensures dir exists. If dir did not exist prior to this
// call, it is created with perm and restricted on Windows to an owner-only
// inheritable NTFS DACL so sockets or files created inside inherit owner-only
// permissions from birth. Pre-existing directories are never mutated so shared
// user-chosen parent directories are left intact.
func MkdirAllOwnerOnly(dir string, perm os.FileMode) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	if err := RestrictDirToOwner(dir); err != nil && !errors.Is(err, ErrACLUnsupported) {
		return err
	}
	return nil
}
