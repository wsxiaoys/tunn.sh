package resume

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
// PING → PONG round trip. The live transport is never frozen or disturbed.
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
	// reconnect handshake, and guards reattachEpoch and the swapCh handoff to
	// the Run loop.
	swapMu        sync.Mutex
	reattachEpoch uint64
	swapCh        chan *swapConn

	// probeMu guards the network-change liveness probe state (see ProbeNow): at
	// most one probe is in flight per transport generation. Lock order is
	// strictly probeMu -> s.mu (never s.mu -> probeMu).
	probeMu      sync.Mutex
	probing      bool
	probeGen     uint64
	probeSeq     uint64
	probeRecvSeq uint64
	probeStart   time.Time
	hedgedGen    uint64
	hedgedDone   chan struct{}

	// hedgedCh hands a speculatively dialed transport from ProbeNow's hedged
	// dial to Run() if the old transport detaches before SwapTransport runs.
	hedgedCh chan hedgedResult

	// wakeRetry wakes Run's backoff timer immediately when ProbeNow is called
	// on an already-detached session (e.g. foreground wake or user tap).
	wakeRetry chan struct{}
}

// hedgedResult bundles a speculatively dialed transport with its optional
// post-commit callback from Config.HedgeDial.
type hedgedResult struct {
	tr     net.Conn
	commit func()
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
		hedgedCh:  make(chan hedgedResult, 1),
		wakeRetry: make(chan struct{}, 1),
	}, nil
}

// SID returns the session id.
func (c *Client) SID() SID {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return c.s.sid
}

