//go:build !linux && !windows

package netiface

import "syscall"

// readbackFactor is 1 on macOS/BSD: getsockopt(SO_RCVBUF/SO_SNDBUF) returns the
// size that was requested, with none of the kernel bookkeeping doubling Linux
// applies.
const readbackFactor = 1

// tuneRaw sizes the socket's OS buffers through its file descriptor, reading the
// current values first so the tune stays grow-only. These platforms have no
// unprivileged-bypass FORCE variant, so only the unforced options are set.
func tuneRaw(rc syscall.RawConn) (rcvSize, sndSize int) {
	var rcv, snd int
	if err := rc.Control(func(fd uintptr) {
		nfd := int(fd)
		rcv = tuneDirection(
			func() (int, error) { return syscall.GetsockoptInt(nfd, syscall.SOL_SOCKET, syscall.SO_RCVBUF) },
			func(size int, _ bool) error {
				return syscall.SetsockoptInt(nfd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
			},
		)
		snd = tuneDirection(
			func() (int, error) { return syscall.GetsockoptInt(nfd, syscall.SOL_SOCKET, syscall.SO_SNDBUF) },
			func(size int, _ bool) error {
				return syscall.SetsockoptInt(nfd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, size)
			},
		)
	}); err != nil {
		return 0, 0
	}
	return rcv, snd
}
