package mesh

import (
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/time/rate"

	"tunn.sh/internal/metrics"
	"tunn.sh/internal/proto"
)

// The per-node rate limit and concurrency cap the server applies to relayed
// data streams (StreamSSH and StreamSSHResume) unless configured otherwise:
// all data streams to a node share one token bucket that moves
// DefaultNodeBurst bytes unshaped, then DefaultNodeRate bytes per
// second, both directions together. MaxNodeDataStreams is also shared with
// per-session reverse-proxy upstream connection pools.
const (
	DefaultNodeRate    = 1_250_000  // 10 Mbit/s (--node-rate)
	DefaultNodeBurst   = 10_000_000 // 10 MB: a node's first 10 MB is never shaped - handshakes, interactive use, SPA/Vite cold loads
	MaxNodeDataStreams = 48         // max concurrent relayed data streams per node
)

// shapeSlicesPerSecond bounds how long one wait for tokens lasts: a shaped
// stream reads and writes at most rate/shapeSlicesPerSecond bytes at a time,
// so a stream that ends mid-transfer is never held up on its limiter for
// more than 1/shapeSlicesPerSecond of a second.
const shapeSlicesPerSecond = 20

// maxReadFromBuf caps the temporary copy buffer allocated by
// shapedStream.ReadFrom so high configured rates do not allocate
// multi-megabyte buffers per copy.
const maxReadFromBuf = 64 * 1024

// RateLimiter is a shared token-bucket rate limiter that paces one or more
// streams or connections in both read and write directions together. A nil
// *RateLimiter (returned by NewRateLimiter when bytesPerSec <= 0) disables
// shaping and returns wrapped streams and connections unchanged.
type RateLimiter struct {
	lim     *rate.Limiter
	slice   int
	metrics *metrics.Metrics
}

// NewRateLimiter returns a shared token-bucket rate limiter that allows burst
// bytes unshaped and then paces at bytesPerSec bytes per second across all
// wrapped streams and connections, both directions together. Returns nil when
// bytesPerSec <= 0.
func NewRateLimiter(bytesPerSec, burst int) *RateLimiter {
	lim, slice := newLimiter(bytesPerSec, burst)
	if lim == nil {
		return nil
	}
	return &RateLimiter{lim: lim, slice: slice}
}

// WithMetrics returns a view of r sharing the same underlying token bucket that
// records throttle wait events on m when non-nil. Returns nil if r is nil.
func (r *RateLimiter) WithMetrics(m *metrics.Metrics) *RateLimiter {
	if r == nil {
		return nil
	}
	cp := *r
	cp.metrics = m
	return &cp
}

// WrapReadWriteCloser wraps rwc so its reads and writes share r's token bucket.
// Cancelling ctx or calling Close on the returned stream cancels any in-flight
// rate-limiter waits for this stream without disturbing sibling streams sharing
// r. Returns rwc unchanged when r is nil (or disabled) or rwc is nil.
func (r *RateLimiter) WrapReadWriteCloser(ctx context.Context, rwc io.ReadWriteCloser) io.ReadWriteCloser {
	if r == nil || r.lim == nil || rwc == nil {
		return rwc
	}
	return r.wrapStream(ctx, rwc)
}

// WrapConn wraps conn so its reads and writes share r's token bucket while
// preserving net.Conn address and deadline methods. Cancelling ctx or calling
// Close on the returned connection cancels any in-flight rate-limiter waits for
// this connection without disturbing sibling connections sharing r. Returns
// conn unchanged when r is nil (or disabled) or conn is nil.
func (r *RateLimiter) WrapConn(ctx context.Context, conn net.Conn) net.Conn {
	if r == nil || r.lim == nil || conn == nil {
		return conn
	}
	return &shapedConn{
		shapedStream: r.wrapStream(ctx, conn),
		conn:         conn,
	}
}

func (r *RateLimiter) wrapStream(ctx context.Context, rwc io.ReadWriteCloser) *shapedStream {
	if ctx == nil {
		ctx = context.Background()
	}
	sctx, cancel := context.WithCancel(ctx)
	return &shapedStream{
		st:            rwc,
		lim:           r.lim,
		slice:         r.slice,
		ctx:           sctx,
		cancel:        cancel,
		metrics:       r.metrics,
		cancelOnClose: true,
	}
}

// isDataStream reports whether kind is a relayed data stream subject to
// per-node rate shaping and the per-node concurrent stream cap. Signaling and
// diagnostic streams (StreamPunch, StreamRelay, StreamDiag) are excluded so
// direct-link setup and diagnostics are never throttled or blocked by data
// traffic.
func isDataStream(kind string) bool {
	return kind == proto.StreamSSH || kind == proto.StreamSSHResume
}

// newLimiter returns a token-bucket limiter and slice size for bytesPerSec and
// burst, or (nil, 0) when bytesPerSec <= 0.
func newLimiter(bytesPerSec, burst int) (*rate.Limiter, int) {
	if bytesPerSec <= 0 {
		return nil, 0
	}
	b := max(burst, 1)
	return rate.NewLimiter(rate.Limit(bytesPerSec), b), min(max(bytesPerSec/shapeSlicesPerSecond, 1), b)
}

// limiter returns n's shared per-node rate limiter and slice size, lazily
// initializing them on first use when bytesPerSec > 0. Returns (nil, 0) when
// bytesPerSec <= 0.
func (n *Node) limiter(bytesPerSec, burst int) (*rate.Limiter, int) {
	if bytesPerSec <= 0 {
		return nil, 0
	}
	n.limOnce.Do(func() {
		n.lim, n.limSlice = newLimiter(bytesPerSec, burst)
	})
	return n.lim, n.limSlice
}