// rotateSID replaces the session id before retrying an unconfirmed OPEN so a
// retry does not collide with an orphaned server-side session entry.
func (c *Client) rotateSID() {
	if id, err := newSID(); err == nil {
		c.s.mu.Lock()
		c.sid = id
		c.s.sid = id
		c.s.mu.Unlock()
	}
}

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
	defer c.drainHedged()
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
		var (
			tr     net.Conn
			commit func()
			derr   error
		)
		if hd := c.activeHedgedDial(); hd != nil {
			select {
			case <-hd:
			case <-ctx.Done():
				c.s.terminate(ctx.Err())
				return ctx.Err()
			case <-c.s.done:
				return c.s.closeErrOf()
			}
		}
		select {
		case hr := <-c.hedgedCh:
			tr, commit = hr.tr, hr.commit
		default:
			tr, derr = c.dial()
		}
		if derr == nil {
			if reattaching {
				emitReconnect(ReconnectState{
					Phase:   "reattach",
					Attempt: attempt + 1,
					LastErr: lastErr,
				})
			}
			c.swapMu.Lock()
			br, openStart, rtt, herr := c.handshake(tr, commit == nil)
			c.swapMu.Unlock()
			if herr == nil {
				if commit != nil {
					commit()
					if c.cfg.OnRTT != nil && openStart.IsZero() {
						c.cfg.OnRTT(rtt)
					}
				}
				c.drainHedged()
				if reattaching {
					attempt = 0
					graceStart = time.Time{}
					lastErr = ""
					emitReconnect(ReconnectState{})
				}
				c.readyOnce.Do(func() { close(c.ready) })
				openConfirmed, openErr := c.serveTransport(tr, br, openStart)
				if c.s.isClosed() {
					return c.s.closeErrOf()
				}
				if !openConfirmed {
					c.rotateSID()
					if isFatal(openErr) {
						c.s.terminate(openErr)
						return openErr
					}
					derr = openErr
				} else {
					c.opened = true
					attempt = 0
					graceStart = time.Time{}
					lastErr = ""
					derr = errors.New("resume: transport detached")
				}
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
// (shared with the read loop so no bytes are lost), a non-zero openStart when
// OPEN was sent optimistically and still awaits frameOK, and a nil error.
func (c *Client) handshake(tr net.Conn, notifyRTT bool) (*bufio.Reader, time.Time, time.Duration, error) {
	if !c.opened {
		br, openStart, err := c.open(tr)
		return br, openStart, 0, err
	}
	br, rtt, err := c.reattachLocked(tr, nil, 0, notifyRTT)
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
	if c.cfg.OnProbe != nil {
		c.cfg.OnProbe()
	}
	gen, recvSeq, ok := c.s.armProbe()
	if !ok {
		if !c.s.isClosed() {
			select {
			case c.wakeRetry <- struct{}{}:
			default:
			}
		}
		return
	}
	start := c.s.clockNow()
	c.probeMu.Lock()
	if c.probing && c.probeGen == gen && !c.s.receivedSince(c.probeStart, c.probeRecvSeq) {
		c.probeMu.Unlock()
		return
	}
	c.probeSeq++
	seq := c.probeSeq
	c.probing = true
	c.probeGen = gen
	c.probeRecvSeq = recvSeq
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
	hedgeDelay := c.s.effectiveHedgeDelay(timeout)
	deadline := start.Add(timeout)
	var hedgeDeadline time.Time
	if hedgeDelay > 0 {
		hedgeDeadline = start.Add(hedgeDelay)
	}
	c.s.queuePing()
	go func() {
		defer clearProbing()
		t := time.NewTimer(timeout)
		defer t.Stop()

		var (
			hedgeTimer *time.Timer
			hedgeC     <-chan time.Time
		)
		if hedgeDelay > 0 {
			hedgeTimer = time.NewTimer(hedgeDelay)
			defer hedgeTimer.Stop()
			hedgeC = hedgeTimer.C
		}

		for {
			resolved, recvWake := c.s.probeStatus(gen, start, recvSeq)
			if resolved {
				return
			}
			select {
			case <-recvWake:
				continue
			case <-c.s.done:
				return
			case <-hedgeC:
				if rem := hedgeDeadline.Sub(c.s.clockNow()); rem > 0 {
					hedgeTimer.Reset(rem)
					continue
				}
				hedgeC = nil
				if c.s.shouldHedge(gen, start, recvSeq) {
					c.startHedgedDial(gen, start, recvSeq, timeout)
				}
			case <-t.C:
				if rem := deadline.Sub(c.s.clockNow()); rem > 0 {
					t.Reset(rem)
					continue
				}
				clearProbing()
				// Nothing arrived in the probe window: if the transport is
				// still connected, un-answered, unfrozen, and not backpressured,
				// sever it so Run immediately enters redial.
				c.s.severIfStale(gen, start, recvSeq)
				return
			}
		}
	}()
}

// activeHedgedDial returns the completion channel of an in-flight hedged dial,
// or nil if none is currently running.
func (c *Client) activeHedgedDial() <-chan struct{} {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	return c.hedgedDone
}

// hedgeDialTimeout bounds a speculative hedged dial: a dial that has not
// resolved within it is abandoned (its ctx cancelled, aborting the dial) so a
// stuck one cannot hold up Run's reconnect past this window. It is
// deliberately below the relay transport's own setup timeout (internal/dial's
// relaySetupTimeout, 5s) — the worst case an OpenChannel on a half-open pooled
// connection would otherwise run to — and above the healthy relay reattach
// (~1.5s), so a hedge that is going to win still completes and wins.
const hedgeDialTimeout = 3 * time.Second

// startHedgedDial launches at most one speculative dial per transport
// generation after HedgeDelay has elapsed without a peer frame during ProbeNow.
func (c *Client) startHedgedDial(gen uint64, start time.Time, recvSeq uint64, timeout time.Duration) {
	if c.s.isClosed() {
		return
	}
	hd := make(chan struct{})
	c.probeMu.Lock()
	if c.hedgedGen == gen {
		c.probeMu.Unlock()
		return
	}
	c.hedgedGen = gen
	c.hedgedDone = hd
	c.probeMu.Unlock()

	go func() {
		defer func() {
			c.probeMu.Lock()
			if c.hedgedDone == hd {
				c.hedgedDone = nil
			}
			c.probeMu.Unlock()
			close(hd)
		}()
		var (
			tr     net.Conn
			commit func()
			err    error
		)
		if c.cfg.HedgeDial != nil {
			hctx, hcancel := context.WithTimeout(context.Background(), hedgeDialTimeout)
			dialDone := make(chan struct{})
			go func() {
				defer hcancel()
				for {
					st, recvWake := c.s.hedgeStateWait(gen, start, recvSeq)
					if st == hedgeClosed || st == hedgeResolved {
						return
					}
					select {
					case <-dialDone:
						return
					case <-c.s.done:
						return
					case <-recvWake:
					}
				}
			}()
			tr, commit, err = c.cfg.HedgeDial(hctx)
			close(dialDone)
		} else {
			tr, err = c.dial()
		}
		if err != nil || tr == nil {
			if tr != nil {
				_ = tr.Close()
			}
			return
		}
		if c.s.isClosed() {
			_ = tr.Close()
			return
		}
		c.trySwapOrHandoff(gen, start, recvSeq, timeout, hedgedResult{tr: tr, commit: commit})
	}()
}

// trySwapOrHandoff installs a speculatively dialed transport via live
// REATTACH if gen is still connected and unresolved, hands it off to Run() if
// gen has already detached, or discards it if the session already recovered or
// closed.
func (c *Client) trySwapOrHandoff(gen uint64, start time.Time, recvSeq uint64, timeout time.Duration, hr hedgedResult) {
	c.swapMu.Lock()
	switch c.s.hedgeState(gen, start, recvSeq) {
	case hedgeClosed, hedgeResolved:
		c.swapMu.Unlock()
		_ = hr.tr.Close()
		return
	case hedgeDetached:
		c.swapMu.Unlock()
		c.handoffHedged(hr)
		return
	case hedgeSwap:
		prevLastRecv, ok := c.s.freezeReturningLastRecv(gen)
		if !ok {
			next := c.s.hedgeState(gen, start, recvSeq)
			c.swapMu.Unlock()
			if next == hedgeDetached {
				c.handoffHedged(hr)
			} else {
				_ = hr.tr.Close()
			}
			return
		}
		stopCancel := make(chan struct{})
		go func() {
			select {
			case <-c.s.done:
				_ = hr.tr.Close()
			case <-stopCancel:
			}
		}()
		br, rtt, err := c.reattachLocked(hr.tr, nil, 0, hr.commit == nil)
		close(stopCancel)
		if err != nil {
			c.s.unfreezeRestoreLastRecv(gen, recvSeq, prevLastRecv)
			c.swapMu.Unlock()
			if c.s.clockNow().Sub(start) >= timeout {
				c.s.severIfStale(gen, start, recvSeq)
			}
			return
		}
		c.s.unfreeze()
		c.enqueueSwapLocked(&swapConn{tr: hr.tr, br: br})
		c.swapMu.Unlock()
		if hr.commit != nil {
			hr.commit()
			if c.cfg.OnRTT != nil {
				c.cfg.OnRTT(rtt)
			}
		}
	}
}

// handoffHedged passes a freshly dialed transport to Run() (waking its retry
// backoff) or closes it if the slot is already full or the session closed.
func (c *Client) handoffHedged(hr hedgedResult) {
	if c.s.isClosed() {
		_ = hr.tr.Close()
		return
	}
	select {
	case c.hedgedCh <- hr:
		select {
		case c.wakeRetry <- struct{}{}:
		default:
		}
	default:
		_ = hr.tr.Close()
	}
	if c.s.isClosed() {
		c.drainHedged()
	}
}

// drainHedged closes any unread speculative transport waiting in hedgedCh.
func (c *Client) drainHedged() {
	for {
		select {
		case hr := <-c.hedgedCh:
			if hr.tr != nil {
				_ = hr.tr.Close()
			}
		default:
			return
		}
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

// SwapTransportIf is SwapTransport with an RTT gate: when accept is non-nil,
// it first probes newTr with a leading PING → PONG round trip WITHOUT freezing
// the live transport and passes the measured RTT to accept. If accept returns
// false, newTr is closed and (rtt, ErrSwapRejected) is returned without ever
// stalling the live transport. If accept returns true (or accept is nil), it
// freezes the live read loop, runs 1-RTT REATTACH, installs newTr, records rtt
// as the session's current RTT (without firing Config.OnRTT, so the caller can
// publish the new route kind alongside rtt), and returns (rtt, nil).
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

// invalidFrom maps a frameInvalid reason to an error. Busy/limit rejections are
// transient (retry); everything else means the session is gone.
func invalidFrom(pl []byte) error {
	if len(pl) == 1 && (pl[0] == codeBusy || pl[0] == codeFull) {
		return errBusyServer
	}
	return ErrInvalidSession
}

// LastDropErr returns the reason the previous transport detached, or nil if no
// transport has dropped since the last successful open/reattach.
func (c *Client) LastDropErr() error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return c.s.lastDropErr
}

// heartbeat performs one heartbeat evaluation for transport generation
// gen: it queues a PING, or — when the peer has been silent past
// DeadTimeout and the session is not backpressured — severs the
// transport so Run reconnects. It returns false when the watchdog must
// stop (the transport was severed, or gen is no longer current).
func (c *Client) heartbeat(tr net.Conn, gen uint64) bool {
	connected, openPending, g := c.s.connectedAndGen()
	if !connected || g != gen {
		return false
	}
	if openPending {
		return true
	}
	if c.s.clockNow().Sub(c.s.lastRecvTime()) > c.cfg.DeadTimeout {
		if c.s.backpressured() {
			// We are deliberately not reading (the local consumer is
			// stalled and the incoming queue is full), so silence is
			// expected, not a dead link. Probe with a PING instead:
			// if the transport is genuinely gone the write fails and
			// detaches the session, and a live transport lets the
			// local reader catch up.
			c.s.queuePing()
			return true
		}
		c.s.detachWithReason(gen, errors.New("dead timeout"))
		tr.Close()
		return false
	}
	c.s.queuePing()
	return true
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

		var timerArmed bool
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
		}
		armTimer := func(d time.Duration) {
			if !probeTimer.Stop() {
				select {
				case <-probeTimer.C:
				default:
				}
			}
			probeTimer.Reset(d)
			timerArmed = true
		}

		for {
			c.s.mu.Lock()
			if !c.s.connected || c.s.closed || c.s.gen != gen {
				c.s.mu.Unlock()
				disarmTimer()
				return
			}
			due, wait := c.s.writeProbeDueLocked(gen)
			recvWake := c.s.recvWake
			writeProbeCh := c.s.writeProbeCh
			c.s.mu.Unlock()

			if due {
				disarmTimer()
				c.ProbeNow()
				continue
			}
			if wait > 0 {
				armTimer(wait)
			} else {
				disarmTimer()
			}

			select {
			case <-pingTicker.C:
				if !c.heartbeat(tr, gen) {
					disarmTimer()
					return
				}
			case <-writeProbeCh:
			case <-recvWake:
			case <-probeTimer.C:
				timerArmed = false
			case <-c.s.done:
				disarmTimer()
				return
			}
		}
	}()
}
