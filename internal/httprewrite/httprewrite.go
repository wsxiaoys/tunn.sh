// Package httprewrite provides shared HTTP Host, Origin, Referer, and Location
// header rewriting, X-Tunn-* header/trailer stripping, interim 1xx response
// handling, and canonical <node>.tunn:<port> origin normalization across
// tunn.sh HTTP proxy and forwarding paths.
package httprewrite

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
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

const xTunnHeaderPrefix = "x-tunn-"

// StripXTunnHeaders deletes every header key starting with "x-tunn-"
// (case-insensitive) without allocating, so untrusted HTTP callers can never
// spoof tunn.sh identity headers (X-Tunn-Key, X-Tunn-Name, X-Tunn-Room, etc.).
func StripXTunnHeaders(h http.Header) {
	for k := range h {
		if len(k) >= len(xTunnHeaderPrefix) && strings.EqualFold(k[:len(xTunnHeaderPrefix)], xTunnHeaderPrefix) {
			delete(h, k)
		}
	}
}

// StripXTunn removes all X-Tunn-* keys from both req.Header and req.Trailer.
// It is a no-op when req is nil.
func StripXTunn(req *http.Request) {
	if req == nil {
		return
	}
	StripXTunnHeaders(req.Header)
	StripXTunnHeaders(req.Trailer)
}

// MaxInterimResponses bounds the number of consecutive HTTP/1.1 interim 1xx
// responses (excluding 101 Switching Protocols) accepted before a final
// response, preventing a malicious upstream from looping a proxy forever.
const MaxInterimResponses = 8

// ErrTooManyInterimResponses is returned by ReadFinalResponse when an upstream
// emits more than MaxInterimResponses consecutive interim 1xx responses.
var ErrTooManyInterimResponses = errors.New("httprewrite: too many interim 1xx responses")

