package resume

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

// errBusyServer is a transient handshake rejection (the server is at its
// session or handshake limit); the client retries after a backoff.
var errBusyServer = errors.New("resume: server busy")

// ErrSwapRejected is returned by SwapTransportIf when its accept predicate
// rejects the candidate transport after measuring the end-to-end
// REATTACH → CHALLENGE round trip. The live transport is untouched.
var ErrSwapRejected = errors.New("resume: swap rejected")

// DialFunc opens one candidate transport to the peer's resume listener.
type DialFunc func() (net.Conn, error)

// Client is the caller-side handle to a logical resumed session. It owns the
// session id and secret, dials the peer with DialFunc, opens the session once
// and reattaches it on every later transport, reconnecting with a fast backoff
// until the session is closed or its grace window elapses. Conn exposes the
// stable byte stream to the caller (e.g. OpenSSH's stdio).
type Client struct {
	cfg    Config
	sid    SID
	secret []byte
	s      *session
	dial   DialFunc

	opened    bool
	ready     chan struct{}
	readyOnce sync.Once

	// swapMu serializes live transport swaps against each other and against the
	// reconnect handshake, and guards the swapCh handoff to the Run loop.
	swapMu sync.Mutex
	swapCh chan *swapConn

	// probeMu guards the network-change liveness probe state (see ProbeNow): at
	// most one probe is in flight per transport generation. Lock order is
	// strictly probeMu -> s.mu (never s.mu -> probeMu).
	probeMu    sync.Mutex
	probing    bool
	probeGen   uint64
	probeSeq   uint64
	probeStart time.Time

	// wakeRetry wakes Run's backoff timer immediately when ProbeNow is called
	// on an already-detached session (e.g. foreground wake or user tap).
	wakeRetry chan struct{}
}

// swapConn is a freshly reattached transport handed by SwapTransport to the Run
// loop, which starts serving it.
type swapConn struct {
	tr net.Conn
	br *bufio.Reader
}

// NewClient creates a client session. cfg may be zero; ClientDefaults fills it.
func NewClient(dial DialFunc, cfg Config) (*Client, error) {
	cfg = cfg.merge(ClientDefaults())
	id, err := newSID()
	if err != nil {
		return nil, err
	}
	secret, err := newSecret()
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:       cfg,
		sid:       id,
		secret:    secret,
		s:         newSession(id, secret, cfg, roleClient),
		dial:      dial,
		ready:     make(chan struct{}),
		swapCh:    make(chan *swapConn, 1),
		wakeRetry: make(chan struct{}, 1),
	}, nil
}

// SID returns the session id.
func (c *Client) SID() SID { return c.sid }

// Conn returns the stable net.Conn view of the session. It is valid for the
// lifetime of the Client: reads and writes block while the transport is down and
// resume when it is reattached.
func (c *Client) Conn() net.Conn { return newVirtualConn(c.s) }

// Ready is closed once the first transport has been opened.
func (c *Client) Ready() <-chan struct{} { return c.ready }

// Close terminates the session gracefully.
func (c *Client) Close() error {
	c.s.closeGraceful()
	return nil
}

