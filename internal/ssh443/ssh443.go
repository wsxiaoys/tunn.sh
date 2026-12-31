// Package ssh443 dials the tunn.sh SSH service over HTTPS :443: it upgrades a
// binary WebSocket (RFC 6455) at the relay root via github.com/coder/websocket,
// authenticated by the caller's SSH key (the signed X-Tunn-Auth credential),
// and exposes the SSH byte stream spliced behind it as a net.Conn.
package ssh443

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

const (
	// authHeader is the signed upgrade credential the relay verifies before it
	// starts SSH (internal/edgehttp: sshAuthHeader).
	authHeader = "X-Tunn-Auth"
	// authDomain is the fixed first line of the string the caller signs; it is
	// domain separation, not a URL (internal/edgehttp: sshAuthMessage).
	authDomain = "tunn.sh-ssh-443"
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
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ssh443: upgrade: %w", err)
	}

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
	hostHeader := upgradeHost(scheme, host, port)

	proxyURL, err := proxyFromEnv(scheme, targetAddr)
	if err != nil {
		return nil, err
	}
	token, err := authToken(signer, hostHeader, formatUnix(time.Now()))
	if err != nil {
		return nil, err
	}

	d := net.Dialer{Control: ctrl, Resolver: resolver}
	dialRaw := func(dctx context.Context) (net.Conn, error) {
		if proxyURL != nil {
			return dialViaHTTPProxy(dctx, &d, proxyURL, targetAddr)
		}
		return d.DialContext(dctx, "tcp", targetAddr)
	}

	var (
		addrMu     sync.Mutex
		localAddr  net.Addr
		remoteAddr net.Addr
	)
	recordAddrs := func(c net.Conn) {
		if c == nil {
			return
		}
		addrMu.Lock()
		localAddr = c.LocalAddr()
		remoteAddr = c.RemoteAddr()
		addrMu.Unlock()
	}

	// http.Transport strips the request context's deadline from the dctx passed
	// to DialContext / DialTLSContext (canceling it asynchronously instead).
	// Re-attach ctx's deadline so mlkemProbeBudget and dialViaHTTPProxy see the
	// exact caller/handshake budget.
	withDialDeadline := func(dctx context.Context) (context.Context, context.CancelFunc) {
		if dl, ok := ctx.Deadline(); ok {
			if ddl, dok := dctx.Deadline(); !dok || dl.Before(ddl) {
				return context.WithDeadline(dctx, dl)
			}
		}
		return dctx, func() {}
	}

	tr := &http.Transport{
		DisableKeepAlives:  true,
		DisableCompression: true,
		ForceAttemptHTTP2:  false,
		TLSNextProto:       map[string]func(string, *tls.Conn) http.RoundTripper{},
		Proxy:              nil,
	}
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
		tr.DialTLSContext = func(dctx context.Context, _, _ string) (net.Conn, error) {
			dctx, dcancel := withDialDeadline(dctx)
			defer dcancel()
			tc, derr := dialTLSWithFallback(dctx, dialRaw, cfg, "ssh443: tls")
			if derr != nil {
				return nil, derr
			}
			recordAddrs(tc)
			return tc, nil
		}
	} else {
		tr.DialContext = func(dctx context.Context, _, _ string) (net.Conn, error) {
			dctx, dcancel := withDialDeadline(dctx)
			defer dcancel()
			raw, derr := dialRaw(dctx)
			if derr != nil {
				return nil, derr
			}
			recordAddrs(raw)
			return raw, nil
		}
	}

	hc := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	dialURL := scheme + "://" + hostHeader + "/"
	ws, resp, err := websocket.Dial(ctx, dialURL, &websocket.DialOptions{
		HTTPClient: hc,
		HTTPHeader: http.Header{authHeader: {token}},
		Host:       hostHeader,
	})
	if err != nil {
		tr.CloseIdleConnections()
		if isAuthRejectedResponse(resp) {
			return nil, fmt.Errorf("%w: status %d", errUnauthorized, resp.StatusCode)
		}
		return nil, fmt.Errorf("ssh443: upgrade: %w", err)
	}

	addrMu.Lock()
	la, ra := localAddr, remoteAddr
	addrMu.Unlock()
	return newWSConn(ws, la, ra), nil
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

// isAuthRejectedResponse reports whether a non-101 upgrade response indicates
// that the relay rejected the X-Tunn-Auth credential (so DialWithOptions
// should try the next key), rather than a proxy/server/captive-portal error
// (502/503/504/429/302/captive-portal 200).
//
// In addition to standard HTTP 401/403, the tunn.sh edge server (edgehttp)
// intentionally responds to an unrecognized upgrade key with HTTP 200 serving
// either the tunn.sh landing page (<title>tunn.sh</title>) or the relay
// pointer ("tunn.sh relay ..."). coder/websocket buffers up to 1024 bytes of
// resp.Body on non-101 responses, letting us distinguish genuine relay
// rejections from arbitrary captive-portal 200s.
func isAuthRejectedResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return true
	case http.StatusOK:
		if resp.Body == nil {
			return false
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		body := string(b)
		return strings.HasPrefix(body, "tunn.sh relay") || strings.Contains(body, "<title>tunn.sh</title>")
	default:
		return false
	}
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
