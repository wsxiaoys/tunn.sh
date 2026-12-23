package socks

import (
	"bufio"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"tunn.sh/internal/httprewrite"
)

// handleHTTP serves an HTTP proxy connection (both CONNECT tunnels for
// HTTPS/WSS and plain HTTP forwarding for http:// and ws://) on the same
// loopback listener as SOCKS5. By default every request must carry valid Basic
// Proxy-Authorization matching this server's per-run credentials; Config.NoAuth
// opts out and skips Proxy-Authorization.
func (s *Server) handleHTTP(c net.Conn, br *bufio.Reader) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	req, err := http.ReadRequest(br)
	if err != nil {
		s.logf("http proxy read from %s: %v", c.RemoteAddr(), err)
		return
	}
	defer func() { _ = req.Body.Close() }()
	if !s.noAuth && !s.checkHTTPProxyAuth(req.Header.Get("Proxy-Authorization")) {
		_, _ = io.WriteString(c,
			"HTTP/1.1 407 Proxy Authentication Required\r\n"+
				"Proxy-Authenticate: Basic realm=\"tunn.sh\"\r\n"+
				"Content-Length: 0\r\n"+
				"Connection: close\r\n\r\n")
		return
	}
	_ = c.SetDeadline(time.Time{})

	if req.Method == http.MethodConnect {
		// RFC 9110 §9.3.6: CONNECT uses authority-form request-target.
		hostPort := req.URL.Host
		if hostPort == "" {
			hostPort = req.Host
		}
		host, port := httprewrite.SplitHostPortDefault(hostPort, "443")
		if host == "" {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return
		}
		normHost := httprewrite.NormalizeHost(host)
		remote, err := s.open(request{host: normHost, port: port})
		if err != nil {
			body := "502 Bad Gateway (CONNECT): " + err.Error() + "\n"
			_, _ = fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			s.logf("http CONNECT %s:%s: %v", host, port, err)
			return
		}
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			_ = remote.Close()
			return
		}
		if s.registerConnOrigin(c, normHost, port, remote) {
			s.spliceOrRewriteHTTP(c, br, remote, normHost, port)
			return
		}
		httprewrite.Splice(&httprewrite.BufConn{Conn: c, R: br}, nil, remote, 0)
		return
	}

	// Plain HTTP proxy request (e.g. GET http://laptop.tunn:8080/path HTTP/1.1).
	hostPort := req.URL.Host
	if hostPort == "" {
		hostPort = req.Host
	}
	host, port := httprewrite.SplitHostPortDefault(hostPort, "80")
	if host == "" {
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	normHost := httprewrite.NormalizeHost(host)
	remote, err := s.open(request{host: normHost, port: port})
	if err != nil {
		body := "502 Bad Gateway (HTTP): " + err.Error() + "\n"
		_, _ = fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		s.logf("http %s %s:%s: %v", req.Method, host, port, err)
		return
	}

	upgrade := httprewrite.IsUpgrade(req.Header)
	rewrite := s.registerConnOrigin(c, normHost, port, remote)

	// Rewrite proxy-form request into origin-form and strip hop-by-hop proxy headers.
	if req.Host == "" {
		req.Host = hostPort
	}
	req.RequestURI = ""
	req.URL.Scheme = ""
	req.URL.Host = ""
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")
	if rewrite {
		httprewrite.RewriteRequestHeaders(req, normHost, port)
	}
	if !upgrade {
		req.Header.Set("Connection", "close")
		req.Close = true
	}

	if err := req.Write(remote); err != nil {
		_ = remote.Close()
		return
	}

	rbr := bufio.NewReader(remote)
	resp, err := http.ReadResponse(rbr, req)
	if err != nil {
		_ = remote.Close()
		return
	}
	if rewrite {
		httprewrite.RewriteResponseHeaders(resp, normHost, port)
	}

	if upgrade && resp.StatusCode == http.StatusSwitchingProtocols {
		writeErr := resp.Write(c)
		_ = resp.Body.Close()
		if writeErr != nil {
			_ = remote.Close()
			return
		}
		httprewrite.Splice(&httprewrite.BufConn{Conn: c, R: br}, nil, &httprewrite.BufRWC{ReadWriteCloser: remote, R: rbr}, 0)
		return
	}

	defer func() { _ = resp.Body.Close() }()
	resp.Close = true
	resp.Header.Set("Connection", "close")
	_ = resp.Write(c)
	_ = remote.Close()
	_ = c.Close()
}

func (s *Server) checkHTTPProxyAuth(header string) bool {
	const prefix = "Basic "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return false
	}
	want := s.user + ":" + s.pass
	return subtle.ConstantTimeCompare(raw, []byte(want)) == 1
}

// formatBasicProxyAuth builds a Basic Proxy-Authorization header value.
func formatBasicProxyAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", user, pass)))
}
