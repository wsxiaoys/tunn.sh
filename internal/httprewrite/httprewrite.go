// Package httprewrite provides shared HTTP Host, Origin, Referer, and Location
// header rewriting and canonical <node>.tunn:<port> origin normalization for
// the mobile SOCKS/HTTP proxy (internal/socks), the system VPN TUN engine
// (internal/tun), and the desktop browser proxy (internal/webproxy).
package httprewrite

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/naming"
)

// NormalizeOrigin parses and validates one rewrite-host origin entry
// (e.g. "laptop.tunn:5173", "laptop.tunn", or "http://laptop.tunn:5173"),
// returning its canonical "<node>.tunn:<port>" key or "" if invalid.
func NormalizeOrigin(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "http://")
	if s == "" {
		return ""
	}
	host, port := SplitHostPortDefault(s, "80")
	host = normalizeHost(host)
	if _, ok := naming.ParseTunnHost(host); !ok {
		return ""
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return ""
	}
	return host + ":" + strconv.Itoa(p)
}

// LocalhostHeader returns the localhost Host header value for port:
// "localhost" when port is "" or "80", else "localhost:<port>".
func LocalhostHeader(port string) string {
	if port == "" || port == "80" {
		return "localhost"
	}
	return "localhost:" + port
}

// OrigHostHeader returns the original Host header value for origHost and port:
// origHost when port is "" or "80", else "<origHost>:<port>".
func OrigHostHeader(origHost, port string) string {
	if port == "" || port == "80" {
		return origHost
	}
	return origHost + ":" + port
}

// RewriteRequestHeaders rewrites the Host header to localhost[:port], and
// rewrites Origin and Referer ONLY when they are same-origin http:// URLs
// matching origHost and port (preserving third-party Origin/Referer headers so
// backend CSRF and Origin checks stay intact).
func RewriteRequestHeaders(req *http.Request, origHost, port string) {
	lh := LocalhostHeader(port)
	req.Host = lh

	if origin := req.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err == nil &&
			strings.EqualFold(u.Scheme, "http") &&
			sameOriginHostPort(u, origHost, port) {
			req.Header.Set("Origin", "http://"+lh)
		}
	}

	if referer := req.Header.Get("Referer"); referer != "" {
		if u, err := url.Parse(referer); err == nil &&
			strings.EqualFold(u.Scheme, "http") &&
			sameOriginHostPort(u, origHost, port) {
			u.Host = lh
			req.Header.Set("Referer", u.String())
		}
	}
}

// RewriteResponseHeaders rewrites a localhost/127.0.0.1 redirect Location on
// the same port back to origHost[:port] so the browser stays on the .tunn URL.
func RewriteResponseHeaders(resp *http.Response, origHost, port string) {
	if loc := resp.Header.Get("Location"); loc != "" {
		if u, err := url.Parse(loc); err == nil &&
			strings.EqualFold(u.Scheme, "http") &&
			isLocalhostPort(u, port) {
			u.Host = OrigHostHeader(origHost, port)
			resp.Header.Set("Location", u.String())
		}
	}
}

// NormalizeHost lowercases the host and trims a trailing root dot, so
// "Laptop.TUNN." and "laptop.tunn" are the same target.
func NormalizeHost(host string) string { return normalizeHost(host) }

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimRight(host, "."))
}

