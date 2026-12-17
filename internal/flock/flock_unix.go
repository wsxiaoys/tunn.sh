//go:build unix

package flock

import (
	"os"
	"syscall"
)

func lockFile(f *os.File, nonBlocking bool) error {
	how := syscall.LOCK_EX
	if nonBlocking {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err == syscall.EINTR {
			continue
		}
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return ErrWouldBlock
		}
		return err
	}
}

func unlockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		if err == syscall.EINTR {
			continue
		}
		return err
	}
}
