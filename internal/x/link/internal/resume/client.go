package resume

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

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
	activeProbe  *probeFlight
	hedgedSeq    uint64
	hedgedDone   chan struct{}
	hedgedCancel context.CancelFunc

	// hedgedCh hands a speculatively dialed transport from ProbeNow's hedged
	// dial to Run() if the old transport detaches before SwapTransport runs.
	hedgedCh chan hedgedResult

	// wakeRetry wakes Run's backoff timer immediately when ProbeNow is called
	// on an already-detached session (e.g. foreground wake or user tap).
	wakeRetry chan struct{}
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

// CloseWithFlush terminates the session gracefully, waiting up to timeout for
// the writer to emit the CLOSE frame to the current transport before returning.
// If timeout <= 0, a 250ms default is used. A flush timeout is not returned as
// an error; the session is terminated so callers can proceed with teardown.
func (c *Client) CloseWithFlush(timeout time.Duration) error {
	c.s.closeGracefulWait(timeout)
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
			preBr  *bufio.Reader
			preRTT time.Duration
			commit func()
			derr   error
		)
		if hd, hcancel := c.activeHedgedDial(); hd != nil {
			// Give an almost-finished hedged dial a short grace window to hand
			// off its transport, but do not sit idle for seconds waiting on a
			// failing hedge after the link is already down.
			wait := time.NewTimer(hedgeHandoffWait)
			select {
			case <-hd:
				wait.Stop()
			case <-wait.C:
				if hcancel != nil {
					hcancel()
				}
			case <-ctx.Done():
				wait.Stop()
				if hcancel != nil {
					hcancel()
				}
				c.s.terminate(ctx.Err())
				return ctx.Err()
			case <-c.s.done:
				wait.Stop()
				if hcancel != nil {
					hcancel()
				}
				return c.s.closeErrOf()
			}
		}
		select {
		case hr := <-c.hedgedCh:
			tr, preBr, preRTT, commit = hr.tr, hr.br, hr.probeRTT, hr.commit
		default:
			tr, derr = c.dial()
		}
		if derr != nil && isFatal(derr) {
			c.s.terminate(derr)
			return derr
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
			br, gen, openStart, rtt, herr := c.handshake(ctx, tr, preBr, preRTT, commit == nil, commit)
			if herr == nil {
				c.drainHedged()
			}
			c.swapMu.Unlock()
			if herr == nil {
				if commit != nil && c.cfg.OnRTT != nil && openStart.IsZero() {
					c.cfg.OnRTT(rtt)
				}
				// Drain any stale wake signal queued before the transport came up.
				select {
				case <-c.wakeRetry:
				default:
				}
				if reattaching {
					graceStart = time.Time{}
					lastErr = ""
					emitReconnect(ReconnectState{})
				}
				c.readyOnce.Do(func() { close(c.ready) })
				servedAt := c.s.clockNow()
				recvBefore := c.s.steadyRecvFramesOf()
				openConfirmed, openErr := c.serveTransport(tr, br, gen, openStart)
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
					now := c.s.clockNow()
					lived := now.Sub(servedAt)
					gotFrames := c.s.steadyRecvFramesOf() > recvBefore
					if gotFrames || lived >= minHealthyTransportAge {
						// Healthy transport detached: skip Backoff[0] and
						// immediately check hedgedCh / dial Attempt 1 with 0ms
						// delay.
						attempt = 0
						graceStart = now
						lastErr = ""
						continue
					}
					// Rapid zero-frame flap (< minHealthyTransportAge with no
					// steady-state frames): fall through to Backoff[attempt] to
					// prevent tight reconnect spin loops.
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
		now := c.s.clockNow()
		if graceStart.IsZero() {
			graceStart = now
		}
		if now.Sub(graceStart) > c.cfg.GraceTTL {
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

// minHealthyTransportAge is the minimum lifetime of an established transport
// that received zero steady-state frames before its detach still qualifies for
// an immediate (0ms backoff) first redial. Transports that detach faster with
// zero received frames are treated as rapid flaps and backed off normally.
const minHealthyTransportAge = time.Second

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

// isFatal reports whether a handshake or dial error is unrecoverable (the
// session is gone for good, the peer's session table is full, or the relay
// permanently denied access such as caller revocation) and reconnecting cannot
// help.
func isFatal(err error) bool {
	if errors.Is(err, ErrInvalidSession) || errors.Is(err, ErrSessionTableFull) {
		return true
	}
	var fe interface{ Fatal() bool }
	return errors.As(err, &fe) && fe.Fatal()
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

// LastDropErr returns the reason the previous transport detached, or nil if no
// transport has dropped since the last successful open/reattach.
func (c *Client) LastDropErr() error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return c.s.lastDropErr
}
