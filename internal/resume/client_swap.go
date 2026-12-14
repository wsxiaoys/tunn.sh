package resume

import (
	"bufio"
	"context"
	"errors"
	"net"
	"time"
)

// ErrSwapRejected is returned by SwapTransportIf when its accept predicate
// rejects the candidate transport after measuring the end-to-end
// PING → PONG round trip. The live transport is never frozen or disturbed.
var ErrSwapRejected = errors.New("resume: swap rejected")

// swapConn is a freshly reattached transport handed by SwapTransport to the Run
// loop, which starts serving it.
type swapConn struct {
	tr net.Conn
	br *bufio.Reader
}

// enqueueSwapLocked drains and closes any unread superseded swapConn sitting in
// swapCh before enqueuing sc, preventing an AB-BA deadlock between a second
// swap holding swapMu and serveTransport's takeSwap waiting on swapMu. Caller
// must hold swapMu.
func (c *Client) enqueueSwapLocked(sc *swapConn) {
	select {
	case prev := <-c.swapCh:
		if prev != nil && prev.tr != nil {
			_ = prev.tr.Close()
		}
	default:
	}
	c.swapCh <- sc
}

// takeSwap returns a transport handed over by SwapTransport, if one is pending.
// It takes swapMu so it cannot observe a swap's generation bump before its
// handoff is queued.
func (c *Client) takeSwap() *swapConn {
	c.swapMu.Lock()
	defer c.swapMu.Unlock()
	select {
	case sc := <-c.swapCh:
		return sc
	default:
		return nil
	}
}

// SwapTransport performs a live transport handoff: it runs the REATTACH
// authentication on newTr while the current transport stays live, and only once
// the peer has authenticated us does it install newTr (superseding and closing
// the old transport). The incoming read loop is frozen at a frame boundary
// first, so the receive offset reported to the peer is exactly the offset the
// read loop resumes from: no byte is dropped and none is replayed twice. A
// failed handshake or a detached session closes newTr and leaves the live
// transport untouched.
func (c *Client) SwapTransport(ctx context.Context, newTr net.Conn) error {
	_, err := c.SwapTransportIf(ctx, newTr, nil)
	return err
}

// waitOpenConfirmed blocks while an optimistic 0-RTT OPEN is still awaiting
// frameOK, so SwapTransport never sends REATTACH before the server has
// confirmed the session open.
func (c *Client) waitOpenConfirmed(ctx context.Context) error {
	for {
		c.s.mu.Lock()
		if c.s.closed {
			c.s.mu.Unlock()
			return ErrClosed
		}
		if !c.s.connected {
			c.s.mu.Unlock()
			return errors.New("resume: no live transport to swap")
		}
		if !c.s.openPending {
			c.s.mu.Unlock()
			return nil
		}
		wake := c.s.wake
		c.s.mu.Unlock()
		if ctx != nil {
			select {
			case <-wake:
			case <-c.s.done:
				return ErrClosed
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			select {
			case <-wake:
			case <-c.s.done:
				return ErrClosed
			}
		}
	}
}

// SwapTransportIf is SwapTransport with an RTT gate: when accept is non-nil,
// it first probes newTr with a leading PING → PONG round trip WITHOUT freezing
// the live transport and passes the measured RTT to accept. If accept returns
// false, newTr is closed and (rtt, ErrSwapRejected) is returned without ever
// stalling the live transport. If accept returns true (or accept is nil), it
// freezes the live read loop, runs 1-RTT REATTACH, installs newTr, records rtt
// as the session's current RTT (without firing Config.OnRTT, so the caller can
// publish the new route kind alongside rtt), and returns (rtt, nil).
func (c *Client) SwapTransportIf(ctx context.Context, newTr net.Conn, accept func(time.Duration) bool) (time.Duration, error) {
	if ctx != nil && ctx.Err() != nil {
		_ = newTr.Close()
		return 0, ctx.Err()
	}
	if err := c.waitOpenConfirmed(ctx); err != nil {
		_ = newTr.Close()
		return 0, err
	}
	var (
		br       *bufio.Reader
		probeRTT time.Duration
	)
	if accept != nil {
		var err error
		br, probeRTT, err = c.probeRTT(newTr)
		if err != nil {
			return probeRTT, err
		}
		if !accept(probeRTT) {
			_ = newTr.Close()
			return probeRTT, ErrSwapRejected
		}
	}
	c.swapMu.Lock()
	defer c.swapMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		_ = newTr.Close()
		return probeRTT, ctx.Err()
	}
	if c.s.isClosed() {
		_ = newTr.Close()
		return probeRTT, ErrClosed
	}
	gen, recvSeq, prevLastRecv, ok := c.s.freezeCurrent()
	if !ok {
		// No live transport to hand off from (already detached or superseded):
		// let the reconnect loop own recovery instead of swapping.
		_ = newTr.Close()
		return probeRTT, errors.New("resume: no live transport to swap")
	}
	br, rtt, err := c.reattachLocked(newTr, br, probeRTT, false)
	if err != nil {
		c.s.unfreezeRestoreLastRecv(gen, recvSeq, prevLastRecv)
		return rtt, err
	}
	// reattach installed newTr and scheduled the old transport's close. Wake the
	// frozen read loop (it returns because its generation is now stale); the Run
	// loop starts serving the new transport.
	c.s.unfreeze()
	c.enqueueSwapLocked(&swapConn{tr: newTr, br: br})
	return rtt, nil
}
