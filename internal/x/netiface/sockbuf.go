package netiface

import (
	"net"
	"syscall"
)

// udpBufConn is the subset of *net.UDPConn that carries the OS socket buffer
// setters. A *net.UDPConn satisfies it; an in-process net.PacketConn (a test
// fake, natlab's synthetic socket) does not, and TuneUDPBuffers no-ops on it.
type udpBufConn interface {
	SetReadBuffer(int) error
	SetWriteBuffer(int) error
}

// udpBufferTargets lists the buffer sizes TuneUDPBuffers attempts, largest
// first. The kernel's own max (kern.ipc.maxsockbuf on macOS, net.core.rmem_max
// on Linux) commonly sits below the 7 MiB quic-go asks for — a single failed
// SetReadBuffer makes quic-go fall back to the OS default (~196 KiB), throttling
// a high-BDP burst — so stepping down claims the largest buffer the kernel will
// grant instead of leaving the socket tiny.
var udpBufferTargets = [...]int{7 << 20, 4 << 20, 2 << 20, 1 << 20, 512 << 10}

// TuneUDPBuffers raises the socket's OS receive and send buffers to the largest
// target the kernel accepts, returning the sizes claimed for the receive and
// send directions. The tune is grow-only: when the socket already carries a
// larger buffer (a host tuned with a big rmem_default/rmem_max), it is left
// untouched rather than shrunk. On Linux it first tries the privileged
// SO_RCVBUFFORCE/SO_SNDBUFFORCE, which bypass the net.core.{r,w}mem_max cap when
// the process has CAP_NET_ADMIN, and falls back to the unforced step-down (7 MiB
// → 4 → 2 → 1 → 512 KiB) otherwise.
//
// It returns (0, 0) when conn carries no buffer setters (an in-process
// net.PacketConn) or when every target is rejected, and is harmless when the
// kernel cap is lower than every target.
func TuneUDPBuffers(conn net.PacketConn) (rcvSize, sndSize int) {
	bc, ok := conn.(udpBufConn)
	if !ok {
		return 0, 0
	}
	// Prefer the raw fd path: it can read the current SO_RCVBUF/SO_SNDBUF so
	// the tune stays grow-only, and on Linux it can reach the *BUFFORCE
	// variants. A synthetic PacketConn (test fake, natlab virtual WAN) exposes
	// the setters but no fd, so it falls through to the portable step-down.
	if sc, ok := conn.(syscall.Conn); ok {
		if rc, err := sc.SyscallConn(); err == nil {
			return tuneRaw(rc)
		}
	}
	return stepDown(bc.SetReadBuffer), stepDown(bc.SetWriteBuffer)
}

// tuneDirection sizes one socket buffer direction. get returns the current raw
// kernel value (0 when unavailable); set applies size at the socket layer, with
// force true only for the top target to let a platform attempt its privileged
// variant first. Targets are tried largest first, and a target at or below the
// current effective size is left alone so an already-larger buffer is never
// shrunk. The return is the size the buffer holds afterwards, or 0 when no
// target could be claimed.
func tuneDirection(get func() (int, error), set func(size int, force bool) error) int {
	cur := 0
	if get != nil {
		if v, err := get(); err == nil && v > 0 {
			cur = v / readbackFactor
		}
	}
	for i, t := range udpBufferTargets {
		if cur >= t {
			return cur
		}
		if set(t, i == 0) == nil {
			if get != nil {
				if v, err := get(); err == nil && v > 0 {
					return v / readbackFactor
				}
			}
			return t
		}
	}
	return 0
}

// stepDown calls set with each target in turn and returns the first size it
// accepts, or 0 when it rejects them all. It is the portable fallback for a
// PacketConn that carries the buffer setters but no raw fd.
func stepDown(set func(int) error) int {
	for _, size := range udpBufferTargets {
		if set(size) == nil {
			return size
		}
	}
	return 0
}
