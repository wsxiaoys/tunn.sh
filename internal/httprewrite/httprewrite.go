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

// SpliceOrRewriteHTTP peeks the initial traffic of a tunnelled stream: non-HTTP
// traffic (such as TLS ClientHello 0x16, SSH banners, or server-speaks-first
// protocols) falls straight through to Splice with all buffered bytes intact,
// while HTTP/1.1 traffic is parsed in a keep-alive loop so Host, same-origin
// Origin/Referer, and localhost Location headers are rewritten. A 101 Switching
// Protocols upgrade hands off to Splice for bidirectional WebSocket frames.
// When br is nil, c is wrapped in a new bufio.Reader.
func SpliceOrRewriteHTTP(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser, origHost, port string) {
	SpliceOrRewriteHTTPWithIdle(c, br, remote, origHost, port, 0)
}

// SpliceOrRewriteHTTPWithIdle is like SpliceOrRewriteHTTP but passes clientIdle
// to Splice for non-HTTP fallbacks and WebSocket upgrades (see Splice).
func SpliceOrRewriteHTTPWithIdle(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser, origHost, port string, clientIdle time.Duration) {
	if br == nil {
		br = bufio.NewReader(c)
	}

	wrappedRemote, clientFirst, ok := waitFirstSpeaker(c, br, remote)
	if !ok {
		_ = remote.Close()
		return
	}
	if !clientFirst || !hasHTTP1MethodPrefix(br) {
		Splice(&BufConn{Conn: c, R: br}, nil, wrappedRemote, clientIdle)
		return
	}

	rbr := bufio.NewReader(wrappedRemote)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			break
		}
		upgrade := IsUpgrade(req.Header)
		RewriteRequestHeaders(req, origHost, port)
		req.RequestURI = ""
		if err := req.Write(wrappedRemote); err != nil {
			_ = req.Body.Close()
			break
		}
		_ = req.Body.Close()

		var resp *http.Response
		for {
			resp, err = http.ReadResponse(rbr, req)
			if err != nil {
				break
			}
			// Forward interim 1xx responses (other than 101 Switching Protocols)
			// and keep reading the final response for this request.
			if resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
				writeErr := resp.Write(c)
				_ = resp.Body.Close()
				if writeErr != nil {
					err = writeErr
					break
				}
				continue
			}
			break
		}
		if err != nil {
			break
		}
		RewriteResponseHeaders(resp, origHost, port)
		if upgrade && resp.StatusCode == http.StatusSwitchingProtocols {
			writeErr := resp.Write(c)
			_ = resp.Body.Close()
			if writeErr != nil {
				_ = wrappedRemote.Close()
				return
			}
			Splice(&BufConn{Conn: c, R: br}, nil, &BufRWC{ReadWriteCloser: wrappedRemote, R: rbr}, clientIdle)
			return
		}
		resp.Header.Set("X-Tunn-Rewrite-Host", LocalhostHeader(port))
		writeErr := resp.Write(c)
		_ = resp.Body.Close()
		if writeErr != nil || req.Close || resp.Close {
			break
		}
	}
	_ = wrappedRemote.Close()
	_ = c.Close()
}

type remoteFirstRead struct {
	b   byte
	has bool
	err error
}

// preReadRWC wraps remote when a single-byte probe goroutine has been started
// on remote.Read. Its first Read drains the probe result before delegating
// directly to remote, avoiding any reliance on remote.SetReadDeadline (which
// ssh.Channel wrappers do not implement).
type preReadRWC struct {
	io.ReadWriteCloser
	ch   <-chan remoteFirstRead
	done bool
	b    byte
	has  bool
	err  error
}

func (p *preReadRWC) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if !p.done {
		res := <-p.ch
		p.done = true
		p.b = res.b
		p.has = res.has
		p.err = res.err
	}
	if p.has {
		dst[0] = p.b
		p.has = false
		return 1, nil
	}
	if p.err != nil {
		err := p.err
		p.err = nil
		return 0, err
	}
	return p.ReadWriteCloser.Read(dst)
}

func (p *preReadRWC) CloseWrite() error {
	if hc, ok := p.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return p.ReadWriteCloser.Close()
}

// waitFirstSpeaker races initial readability on client (br) vs remote so
// server-speaks-first protocols (SSH/SMTP/MySQL/etc.) do not deadlock waiting
// for client bytes. It does not require remote to support SetReadDeadline.
func waitFirstSpeaker(c net.Conn, br *bufio.Reader, remote io.ReadWriteCloser) (wrapped io.ReadWriteCloser, clientFirst bool, ok bool) {
	clientCh := make(chan error, 1)
	remoteCh := make(chan remoteFirstRead, 1)

	go func() {
		_, err := br.Peek(1)
		clientCh <- err
	}()
	go func() {
		var buf [1]byte
		n, err := remote.Read(buf[:])
		remoteCh <- remoteFirstRead{b: buf[0], has: n == 1, err: err}
	}()

	select {
	case err := <-clientCh:
		if err != nil {
			return nil, false, false
		}
		return &preReadRWC{ReadWriteCloser: remote, ch: remoteCh}, true, true

	case res := <-remoteCh:
		_ = c.SetReadDeadline(time.Now())
		<-clientCh
		_ = c.SetReadDeadline(time.Time{})
		return &preReadRWC{
			ReadWriteCloser: remote,
			done:            true,
			b:               res.b,
			has:             res.has,
			err:             res.err,
		}, false, true
	}
}

var http1MethodPrefixes = []string{
	"GET ",
	"HEAD ",
	"POST ",
	"PUT ",
	"DELETE ",
	"CONNECT ",
	"OPTIONS ",
	"TRACE ",
	"PATCH ",
}

// hasHTTP1MethodPrefix peeks without consuming from br to verify the client's
// first bytes start with a standard HTTP/1.x method followed by a space. Any
// non-matching protocol (TLS 0x16, SSH "SSH-2.0-", Redis "PING", etc.) returns
// false immediately so Splice can replay all buffered bytes untouched.
func hasHTTP1MethodPrefix(br *bufio.Reader) bool {
	const maxMethodPrefix = 8 // len("OPTIONS ") == len("CONNECT ") == 8
	for n := 1; n <= maxMethodPrefix; n++ {
		if b := br.Buffered(); b > n {
			n = min(b, maxMethodPrefix)
		}
		buf, err := br.Peek(n)
		if len(buf) == 0 {
			return false
		}
		s := string(buf)
		couldMatch := false
		for _, m := range http1MethodPrefixes {
			if strings.HasPrefix(s, m) {
				return true
			}
			if len(s) < len(m) && strings.HasPrefix(m, s) {
				couldMatch = true
			}
		}
		if !couldMatch || err != nil {
			return false
		}
	}
	return false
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
