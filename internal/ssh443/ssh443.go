// Package ssh443 dials the tunn.sh SSH service over HTTPS :443: it upgrades a
// binary WebSocket (RFC 6455) at the relay root, authenticated by the caller's
// SSH key (the signed X-Tunn-Auth credential), and exposes the SSH byte stream
// spliced behind it as a net.Conn.
//
// It is standard library + golang.org/x/crypto/ssh only: `cmd/tunn` must not
// link the server's WebSocket library (deps_test.go), so the handshake and the
// framing are implemented here.
package ssh443

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// authHeader is the signed upgrade credential the relay verifies before it
	// starts SSH (internal/edgehttp: sshAuthHeader).
	authHeader = "X-Tunn-Auth"
	// authDomain is the fixed first line of the string the caller signs; it is
	// domain separation, not a URL (internal/edgehttp: sshAuthMessage).
	authDomain = "tunn.sh-ssh-443"
	// wsGUID is the RFC 6455 §4.2.2 accept-key GUID.
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// handshakeTimeout bounds the whole :443 dial sequence — TCP connect, TLS
// handshake and WebSocket upgrade — whenever the caller's context carries no
// tighter deadline, so a blackholed :443 or a captive portal fails in seconds
// instead of hanging for the OS TCP SYN timeout. It is a var so a test can
// shrink it.
var handshakeTimeout = 15 * time.Second

// clientSessionCache is shared across all wss:// dials in the process so repeat
// connections resume TLS sessions (saving a handshake round trip).
var clientSessionCache = tls.NewLRUClientSessionCache(64)

// errUnauthorized reports that the relay rejected the upgrade credential, so a
// caller holding several identities can try the next one.
var errUnauthorized = errors.New("ssh443: relay rejected the credential")

// Dial opens the tunn.sh SSH-over-:443 endpoint at addr (host[:port]) over TLS
// (wss://) and returns the spliced SSH byte stream as a net.Conn. The signer
// authenticates the upgrade: it must be an SSH key that belongs to a room the
// relay knows.
func Dial(ctx context.Context, addr string, signer ssh.Signer) (net.Conn, error) {
	return dial(ctx, "wss", addr, signer, nil, nil, nil)
}

// DialWS is Dial over plaintext (ws://), for a local relay or a test where TLS
// is provided out of band. It never negotiates TLS.
func DialWS(ctx context.Context, addr string, signer ssh.Signer) (net.Conn, error) {
	return dial(ctx, "ws", addr, signer, nil, nil, nil)
}

// DialTLS is Dial with an explicit TLS configuration (a pinned CA, a test
// certificate). A nil cfg derives a default (ServerName from addr).
func DialTLS(ctx context.Context, addr string, signer ssh.Signer, cfg *tls.Config) (net.Conn, error) {
	return dial(ctx, "wss", addr, signer, cfg, nil, nil)
}

// withHandshakeTimeout returns a context bounded by handshakeTimeout unless
// ctx already carries a deadline at least as tight (a caller that set one knows
// better). The cancel func is a no-op for the caller's own deadline, so callers
// can always defer it.
func withHandshakeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= handshakeTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, handshakeTimeout)
}

func dial(ctx context.Context, scheme, addr string, signer ssh.Signer, tlsCfg *tls.Config, ctrl func(network, address string, c syscall.RawConn) error, resolver *net.Resolver) (net.Conn, error) {
	if signer == nil {
		return nil, errors.New("ssh443: no signer")
	}
	// Bound the entire sequence — TCP dial, TLS handshake and the WebSocket
	// upgrade — by handshakeTimeout unless the caller already set a tighter
	// deadline. Without this a caller passing context.Background() hangs on a
	// blackholed :443 until the OS gives up on the SYN.
	ctx, cancel := withHandshakeTimeout(ctx)
	defer cancel()
	defaultPort := "80"
	if scheme == "wss" {
		defaultPort = "443"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.Trim(addr, "[]")
		port = defaultPort
	} else if port == "" {
		port = defaultPort
	}
	targetAddr := net.JoinHostPort(host, port)
	d := net.Dialer{Control: ctrl, Resolver: resolver}
	proxyURL, err := proxyFromEnv(scheme, targetAddr)
	if err != nil {
		return nil, err
	}
	dialRaw := func(dctx context.Context) (net.Conn, error) {
		if proxyURL != nil {
			return dialViaHTTPProxy(dctx, &d, proxyURL, targetAddr)
		}
		return d.DialContext(dctx, "tcp", targetAddr)
	}
	var conn net.Conn
	if scheme == "wss" {
		var cfg *tls.Config
		if tlsCfg == nil {
			cfg = &tls.Config{
				ServerName:         host,
				MinVersion:         tls.VersionTLS12,
				NextProtos:         []string{"http/1.1"},
				ClientSessionCache: clientSessionCache,
			}
		} else {
			cfg = tlsCfg.Clone()
			if len(cfg.NextProtos) == 0 {
				cfg.NextProtos = []string{"http/1.1"}
			}
			if cfg.ClientSessionCache == nil {
				cfg.ClientSessionCache = clientSessionCache
			}
		}
		tc, err := dialTLSWithFallback(ctx, dialRaw, cfg, "ssh443: tls")
		if err != nil {
			return nil, err
		}
		conn = tc
	} else {
		raw, err := dialRaw(ctx)
		if err != nil {
			return nil, err
		}
		conn = raw
	}
	br, err := upgrade(ctx, conn, upgradeHost(scheme, host, port), signer)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newConn(conn, br), nil
}

