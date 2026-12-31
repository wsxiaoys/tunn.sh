//go:build linux

package netiface

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// readbackFactor is the Linux kernel's SO_RCVBUF/SO_SNDBUF bookkeeping factor:
// getsockopt returns twice the value that was requested, so a raw reading must
// be halved before it is compared against a requested target.
const readbackFactor = 2

// tuneRaw sizes the socket's OS buffers through its file descriptor. The fd
// lets it read the current values (keeping the tune grow-only) and lets it try
// the privileged SO_*BUFFORCE variants before the unforced step-down.
func tuneRaw(rc syscall.RawConn) (rcvSize, sndSize int) {
	var rcv, snd int
	if err := rc.Control(func(fd uintptr) {
		nfd := int(fd)
		rcv = tuneDirection(
			func() (int, error) { return unix.GetsockoptInt(nfd, unix.SOL_SOCKET, unix.SO_RCVBUF) },
			func(size int, force bool) error {
				return setSockBuf(nfd, unix.SO_RCVBUFFORCE, unix.SO_RCVBUF, size, force)
			},
		)
		snd = tuneDirection(
			func() (int, error) { return unix.GetsockoptInt(nfd, unix.SOL_SOCKET, unix.SO_SNDBUF) },
			func(size int, force bool) error {
				return setSockBuf(nfd, unix.SO_SNDBUFFORCE, unix.SO_SNDBUF, size, force)
			},
		)
	}); err != nil {
		return 0, 0
	}
	return rcv, snd
}

// setSockBuf sets one socket buffer. When force is true it first tries the
// privileged variant (SO_RCVBUFFORCE/SO_SNDBUFFORCE), which bypasses the
// net.core.rmem_max / net.core.wmem_max cap but needs CAP_NET_ADMIN; without it
// the call fails EPERM and we fall back to the unforced option, which the
// kernel silently clamps to its cap. A failed FORCE is ordinary (unprivileged
// execution is the common case), so it is deliberately not logged or surfaced.
func setSockBuf(fd, forceOpt, opt, size int, force bool) error {
	if force {
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, forceOpt, size); err == nil {
			return nil
		}
	}
	return unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, size)
}