// Run maintains the session: it dials, opens or reattaches, serves the
// transport, and reconnects after a drop until the session is closed (by
// Run's ctx, a peer CLOSE, or an unrecoverable reattach). It returns the
// session's terminal error (io.EOF for a graceful peer CLOSE).
func (c *Client) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	attempt := 0
	var graceStart time.Time
	var lastErr string
	emitReconnect := func(st ReconnectState) {
		if c.cfg.OnReconnect != nil {
			c.cfg.OnReconnect(st)
		}
	}
	for {
		if c.s.isClosed() {
			return c.s.closeErrOf()
		}
		if err := ctx.Err(); err != nil {
			c.s.terminate(err)
			return err
		}

		reattaching := c.opened
		if reattaching {
			emitReconnect(ReconnectState{
				Phase:   "dial",
				Attempt: attempt + 1,
				LastErr: lastErr,
			})
		}
		tr, derr := c.dial()
		if derr == nil {
			if reattaching {
				emitReconnect(ReconnectState{
					Phase:   "reattach",
					Attempt: attempt + 1,
					LastErr: lastErr,
				})
			}
			c.swapMu.Lock()
			br, herr := c.handshake(tr)
			c.swapMu.Unlock()
			if herr == nil {
				attempt = 0
				graceStart = time.Time{}
				lastErr = ""
				if reattaching {
					emitReconnect(ReconnectState{})
				}
				c.readyOnce.Do(func() { close(c.ready) })
				c.serveTransport(tr, br)
				if c.s.isClosed() {
					return c.s.closeErrOf()
				}
				derr = errors.New("resume: transport detached")
			} else if isFatal(herr) {
				c.s.terminate(herr)
				return herr
			} else {
				derr = herr
			}
		}

		if c.s.isClosed() {
			return c.s.closeErrOf()
		}
		if graceStart.IsZero() {
			graceStart = time.Now()
		}
		if time.Since(graceStart) > c.cfg.GraceTTL {
			c.s.terminate(ErrGraceExpired)
			return ErrGraceExpired
		}
		d := c.backoffFor(attempt)
		attempt++
		if c.opened {
			if derr != nil {
				lastErr = sanitizeReconnectErr(derr)
			}
			emitReconnect(ReconnectState{
				Phase:   "backoff",
				Attempt: attempt,
				LastErr: lastErr,
			})
		}
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-c.wakeRetry:
			t.Stop()
			attempt = 0
		case <-ctx.Done():
			t.Stop()
			c.s.terminate(ctx.Err())
			return ctx.Err()
		case <-c.s.done:
			t.Stop()
			return c.s.closeErrOf()
		}
	}
}

const maxReconnectErrLen = 160

// sanitizeReconnectErr formats err into a single-line string of at most
// maxReconnectErrLen bytes for UI reconnect diagnostics.
func sanitizeReconnectErr(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) <= maxReconnectErrLen {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxReconnectErrLen-3 {
			break
		}
		cut = i
	}
	return s[:cut] + "..."
}

// backoffFor returns the reconnect delay for the given attempt index.
func (c *Client) backoffFor(attempt int) time.Duration {
	b := c.cfg.Backoff
	if len(b) == 0 {
		return 0
	}
	if attempt >= len(b) {
		return b[len(b)-1]
	}
	return b[attempt]
}

// isFatal reports whether a handshake error means the session is gone for good
// and reconnecting cannot help.
func isFatal(err error) bool {
	return errors.Is(err, ErrInvalidSession)
}

// handshake performs OPEN (first time) or the REATTACH challenge-response, then
// installs the transport generation. On success it returns the buffered reader
// (shared with the read loop so no bytes are lost) and the session is connected.
func (c *Client) handshake(tr net.Conn) (*bufio.Reader, error) {
	if !c.opened {
		return c.open(tr)
	}
	return c.reattach(tr)
}

// setHandshakeDeadline bounds a handshake's I/O when configured.
func (c *Client) setHandshakeDeadline(tr net.Conn) {
	if c.cfg.HandshakeTimeout > 0 {
		_ = tr.SetDeadline(time.Now().Add(c.cfg.HandshakeTimeout))
	}
}

// open performs the first OPEN of the session: it writes the magic, presents
// the session id and secret, and installs the transport. On failure (when the
// previous OPEN may have already been accepted by the server before the
// transport dropped, e.g. a 0-RTT connection closed before frameOK arrived),
// it rotates the session id so the next retry does not collide with the
// server's orphaned session entry.
func (c *Client) open(tr net.Conn) (*bufio.Reader, error) {
	c.setHandshakeDeadline(tr)
	fail := func(err error) (*bufio.Reader, error) {
		tr.Close()
		if id, rerr := newSID(); rerr == nil {
			c.sid = id
			c.s.sid = id
		}
		return nil, err
	}
	br := bufio.NewReader(tr)
	if err := writeMagic(tr); err != nil {
		return fail(err)
	}
	payload := make([]byte, 0, SidLen+SecretLen)
	payload = append(payload, c.sid[:]...)
	payload = append(payload, c.secret...)
	start := time.Now()
	if err := writeFrame(tr, frameOpen, payload); err != nil {
		return fail(err)
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		return fail(err)
	}
	rtt := time.Since(start)
	if typ == frameInvalid {
		return fail(invalidFrom(pl))
	}
	if typ != frameOK {
		return fail(errBadFrame)
	}
	c.opened = true
	_ = tr.SetDeadline(time.Time{})
	c.s.setOpen(tr)
	c.s.setRTT(rtt, true)
	return br, nil
}