// upgradeHost formats the HTTP Host header (and signed X-Tunn-Auth host) for
// the WebSocket upgrade, omitting the scheme's default port (:443 for wss, :80
// for ws) per RFC 9110 §7.2. TLS-terminating egress proxies routinely strip
// default ports from Host when forwarding upstream, which would otherwise
// break signature verification on r.Host.
func upgradeHost(scheme, host, port string) string {
	defaultPort := "80"
	if scheme == "wss" {
		defaultPort = "443"
	}
	if port == defaultPort {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, port)
}

// upgrade performs the HTTP/1.1 WebSocket handshake at "/" with the signed
// credential and returns the reader positioned at the first frame byte.
func upgrade(ctx context.Context, conn net.Conn, host string, signer ssh.Signer) (*bufio.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ssh443: upgrade: %w", err)
	}
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	ts := formatUnix(time.Now())
	token, err := authToken(signer, host, ts)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	sb.WriteString("GET / HTTP/1.1\r\n")
	sb.WriteString("Host: " + host + "\r\n")
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	sb.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	sb.WriteString(authHeader + ": " + token + "\r\n")
	sb.WriteString("\r\n")

	deadline := time.Now().Add(handshakeTimeout)
	if dl, ok := ctx.Deadline(); ok {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer func() {
		stop()
		_ = conn.SetDeadline(time.Time{})
	}()

	if _, err := io.WriteString(conn, sb.String()); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh443: upgrade: %w", ctx.Err())
		}
		return nil, err
	}
	br := bufio.NewReader(conn)
	status, headers, err := readResponseHead(br)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh443: upgrade: %w", ctx.Err())
		}
		return nil, fmt.Errorf("ssh443: upgrade: %w", err)
	}
	if status != "101" {
		if isAuthRejectedStatus(status, headers, br) {
			return nil, fmt.Errorf("%w: status %s", errUnauthorized, status)
		}
		return nil, fmt.Errorf("ssh443: upgrade: unexpected status %s", status)
	}
	if !headerHasToken(headers, "Connection", "upgrade") || !headerHasToken(headers, "Upgrade", "websocket") {
		return nil, errors.New("ssh443: upgrade: missing upgrade headers")
	}
	if got, want := headers.Get("Sec-WebSocket-Accept"), acceptKey(key); got != want {
		return nil, fmt.Errorf("ssh443: upgrade: bad accept %q", got)
	}
	if !stop() {
		return nil, fmt.Errorf("ssh443: upgrade: %w", ctx.Err())
	}
	return br, nil
}

// isAuthRejectedStatus reports whether a non-101 upgrade response indicates
// that the relay rejected the X-Tunn-Auth credential (so DialWithOptions
// should try the next key), rather than a proxy/server/captive-portal error
// (502/503/504/429/302/captive-portal 200).
//
// In addition to standard HTTP 401/403, the tunn.sh edge server (edgehttp)
// intentionally responds to an unrecognized upgrade key with HTTP 200 serving
// either the tunn.sh landing page (<title>tunn.sh</title>) or the relay
// pointer ("tunn.sh relay ..."). Inspecting a bounded body prefix lets us
// distinguish genuine relay rejections from arbitrary captive-portal 200s.
func isAuthRejectedStatus(status string, headers headerMap, br *bufio.Reader) bool {
	if status == "401" || status == "403" {
		return true
	}
	if status != "200" {
		return false
	}
	const maxProbe = 1024
	var buf [maxProbe]byte
	var n int
	if clStr := headers.Get("Content-Length"); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil || cl <= 0 {
			return false
		}
		want := min(cl, maxProbe)
		n, _ = io.ReadFull(br, buf[:want])
	} else {
		n, _ = br.Read(buf[:])
	}
	body := string(buf[:n])
	return strings.HasPrefix(body, "tunn.sh relay") || strings.Contains(body, "<title>tunn.sh</title>")
}

