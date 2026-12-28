package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
)

// ErrSignalStreamUnavailable is returned by SignalOpener.OpenSignalStream when
// the node has no live relay session or the relay did not advertise
// welcome.SignalStream (e.g. a restricted node or an older server).
var ErrSignalStreamUnavailable = errors.New("node: signal stream unavailable")

// SignalOpener opens client-initiated StreamSignal streams over the node's
// currently connected relay yamux session. Its zero value is ready to use and
// safe for concurrent access; a host (such as the unified local daemon's
// SignalMux) may pass one instance into Config.SignalOpener across reconnects
// and node restarts.
type SignalOpener struct {
	mu       sync.RWMutex
	sess     *yamux.Session
	onChange func(available bool)
}

// NewSignalOpener returns a ready-to-use SignalOpener.
func NewSignalOpener() *SignalOpener { return &SignalOpener{} }

// SetOnChange registers an optional callback invoked whenever the opener's
// availability changes (a relay session with SignalStream attaches or detaches).
// The callback is invoked outside the internal mutex.
func (o *SignalOpener) SetOnChange(fn func(available bool)) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.onChange = fn
	o.mu.Unlock()
}

// Available reports whether a live relay session with SignalStream support is
// currently attached.
func (o *SignalOpener) Available() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	sess := o.sess
	o.mu.RUnlock()
	return sess != nil && !sess.IsClosed()
}

// OpenSignalStream opens a new yamux stream on the live node uplink, writes the
// StreamSignal header line, and returns the stream ready for NDJSON SignalReq /
// SignalResp framing. It returns ErrSignalStreamUnavailable when no live uplink
// with SignalStream support is connected, or ctx.Err() if ctx is canceled.
func (o *SignalOpener) OpenSignalStream(ctx context.Context) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o == nil {
		return nil, ErrSignalStreamUnavailable
	}
	o.mu.RLock()
	sess := o.sess
	o.mu.RUnlock()
	if sess == nil || sess.IsClosed() {
		return nil, ErrSignalStreamUnavailable
	}

	st, err := openYamuxStream(ctx, sess)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if sess.IsClosed() || errors.Is(err, yamux.ErrSessionShutdown) {
			return nil, fmt.Errorf("%w: %v", ErrSignalStreamUnavailable, err)
		}
		return nil, err
	}

	if err := writeSignalHeader(ctx, st); err != nil {
		_ = st.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if sess.IsClosed() || errors.Is(err, yamux.ErrSessionShutdown) {
			return nil, fmt.Errorf("%w: %v", ErrSignalStreamUnavailable, err)
		}
		return nil, err
	}
	return st, nil
}

func (o *SignalOpener) set(sess *yamux.Session) {
	if o == nil {
		return
	}
	o.mu.Lock()
	prevAvail := o.sess != nil && !o.sess.IsClosed()
	o.sess = sess
	avail := o.sess != nil && !o.sess.IsClosed()
	fn := o.onChange
	o.mu.Unlock()
	if fn != nil && avail != prevAvail {
		fn(avail)
	}
}

func (o *SignalOpener) clear(sess *yamux.Session) {
	if o == nil {
		return
	}
	o.mu.Lock()
	prevAvail := o.sess != nil && !o.sess.IsClosed()
	if o.sess == sess {
		o.sess = nil
	}
	avail := o.sess != nil && !o.sess.IsClosed()
	fn := o.onChange
	o.mu.Unlock()
	if fn != nil && avail != prevAvail {
		fn(avail)
	}
}

func openYamuxStream(ctx context.Context, sess *yamux.Session) (*yamux.Stream, error) {
	if ctx.Done() == nil {
		return sess.OpenStream()
	}
	type openResult struct {
		st  *yamux.Stream
		err error
	}
	ch := make(chan openResult, 1)
	go func() {
		st, err := sess.OpenStream()
		ch <- openResult{st: st, err: err}
	}()
	select {
	case res := <-ch:
		return res.st, res.err
	case <-ctx.Done():
		go func() {
			if res := <-ch; res.st != nil {
				_ = res.st.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func writeSignalHeader(ctx context.Context, st *yamux.Stream) error {
	if deadline, ok := ctx.Deadline(); ok {
		_ = st.SetWriteDeadline(deadline)
		defer func() { _ = st.SetWriteDeadline(time.Time{}) }()
	}
	stop := context.AfterFunc(ctx, func() { _ = st.Close() })
	err := proto.WriteStreamHeader(st, proto.StreamSignal)
	if !stop() && err == nil {
		return ctx.Err()
	}
	return err
}
