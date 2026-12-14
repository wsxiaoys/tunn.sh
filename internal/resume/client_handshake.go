package resume

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"
)

// errBusyServer is a transient handshake rejection (the server is at its
// session or handshake limit); the client retries after a backoff.
var errBusyServer = errors.New("resume: server busy")

// invalidFrom maps a frameInvalid reason to an error. Busy/limit rejections are
// transient (retry); everything else means the session is gone.
func invalidFrom(pl []byte) error {
	if len(pl) == 1 && (pl[0] == codeBusy || pl[0] == codeFull) {
		return errBusyServer
	}
	return ErrInvalidSession
}

// handshake performs OPEN (first time) or the REATTACH challenge-response, then
// installs the transport generation. On success it returns the buffered reader
// (shared with the read loop so no bytes are lost), a non-zero openStart when
// OPEN was sent optimistically and still awaits frameOK, and a nil error.
// beforeAttach, when non-nil on a REATTACH, runs right after frameOK is
// authenticated and before setReattach fires OnTransport(true).
func (c *Client) handshake(tr net.Conn, notifyRTT bool, beforeAttach func()) (*bufio.Reader, time.Time, time.Duration, error) {
	if !c.opened {
		br, openStart, err := c.open(tr)
		return br, openStart, 0, err
	}
	br, rtt, err := c.reattachLockedHook(tr, nil, 0, notifyRTT, beforeAttach)
	return br, time.Time{}, rtt, err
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
func (c *Client) open(tr net.Conn) (*bufio.Reader, time.Time, error) {
	c.setHandshakeDeadline(tr)
	br := bufio.NewReader(tr)
	sid := c.SID()
	payload := make([]byte, 0, SidLen+SecretLen)
	payload = append(payload, sid[:]...)
	payload = append(payload, c.secret...)
	start := c.s.clockNow()
	if err := writeMagicAndFrame(tr, frameOpen, payload); err != nil {
		tr.Close()
		c.rotateSID()
		return nil, time.Time{}, err
	}
	c.s.setOpenPending(tr)
	return br, start, nil
}

// reattach performs a 1-RTT tunnres! REATTACH on tr and, on success, installs
// tr as the session's transport (bumping the generation and scheduling the
// previous transport's close). It never disturbs the currently active transport
// until the peer has authenticated us: every failure closes only tr. Caller
// must hold swapMu. It is used by the reconnect loop.
func (c *Client) reattach(tr net.Conn) (*bufio.Reader, error) {
	br, _, err := c.reattachLocked(tr, nil, 0, true)
	return br, err
}

// probeRTT sends magic + framePing on tr and waits for framePong, measuring
// the 1-RTT end-to-end round trip to the peer without freezing or touching the
// live session. On success it returns the buffered reader (which must be reused
// for a subsequent frameReattach without resending magic) and the measured RTT.
func (c *Client) probeRTT(tr net.Conn) (*bufio.Reader, time.Duration, error) {
	c.setHandshakeDeadline(tr)
	br := bufio.NewReader(tr)
	start := c.s.clockNow()
	if err := writeMagicAndFrame(tr, framePing, nil); err != nil {
		tr.Close()
		return nil, 0, err
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		tr.Close()
		return nil, 0, err
	}
	rtt := clampRTT(c.s.clockNow().Sub(start))
	if typ == frameInvalid {
		tr.Close()
		return nil, rtt, invalidFrom(pl)
	}
	if typ != framePong {
		tr.Close()
		return nil, rtt, errBadFrame
	}
	return br, rtt, nil
}

// reattachLocked performs the 1-RTT tunnres! REATTACH on tr with a monotonic
// epoch and HMAC-SHA256 authenticator. When br is nil, magic is prepended in
// the same Write and RTT is measured across REATTACH → OK; when br is non-nil
// (following probeRTT), magic was already written and measuredRTT is preserved.
// Caller must hold swapMu.
func (c *Client) reattachLocked(tr net.Conn, br *bufio.Reader, measuredRTT time.Duration, notifyRTT bool) (*bufio.Reader, time.Duration, error) {
	return c.reattachLockedHook(tr, br, measuredRTT, notifyRTT, nil)
}

func (c *Client) reattachLockedHook(tr net.Conn, br *bufio.Reader, measuredRTT time.Duration, notifyRTT bool, beforeAttach func()) (*bufio.Reader, time.Duration, error) {
	c.setHandshakeDeadline(tr)
	fail := func(rtt time.Duration, err error) (*bufio.Reader, time.Duration, error) {
		tr.Close()
		return nil, rtt, err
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
	if typ != frameOK || len(pl) != 8 {
		return fail(rtt, errBadFrame)
	}
	serverRecv := binary.BigEndian.Uint64(pl)
	if _, ok := c.s.setReattachHook(tr, serverRecv, beforeAttach); !ok {
		return fail(rtt, ErrInvalidSession)
	}
	_ = tr.SetDeadline(time.Time{})
	c.s.setRTT(rtt, notifyRTT)
	return br, rtt, nil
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
func (c *Client) serveTransport(tr net.Conn, br *bufio.Reader, openStart time.Time) (bool, error) {
	openConfirmed := openStart.IsZero()
	for {
		gen := c.s.genOf()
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
		tr, br = sc.tr, sc.br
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
		c.s.detach(gen)
		return false, invalidFrom(pl)
	}
	if typ != frameOK {
		c.s.detach(gen)
		return false, errBadFrame
	}
	_ = tr.SetDeadline(time.Time{})
	if !c.s.confirmOpen(gen) {
		c.s.detach(gen)
		return false, errors.New("resume: transport detached")
	}
	c.s.setRTT(rtt, true)
	c.s.readLoop(tr, br, gen)
	return true, nil
}
