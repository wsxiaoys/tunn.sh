package resume

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// errBusyServer is a transient handshake rejection (the server is at its
// concurrent handshake limit); the client retries after a backoff.
var errBusyServer = errors.New("resume: server busy")

// invalidFrom maps a frameInvalid reason to an error. codeBusy is transient
// (retry); codeFull means the server's session table is full (fail fast);
// everything else means the session is gone.
func invalidFrom(pl []byte) error {
	if len(pl) == 1 {
		switch pl[0] {
		case codeBusy:
			return errBusyServer
		case codeFull:
			return ErrSessionTableFull
		}
	}
	return ErrInvalidSession
}

// handshake performs OPEN (first time) or the REATTACH challenge-response, then
// installs the transport generation. On success it returns the buffered reader
// (shared with the read loop so no bytes are lost), the installed transport
// generation, a non-zero openStart when OPEN was sent optimistically and still
// awaits frameOK, the measured RTT, and a nil error. When br is non-nil on a
// REATTACH (following probeRTT), magic is not resent and measuredRTT is
// preserved. beforeAttach, when non-nil on a REATTACH, runs right after
// frameOK is authenticated and before setReattach fires OnTransport(true).
func (c *Client) handshake(ctx context.Context, tr net.Conn, br *bufio.Reader, measuredRTT time.Duration, notifyRTT bool, beforeAttach func()) (*bufio.Reader, uint64, time.Time, time.Duration, error) {
	if !c.opened {
		if br != nil {
			_ = tr.Close()
			return nil, 0, time.Time{}, 0, errBadFrame
		}
		br, gen, openStart, err := c.open(tr)
		return br, gen, openStart, 0, err
	}
	br, gen, rtt, err := c.reattachLockedHook(ctx, tr, br, measuredRTT, c.cfg.HandshakeTimeout, notifyRTT, beforeAttach)
	return br, gen, time.Time{}, rtt, err
}

// startHandshakeGuard bounds a handshake I/O phase on tr by timeout, ctx, and
// c.s.done. It sets a net.Conn deadline (when timeout > 0) and runs a watcher
// goroutine that closes tr if ctx, c.s.done, or timeout fires first — ensuring
// transports without deadline support (e.g. Windows os.Pipe) still abort
// promptly.
//
// The returned disarm function MUST be called before returning from the
// guarded phase (and strictly before installing tr into the session). It
// atomically claims ownership of tr, stops and joins the watcher goroutine, and
// returns nil if the caller retained ownership or the cancellation error if the
// watcher already closed tr.
func (c *Client) startHandshakeGuard(ctx context.Context, tr net.Conn, timeout time.Duration) func() error {
	var (
		claimed    atomic.Bool
		cancelErr  error
		stopCancel = make(chan struct{})
		cancelDone = make(chan struct{})
		disarmOnce sync.Once
		disarmErr  error
	)
	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)
	if timeout > 0 {
		_ = tr.SetDeadline(time.Now().Add(timeout))
		timer = time.NewTimer(timeout)
		timerC = timer.C
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	go func() {
		defer close(cancelDone)
		if timer != nil {
			defer timer.Stop()
		}
		select {
		case <-stopCancel:
		case <-ctxDone:
			if claimed.CompareAndSwap(false, true) {
				cancelErr = ctx.Err()
				_ = tr.Close()
			}
		case <-c.s.done:
			if claimed.CompareAndSwap(false, true) {
				cancelErr = c.s.closeErrOf()
				if cancelErr == nil {
					cancelErr = ErrClosed
				}
				_ = tr.Close()
			}
		case <-timerC:
			if claimed.CompareAndSwap(false, true) {
				cancelErr = context.DeadlineExceeded
				_ = tr.Close()
			}
		}
	}()
	return func() error {
		disarmOnce.Do(func() {
			won := claimed.CompareAndSwap(false, true)
			close(stopCancel)
			<-cancelDone
			if !won {
				disarmErr = cancelErr
			}
		})
		return disarmErr
	}
}

// setHandshakeDeadline bounds a handshake's I/O when configured.
func (c *Client) setHandshakeDeadline(tr net.Conn) {
	if c.cfg.HandshakeTimeout > 0 {
		_ = tr.SetDeadline(time.Now().Add(c.cfg.HandshakeTimeout))
	}
}

// open starts the first OPEN of the session in 0-RTT pipelined mode: it writes
// magic + frameOpen(sid, secret) in a single Write and immediately installs tr
// in openPending state so the caller's first DATA frames ride behind frameOpen
// without waiting a round trip for frameOK. The handshake deadline stays armed
// on tr until readLoopOpen receives frameOK; if tr fails before frameOK, Run
// rotates the session id and replays all pipelined bytes from offset 0.
func (c *Client) open(tr net.Conn) (*bufio.Reader, uint64, time.Time, error) {
	c.setHandshakeDeadline(tr)
	br := bufio.NewReader(tr)
	sid := c.SID()
	payload := encodeOpenPayload(sid, c.secret, c.s.cfg.MaxBackup)
	start := c.s.clockNow()
	if err := writeMagicAndFrame(tr, frameOpen, payload); err != nil {
		tr.Close()
		c.rotateSID()
		return nil, 0, time.Time{}, err
	}
	gen := c.s.setOpenPending(tr)
	return br, gen, start, nil
}

