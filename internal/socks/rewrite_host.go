package socks

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// normalizeRewriteOrigin parses and validates one rewrite-host origin entry
// (e.g. "laptop.tunn:5173", "laptop.tunn", or "http://laptop.tunn:5173"),
// returning its canonical "<node>.tunn:<port>" key or "" if invalid.
func normalizeRewriteOrigin(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "http://")
	if s == "" {
		return ""
	}
	host, port := splitHostPortDefault(s, "80")
	host = normalizeHost(host)
	if _, ok := tunnNode(host); !ok {
		return ""
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return ""
	}
	return host + ":" + strconv.Itoa(p)
}

func localhostHostHeader(port string) string {
	if port == "" || port == "80" {
		return "localhost"
	}
	return "localhost:" + port
}

func origHostHeader(origHost, port string) string {
	if port == "" || port == "80" {
		return origHost
	}
	return origHost + ":" + port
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

// rewriteRequestHeaders rewrites the Host header to localhost[:port], and
// rewrites Origin and Referer ONLY when they are same-origin http:// URLs
// matching origHost and port (preserving third-party Origin/Referer headers so
// backend CSRF and Origin checks stay intact).
func rewriteRequestHeaders(req *http.Request, origHost, port string) {
	lh := localhostHostHeader(port)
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

// rewriteResponseHeaders rewrites a localhost/127.0.0.1 redirect Location on
// the same port back to origHost[:port] so the browser stays on the .tunn URL.
func rewriteResponseHeaders(resp *http.Response, origHost, port string) {
	if loc := resp.Header.Get("Location"); loc != "" {
		if u, err := url.Parse(loc); err == nil &&
			strings.EqualFold(u.Scheme, "http") &&
			isLocalhostPort(u, port) {
			u.Host = origHostHeader(origHost, port)
			resp.Header.Set("Location", u.String())
		}
	}
}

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
		splice(&bufConn{Conn: c, r: br}, remote)
		return
	}

	rbr := bufio.NewReader(remote)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			break
		}
		upgrade := isUpgradeRequest(req.Header)
		rewriteRequestHeaders(req, origHost, port)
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
		rewriteResponseHeaders(resp, origHost, port)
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
		writeErr := resp.Write(c)
		_ = resp.Body.Close()
		if writeErr != nil || req.Close || resp.Close {
			break
		}
	}
	_ = remote.Close()
	_ = c.Close()
}