// reattach performs the tunnres! REATTACH challenge-response on tr and, on
// success, installs tr as the session's transport (bumping the generation and
// scheduling the previous transport's close). It never disturbs the currently
// active transport until the peer has authenticated us: every failure closes
// only tr. It is used by the reconnect loop.
func (c *Client) reattach(tr net.Conn) (*bufio.Reader, error) {
	br, _, err := c.reattachWithGate(tr, nil, true)
	return br, err
}

// reattachWithGate performs the tunnres! REATTACH challenge-response on tr,
// measuring the 1-RTT end-to-end REATTACH → CHALLENGE round trip to the peer.
// When accept is non-nil and returns false for that RTT, tr is closed BEFORE
// frameAuth is sent — so the peer never switches its transport — and
// ErrSwapRejected is returned alongside the measured RTT. On success it
// installs tr, updates the session's RTT (firing Config.OnRTT only when
// notifyRTT is true), and returns the buffered reader and measured RTT.
func (c *Client) reattachWithGate(tr net.Conn, accept func(time.Duration) bool, notifyRTT bool) (*bufio.Reader, time.Duration, error) {
	c.setHandshakeDeadline(tr)
	fail := func(rtt time.Duration, err error) (*bufio.Reader, time.Duration, error) {
		tr.Close()
		return nil, rtt, err
	}
	br := bufio.NewReader(tr)
	if err := writeMagic(tr); err != nil {
		return fail(0, err)
	}
	_, _, recv := c.s.offsets()
	payload := make([]byte, 0, SidLen+8)
	payload = append(payload, c.sid[:]...)
	var ob [8]byte
	binary.BigEndian.PutUint64(ob[:], recv)
	payload = append(payload, ob[:]...)
	start := time.Now()
	if err := writeFrame(tr, frameReattach, payload); err != nil {
		return fail(0, err)
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		return fail(0, err)
	}
	rtt := time.Since(start)
	if typ == frameInvalid {
		return fail(rtt, invalidFrom(pl))
	}
	if typ != frameChallenge || len(pl) != NonceLen {
		return fail(rtt, errBadFrame)
	}
	if accept != nil && !accept(rtt) {
		return fail(rtt, ErrSwapRejected)
	}
	tag := authMAC(c.secret, pl, c.sid[:], recv)
	if err := writeFrame(tr, frameAuth, tag); err != nil {
		return fail(rtt, err)
	}
	typ, pl, err = readFrame(br)
	if err != nil {
		return fail(rtt, err)
	}
	if typ == frameInvalid {
		return fail(rtt, invalidFrom(pl))
	}
	if typ != frameOK || len(pl) != 8 {
		return fail(rtt, errBadFrame)
	}
	serverRecv := binary.BigEndian.Uint64(pl)
	if _, ok := c.s.setReattach(tr, serverRecv); !ok {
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
func (c *Client) serveTransport(tr net.Conn, br *bufio.Reader) {
	for {
		gen := c.s.genOf()
		c.startWatchdog(tr, gen)
		c.s.serve(tr, br, gen)
		sc := c.takeSwap()
		if sc == nil {
			return
		}
		tr, br = sc.tr, sc.br
	}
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

// Connected reports whether the session currently has a live transport.
func (c *Client) Connected() bool { return c.s.isConnected() }

// OnTransport registers f to observe transport up/down transitions: true when a
// transport is installed (OPEN or REATTACH) and false when the session detaches
// or terminates. When f is non-nil, f is invoked synchronously at registration
// with the session's current authoritative state (true or false). Pass nil to
// unregister (which fences any in-flight callback before returning). f runs
// without the session mutex held and must not call back into the Client.
func (c *Client) OnTransport(f func(up bool)) { c.s.setConnCallbackWithState(f) }

// LastRTT returns the most recent PING/PONG round-trip sample and whether one
// has been recorded yet.
func (c *Client) LastRTT() (time.Duration, bool) { return c.s.rttOf() }

// SampleRTT sends a PING and waits for the next PONG, returning a current
// round-trip measurement. It is used by the caller's background path upgrade to
// get a live relay RTT before deciding whether a candidate path is worth
// switching to.
func (c *Client) SampleRTT(ctx context.Context) (time.Duration, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Drop any stale sample so the wait below is satisfied by our own ping.
	select {
	case <-c.s.rttCh:
	default:
	}
	c.s.queuePing()
	select {
	case d := <-c.s.rttCh:
		return d, true
	case <-ctx.Done():
		return 0, false
	case <-c.s.done:
		return 0, false
	}
}

// ProbeNow asks the active transport to prove it is alive right now. It is
// called when the caller notices a userspace network change or a wake from
// sleep (internal/netmon): it sends a PING and, if no frame is received within
// cfg.ProbeTimeout, severs the transport so Run reconnects immediately instead
// of waiting the full DeadTimeout (15s by default). On a live transport the
// PONG returns within a round trip and the session is not disturbed. It is a
// no-op when the session has no live transport, or while a probe for the same
// transport generation is already in flight.
func (c *Client) ProbeNow() {
	gen, ok := c.s.armProbe()
	if !ok {
		if !c.s.isClosed() {
			select {
			case c.wakeRetry <- struct{}{}:
			default:
			}
		}
		return
	}
	start := time.Now()
	c.probeMu.Lock()
	if c.probing && c.probeGen == gen && !c.s.receivedSince(c.probeStart) {
		c.probeMu.Unlock()
		return
	}
	c.probeSeq++
	seq := c.probeSeq
	c.probing = true
	c.probeGen = gen
	c.probeStart = start
	c.probeMu.Unlock()

	clearProbing := func() {
		c.probeMu.Lock()
		if c.probeSeq == seq {
			c.probing = false
		}
		c.probeMu.Unlock()
	}

	timeout := c.s.effectiveProbeTimeout()
	c.s.queuePing()
	go func() {
		defer clearProbing()
		t := time.NewTimer(timeout)
		defer t.Stop()
		for {
			resolved, recvWake := c.s.probeStatus(gen, start)
			if resolved {
				return
			}
			select {
			case <-recvWake:
				continue
			case <-c.s.done:
				return
			case <-t.C:
				clearProbing()
				// Nothing arrived in the probe window: if the transport is
				// still connected, un-answered, unfrozen, and not backpressured,
				// sever it so Run immediately enters redial.
				c.s.severIfStale(gen, start)
				return
			}
		}
	}()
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

// SwapTransportIf is SwapTransport with an RTT gate: it measures the end-to-end
// 1-RTT REATTACH → CHALLENGE round trip to the peer on newTr and passes it to
// accept (when non-nil) BEFORE sending frameAuth. If accept returns false,
// newTr is closed, the live transport is unfrozen untouched, and
// (rtt, ErrSwapRejected) is returned. On success it installs newTr, records
// rtt as the session's current RTT (without firing Config.OnRTT, so the caller
// can publish the new route kind alongside rtt), and returns (rtt, nil).
func (c *Client) SwapTransportIf(ctx context.Context, newTr net.Conn, accept func(time.Duration) bool) (time.Duration, error) {
	c.swapMu.Lock()
	defer c.swapMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		_ = newTr.Close()
		return 0, ctx.Err()
	}
	if c.s.isClosed() {
		_ = newTr.Close()
		return 0, ErrClosed
	}
	if !c.s.freeze(c.s.genOf()) {
		// No live transport to hand off from (already detached or superseded):
		// let the reconnect loop own recovery instead of swapping.
		_ = newTr.Close()
		return 0, errors.New("resume: no live transport to swap")
	}
	br, rtt, err := c.reattachWithGate(newTr, accept, false)
	if err != nil {
		c.s.unfreeze()
		return rtt, err
	}
	// reattach installed newTr and scheduled the old transport's close. Wake the
	// frozen read loop (it returns because its generation is now stale); the Run
	// loop starts serving the new transport.
	c.s.unfreeze()
	c.swapCh <- &swapConn{tr: newTr, br: br}
	return rtt, nil
}

// invalidFrom maps a frameInvalid reason to an error. Busy/limit rejections are
// transient (retry); everything else means the session is gone.
func invalidFrom(pl []byte) error {
	if len(pl) == 1 && (pl[0] == codeBusy || pl[0] == codeFull) {
		return errBusyServer
	}
	return ErrInvalidSession
}

// startWatchdog runs a heartbeat and write-triggered active liveness probe for
// one transport generation: it pings the peer every PingInterval, severs the
// transport if nothing has been received for DeadTimeout, and triggers ProbeNow
// if a DATA frame goes unanswered by any peer frame for WriteProbeDelay
// (throttled by WriteProbeCooldown and adapted to measured RTT).
func (c *Client) startWatchdog(tr net.Conn, gen uint64) {
	go func() {
		pingTicker := time.NewTicker(c.cfg.PingInterval)
		defer pingTicker.Stop()

		probeTimer := time.NewTimer(time.Hour)
		if !probeTimer.Stop() {
			select {
			case <-probeTimer.C:
			default:
			}
		}
		defer probeTimer.Stop()

		var (
			timerArmed     bool
			armedTarget    time.Time
			lastWriteProbe time.Time
		)
		disarmTimer := func() {
			if !timerArmed {
				return
			}
			if !probeTimer.Stop() {
				select {
				case <-probeTimer.C:
				default:
				}
			}
			timerArmed = false
			armedTarget = time.Time{}
		}
		armTimer := func(target time.Time, d time.Duration) {
			if timerArmed && target.Equal(armedTarget) {
				return
			}
			if !probeTimer.Stop() {
				select {
				case <-probeTimer.C:
				default:
				}
			}
			probeTimer.Reset(d)
			timerArmed = true
			armedTarget = target
		}

		for {
			c.s.mu.Lock()
			if !c.s.connected || c.s.closed || c.s.gen != gen {
				c.s.mu.Unlock()
				disarmTimer()
				return
			}
			paused := c.s.frozen || c.s.backpressuredLocked()
			if c.s.awaitingPeer && paused {
				c.s.awaitingPeer = false
				c.s.awaitingSince = time.Time{}
			}
			awaiting := c.s.awaitingPeer
			awaitingSince := c.s.awaitingSince
			recvWake := c.s.recvWake
			writeProbeCh := c.s.writeProbeCh
			delay, cooldown := c.s.effectiveWriteProbeTimingLocked()
			c.s.mu.Unlock()

			if awaiting && !paused {
				fireAt := awaitingSince.Add(delay)
				if !lastWriteProbe.IsZero() {
					if cd := lastWriteProbe.Add(cooldown); cd.After(fireAt) {
						fireAt = cd
					}
				}
				if rem := time.Until(fireAt); rem <= 0 {
					c.s.mu.Lock()
					shouldProbe := c.s.connected && !c.s.closed && c.s.gen == gen &&
						!c.s.frozen && !c.s.backpressuredLocked() &&
						c.s.awaitingPeer && c.s.awaitingSince.Equal(awaitingSince)
					if shouldProbe {
						c.s.awaitingPeer = false
						c.s.awaitingSince = time.Time{}
					}
					c.s.mu.Unlock()
					disarmTimer()
					if shouldProbe {
						lastWriteProbe = time.Now()
						c.ProbeNow()
					}
					continue
				} else {
					armTimer(fireAt, rem)
				}
			} else {
				disarmTimer()
			}

			select {
			case <-pingTicker.C:
				connected, g := c.s.connectedAndGen()
				if !connected || g != gen {
					disarmTimer()
					return
				}
				if time.Since(c.s.lastRecvTime()) > c.cfg.DeadTimeout {
					if c.s.backpressured() {
						// We are deliberately not reading (the local consumer is
						// stalled and the incoming queue is full), so silence is
						// expected, not a dead link. Probe with a PING instead:
						// if the transport is genuinely gone the write fails and
						// detaches the session, and a live transport lets the
						// local reader catch up.
						c.s.queuePing()
						continue
					}
					disarmTimer()
					tr.Close()
					return
				}
				c.s.queuePing()
			case <-writeProbeCh:
			case <-recvWake:
			case <-probeTimer.C:
				timerArmed = false
				armedTarget = time.Time{}
			case <-c.s.done:
				disarmTimer()
				return
			}
		}
	}()
}