// authToken builds the X-Tunn-Auth credential: <base64url pubkey>.<ts>.<base64url sig>,
// where the signature is the SSH wire-marshaled *ssh.Signature (preserving
// sig.Format for RSA-SHA2 keys) covering the relay's exact upgrade message.
func authToken(signer ssh.Signer, host, ts string) (string, error) {
	msg := authDomain + "\nGET\n/\n" + host + "\n" + ts
	sig, err := signer.Sign(rand.Reader, []byte(msg))
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(signer.PublicKey().Marshal()) + "." + ts + "." +
		base64.RawURLEncoding.EncodeToString(ssh.Marshal(sig)), nil
}

// maxResponseHeadBytes bounds the total bytes read for the HTTP/1.1 status
// line and headers during the WebSocket upgrade handshake, preventing a hostile
// middlebox from exhausting memory while staying generous for corporate
// Kerberos/SSO/Set-Cookie proxies.
const maxResponseHeadBytes = 64 << 10 // 64 KiB

// readBoundedLine reads one '\n'-terminated line directly from br (without
// wrapping br in another bufio.Reader, which would over-read past \r\n\r\n into
// the first WebSocket frame), decrementing *remaining for every byte consumed.
func readBoundedLine(br *bufio.Reader, remaining *int) (string, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > *remaining {
			return "", fmt.Errorf("ssh443: HTTP response header exceeds %d bytes", maxResponseHeadBytes)
		}
		*remaining -= len(frag)
		if err == nil {
			if len(buf) == 0 {
				return string(frag), nil
			}
			buf = append(buf, frag...)
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		return "", err
	}
}

// readResponseHead reads an HTTP/1.1 status line and headers, leaving the
// reader at the first byte after the blank line (the first WebSocket frame).
func readResponseHead(br *bufio.Reader) (string, headerMap, error) {
	remaining := maxResponseHeadBytes
	line, err := readBoundedLine(br, &remaining)
	if err != nil {
		return "", nil, err
	}
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return "", nil, fmt.Errorf("bad status line %q", line)
	}
	h := headerMap{}
	for {
		line, err := readBoundedLine(br, &remaining)
		if err != nil {
			return "", nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return parts[1], h, nil
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return "", nil, fmt.Errorf("bad header %q", line)
		}
		h[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
}

type headerMap map[string]string

func (h headerMap) Get(k string) string { return h[strings.ToLower(k)] }

func headerHasToken(h headerMap, name, token string) bool {
	for _, f := range strings.Split(h.Get(name), ",") {
		if strings.EqualFold(strings.TrimSpace(f), token) {
			return true
		}
	}
	return false
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// DialURL is Dial for a ws:// or wss:// URL (the form the ProxyCommand bridge
// and the ssh config use).
func DialURL(ctx context.Context, raw string, signer ssh.Signer) (net.Conn, error) {
	return DialURLWithOptions(ctx, raw, signer, nil, nil)
}

// DialURLWithOptions is DialURL with an optional net.Dialer.Control hook (e.g.
// mobile VPN socket protection via Android VpnService.protect or Darwin
// IP_BOUND_IF) and an optional custom *net.Resolver (e.g. a protected direct
// DNS resolver inside a VPN extension so the relay hostname never resolves
// through the tunnel's own Fake-IP DNS).
func DialURLWithOptions(ctx context.Context, raw string, signer ssh.Signer, ctrl func(network, address string, c syscall.RawConn) error, resolver *net.Resolver) (net.Conn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "ws", "wss":
		return dial(ctx, u.Scheme, u.Host, signer, nil, ctrl, resolver)
	default:
		return nil, fmt.Errorf("ssh443: unsupported scheme %q", u.Scheme)
	}
}

// formatUnix renders a Unix timestamp as the decimal seconds the relay parses.
func formatUnix(t time.Time) string { return fmt.Sprintf("%d", t.Unix()) }