// reattach performs a 1-RTT tunnres! REATTACH on tr and, on success, installs
// tr as the session's transport (bumping the generation and scheduling the
// previous transport's close). It never disturbs the currently active transport
// until the peer has authenticated us: every failure closes only tr. Caller
// must hold swapMu. It is used by the reconnect loop.
func (c *Client) reattach(tr net.Conn) (*bufio.Reader, error) {
	br, _, _, err := c.reattachLocked(context.Background(), tr, nil, 0, true)
	return br, err
}

// probeRTT sends magic + framePing on tr and waits for framePong, measuring
// the 1-RTT end-to-end round trip to the peer without freezing or touching the
// live session. It is bounded by timeout (falling back to HandshakeTimeout when
// timeout <= 0), ctx.Done(), and c.s.done. On success it returns the buffered
// reader (which must be reused for a subsequent frameReattach without resending
// magic) and the measured RTT.
func (c *Client) probeRTT(ctx context.Context, tr net.Conn, timeout time.Duration) (*bufio.Reader, time.Duration, error) {
	if ctx != nil && ctx.Err() != nil {
		_ = tr.Close()
		return nil, 0, ctx.Err()
	}
	if c.s.isClosed() {
		_ = tr.Close()
		return nil, 0, ErrClosed
	}
	if timeout <= 0 {
		timeout = c.cfg.HandshakeTimeout
	}
	disarm := c.startHandshakeGuard(ctx, tr, timeout)
	fail := func(rtt time.Duration, err error) (*bufio.Reader, time.Duration, error) {
		if cerr := disarm(); cerr != nil {
			return nil, rtt, cerr
		}
		_ = tr.Close()
		return nil, rtt, err
	}
	br := bufio.NewReader(tr)
	start := c.s.clockNow()
	if err := writeMagicAndFrame(tr, framePing, nil); err != nil {
		return fail(0, err)
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		return fail(0, err)
	}
	rtt := clampRTT(c.s.clockNow().Sub(start))
	if typ == frameInvalid {
		return fail(rtt, invalidFrom(pl))
	}
	if typ != framePong {
		return fail(rtt, errBadFrame)
	}
	if cerr := disarm(); cerr != nil {
		return nil, rtt, cerr
	}
	_ = tr.SetDeadline(time.Time{})
	return br, rtt, nil
}

// reattachLocked performs the 1-RTT tunnres! REATTACH on tr with a monotonic
// epoch and HMAC-SHA256 authenticator. When br is nil, magic is prepended in
// the same Write and RTT is measured across REATTACH → OK; when br is non-nil
// (following probeRTT), magic was already written and measuredRTT is preserved.
// Caller must hold swapMu.
func (c *Client) reattachLocked(ctx context.Context, tr net.Conn, br *bufio.Reader, measuredRTT time.Duration, notifyRTT bool) (*bufio.Reader, uint64, time.Duration, error) {
	return c.reattachLockedHook(ctx, tr, br, measuredRTT, c.cfg.HandshakeTimeout, notifyRTT, nil)
}

// swapReattachTimeout bounds the frozen REATTACH round trip of a live transport
// swap so a candidate that blackholes after probeRTT cannot freeze a healthy
// live session for the full HandshakeTimeout.
func (c *Client) swapReattachTimeout(probeTimeout time.Duration) time.Duration {
	t := c.cfg.HandshakeTimeout
	if probeTimeout > 0 && (t <= 0 || probeTimeout < t) {
		t = probeTimeout
	}
	return t
}

