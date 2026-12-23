// Package atomicfile provides atomic file replacement via temp-file write and
// rename with brief retry for transient Windows sharing violations.
package atomicfile

import (
	"os"
	"path/filepath"
	"time"
)

// Rename moves src to dst, retrying briefly on failure to handle transient
// Windows sharing/access errors when concurrent readers hold dst open without
// FILE_SHARE_DELETE.
func Rename(src, dst string) error {
	const attempts = 10
	var err error
	for attempt := range attempts {
		if attempt > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
}

// Write atomically writes data to path with perm via a unique temp file in the
// same directory and Rename.
func Write(path, tempPattern string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
