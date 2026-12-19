package socks

import (
	"bufio"
	"io"
	"net"

	"tunn.sh/internal/httprewrite"
)

// spliceOrRewriteHTTP peeks the first byte of the tunnelled stream: non-HTTP
// traffic (such as a TLS ClientHello 0x16) falls straight through to splice,
// while HTTP/1.1 traffic is parsed in a keep-alive loop so Host, same-origin
// Origin/Referer, and localhost Location headers are rewritten. A 101 Switching
// Protocols upgrade hands off to splice for bidirectional WebSocket frames.
func (s *Server) spliceOrRewriteHTTP(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser, origHost, port string) {
	httprewrite.SpliceOrRewriteHTTP(c, br, remote, origHost, port)
}