// ReadFinalResponse reads HTTP responses from rbr for req until a final
// response (status < 100, >= 200, or 101 Switching Protocols) arrives.
//
// Per RFC 9110 §15.2, interim 1xx responses (other than 101) are forwarded to
// interimDst only when interimDst != nil and the client request is HTTP/1.1 or
// newer (req == nil || req.ProtoAtLeast(1, 1)); for HTTP/1.0 clients they are
// consumed and discarded. If interimDst implements Flush() error (such as
// *bufio.Writer), it is flushed after each forwarded 1xx response.
//
// At most MaxInterimResponses consecutive interim 1xx responses are accepted;
// exceeding the cap returns ErrTooManyInterimResponses.
func ReadFinalResponse(rbr *bufio.Reader, req *http.Request, interimDst io.Writer) (*http.Response, error) {
	forwardInterim := interimDst != nil && (req == nil || req.ProtoAtLeast(1, 1))
	flusher, _ := interimDst.(interface{ Flush() error })

	for interim := 0; ; {
		resp, err := http.ReadResponse(rbr, req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 100 || resp.StatusCode >= 200 || resp.StatusCode == http.StatusSwitchingProtocols {
			return resp, nil
		}
		interim++
		if interim > MaxInterimResponses {
			_ = resp.Body.Close()
			return nil, ErrTooManyInterimResponses
		}
		if forwardInterim {
			resp.Close = false
			writeErr := resp.Write(interimDst)
			_ = resp.Body.Close()
			if writeErr != nil {
				return nil, writeErr
			}
			if flusher != nil {
				if flushErr := flusher.Flush(); flushErr != nil {
					return nil, flushErr
				}
			}
		} else {
			_ = resp.Body.Close()
		}
	}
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

// StandardHTTP1Methods are the HTTP/1.x request method prefixes matched by
// HTTP/1.x Host-header rewriting (including CONNECT and TRACE).
var StandardHTTP1Methods = []string{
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

// ForwardingHTTP1Methods are the HTTP/1.x request method prefixes intercepted
// by direct-tcpip identity forwarding. CONNECT and TRACE are intentionally
// omitted so HTTP tunnel proxies on loopback fall through to transparent L4
// forwarding.
var ForwardingHTTP1Methods = []string{
	"GET ",
	"POST ",
	"PUT ",
	"DELETE ",
	"PATCH ",
	"HEAD ",
	"OPTIONS ",
}

// HasHTTP1MethodPrefix peeks without consuming from br to decide whether the
// caller's opening bytes match one of prefixes (each an HTTP/1.x method
// followed by a space; defaults to StandardHTTP1Methods when empty). It
// handles fragmented reads incrementally up to the longest prefix and returns
// false as soon as an early byte rules out every method, so non-HTTP protocols
// (TLS 0x16, SSH, Redis, Postgres, binary protocols) never wait for extra bytes.
func HasHTTP1MethodPrefix(br *bufio.Reader, prefixes []string) bool {
	if len(prefixes) == 0 {
		prefixes = StandardHTTP1Methods
	}
	maxPrefix := 0
	for _, m := range prefixes {
		if len(m) > maxPrefix {
			maxPrefix = len(m)
		}
	}
	for n := 1; n <= maxPrefix; n++ {
		if b := br.Buffered(); b > n {
			n = min(b, maxPrefix)
		}
		buf, err := br.Peek(n)
		if len(buf) == 0 {
			return false
		}
		s := string(buf)
		couldMatch := false
		for _, m := range prefixes {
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

const spliceCopyBufSize = 32 << 10

var spliceCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, spliceCopyBufSize)
		return &b
	},
}

func copyWithPooledBuf(dst io.Writer, src io.Reader) {
	if wt, ok := src.(io.WriterTo); ok {
		_, _ = wt.WriteTo(dst)
		return
	}
	if rt, ok := dst.(io.ReaderFrom); ok {
		_, _ = rt.ReadFrom(src)
		return
	}
	bp := spliceCopyBufPool.Get().(*[]byte)
	defer spliceCopyBufPool.Put(bp)
	_, _ = io.CopyBuffer(dst, src, *bp)
}

// SpliceStreams copies bytes both ways between client and remote using optional
// pre-buffered readers (nil reads directly from the corresponding endpoint),
// half-closing each direction as its source ends so request/response protocols
// see a clean EOF in both directions.
//
// When clientIdle > 0 and client supports SetReadDeadline, once remote->client
// ends and client's write side is half-closed, SpliceStreams sets a read
// deadline of clientIdle on client so a peer that never half-closes cannot pin
// the splice (or any pooled backend slot) forever. remote is always closed on
// exit; client is closed when closeClient is true.
func SpliceStreams(client io.ReadWriteCloser, clientReader io.Reader, remote io.ReadWriteCloser, remoteReader io.Reader, clientIdle time.Duration, closeClient bool) {
	if clientReader == nil {
		clientReader = client
	}
	if remoteReader == nil {
		remoteReader = remote
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyWithPooledBuf(remote, clientReader)
		closeWrite(remote)
	}()
	copyWithPooledBuf(client, remoteReader)
	closeWrite(client)
	if clientIdle > 0 {
		if rd, ok := client.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = rd.SetReadDeadline(time.Now().Add(clientIdle))
		}
	}
	<-done
	if closeClient {
		_ = client.Close()
	}
	_ = remote.Close()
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
	SpliceStreams(client, clientReader, remote, nil, clientIdle, false)
}

// SniffConfig configures SniffAndDispatch.
type SniffConfig struct {
	// Methods lists the HTTP/1.x method prefixes (including trailing space)
	// that dispatch to OnHTTP. Defaults to StandardHTTP1Methods when empty.
	Methods []string

	// ClientIdle is passed to SpliceStreams on L4 fallback.
	ClientIdle time.Duration

	// CloseClientOnFallback controls whether client is closed when an L4
	// fallback splice finishes (remote is always closed).
	CloseClientOnFallback bool

	// OnHTTP handles streams where the client spoke first with a matching
	// HTTP/1.x method prefix. clientReader holds any peeked client bytes;
	// remote is ready to read the server's response (the original remote when
	// remote supports SetReadDeadline, or a replay wrapper otherwise).
	OnHTTP func(clientReader *bufio.Reader, remote io.ReadWriteCloser)
}

// SniffAndDispatch races initial readability on client vs remote so
// server-speaks-first protocols (SSH, SMTP, MySQL, FTP, etc.) fall through
// immediately to bidirectional L4 splicing with zero artificial delay. When the
// client speaks first with a method matching cfg.Methods and cfg.OnHTTP is
// non-nil, it invokes cfg.OnHTTP with the buffered client reader and remote;
// otherwise it splices both directions transparently with all buffered/probed
// bytes preserved.
//
// Neither endpoint is required to support SetReadDeadline; whichever side
// implements SetReadDeadline is interrupted cleanly when the other speaks first.
func SniffAndDispatch(client io.ReadWriteCloser, br *bufio.Reader, remote io.ReadWriteCloser, cfg SniffConfig) {
	if br == nil {
		br = bufio.NewReader(client)
	}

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
	case clientErr := <-clientCh:
		if rd, ok := remote.(interface{ SetReadDeadline(time.Time) error }); ok && rd.SetReadDeadline(time.Now()) == nil {
			rRes := <-remoteCh
			_ = rd.SetReadDeadline(time.Time{})

			err := rRes.err
			if isTimeoutErr(err) {
				err = nil
			}
			if clientErr != nil || rRes.has || err != nil {
				var remoteReader io.Reader = remote
				if rRes.has || err != nil {
					remoteReader = &preReadRWC{
						ReadWriteCloser: remote,
						done:            true,
						b:               rRes.b,
						has:             rRes.has,
						err:             err,
					}
				}
				SpliceStreams(client, br, remote, remoteReader, cfg.ClientIdle, cfg.CloseClientOnFallback)
				return
			}
			if cfg.OnHTTP != nil && HasHTTP1MethodPrefix(br, cfg.Methods) {
				cfg.OnHTTP(br, remote)
				return
			}
			SpliceStreams(client, br, remote, remote, cfg.ClientIdle, cfg.CloseClientOnFallback)
			return
		}

		wrappedRemote := &preReadRWC{ReadWriteCloser: remote, ch: remoteCh}
		if clientErr != nil {
			SpliceStreams(client, br, wrappedRemote, wrappedRemote, cfg.ClientIdle, cfg.CloseClientOnFallback)
			return
		}
		if cfg.OnHTTP != nil && HasHTTP1MethodPrefix(br, cfg.Methods) {
			cfg.OnHTTP(br, wrappedRemote)
			return
		}
		SpliceStreams(client, br, wrappedRemote, wrappedRemote, cfg.ClientIdle, cfg.CloseClientOnFallback)

	case rRes := <-remoteCh:
		var clientReader io.Reader
		if cd, ok := client.(interface{ SetReadDeadline(time.Time) error }); ok && cd.SetReadDeadline(time.Now()) == nil {
			<-clientCh
			_ = cd.SetReadDeadline(time.Time{})
			clientReader = br
		} else {
			clientReader = &deferredBufReader{br: br, firstCh: clientCh}
		}
		remoteReader := &preReadRWC{
			ReadWriteCloser: remote,
			done:            true,
			b:               rRes.b,
			has:             rRes.has,
			err:             rRes.err,
		}
		SpliceStreams(client, clientReader, remote, remoteReader, cfg.ClientIdle, cfg.CloseClientOnFallback)
	}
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
	SniffAndDispatch(c, br, remote, SniffConfig{
		Methods:    StandardHTTP1Methods,
		ClientIdle: clientIdle,
		OnHTTP: func(clientReader *bufio.Reader, wrappedRemote io.ReadWriteCloser) {
			rewriteHTTPStream(c, clientReader, wrappedRemote, origHost, port, clientIdle)
		},
	})
}

func rewriteHTTPStream(c net.Conn, br *bufio.Reader, wrappedRemote io.ReadWriteCloser, origHost, port string, clientIdle time.Duration) {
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

		resp, err := ReadFinalResponse(rbr, req, c)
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

func isTimeoutErr(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// deferredBufReader waits for the initial br.Peek(1) goroutine to finish before
// reading from br, guaranteeing exclusive ownership of br without races when
// client does not implement SetReadDeadline (e.g. ssh.Channel).
type deferredBufReader struct {
	br      *bufio.Reader
	firstCh <-chan error
	ready   bool
	err     error
}

func (d *deferredBufReader) Read(p []byte) (int, error) {
	if !d.ready {
		d.err = <-d.firstCh
		d.ready = true
	}
	if d.br.Buffered() > 0 {
		return d.br.Read(p)
	}
	if d.err != nil {
		err := d.err
		d.err = nil
		return 0, err
	}
	return d.br.Read(p)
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