func (c *Client) reattachLockedHook(ctx context.Context, tr net.Conn, br *bufio.Reader, measuredRTT time.Duration, timeout time.Duration, notifyRTT bool, beforeAttach func()) (*bufio.Reader, uint64, time.Duration, error) {
	if ctx != nil && ctx.Err() != nil {
		_ = tr.Close()
		return nil, 0, measuredRTT, ctx.Err()
	}
	if c.s.isClosed() {
		_ = tr.Close()
		return nil, 0, measuredRTT, ErrClosed
	}
	if timeout <= 0 {
		timeout = c.cfg.HandshakeTimeout
	}
	disarm := c.startHandshakeGuard(ctx, tr, timeout)
	fail := func(rtt time.Duration, err error) (*bufio.Reader, uint64, time.Duration, error) {
		if cerr := disarm(); cerr != nil {
			return nil, 0, rtt, cerr
		}
		_ = tr.Close()
		return nil, 0, rtt, err
	}
	sendMagic := br == nil
	if sendMagic {
		br = bufio.NewReader(tr)
	}
	sid := c.SID()
	_, _, recv := c.s.offsets()
	c.reattachEpoch++
	epoch := c.reattachEpoch
	tag := reattachMAC(c.secret, sid[:], epoch, recv)
	payload := make([]byte, reattachPayloadLen)
	copy(payload[:SidLen], sid[:])
	binary.BigEndian.PutUint64(payload[SidLen:SidLen+8], epoch)
	binary.BigEndian.PutUint64(payload[SidLen+8:SidLen+16], recv)
	copy(payload[SidLen+16:], tag)

	start := c.s.clockNow()
	var err error
	if sendMagic {
		err = writeMagicAndFrame(tr, frameReattach, payload)
	} else {
		err = writeFrame(tr, frameReattach, payload)
	}
	if err != nil {
		return fail(measuredRTT, err)
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		return fail(measuredRTT, err)
	}
	rtt := measuredRTT
	if sendMagic {
		rtt = clampRTT(c.s.clockNow().Sub(start))
	}
	if typ == frameInvalid {
		return fail(rtt, invalidFrom(pl))
	}
	if typ != frameOK || len(pl) != okPayloadLen {
		return fail(rtt, errBadFrame)
	}
	if cerr := disarm(); cerr != nil {
		return nil, 0, rtt, cerr
	}
	_ = tr.SetDeadline(time.Time{})
	serverRecv := binary.BigEndian.Uint64(pl[:8])
	peerMaxBackup := uint64(binary.BigEndian.Uint32(pl[8:12]))
	gen, ok := c.s.setReattachHook(tr, serverRecv, recv, peerMaxBackup, beforeAttach)
	if !ok {
		_ = tr.Close()
		return nil, 0, rtt, ErrInvalidSession
	}
	c.s.setRTT(rtt, notifyRTT)
	return br, gen, rtt, nil
}

// serveTransport serves tr and any transports swapped in for it, until the
// transport detaches for real or the session closes. A live swap (SwapTransport)
// supersedes the current generation; when that happens, serve returns and the
// new transport handed over on swapCh is served instead, so no reconnect is
// attempted and the caller sees no interruption.
//
// When openStart is non-zero, tr is an optimistically opened transport awaiting
// its initial frameOK. serveTransport returns (openConfirmed, openErr); if
// openConfirmed is false, frameOK never arrived and Run must rotate the SID and
// retry OPEN.
func (c *Client) serveTransport(tr net.Conn, br *bufio.Reader, gen uint64, openStart time.Time) (bool, error) {
	openConfirmed := openStart.IsZero()
	for {
		c.startWatchdog(tr, gen)
		if !openConfirmed {
			ok, openErr := c.serveOpen(tr, br, gen, openStart)
			if !ok {
				return false, openErr
			}
			openConfirmed = true
		} else {
			c.s.serve(tr, br, gen)
		}
		sc := c.takeSwap()
		if sc == nil {
			return openConfirmed, nil
		}
		tr, br, gen = sc.tr, sc.br, sc.gen
	}
}

// serveOpen runs writeLoop immediately alongside readLoopOpen, which consumes
// the initial frameOK before handing off to the steady-state readLoop.
func (c *Client) serveOpen(tr net.Conn, br *bufio.Reader, gen uint64, openStart time.Time) (bool, error) {
	var (
		openConfirmed bool
		openErr       error
	)
	done := make(chan struct{}, 2)
	go func() {
		openConfirmed, openErr = c.readLoopOpen(tr, br, gen, openStart)
		done <- struct{}{}
	}()
	go func() {
		c.s.writeLoop(tr, gen)
		done <- struct{}{}
	}()
	<-done
	tr.Close() // unblock the sibling loop
	<-done
	return openConfirmed, openErr
}

// readLoopOpen reads the peer's response to an optimistic 0-RTT OPEN, confirms
// the session on frameOK (clearing the handshake deadline and recording RTT),
// and then continues into the steady-state readLoop on the same buffered reader.
func (c *Client) readLoopOpen(tr net.Conn, br *bufio.Reader, gen uint64, openStart time.Time) (bool, error) {
	typ, pl, err := readFrame(br)
	if err != nil {
		c.s.detachWithReason(gen, fmt.Errorf("read: %w", err))
		return false, err
	}
	rtt := clampRTT(c.s.clockNow().Sub(openStart))
	if typ == frameInvalid {
		reason := invalidFrom(pl)
		c.s.detachWithReason(gen, reason)
		return false, reason
	}
	if typ != frameOK || len(pl) != okPayloadLen {
		c.s.detach(gen)
		return false, errBadFrame
	}
	_ = tr.SetDeadline(time.Time{})
	peerMaxBackup := uint64(binary.BigEndian.Uint32(pl[8:12]))
	if !c.s.confirmOpen(gen, peerMaxBackup) {
		c.s.detach(gen)
		return false, errors.New("resume: transport detached")
	}
	c.s.setRTT(rtt, true)
	c.s.readLoop(tr, br, gen)
	return true, nil
}
