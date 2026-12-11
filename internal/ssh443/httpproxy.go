package ssh443

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// proxyTLSConfig builds the TLS config used when dialing an https:// proxy.
// It is a var so tests can supply a local CA without changing the public API.
var proxyTLSConfig = func(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// proxyFromEnv resolves the HTTP/HTTPS proxy URL for scheme ("wss" or "ws")
// and targetAddr (host:port) from the current process environment, honoring
// HTTPS_PROXY/https_proxy, HTTP_PROXY/http_proxy, and NO_PROXY/no_proxy.
//
// Unlike net/http.ProxyFromEnvironment, this reads os.Getenv on each call
// rather than caching behind sync.Once, so tests and callers that update the
// environment see the change immediately.
func proxyFromEnv(scheme, targetAddr string) (*url.URL, error) {
	var raw string
	switch scheme {
	case "wss":
		raw = getEnvAny("HTTPS_PROXY", "https_proxy")
	case "ws":
		raw = getEnvAny("HTTP_PROXY", "http_proxy")
	default:
		return nil, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !shouldUseProxy(targetAddr, getEnvAny("NO_PROXY", "no_proxy")) {
		return nil, nil
	}
	return parseProxyURL(raw)
}

func getEnvAny(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

func parseProxyURL(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("ssh443: invalid proxy URL: %w", err)
	}
	return u, nil
}

// shouldUseProxy reports whether targetAddr should traverse a proxy given
// noProxy. Matching Go's http.ProxyFromEnvironment, localhost and loopback IPs
// always bypass the proxy.
func shouldUseProxy(targetAddr, noProxy string) bool {
	host, port, err := net.SplitHostPort(targetAddr)
	if err != nil {
		host = targetAddr
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return false
	}
	if noProxy == "" {
		return true
	}
	hostNoDot := strings.TrimSuffix(host, ".")
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return false
		}
		if strings.Contains(entry, "/") {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && ip != nil && cidr.Contains(ip) {
				return false
			}
			continue
		}
		eHost, ePort, err := net.SplitHostPort(entry)
		if err != nil {
			eHost = entry
			ePort = ""
		}
		eHost = strings.Trim(eHost, "[]")
		if ePort != "" && ePort != port {
			continue
		}
		if ip != nil {
			if eIP := net.ParseIP(eHost); eIP != nil && ip.Equal(eIP) {
				return false
			}
			continue
		}
		eHost = strings.TrimSuffix(eHost, ".")
		if strings.HasPrefix(eHost, ".") {
			if strings.HasSuffix(hostNoDot, eHost) {
				return false
			}
		} else if hostNoDot == eHost || strings.HasSuffix(hostNoDot, "."+eHost) {
			return false
		}
	}
	return true
}

// dialViaHTTPProxy establishes a tunnel to targetAddr through an HTTP or HTTPS
// proxy using HTTP CONNECT (with optional Basic Proxy-Authorization). Only the
// proxy's host:port is dialed over TCP, so targetAddr is never resolved locally.
func dialViaHTTPProxy(ctx context.Context, d *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	var defaultPort string
	switch strings.ToLower(proxyURL.Scheme) {
	case "http":
		defaultPort = "80"
	case "https":
		defaultPort = "443"
	default:
		return nil, fmt.Errorf("ssh443: unsupported proxy scheme %q", proxyURL.Scheme)
	}
	proxyHost := proxyURL.Hostname()
	if proxyHost == "" {
		return nil, fmt.Errorf("ssh443: invalid proxy URL %q: missing host", proxyURL.Redacted())
	}
	proxyPort := proxyURL.Port()
	if proxyPort == "" {
		proxyPort = defaultPort
	}
	proxyAddr := net.JoinHostPort(proxyHost, proxyPort)

	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("ssh443: proxy dial %s: %w", proxyAddr, err)
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		tc := tls.Client(conn, proxyTLSConfig(proxyHost))
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("ssh443: proxy tls %s: %w", proxyAddr, err)
		}
		conn = tc
	}

	deadline := time.Now().Add(handshakeTimeout)
	if dl, ok := ctx.Deadline(); ok {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})

	var sb strings.Builder
	sb.WriteString("CONNECT " + targetAddr + " HTTP/1.1\r\n")
	sb.WriteString("Host: " + targetAddr + "\r\n")
	if proxyURL.User != nil {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		sb.WriteString("Proxy-Authorization: Basic " + cred + "\r\n")
	}
	sb.WriteString("\r\n")

	if _, err := io.WriteString(conn, sb.String()); err != nil {
		stop()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh443: proxy connect %s: %w", targetAddr, ctx.Err())
		}
		return nil, fmt.Errorf("ssh443: proxy connect %s: %w", targetAddr, err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		stop()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh443: proxy connect %s: %w", targetAddr, ctx.Err())
		}
		return nil, fmt.Errorf("ssh443: proxy connect %s: %w", targetAddr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		stop()
		_ = conn.Close()
		return nil, fmt.Errorf("ssh443: proxy connect %s: %s", targetAddr, resp.Status)
	}
	if !stop() {
		_ = conn.Close()
		return nil, fmt.Errorf("ssh443: proxy connect %s: %w", targetAddr, ctx.Err())
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if n := br.Buffered(); n > 0 {
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = &bufferedConn{Conn: conn, buf: buf}
	}
	return conn, nil
}

// bufferedConn replays bytes read ahead by bufio.Reader during HTTP CONNECT
// response parsing before reading from the underlying net.Conn.
type bufferedConn struct {
	net.Conn
	buf []byte
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		if len(c.buf) == 0 {
			c.buf = nil
		}
		return n, nil
	}
	return c.Conn.Read(p)
}
