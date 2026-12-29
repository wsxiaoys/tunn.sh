package edgehttp

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/metrics"
)

const exposeInterEdgeResponseHeaderTimeout = 35 * time.Second

// exposeInterEdgeOpenTimeout bounds the inter-edge expose Open/Result exchange.
// It is a variable so tests can shorten it to exercise stream deadline timeouts.
var exposeInterEdgeOpenTimeout = interedge.OpenTimeout

var errExposeRemoteNotFound = errors.New("expose: remote route not found")

func normalizeExposeDomain(raw string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(raw)), ".")
}

// stripXTunnHeaders deletes every header key starting with "x-tunn-"
// (case-insensitive) so public HTTP callers can never spoof caller identity
// headers (X-Tunn-Key, X-Tunn-Name, X-Tunn-Room, etc.).
func stripXTunnHeaders(h http.Header) {
	for k := range h {
		if len(k) >= 7 && strings.EqualFold(k[:7], "x-tunn-") {
			delete(h, k)
		}
	}
}

func (s *Server) serveExpose(w http.ResponseWriter, r *http.Request, label string) {
	if s.cfg.Expose == nil {
		s.cfg.Metrics.IncExposeRequest(http.StatusNotFound)
		http.NotFound(w, r)
		return
	}
	res, ok, err := s.cfg.Expose.LookupContext(r.Context(), label)
	if err != nil {
		s.log().Warn("expose lookup failed", "label", label, "err", err)
		s.cfg.Metrics.IncExposeRequest(http.StatusServiceUnavailable)
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		s.cfg.Metrics.IncExposeRequest(http.StatusNotFound)
		http.NotFound(w, r)
		return
	}
	if res.Local != nil {
		serveLocalExpose(w, r, res.Local, s.cfg.Metrics, s.log(), false, true)
		return
	}
	if res.RemoteEdgeAddr != "" {
		s.serveRemoteExpose(w, r, label, res.RemoteEdgeAddr, res.Lease)
		return
	}
	s.cfg.Metrics.IncExposeRequest(http.StatusNotFound)
	http.NotFound(w, r)
}

func serveLocalExpose(
	w http.ResponseWriter,
	r *http.Request,
	rt *expose.Route,
	m *metrics.Metrics,
	log *slog.Logger,
	fromInterEdge bool,
	recordMetrics bool,
) {
	start := time.Now()
	rcfg := rt.Config()

	ew := &exposeResponseWriter{ResponseWriter: w}
	var reqCounter *countingReadCloser
	if r.Body != nil {
		reqCounter = &countingReadCloser{ReadCloser: r.Body}
		r = r.Clone(r.Context())
		r.Body = reqCounter
	}

	defer func() {
		status := ew.statusCode()
		totalBytes := ew.bytes.Load()
		if reqCounter != nil {
			totalBytes += reqCounter.n.Load()
		}
		if recordMetrics && status > 0 {
			m.IncExposeRequest(status)
		}
		if recordMetrics && totalBytes > 0 {
			m.AddExposeBytes(totalBytes)
		}
		rt.LogAccess(expose.AccessLogEntry{
			Time:     start,
			Host:     r.Host,
			Method:   r.Method,
			Path:     r.URL.RequestURI(),
			Status:   status,
			Duration: time.Since(start),
			Bytes:    totalBytes,
		})
	}()

	if rcfg.HasBasicAuth() {
		user, pass, ok := r.BasicAuth()
		userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(rcfg.BasicAuthUser))
		passMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(rcfg.BasicAuthPass))
		if !ok || (userMatch&passMatch) != 1 {
			m.IncExposeRejected("auth")
			ew.Header().Set("WWW-Authenticate", `Basic realm="tunn.sh"`)
			http.Error(ew, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}

	if rt.Transport == nil {
		if rt.Handler != nil {
			out := r.Clone(r.Context())
			stripXTunnHeaders(out.Header)
			stripXTunnHeaders(out.Trailer)
			origHost := r.Host
			if rcfg.PreserveHost {
				out.Host = origHost
			} else {
				out.Host = "localhost"
			}
			out.Header.Set("X-Forwarded-Host", origHost)
			out.Header.Set("X-Forwarded-Proto", "https")
			rt.Handler.ServeHTTP(ew, out)
			return
		}
		http.Error(ew, "Bad Gateway", http.StatusBadGateway)
		return
	}

	rp := &httputil.ReverseProxy{
		Transport:     rt.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			stripXTunnHeaders(pr.Out.Header)
			stripXTunnHeaders(pr.Out.Trailer)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "localhost"
			if rcfg.PreserveHost {
				pr.Out.Host = pr.In.Host
			} else {
				pr.Out.Host = "localhost"
			}
			if fromInterEdge {
				if xff := pr.In.Header.Values("X-Forwarded-For"); len(xff) > 0 {
					pr.Out.Header["X-Forwarded-For"] = slices.Clone(xff)
				}
			} else {
				pr.SetXForwarded()
			}
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Debug("expose proxy error", "host", rt.HostLabel, "err", err)
			var ne net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
				http.Error(rw, "Gateway Timeout", http.StatusGatewayTimeout)
				return
			}
			http.Error(rw, "Bad Gateway", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(ew, r)
}

func (s *Server) serveRemoteExpose(w http.ResponseWriter, r *http.Request, label, remoteEdgeAddr string, lease expose.Lease) {
	if s.cfg.Peers == nil {
		s.cfg.Metrics.IncExposeRequest(http.StatusBadGateway)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}

	ew := &exposeResponseWriter{ResponseWriter: w}
	var reqCounter *countingReadCloser
	if r.Body != nil {
		reqCounter = &countingReadCloser{ReadCloser: r.Body}
		r = r.Clone(r.Context())
		r.Body = reqCounter
	}

	defer func() {
		status := ew.statusCode()
		totalBytes := ew.bytes.Load()
		if reqCounter != nil {
			totalBytes += reqCounter.n.Load()
		}
		if status > 0 {
			s.cfg.Metrics.IncExposeRequest(status)
		}
		if totalBytes > 0 {
			s.cfg.Metrics.AddExposeBytes(totalBytes)
		}
	}()

	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return dialInterEdgeExpose(dialCtx, s.cfg.Peers, remoteEdgeAddr, lease, label)
		},
		DisableKeepAlives:     true,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: exposeInterEdgeResponseHeaderTimeout,
	}
	defer tr.CloseIdleConnections()

	rp := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			stripXTunnHeaders(pr.Out.Header)
			stripXTunnHeaders(pr.Out.Trailer)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "interedge"
			// Preserve the original public Host so the holding edge can apply
			// --preserve-host, X-Forwarded-Host, and access logging accurately.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, errExposeRemoteNotFound) {
				http.NotFound(rw, req)
				return
			}
			s.log().Warn("inter-edge expose forward failed", "label", label, "edge", remoteEdgeAddr, "err", err)
			var ne net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
				http.Error(rw, "Gateway Timeout", http.StatusGatewayTimeout)
				return
			}
			http.Error(rw, "Bad Gateway", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(ew, r)
}

func isInterEdgeTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, yamux.ErrTimeout) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isInterEdgeSessionError(sess *yamux.Session, err error) bool {
	if sess.IsClosed() {
		return true
	}
	return errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, yamux.ErrRemoteGoAway) ||
		errors.Is(err, yamux.ErrConnectionReset) ||
		errors.Is(err, yamux.ErrStreamsExhausted) ||
		errors.Is(err, net.ErrClosed)
}

// abortInterEdgeStream ends c in both directions at once. hashicorp/yamux v0.1.2
// Stream.Close only sends a FIN (waking blocked writes) and does not wake a
// goroutine blocked in Stream.Read; expiring the read deadline wakes blocked
// reads immediately (matching internal/mesh/splice.go abort semantics).
func abortInterEdgeStream(c net.Conn) {
	// Expire deadlines BEFORE Close so a stalled yamux sendClose (which blocks
	// on ConnectionWriteTimeout under hashicorp/yamux#192) cannot delay waking
	// a blocked Read.
	_ = c.SetDeadline(time.Now())
	_ = c.Close()
}

// abortOnCloseConn wraps an inter-edge stream so Close aborts both read and
// write directions immediately (waking any goroutine blocked in yamux
// Stream.Read, such as httputil.ReverseProxy's WebSocket splice copiers) and
// closes the closed channel once torn down.
type abortOnCloseConn struct {
	net.Conn
	closeOnce sync.Once
	closed    chan struct{}
}

func newAbortOnCloseConn(c net.Conn) *abortOnCloseConn {
	return &abortOnCloseConn{
		Conn:   c,
		closed: make(chan struct{}),
	}
}

func (c *abortOnCloseConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		_ = c.Conn.SetDeadline(time.Now())
		err = c.Conn.Close()
		close(c.closed)
	})
	return err
}

