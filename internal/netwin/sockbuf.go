package netwin

import (
	"net"

	"tunn.sh/internal/x/netiface"
)

// TuneUDPBuffers raises the socket's OS receive and send buffers to the largest
// target the kernel accepts, delegating to netiface.TuneUDPBuffers.
func TuneUDPBuffers(conn net.PacketConn) (rcvSize, sndSize int) {
	return netiface.TuneUDPBuffers(conn)
}
