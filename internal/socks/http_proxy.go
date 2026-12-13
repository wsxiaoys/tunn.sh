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

// bufConn pairs a net.Conn with a bufio.Reader that has already peeked or
// buffered bytes from it, while preserving CloseWrite so splice() still
// half-closes TCP connections cleanly.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bufConn) CloseWrite() error {
	if hc, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return b.Conn.Close()
}

// bufRWC pairs an io.ReadWriteCloser with a bufio.Reader that has already
// buffered bytes from it, while preserving CloseWrite so splice() still
// half-closes streams (TCP connections and SSH channels) cleanly.
type bufRWC struct {
	io.ReadWriteCloser
	r *bufio.Reader
}

func (b *bufRWC) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bufRWC) CloseWrite() error {
	if hc, ok := b.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return b.ReadWriteCloser.Close()
}

// handleHTTP serves an HTTP proxy connection (both CONNECT tunnels for
// HTTPS/WSS and plain HTTP forwarding for http:// and ws://) on the same
// loopback listener as SOCKS5. Every request must carry valid Basic
// Proxy-Authorization matching this server's per-run credentials.
func (s *Server) handleHTTP(c net.Conn, br *bufio.Reader) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	req, err := http.ReadRequest(br)
	if err != nil {
		s.logf("http proxy read from %s: %v", c.RemoteAddr(), err)
		return
	}
	defer func() { _ = req.Body.Close() }()
	if !s.checkHTTPProxyAuth(req.Header.Get("Proxy-Authorization")) {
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
		host, port := splitHostPortDefault(hostPort, "443")
		if host == "" {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return
		}
		normHost := normalizeHost(host)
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
		splice(&bufConn{Conn: c, r: br}, remote)
		return
	}

	// Plain HTTP proxy request (e.g. GET http://laptop.tunn:8080/path HTTP/1.1).
	hostPort := req.URL.Host
	if hostPort == "" {
		hostPort = req.Host
	}
	host, port := splitHostPortDefault(hostPort, "80")
	if host == "" {
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	normHost := normalizeHost(host)
	remote, err := s.open(request{host: normHost, port: port})
	if err != nil {
		body := "502 Bad Gateway (HTTP): " + err.Error() + "\n"
		_, _ = fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		s.logf("http %s %s:%s: %v", req.Method, host, port, err)
		return
	}

	upgrade := isUpgradeRequest(req.Header)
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
		splice(&bufConn{Conn: c, r: br}, &bufRWC{ReadWriteCloser: remote, r: rbr})
		return
	}

	defer func() { _ = resp.Body.Close() }()
	resp.Close = true
	resp.Header.Set("Connection", "close")
	_ = resp.Write(c)
	_ = remote.Close()
	_ = c.Close()
}

func isUpgradeRequest(h http.Header) bool {
	if strings.TrimSpace(h.Get("Upgrade")) == "" {
		return false
	}
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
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

func splitHostPortDefault(hostPort, defaultPort string) (string, string) {
	hostPort = strings.TrimSpace(hostPort)
	if hostPort == "" {
		return "", ""
	}
	if h, p, err := net.SplitHostPort(hostPort); err == nil {
		if p == "" {
			p = defaultPort
		}
		return h, p
	}
	// Bare host or IPv6 literal without port.
	host := strings.Trim(hostPort, "[]")
	return host, defaultPort
}

// formatBasicProxyAuth builds a Basic Proxy-Authorization header value.
func formatBasicProxyAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", user, pass)))
}
