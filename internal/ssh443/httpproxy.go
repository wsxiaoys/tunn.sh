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
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/proxyutil"
)

// ExcludeProxyEnv is a comma-separated list of proxy host:port addresses (for
// example tunn up's own MixedServer listener) that ssh443 must never select
// from HTTP_PROXY/HTTPS_PROXY, preventing self-proxy loops across child
// `tunn _ssh443` / `tunn dial` processes.
const ExcludeProxyEnv = "TUNN_SSH443_EXCLUDE_PROXY"

var (
	excludedProxiesMu sync.RWMutex
	excludedProxies   = map[string]int{}
)

// ExcludeProxyAddr registers a local proxy listen address (host:port) so
// in-process ssh443 dials ignore HTTP_PROXY/HTTPS_PROXY pointing at it. When
// addr is on loopback (127.0.0.0/8, ::1, or localhost), any loopback alias on
// the same port (127.0.0.1:<port>, localhost:<port>, [::1]:<port>) is excluded.
// Call the returned function to remove the registration.
func ExcludeProxyAddr(addr string) func() {
	addr = strings.TrimSpace(addr)
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		return func() {}
	}
	excludedProxiesMu.Lock()
	excludedProxies[addr]++
	excludedProxiesMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			excludedProxiesMu.Lock()
			if n := excludedProxies[addr]; n <= 1 {
				delete(excludedProxies, addr)
			} else {
				excludedProxies[addr] = n - 1
			}
			excludedProxiesMu.Unlock()
		})
	}
}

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
	u, err := parseProxyURL(raw)
	if err != nil {
		return nil, err
	}
	if isExcludedProxy(u) {
		return nil, nil
	}
	return u, nil
}

func isExcludedProxy(u *url.URL) bool {
	excludedProxiesMu.RLock()
	for addr := range excludedProxies {
		if proxyMatchesExcluded(u, addr) {
			excludedProxiesMu.RUnlock()
			return true
		}
	}
	excludedProxiesMu.RUnlock()

	if raw := os.Getenv(ExcludeProxyEnv); raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			if proxyMatchesExcluded(u, entry) {
				return true
			}
		}
	}
	return false
}

func proxyHostPort(u *url.URL) (host, port string, ok bool) {
	if u == nil {
		return "", "", false
	}
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return "", "", false
		}
	}
	return host, port, true
}

func proxyMatchesExcluded(u *url.URL, excluded string) bool {
	pHost, pPort, ok := proxyHostPort(u)
	if !ok {
		return false
	}
	eHost, ePort, err := net.SplitHostPort(strings.TrimSpace(excluded))
	if err != nil || ePort == "" {
		return false
	}
	if pPort != ePort {
		return false
	}
	eHost = strings.TrimRight(strings.ToLower(strings.Trim(strings.TrimSpace(eHost), "[]")), ".")
	if eHost == "" {
		return false
	}
	if proxyutil.IsLoopbackHost(eHost) && proxyutil.IsLoopbackHost(pHost) {
		return true
	}
	if pIP, err := netip.ParseAddr(pHost); err == nil && pIP.Zone() == "" {
		if eIP, err := netip.ParseAddr(eHost); err == nil && eIP.Zone() == "" {
			return pIP.Unmap() == eIP.Unmap()
		}
	}
	return pHost == eHost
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

	var (
		conn net.Conn
		err  error
	)
	if strings.EqualFold(proxyURL.Scheme, "https") {
		dialProxyRaw := func(dctx context.Context) (net.Conn, error) {
			c, derr := d.DialContext(dctx, "tcp", proxyAddr)
			if derr != nil {
				return nil, fmt.Errorf("ssh443: proxy dial %s: %w", proxyAddr, derr)
			}
			return c, nil
		}
		cfg := proxyTLSConfig(proxyHost)
		if cfg == nil {
			cfg = &tls.Config{ServerName: proxyHost, MinVersion: tls.VersionTLS12}
		} else {
			cfg = cfg.Clone()
		}
		conn, err = dialTLSWithFallback(ctx, dialProxyRaw, cfg, fmt.Sprintf("ssh443: proxy tls %s", proxyAddr))
		if err != nil {
			return nil, err
		}
	} else {
		conn, err = d.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("ssh443: proxy dial %s: %w", proxyAddr, err)
		}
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
