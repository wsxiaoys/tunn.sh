package node

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/httprewrite"
)

// forwardConn routes an accepted direct-tcpip loopback stream either to the
// identity-injecting HTTP/1.x reverse proxy (when the client speaks first with
// an HTTP/1.x method) or directly to transparent L4 TCP splicing via
// httprewrite.SniffAndDispatch.
func (s *innerServer) forwardConn(ch ssh.Channel, c net.Conn, host string, port int, fp string) {
	httprewrite.SniffAndDispatch(ch, nil, c, httprewrite.SniffConfig{
		Methods:               httprewrite.ForwardingHTTP1Methods,
		CloseClientOnFallback: true,
		OnHTTP: func(br *bufio.Reader, _ io.ReadWriteCloser) {
			s.serveHTTPForward(ch, br, c, host, port, fp)
		},
	})
}

// serveHTTPForward proxies HTTP/1.x traffic arriving on ch (with peeked bytes
// in br) to the loopback target (reusing the already-dialed c for the first
// backend connection). Every request has incoming X-Tunn-* headers stripped,
// verified caller identity headers injected, and Host preserved untouched.
func (s *innerServer) serveHTTPForward(ch ssh.Channel, br *bufio.Reader, c net.Conn, host string, port int, fp string) {
	cc := newChannelConn(ch, br)
	defer func() {
		_ = cc.Close()
		<-cc.readDone
	}()

	var preDialMu sync.Mutex
	preDialed := c

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			preDialMu.Lock()
			conn := preDialed
			preDialed = nil
			preDialMu.Unlock()
			if conn != nil {
				return conn, nil
			}
			return dialLoopbackContext(ctx, host, port)
		},
		DisableCompression: true,
		MaxIdleConns:       4,
		IdleConnTimeout:    90 * time.Second,
	}
	defer func() {
		transport.CloseIdleConnections()
		preDialMu.Lock()
		unused := preDialed
		preDialed = nil
		preDialMu.Unlock()
		if unused != nil {
			_ = unused.Close()
		}
	}()

	targetHost := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = targetHost
			pr.Out.Host = pr.In.Host

			for k := range pr.Out.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
					delete(pr.Out.Header, k)
				}
			}

			name, room, key := s.callerIdentity(fp)
			if key != "" {
				pr.Out.Header.Set("X-Tunn-Key", key)
			}
			if name != "" {
				pr.Out.Header.Set("X-Tunn-Name", name)
			}
			if room != "" {
				pr.Out.Header.Set("X-Tunn-Room", room)
			}
		},
	}

	srv := &http.Server{
		Handler:  proxy,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	if s.ctx != nil {
		srv.BaseContext = func(net.Listener) context.Context { return s.ctx }
	}

	ln := newSingleConnListener(cc, cc.closed)
	_ = srv.Serve(ln)
}

// singleConnListener yields one pre-accepted net.Conn and then blocks on its
// completion so http.Server.Serve stays alive for the lifetime of the
// connection (including Keep-Alive and hijacked WebSockets).
type singleConnListener struct {
	conn      net.Conn
	done      <-chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	served    bool
}

func newSingleConnListener(conn net.Conn, done <-chan struct{}) *singleConnListener {
	return &singleConnListener{
		conn:   conn,
		done:   done,
		closed: make(chan struct{}),
	}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if !l.served {
		l.served = true
		return l.conn, nil
	}
	select {
	case <-l.done:
	case <-l.closed:
	}
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// connDeadline implements reusable net.Conn read deadlines for ssh.Channel,
// which does not natively support SetReadDeadline. http.Server relies on
// SetReadDeadline(aLongTimeAgo) to abort its background disconnect-detection
// read between Keep-Alive requests.
type connDeadline struct {
	mu     sync.Mutex
	gen    uint64
	timer  *time.Timer
	cancel chan struct{}
}

func newConnDeadline() *connDeadline {
	return &connDeadline{cancel: make(chan struct{})}
}

func (d *connDeadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}

	expired := isClosedChan(d.cancel)
	if t.IsZero() {
		if expired {
			d.cancel = make(chan struct{})
		}
		return
	}
	if dur := time.Until(t); dur <= 0 {
		if !expired {
			close(d.cancel)
		}
		return
	} else {
		if expired {
			d.cancel = make(chan struct{})
		}
		gen := d.gen
		ch := d.cancel
		d.timer = time.AfterFunc(dur, func() {
			d.mu.Lock()
			if d.gen == gen && !isClosedChan(ch) {
				close(ch)
			}
			d.mu.Unlock()
		})
	}
}

func (d *connDeadline) stop() {
	d.mu.Lock()
	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
}

func (d *connDeadline) wait() <-chan struct{} {
	d.mu.Lock()
	ch := d.cancel
	d.mu.Unlock()
	return ch
}

func isClosedChan(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type chanReadChunk struct {
	data []byte
	err  error
}

var channelLoopbackAddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}

// channelConn adapts an ssh.Channel (plus its already-peeked bufio.Reader) to
// net.Conn with working SetReadDeadline support and bounded read-ahead so SSH
// window flow control stays intact.
type channelConn struct {
	ch       ssh.Channel
	br       *bufio.Reader
	chunks   chan chanReadChunk
	readDone chan struct{}

	// Owned by the single active reader (http.Server connReader or hijacked
	// ReverseProxy).
	pending []byte
	readErr error

	readDL    *connDeadline
	closed    chan struct{}
	closeOnce sync.Once
}

func newChannelConn(ch ssh.Channel, br *bufio.Reader) *channelConn {
	cc := &channelConn{
		ch:       ch,
		br:       br,
		chunks:   make(chan chanReadChunk),
		readDone: make(chan struct{}),
		readDL:   newConnDeadline(),
		closed:   make(chan struct{}),
	}
	go cc.readLoop()
	return cc
}

func (c *channelConn) readLoop() {
	defer close(c.readDone)
	defer close(c.chunks)
	for {
		buf := make([]byte, 32*1024)
		n, err := c.br.Read(buf)
		if n > 0 || err != nil {
			select {
			case c.chunks <- chanReadChunk{data: buf[:n], err: err}:
			case <-c.closed:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *channelConn) Read(p []byte) (int, error) {
	dl := c.readDL.wait()
	select {
	case <-dl:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}

	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		return n, nil
	}
	if c.readErr != nil {
		err := c.readErr
		c.readErr = nil
		return 0, err
	}

	select {
	case chunk, ok := <-c.chunks:
		if !ok {
			return 0, io.EOF
		}
		if len(chunk.data) > 0 {
			n := copy(p, chunk.data)
			if n < len(chunk.data) {
				c.pending = chunk.data[n:]
				c.readErr = chunk.err
				return n, nil
			}
			return n, chunk.err
		}
		return 0, chunk.err
	case <-dl:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *channelConn) Write(p []byte) (int, error) { return c.ch.Write(p) }

func (c *channelConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.readDL.stop()
		close(c.closed)
		err = c.ch.Close()
	})
	return err
}

func (c *channelConn) LocalAddr() net.Addr                { return channelLoopbackAddr }
func (c *channelConn) RemoteAddr() net.Addr               { return channelLoopbackAddr }
func (c *channelConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *channelConn) SetReadDeadline(t time.Time) error  { c.readDL.set(t); return nil }
func (c *channelConn) SetWriteDeadline(t time.Time) error { return nil }
