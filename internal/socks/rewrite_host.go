package socks

import (
	"bufio"
	"io"
	"net"
	"net/http"

	"tunn.sh/internal/httprewrite"
)

// spliceOrRewriteHTTP peeks the first byte of the tunnelled stream: non-HTTP
// traffic (such as a TLS ClientHello 0x16) falls straight through to splice,
// while HTTP/1.1 traffic is parsed in a keep-alive loop so Host, same-origin
// Origin/Referer, and localhost Location headers are rewritten. A 101 Switching
// Protocols upgrade hands off to splice for bidirectional WebSocket frames.
func (s *Server) spliceOrRewriteHTTP(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser, origHost, port string) {
	head, err := br.Peek(1)
	if err != nil {
		_ = remote.Close()
		return
	}
	if head[0] < 'A' || head[0] > 'Z' {
		httprewrite.Splice(&bufConn{Conn: c, r: br}, nil, remote, 0)
		return
	}

	rbr := bufio.NewReader(remote)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			break
		}
		upgrade := httprewrite.IsUpgrade(req.Header)
		httprewrite.RewriteRequestHeaders(req, origHost, port)
		req.RequestURI = ""
		if err := req.Write(remote); err != nil {
			_ = req.Body.Close()
			break
		}
		_ = req.Body.Close()

		resp, err := http.ReadResponse(rbr, req)
		if err != nil {
			break
		}
		httprewrite.RewriteResponseHeaders(resp, origHost, port)
		if upgrade && resp.StatusCode == http.StatusSwitchingProtocols {
			writeErr := resp.Write(c)
			_ = resp.Body.Close()
			if writeErr != nil {
				_ = remote.Close()
				return
			}
			httprewrite.Splice(&bufConn{Conn: c, r: br}, nil, &bufRWC{ReadWriteCloser: remote, r: rbr}, 0)
			return
		}
		writeErr := resp.Write(c)
		_ = resp.Body.Close()
		if writeErr != nil || req.Close || resp.Close {
			break
		}
	}
	_ = remote.Close()
	_ = c.Close()
}