// acquireDataStream reserves one of limit concurrent data stream slots on n
// using a lock-free CAS loop, returning false when n is already at limit.
func (n *Node) acquireDataStream(limit int) bool {
	for {
		cur := n.dataStreams.Load()
		if cur >= int64(limit) {
			return false
		}
		if n.dataStreams.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// releaseDataStream releases a data stream slot previously reserved on n.
func (n *Node) releaseDataStream() {
	n.dataStreams.Add(-1)
}

// trackedStream wraps a node data stream and releases its concurrency slot on
// node exactly once when aborted. Close is a half-close FIN and does NOT
// release the slot, because relay still drains node output back to the caller.
type trackedStream struct {
	st      io.ReadWriteCloser
	node    *Node
	relOnce sync.Once
}

func (t *trackedStream) Read(p []byte) (int, error)  { return t.st.Read(p) }
func (t *trackedStream) Write(p []byte) (int, error) { return t.st.Write(p) }
func (t *trackedStream) Close() error                { return t.st.Close() }

// ReadFrom forwards to the inner stream's io.ReaderFrom (shapedStream.ReadFrom)
// when present, so relay's io.Copy(st, caller) keeps slice-sized reads.
func (t *trackedStream) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := t.st.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(t.st, r)
}

func (t *trackedStream) release() {
	t.relOnce.Do(func() {
		t.node.releaseDataStream()
	})
}

// shapedStream is a stream whose bytes, both directions together, are paced by
// a shared token bucket. For node tunnels it wraps only data streams
// (StreamSSH, StreamSSHResume), never the node's tunnel control stream or
// signaling/diagnostic streams (StreamPunch, StreamRelay, StreamDiag). Each
// shapedStream keeps its own ctx/cancel so abort or Close cancels only this
// stream's pending WaitN calls without disturbing other streams sharing the
// same limiter.
type shapedStream struct {
	st            io.ReadWriteCloser
	lim           *rate.Limiter
	slice         int // the most bytes one wait covers; never more than the burst
	ctx           context.Context
	cancel        context.CancelFunc
	metrics       *metrics.Metrics
	cancelOnClose bool
}

// shapedConn wraps a net.Conn with shapedStream pacing while forwarding
// net.Conn address and deadline methods to the underlying connection.
type shapedConn struct {
	*shapedStream
	conn net.Conn
}

func (c *shapedConn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *shapedConn) RemoteAddr() net.Addr               { return c.conn.RemoteAddr() }
func (c *shapedConn) SetDeadline(t time.Time) error      { return c.conn.SetDeadline(t) }
func (c *shapedConn) SetReadDeadline(t time.Time) error  { return c.conn.SetReadDeadline(t) }
func (c *shapedConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }

// shape paces st with its own limiter at bytesPerSec after a burst of burst
// bytes, or returns st as is when bytesPerSec <= 0.
func shape(st *yamux.Stream, bytesPerSec, burst int) io.ReadWriteCloser {
	lim, slice := newLimiter(bytesPerSec, burst)
	return shapeWithLimiter(st, lim, slice)
}

// shapeWithLimiter paces st using lim and slice, or returns st as is when lim
// is nil.
func shapeWithLimiter(st *yamux.Stream, lim *rate.Limiter, slice int) io.ReadWriteCloser {
	return shapeWithLimiterMetrics(st, lim, slice, nil)
}

// shapeWithLimiterMetrics paces st using lim and slice and records throttle
// events on m when non-nil, or returns st as is when lim is nil.
func shapeWithLimiterMetrics(st *yamux.Stream, lim *rate.Limiter, slice int, m *metrics.Metrics) io.ReadWriteCloser {
	if lim == nil {
		return st
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &shapedStream{
		st:      st,
		lim:     lim,
		slice:   slice,
		ctx:     ctx,
		cancel:  cancel,
		metrics: m,
	}
}

func (s *shapedStream) waitN(k int) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.metrics == nil {
		return s.lim.WaitN(s.ctx, k)
	}
	if s.lim.AllowN(time.Now(), k) {
		return nil
	}
	s.metrics.IncRelayThrottled()
	return s.lim.WaitN(s.ctx, k)
}

// Read waits for the tokens of what it read before returning it, so the
// stream's bytes are paced before they are returned to the caller.
func (s *shapedStream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > s.slice {
		p = p[:s.slice]
	}
	n, err := s.st.Read(p)
	if n > 0 {
		if werr := s.waitN(n); werr != nil && err == nil {
			err = werr
		}
	}
	return n, err
}

// Write waits for the tokens of each slice before writing it.
func (s *shapedStream) Write(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	written := 0
	for len(p) > 0 {
		k := min(len(p), s.slice)
		if err := s.waitN(k); err != nil {
			return written, err
		}
		n, err := s.st.Write(p[:k])
		written += n
		if err != nil {
			return written, err
		}
		p = p[k:]
	}
	return written, nil
}

// ReadFrom is relay's caller → node copy (io.Copy prefers it): it reads
// one slice at a time, so a caller that ends mid-transfer is seen after at
// most one slice's wait rather than a whole copy buffer's.
func (s *shapedStream) ReadFrom(r io.Reader) (int64, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	buf := make([]byte, min(s.slice, maxReadFromBuf))
	var total int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			w, werr := s.Write(buf[:n])
			total += int64(w)
			if werr != nil {
				return total, werr
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// Close closes the underlying stream. For yamux node streams, Close is a
// half-close FIN so the node's output still drains back paced until abort
// tears the stream down. For generic wrapped streams/connections, Close
// cancels the rate-limiter context so pending waits end immediately.
func (s *shapedStream) Close() error {
	if s.cancelOnClose {
		s.cancel()
	}
	return s.st.Close()
}
