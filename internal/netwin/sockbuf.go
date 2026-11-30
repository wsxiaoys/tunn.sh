package netwin

import "net"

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

// TuneUDPBuffers steps the socket's OS receive and send buffers down from 7 MiB
// to the largest target the kernel accepts, returning the sizes claimed for the
// receive and send directions. It returns (0, 0) when conn carries no buffer
// setters (an in-process net.PacketConn) or when every target is rejected, and
// is harmless when the kernel cap is lower than every target.
func TuneUDPBuffers(conn net.PacketConn) (rcvSize, sndSize int) {
	bc, ok := conn.(udpBufConn)
	if !ok {
		return 0, 0
	}
	return stepDown(bc.SetReadBuffer), stepDown(bc.SetWriteBuffer)
}

// stepDown calls set with each target in turn and returns the first size it
// accepts, or 0 when it rejects them all.
func stepDown(set func(int) error) int {
	for _, size := range udpBufferTargets {
		if set(size) == nil {
			return size
		}
	}
	return 0
}