func dialInterEdgeExpose(ctx context.Context, peers *interedge.Pool, remoteEdgeAddr string, lease expose.Lease, label string) (net.Conn, error) {
	if peers == nil {
		return nil, errors.New("inter-edge pool unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sess, err := peers.DataSession(ctx, remoteEdgeAddr)
		if err != nil {
			return nil, err
		}
		if lease.EdgeID != "" && sess.Edge != lease.EdgeID {
			_ = sess.Close()
			if attempt == 0 {
				continue
			}
			return nil, fmt.Errorf("inter-edge peer mismatch at %s: got %s, want %s", remoteEdgeAddr, sess.Edge, lease.EdgeID)
		}
		// Apply only the stream-level OpenTimeout as the yamux deadline and let
		// OpenAndWriteBounded / context.AfterFunc enforce ctx cancellation and
		// deadline. Clamping the yamux deadline to ctx.Deadline() races yamux's
		// timer against ctx's own timer, allowing ReadResult to return
		// yamux.ErrTimeout before ctx.Err() becomes context.DeadlineExceeded.
		deadline := time.Now().Add(exposeInterEdgeOpenTimeout)
		open := interedge.Open{
			Room:   lease.RoomID,
			Target: label,
			Kind:   interedge.KindExposeHTTP,
		}
		st, err := interedge.OpenAndWriteBounded(ctx, sess.Session, deadline, func(st *yamux.Stream) error {
			return interedge.WriteOpen(st, open)
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !isInterEdgeTimeoutError(err) && isInterEdgeSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, err
		}
		_ = st.SetReadDeadline(deadline)
		stopCancel := context.AfterFunc(ctx, func() {
			abortInterEdgeStream(st)
		})
		result, err := interedge.ReadResult(st)
		if err != nil {
			if stopCancel() {
				abortInterEdgeStream(st)
			} else {
				_ = st.SetDeadline(time.Now())
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !isInterEdgeTimeoutError(err) && isInterEdgeSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, err
		}
		if !stopCancel() {
			_ = st.SetDeadline(time.Now())
			return nil, ctx.Err()
		}
		if result == interedge.ResultOffline {
			abortInterEdgeStream(st)
			return nil, errExposeRemoteNotFound
		}
		if result != interedge.ResultOK {
			abortInterEdgeStream(st)
			return nil, fmt.Errorf("inter-edge expose rejected: %s", result)
		}
		_ = st.SetDeadline(time.Time{})
		return newAbortOnCloseConn(st), nil
	}
	return nil, errors.New("inter-edge expose dial failed")
}

// ServeInterEdgeExpose serves one inter-edge stream carrying a forwarded
// public expose HTTP/WebSocket/SSE request for hostLabel against this edge's
// local expose registry. It never forwards to another edge.
func ServeInterEdgeExpose(ctx context.Context, st net.Conn, hostLabel string, reg *expose.Registry, m *metrics.Metrics, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	rt, ok := reg.LookupLocal(hostLabel)
	if !ok {
		_ = interedge.WriteResult(st, interedge.ResultOffline)
		abortInterEdgeStream(st)
		return
	}
	if err := interedge.WriteResult(st, interedge.ResultOK); err != nil {
		abortInterEdgeStream(st)
		return
	}
	_ = st.SetDeadline(time.Time{})

	ac := newAbortOnCloseConn(st)
	ln := newSingleConnListener(ac)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveLocalExpose(w, r, rt, m, log, true, false)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
		BaseContext: func(net.Listener) context.Context {
			if ctx != nil {
				return ctx
			}
			return context.Background()
		},
		ConnState: func(_ net.Conn, cs http.ConnState) {
			if cs == http.StateClosed || cs == http.StateHijacked {
				_ = ln.Close()
			}
		},
	}
	srv.SetKeepAlivesEnabled(false)
	if ctx != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = ln.Close()
			_ = ac.Close()
		})
		defer stop()
	}
	_ = srv.Serve(ln)
	if ln.wasAccepted() {
		// For hijacked connections (WebSockets), srv.Serve returns as soon as
		// http.StateHijacked closes ln while httputil.ReverseProxy is still
		// splicing ac. Wait until ac is actually closed so ctx cancellation
		// stays armed and both directions tear down cleanly.
		<-ac.closed
	} else {
		_ = ac.Close()
	}
}

type singleConnListener struct {
	conn      net.Conn
	acceptOne sync.Once
	accepted  atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
}

func newSingleConnListener(c net.Conn) *singleConnListener {
	return &singleConnListener{
		conn:   c,
		closed: make(chan struct{}),
	}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.acceptOne.Do(func() {
		l.accepted.Store(true)
		c = l.conn
	})
	if c != nil {
		return c, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *singleConnListener) wasAccepted() bool { return l.accepted.Load() }

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	if l.conn != nil && l.conn.LocalAddr() != nil {
		return l.conn.LocalAddr()
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

type exposeResponseWriter struct {
	http.ResponseWriter
	status   int
	wroteHdr bool
	bytes    atomic.Int64
}

func (w *exposeResponseWriter) statusCode() int {
	if w.wroteHdr {
		return w.status
	}
	return 0
}

func (w *exposeResponseWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if !w.wroteHdr {
		w.status = code
		w.wroteHdr = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *exposeResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHdr {
		w.status = http.StatusOK
		w.wroteHdr = true
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.bytes.Add(int64(n))
	}
	return n, err
}

func (w *exposeResponseWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *exposeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if !w.wroteHdr {
		w.status = http.StatusSwitchingProtocols
		w.wroteHdr = true
	}
	return &countingConn{Conn: conn, n: &w.bytes}, rw, nil
}

func (w *exposeResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type countingReadCloser struct {
	io.ReadCloser
	n atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

type countingConn struct {
	net.Conn
	n *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}
