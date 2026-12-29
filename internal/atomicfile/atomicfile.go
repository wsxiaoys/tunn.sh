// Package atomicfile provides atomic file replacement via temp-file write and
// rename, plus bounded Windows AV/sharing-lock retries for rename and read
// operations.
package atomicfile

import (
	"os"
	"path/filepath"
	"time"
)

// retryBackoff is the bounded exponential backoff schedule used on Windows for
// strictly transient sharing/lock errors (total sleep budget 355ms, capped at
// maxRetryElapsed).
var retryBackoff = []time.Duration{
	5 * time.Millisecond,
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	80 * time.Millisecond,
	100 * time.Millisecond,
	100 * time.Millisecond,
}

const maxRetryElapsed = 400 * time.Millisecond

// Test seams for deterministic backoff unit tests.
var (
	sleepFn = time.Sleep
	nowFn   = time.Now
)

func retryWithBackoff(op func() error, shouldRetry func(error) bool) error {
	start := nowFn()
	err := op()
	if err == nil || !shouldRetry(err) {
		return err
	}
	for _, d := range retryBackoff {
		elapsed := nowFn().Sub(start)
		if elapsed >= maxRetryElapsed {
			break
		}
		if rem := maxRetryElapsed - elapsed; d > rem {
			d = rem
		}
		sleepFn(d)
		err = op()
		if err == nil || !shouldRetry(err) {
			return err
		}
	}
	return err
}

// Rename moves src to dst, retrying strictly transient Windows sharing/lock
// errors with bounded exponential backoff. Permanent errors (and read-only
// targets on Windows) fail fast without retrying.
func Rename(src, dst string) error {
	return renameFile(src, dst, false)
}

// ReadFile reads path, retrying strictly transient Windows sharing/lock errors
// (ERROR_SHARING_VIOLATION, ERROR_LOCK_VIOLATION) with bounded exponential
// backoff. Permanent errors fail fast.
func ReadFile(path string) ([]byte, error) {
	return readFile(path)
}

// Write atomically writes data to path with perm via a unique temp file in the
// same directory and Rename. It never modifies read-only attributes on path.
func Write(path, tempPattern string, data []byte, perm os.FileMode) error {
	return writeFile(path, tempPattern, data, perm, false)
}

// WriteManaged atomically writes data to a tunn-owned client state file at path
// with perm. On Windows, if replacing an existing regular file fails with
// ERROR_ACCESS_DENIED because FILE_ATTRIBUTE_READONLY is set, WriteManaged
// clears FILE_ATTRIBUTE_READONLY (strictly skipping directories and
// symlinks/reparse points) before retrying the rename.
func WriteManaged(path, tempPattern string, data []byte, perm os.FileMode) error {
	return writeFile(path, tempPattern, data, perm, true)
}

func writeFile(path, tempPattern string, data []byte, perm os.FileMode, managed bool) error {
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
	if err := renameFile(tmp, path, managed); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
