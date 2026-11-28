package mesh

import (
	"context"
	"io"

	"github.com/hashicorp/yamux"
	"golang.org/x/time/rate"
)

// The per-session rate limit the server applies unless configured
// otherwise: a session moves DefaultSessionBurst bytes unshaped, then
// DefaultSessionRate bytes per second, both directions together.
const (
	DefaultSessionRate  = 125_000   // 1 Mbit/s (--session-rate)
	DefaultSessionBurst = 1_000_000 // 1 MB: a session's first MB is never shaped - handshakes, interactive use, small transfers
)

// shapeSlicesPerSecond bounds how long one wait for tokens lasts: a shaped
// stream reads and writes at most rate/shapeSlicesPerSecond bytes at a time,
// so a stream that ends mid-transfer is never held up on its limiter for
// more than 1/shapeSlicesPerSecond of a second.
const shapeSlicesPerSecond = 20

// shapedStream is a node stream whose bytes, both directions together, are
// paced by one token bucket: the per-session rate limit (Mesh.SessionRate).
// It wraps the one stream of a session, never the node's tunnel, so the
// tunnel's own control traffic (hello, lease refresh, node.*) is never
// shaped. abort cancels any wait.
type shapedStream struct {
	st     *yamux.Stream
	lim    *rate.Limiter
	slice  int // the most bytes one wait covers; never more than the burst
	ctx    context.Context
	cancel context.CancelFunc
}

// shape paces st at bytesPerSec after a burst of burst bytes, or returns
// st as is when bytesPerSec is 0.
func shape(st *yamux.Stream, bytesPerSec, burst int) io.ReadWriteCloser {
	if bytesPerSec <= 0 {
		return st
	}
	burst = max(burst, 1)
	ctx, cancel := context.WithCancel(context.Background())
	return &shapedStream{
		st:     st,
		lim:    rate.NewLimiter(rate.Limit(bytesPerSec), burst),
		slice:  min(max(bytesPerSec/shapeSlicesPerSecond, 1), burst),
		ctx:    ctx,
		cancel: cancel,
	}
}

// Read waits for the tokens of what it read before returning it, so the
// node's bytes are paced before they are written to the caller.
func (s *shapedStream) Read(p []byte) (int, error) {
	if len(p) > s.slice {
		p = p[:s.slice]
	}
	n, err := s.st.Read(p)
	if n > 0 {
		if werr := s.lim.WaitN(s.ctx, n); werr != nil && err == nil {
			err = werr
		}
	}
	return n, err
}

// Write waits for the tokens of each slice before writing it.
func (s *shapedStream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		k := min(len(p), s.slice)
		if err := s.lim.WaitN(s.ctx, k); err != nil {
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
	buf := make([]byte, s.slice)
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

// Close is the stream's FIN: the node's output still drains back, paced.
func (s *shapedStream) Close() error { return s.st.Close() }
