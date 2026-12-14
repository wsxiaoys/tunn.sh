package resume

import (
	"context"
	"errors"
	"net"
	"time"
)

// hedgedResult bundles a speculatively dialed transport with its optional
// post-commit callback from Config.HedgeDial.
type hedgedResult struct {
	tr     net.Conn
	commit func()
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
