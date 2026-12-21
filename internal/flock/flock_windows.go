//go:build windows

package flock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockOffsetHigh/lockOffset place the 1-byte LockFileEx region far past EOF so
// the mandatory Windows byte-range lock behaves like Unix advisory flock(2):
// concurrent Lock/TryLock callers still exclude each other, while readers such
// as readPID(daemon.pid) can still os.ReadFile the file's real bytes without
// hitting ERROR_LOCK_VIOLATION.
const (
	lockOffsetHigh = 0x7FFFFFFF
	lockOffset     = 0xFFFFFFFF
)

func lockFile(f *os.File, nonBlocking bool) error {
	ol := windows.Overlapped{
		Offset:     lockOffset,
		OffsetHigh: lockOffsetHigh,
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if nonBlocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrWouldBlock
	}
	return err
}

func unlockFile(f *os.File) error {
	ol := windows.Overlapped{
		Offset:     lockOffset,
		OffsetHigh: lockOffsetHigh,
	}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
