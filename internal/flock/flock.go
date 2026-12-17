// Package flock provides cross-platform advisory exclusive file locking
// (flock(2) on Unix, LockFileEx on Windows).
package flock

import (
	"errors"
	"os"
)

// ErrWouldBlock is returned by TryLock and TryLockFile when another process or
// open file description already holds the lock.
var ErrWouldBlock = errors.New("flock: resource temporarily unavailable")

// Guard holds an acquired exclusive advisory file lock.
type Guard struct {
	f *os.File
}

// File returns the underlying locked *os.File, or nil after Release.
func (g *Guard) File() *os.File {
	if g == nil {
		return nil
	}
	return g.f
}

// Release unlocks and closes the underlying file. It is safe to call on a nil
// *Guard or more than once.
func (g *Guard) Release() error {
	if g == nil || g.f == nil {
		return nil
	}
	f := g.f
	g.f = nil
	uerr := unlockFile(f)
	cerr := f.Close()
	if uerr != nil {
		return uerr
	}
	return cerr
}

// Lock opens or creates path with perm and acquires a blocking exclusive lock.
// Call Release on the returned Guard to unlock and close the file.
func Lock(path string, perm os.FileMode) (*Guard, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, perm)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, false); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Guard{f: f}, nil
}

// TryLock opens or creates path with perm and attempts a non-blocking exclusive
// lock. It returns ErrWouldBlock if the lock is already held.
func TryLock(path string, perm os.FileMode) (*Guard, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, perm)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, true); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Guard{f: f}, nil
}

// TryLockFile attempts a non-blocking exclusive lock on an already-open file
// without taking ownership of closing it. It returns ErrWouldBlock if held.
func TryLockFile(f *os.File) error {
	return lockFile(f, true)
}

// UnlockFile releases a lock previously acquired with TryLockFile.
func UnlockFile(f *os.File) error {
	return unlockFile(f)
}
