package relayssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"syscall"
	"time"

	"tunn.sh/internal/proto"
)

// connect returns the shared relay connection from the pool, dialing it on
// first use so the handshake overlaps the caller's STUN gather (StartPunch is
// called first).
func (c *RelayClient) connect(ctx context.Context) (*relayConn, error) {
	return c.cfg.Pool.get(ctx, c.cfg, c.key)
}

// Close is a no-op for shared pooled clients: the relay connection is owned by
// the shared RelayPool and serves every client keyed to the same
// relay/identity/pin, so one client may not tear it down under the others. A
// foreground resume or network switch calls RelayPool.Reset instead.
//
// For a client with an unkeyed custom HostKey callback (HostKey != nil with
// HostKeyPin == ""), its private pool entry is never shared and is retired
// here (closing immediately if idle, or once any active stream closes).
func (c *RelayClient) Close() error {
	if c.unkeyed && c.cfg.Pool != nil {
		c.cfg.Pool.retireStale(c.key, time.Time{})
	}
	return nil
}

// errSessionAbandoned marks an operation cut short by the caller's context
// ending or the request's bound elapsing, as opposed to the relay connection
// dying. Only the second is grounds for dropping the cached connection: the
// client is shared with the live fallback stream, so dropping it over an
// abandoned request closes the caller's data stream out from under it.
var errSessionAbandoned = errors.New("tunn.sh: relay session abandoned by the caller")

// relayConnDead reports whether err means the relay connection itself is gone —
// the connection-level failures a network change produces (EOF, a closed or
// reset TCP: net.ErrClosed, EPIPE, ECONNRESET, ECONNABORTED) — as opposed to a
// relay-level refusal, where the relay answered and the connection is healthy.
// Only the former may drop the cached connection: invalidating on a refusal
// would turn one offline node into a re-dial storm.
func relayConnDead(err error) bool {
	if err == nil {
		return false
	}
	// An abandoned session says nothing about the connection, whatever the read
	// reported. Checked before the heuristics below so the wrapped cause is
	// never re-read as a connection-level failure.
	if errors.Is(err, errSessionAbandoned) {
		return false
	}
	if errors.Is(err, errRelayConnStalled) || errors.Is(err, errSignalMuxDead) {
		return true
	}
	// The relay answered and refused the channel: the connection is fine.
	if RelayRefused(err) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ENOTCONN) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// runPooledSetup runs one connection-touching setup step (NewSession, Start,
// OpenChannel) against rc under timeout, so a stalled connection fails fast
// instead of pinning the caller past its own deadline.
//
// A step cut short by the CALLER's context ending is an abandoned request, not
// a dead connection: runPooledSetup returns ctx.Err() without touching rc and
// closes any late-arriving io.Closer asynchronously so a blackholed socket
// never stalls the caller. Only a connection-level failure or timeout expiring
// while ctx is still live retires rc via pool.retire (activeRefs-aware: idle
// connections close immediately while connections carrying active sibling
// streams keep running until their last pin releases). A relay-level refusal
// passes through with rc left in place.
func runPooledSetup[T any](ctx context.Context, pool *RelayPool, rc *relayConn, timeout time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	// The caller already abandoned this request: do not start the step at all.
	// Launching fn here would race it against ctx.Done and, losing that race,
	// leak whatever fn opened (a session with a live watchdog goroutine) — the
	// abandoned StartPunch case. Checking first makes the abandonment
	// deterministic: nothing is opened, so nothing is left to close.
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		v   T
		err error
	}
	ch := make(chan outcome)
	go func() {
		v, err := fn()
		select {
		case ch <- outcome{v, err}:
		case <-sctx.Done():
			if err == nil {
				closeIfCloser(v)
			}
		}
	}()
	select {
	case o := <-ch:
		if err := ctx.Err(); err != nil {
			if o.err == nil {
				go closeIfCloser(o.v)
			}
			return zero, err
		}
		if o.err != nil {
			if rc != nil && pool != nil && relayConnDead(o.err) {
				pool.retire(rc)
			}
			return zero, o.err
		}
		return o.v, nil
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if rc != nil && pool != nil {
			pool.retire(rc)
		}
		return zero, fmt.Errorf("%w: %w", errRelayConnStalled, sctx.Err())
	}
}

// setup runs one RelayClient setup step (NewSession, Start, OpenChannel) under
// the pool's effectiveSetupTimeout().
func setup[T any](c *RelayClient, ctx context.Context, rc *relayConn, fn func() (T, error)) (T, error) {
	var pool *RelayPool
	if c != nil {
		pool = c.cfg.Pool
	}
	return runPooledSetup(ctx, pool, rc, pool.effectiveSetupTimeout(), fn)
}

// closeIfCloser closes v if it implements io.Closer (guarding against typed
// nil pointers), so a setup step that completes after its caller already timed
// out or cancelled does not leak an opened session, pipe, or channel.
func closeIfCloser[T any](v T) {
	cl, ok := any(v).(io.Closer)
	if !ok || cl == nil {
		return
	}
	rv := reflect.ValueOf(cl)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return
	}
	_ = cl.Close()
}

// setupStep is setup for a connection-touching step that returns only an error
// (sess.Start).
func (c *RelayClient) setupStep(ctx context.Context, rc *relayConn, fn func() error) error {
	_, err := setup(c, ctx, rc, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// withRelay returns the shared relay connection and runs fn against it. When fn
// fails with a connection-level error the dead connection is dropped and fn is
// given one chance on a freshly dialed one, so a single operation survives the
// network blip that killed the cached connection — the recovery the embedded
// GUI transport needs and the desktop ControlMaster gets for free. A
// relay-level refusal is returned as-is, leaving the healthy connection in
// place.
func withRelay[T any](c *RelayClient, ctx context.Context, fn func(rc *relayConn) (T, error)) (T, error) {
	rc, err := c.connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := fn(rc)
	if err == nil || ctx.Err() != nil || !relayConnDead(err) {
		return v, wrapRelayRefusal(err)
	}
	if errors.Is(err, errRelayConnStalled) || errors.Is(err, errSignalMuxDead) {
		c.cfg.Pool.retire(rc)
	} else {
		c.cfg.Pool.drop(rc)
	}
	rc, err = c.connect(ctx)
	if err != nil {
		var zero T
		return zero, wrapRelayRefusal(err)
	}
	v, err = fn(rc)
	return v, wrapRelayRefusal(err)
}

// signalOp issues one signaling op over the connection's multiplexed `signal`
// stream, bounding the RPC by timeout while keeping caller parentCtx expiry
// (Canceled or DeadlineExceeded) distinct from an op timeout.
func (c *RelayClient) signalOp(rc *relayConn, parentCtx context.Context, timeout time.Duration, op, target string, payload any) (proto.SignalResp, error) {
	m, err := rc.ensureMux(parentCtx)
	if err != nil {
		return proto.SignalResp{}, err
	}
	opCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	return m.do(parentCtx, opCtx, op, target, payload)
}

// signalOpStream issues one streaming signaling op over the connection's
// multiplexed `signal` stream, delivering each SignalResp frame to onResp until
// a terminal frame (More == false) arrives or onResp returns false.
func (c *RelayClient) signalOpStream(rc *relayConn, parentCtx context.Context, timeout time.Duration, op, target string, payload any, onResp func(proto.SignalResp) bool) error {
	m, err := rc.ensureMux(parentCtx)
	if err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	return m.doStream(parentCtx, opCtx, op, target, payload, onResp)
}
