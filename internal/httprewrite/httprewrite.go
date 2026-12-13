// Package httprewrite provides shared HTTP Host, Origin, Referer, and Location
// header rewriting and canonical <node>.tunn:<port> origin normalization for
// both the mobile SOCKS/HTTP proxy (internal/socks) and the desktop browser
// proxy (internal/webproxy).
package httprewrite

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
	host, port := splitHostPortDefault(s, "80")
	host = normalizeHost(host)
	if !isTunnHost(host) {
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

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimRight(host, "."))
}

func isTunnHost(host string) bool {
	if !strings.HasSuffix(host, naming.TargetSuffix) {
		return false
	}
	name := strings.TrimSuffix(host, naming.TargetSuffix)
	return naming.ValidName(name)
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
