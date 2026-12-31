//go:build windows

package netiface

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// readbackFactor is 1 on Windows: getsockopt(SO_RCVBUF/SO_SNDBUF) returns the
// size that was requested, with none of the kernel bookkeeping doubling Linux
// applies.
const readbackFactor = 1

// tuneRaw sizes the socket's OS buffers through its WinSock handle, reading the
// current values first so the tune stays grow-only. Windows has no FORCE
// variant, so only the standard SOL_SOCKET options are set.
func tuneRaw(rc syscall.RawConn) (rcvSize, sndSize int) {
	var rcv, snd int
	if err := rc.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		rcv = tuneDirection(
			func() (int, error) { return windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF) },
			func(size int, _ bool) error {
				return windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF, size)
			},
		)
		snd = tuneDirection(
			func() (int, error) { return windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF) },
			func(size int, _ bool) error {
				return windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF, size)
			},
		)
	}); err != nil {
		return 0, 0
	}
	return rcv, snd
}