// IsUpgrade reports whether the header set requests a protocol upgrade
// (RFC 7230 §6.7): a non-empty Upgrade header AND an "upgrade" token in
// Connection.
func IsUpgrade(h http.Header) bool {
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

// Splice copies bytes both ways between client and remote, half-closing
// each direction as its source ends so a request/response protocol sees a
// clean EOF in both directions. clientReader is the reader for the
// client->remote direction (nil means read from client), so a caller with
// already-buffered bytes can pass its buffered reader.
//
// When clientIdle > 0, once the remote->client direction ends and client's
// write side is half-closed, Splice sets a read deadline of clientIdle on
// client so a client that never half-closes cannot pin the splice (or any
// pooled backend slot) forever. When clientIdle <= 0, Splice waits
// indefinitely for client->remote to finish.
func Splice(client net.Conn, clientReader io.Reader, remote io.ReadWriteCloser, clientIdle time.Duration) {
	if clientReader == nil {
		clientReader = client
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(remote, clientReader)
		closeWrite(remote)
	}()
	_, _ = io.Copy(client, remote)
	closeWrite(client)
	if clientIdle > 0 {
		_ = client.SetReadDeadline(time.Now().Add(clientIdle))
	}
	<-done
	_ = remote.Close()
}

// SpliceOrRewriteHTTP peeks the first byte of the tunnelled stream: non-HTTP
// traffic (such as a TLS ClientHello 0x16) falls straight through to Splice,
// while HTTP/1.1 traffic is parsed in a keep-alive loop so Host, same-origin
// Origin/Referer, and localhost Location headers are rewritten. A 101 Switching
// Protocols upgrade hands off to Splice for bidirectional WebSocket frames.
// When br is nil, c is wrapped in a new bufio.Reader.
func SpliceOrRewriteHTTP(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser, origHost, port string) {
	if br == nil {
		br = bufio.NewReader(c)
	}
	head, err := br.Peek(1)
	if err != nil {
		_ = remote.Close()
		return
	}
	if head[0] < 'A' || head[0] > 'Z' {
		Splice(&BufConn{Conn: c, R: br}, nil, remote, 0)
		return
	}

	rbr := bufio.NewReader(remote)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			break
		}
		upgrade := IsUpgrade(req.Header)
		RewriteRequestHeaders(req, origHost, port)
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
		RewriteResponseHeaders(resp, origHost, port)
		resp.Header.Set("X-Tunn-Rewrite-Host", LocalhostHeader(port))
		if upgrade && resp.StatusCode == http.StatusSwitchingProtocols {
			writeErr := resp.Write(c)
			_ = resp.Body.Close()
			if writeErr != nil {
				_ = remote.Close()
				return
			}
			Splice(&BufConn{Conn: c, R: br}, nil, &BufRWC{ReadWriteCloser: remote, R: rbr}, 0)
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

// BufConn pairs a net.Conn with a bufio.Reader that has already peeked or
// buffered bytes from it, while preserving CloseWrite so Splice still
// half-closes TCP connections cleanly.
type BufConn struct {
	net.Conn
	R *bufio.Reader
}

func (b *BufConn) Read(p []byte) (int, error) { return b.R.Read(p) }

func (b *BufConn) CloseWrite() error {
	if hc, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return b.Conn.Close()
}

// BufRWC pairs an io.ReadWriteCloser with a bufio.Reader that has already
// buffered bytes from it, while preserving CloseWrite so Splice still
// half-closes streams (TCP connections and SSH channels) cleanly.
type BufRWC struct {
	io.ReadWriteCloser
	R *bufio.Reader
}

func (b *BufRWC) Read(p []byte) (int, error) { return b.R.Read(p) }

func (b *BufRWC) CloseWrite() error {
	if hc, ok := b.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return b.ReadWriteCloser.Close()
}

// closeWrite half-closes w when it can (an ssh channel, a TCP conn), and
// closes it otherwise.
func closeWrite(w io.Writer) {
	if hc, ok := w.(interface{ CloseWrite() error }); ok {
		_ = hc.CloseWrite()
		return
	}
	if c, ok := w.(io.Closer); ok {
		_ = c.Close()
	}
}

// SplitHostPortDefault splits hostPort into host and port, using defaultPort
// when no port is present. Bare IPv6 literals have surrounding brackets
// stripped.
func SplitHostPortDefault(hostPort, defaultPort string) (string, string) {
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
	host := strings.Trim(hostPort, "[]")
	return host, defaultPort
}

func sameOriginHostPort(u *url.URL, origHost, port string) bool {
	if !strings.EqualFold(normalizeHost(u.Hostname()), normalizeHost(origHost)) {
		return false
	}
	uPort := u.Port()
	if uPort == "" {
		uPort = "80"
	}
	if port == "" {
		port = "80"
	}
	return uPort == port
}

func isLocalhostPort(u *url.URL, port string) bool {
	h := strings.ToLower(u.Hostname())
	if h != "localhost" && h != "127.0.0.1" {
		return false
	}
	uPort := u.Port()
	if uPort == "" {
		uPort = "80"
	}
	if port == "" {
		port = "80"
	}
	return uPort == port
}
