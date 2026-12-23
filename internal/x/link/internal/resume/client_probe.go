package resume

import (
	"bufio"
	"context"
	"errors"
	"net"
	"time"
)

// hedgedResult bundles a speculatively dialed transport with its optional
// post-commit callback from Config.HedgeDial and, if probeRTT already ran on tr
// before handoff, its buffered reader and measured RTT.
type hedgedResult struct {
	tr       net.Conn
	br       *bufio.Reader
	probeRTT time.Duration
	commit   func()
}

// probeFlight tracks one in-flight liveness probe on a transport generation and
// any callbacks waiting for confirmation that the probed transport answered.
type probeFlight struct {
	gen     uint64
	recvSeq uint64
	start   time.Time
	timeout time.Duration
	hedged  bool
	onAlive []func()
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
	c.ProbeNowWithAlive(nil)
}

// ProbeNowWithAlive is ProbeNow with an optional callback invoked once if and
// only if the probed transport generation proves alive by receiving a peer
// frame before timeout, detach, close, or supersession. If a probe is already
// in flight on the same generation, onAlive joins it. If the session is already
// detached or closed, onAlive is not called (and wakeRetry is still signaled
// when detached).
func (c *Client) ProbeNowWithAlive(onAlive func()) {
	if c.cfg.OnProbe != nil {
		c.cfg.OnProbe()
	}
	gen, recvSeq, openPending, ok := c.s.armProbe()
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
	timeout := c.s.effectiveProbeTimeout()
	c.probeMu.Lock()
	if ap := c.activeProbe; ap != nil && ap.gen == gen && !c.s.receivedSince(ap.start, ap.recvSeq) {
		if onAlive != nil {
			ap.onAlive = append(ap.onAlive, onAlive)
		}
		retryHedge := ap.hedged
		pStart := ap.start
		pRecvSeq := ap.recvSeq
		pTimeout := ap.timeout
		c.probeMu.Unlock()
		if retryHedge {
			c.startHedgedDial(gen, pStart, pRecvSeq, pTimeout)
		}
		return
	}
	ap := &probeFlight{
		gen:     gen,
		recvSeq: recvSeq,
		start:   start,
		timeout: timeout,
	}
	if onAlive != nil {
		ap.onAlive = []func(){onAlive}
	}
	c.activeProbe = ap
	c.probeMu.Unlock()

	finishProbe := func(alive bool) {
		c.probeMu.Lock()
		if c.activeProbe == ap {
			c.activeProbe = nil
		}
		cbs := ap.onAlive
		ap.onAlive = nil
		c.probeMu.Unlock()
		if alive {
			for _, cb := range cbs {
				cb()
			}
		}
	}

	var hedgeDelay time.Duration
	if !openPending {
		hedgeDelay = c.s.effectiveHedgeDelay(timeout)
	}
	deadline := start.Add(timeout)
	var hedgeDeadline time.Time
	if hedgeDelay > 0 {
		hedgeDeadline = start.Add(hedgeDelay)
	}
	if !openPending {
		c.s.queuePing()
	}
	go func() {
		defer finishProbe(false)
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
			st, recvWake := c.s.probeStatus(gen, start, recvSeq)
			switch st {
			case probeAlive:
				finishProbe(true)
				return
			case probeEnded:
				finishProbe(false)
				return
			}
			select {
			case <-recvWake:
				continue
			case <-c.s.done:
				finishProbe(false)
				return
			case <-hedgeC:
				if rem := hedgeDeadline.Sub(c.s.clockNow()); rem > 0 {
					hedgeTimer.Reset(rem)
					continue
				}
				hedgeC = nil
				c.probeMu.Lock()
				if c.activeProbe == ap {
					ap.hedged = true
				}
				c.probeMu.Unlock()
				c.startHedgedDial(gen, start, recvSeq, timeout)
			case <-t.C:
				if rem := deadline.Sub(c.s.clockNow()); rem > 0 {
					t.Reset(rem)
					continue
				}
				if st, _ := c.s.probeStatus(gen, start, recvSeq); st == probeAlive {
					finishProbe(true)
					return
				}
				finishProbe(false)
				// Nothing arrived in the probe window: if the transport is
				// still connected, un-answered, unfrozen, and not backpressured,
				// sever it so Run immediately enters redial.
				c.s.severIfStale(gen, start, recvSeq)
				return
			}
		}
	}()
}

// activeHedgedDial returns the completion channel and optional cancel func of
// an in-flight hedged dial, or (nil, nil) if none is currently running.
func (c *Client) activeHedgedDial() (<-chan struct{}, context.CancelFunc) {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	return c.hedgedDone, c.hedgedCancel
}

func (c *Client) isCurrentHedge(seq uint64) bool {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	return c.hedgedSeq == seq
}

// hedgeDialTimeout bounds a speculative hedged dial: a dial that has not
// resolved within it is abandoned (its ctx cancelled, aborting the dial) so a
// stuck one cannot linger indefinitely. It is deliberately below the relay
// transport's own setup timeout (internal/device/relayssh's relaySetupTimeout, 5s).
const hedgeDialTimeout = 3 * time.Second

// hedgeHandoffWait bounds how long Run() waits after transport detach for an
// already-in-flight hedged dial to finish and hand off its transport before
// cancelling it and starting primary redial immediately.
const hedgeHandoffWait = 300 * time.Millisecond

// startHedgedDial launches a speculative dial after HedgeDelay has elapsed
// without a peer frame during ProbeNow, or restarts it when a subsequent
// roam/ProbeNow arrives while a previous hedge is failing or has already
// failed. Checking shouldHedge and registering hedgedDone atomically under
// probeMu prevents a concurrent detach + Run activeHedgedDial from missing the
// hedge.
func (c *Client) startHedgedDial(gen uint64, start time.Time, recvSeq uint64, timeout time.Duration) {
	c.probeMu.Lock()
	if !c.s.shouldHedge(gen, start, recvSeq) {
		c.probeMu.Unlock()
		return
	}
	if c.hedgedDone != nil && c.hedgedCancel == nil {
		// An uncancelable primary-dial hedge is already in flight.
		c.probeMu.Unlock()
		return
	}
	oldCancel := c.hedgedCancel
	c.hedgedSeq++
	seq := c.hedgedSeq
	hd := make(chan struct{})
	var (
		hctx    context.Context
		hcancel context.CancelFunc
	)
	if c.cfg.HedgeDial != nil {
		hctx, hcancel = context.WithTimeout(context.Background(), hedgeDialTimeout)
	}
	c.hedgedDone = hd
	c.hedgedCancel = hcancel
	c.probeMu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}

	go func() {
		defer func() {
			if hcancel != nil {
				hcancel()
			}
			c.probeMu.Lock()
			if c.hedgedSeq == seq {
				c.hedgedDone = nil
				c.hedgedCancel = nil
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
			dialDone := make(chan struct{})
			go func() {
				for {
					st, recvWake := c.s.hedgeStateWait(gen, start, recvSeq)
					if st == hedgeClosed || st == hedgeResolved {
						hcancel()
						return
					}
					select {
					case <-dialDone:
						return
					case <-hctx.Done():
						return
					case <-c.s.done:
						hcancel()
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
		if c.s.isClosed() || (hctx != nil && hctx.Err() != nil) || !c.isCurrentHedge(seq) {
			_ = tr.Close()
			return
		}
		c.trySwapOrHandoffCtx(hctx, gen, start, recvSeq, timeout, hedgedResult{tr: tr, commit: commit})
	}()
}

// trySwapOrHandoff installs a speculatively dialed transport via live
// REATTACH if gen is still connected and unresolved, hands it off to Run() if
// gen has already detached, or discards it if the session already recovered or
// closed. When swapping, it runs probeRTT BEFORE acquiring swapMu or freezing
// the live session so a stalled hedged candidate cannot block swapMu or freeze.
func (c *Client) trySwapOrHandoff(gen uint64, start time.Time, recvSeq uint64, timeout time.Duration, hr hedgedResult) {
	c.trySwapOrHandoffCtx(nil, gen, start, recvSeq, timeout, hr)
}

func (c *Client) trySwapOrHandoffCtx(parentCtx context.Context, gen uint64, start time.Time, recvSeq uint64, timeout time.Duration, hr hedgedResult) {
	if parentCtx != nil && parentCtx.Err() != nil {
		_ = hr.tr.Close()
		return
	}
	switch c.s.hedgeState(gen, start, recvSeq) {
	case hedgeClosed, hedgeResolved:
		_ = hr.tr.Close()
		return
	case hedgeSwap:
		baseCtx := parentCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		pctx, pcancel := context.WithCancel(baseCtx)
		probeDone := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			defer pcancel()
			for {
				st, recvWake := c.s.hedgeStateWait(gen, start, recvSeq)
				if st == hedgeClosed || st == hedgeResolved {
					return
				}
				select {
				case <-probeDone:
					return
				case <-pctx.Done():
					return
				case <-c.s.done:
					return
				case <-recvWake:
				}
			}
		}()
		br, probeRTT, err := c.probeRTT(pctx, hr.tr, timeout)
		close(probeDone)
		<-watchDone
		if err != nil {
			if c.s.clockNow().Sub(start) >= timeout {
				c.s.severIfStale(gen, start, recvSeq)
			}
			return
		}
		hr.br = br
		hr.probeRTT = probeRTT
	}

	if parentCtx != nil && parentCtx.Err() != nil {
		_ = hr.tr.Close()
		return
	}
	c.swapMu.Lock()
	switch c.s.hedgeState(gen, start, recvSeq) {
	case hedgeClosed, hedgeResolved:
		c.swapMu.Unlock()
		_ = hr.tr.Close()
		return
	case hedgeDetached:
		c.handoffHedgedLocked(gen, hr)
		c.swapMu.Unlock()
		return
	case hedgeSwap:
		if !c.s.freeze(gen) {
			next := c.s.hedgeState(gen, start, recvSeq)
			if next == hedgeDetached {
				c.handoffHedgedLocked(gen, hr)
			} else {
				_ = hr.tr.Close()
			}
			c.swapMu.Unlock()
			return
		}
		rctx := parentCtx
		if rctx == nil {
			rctx = context.Background()
		}
		br, newGen, rtt, err := c.reattachLockedHook(rctx, hr.tr, hr.br, hr.probeRTT, c.swapReattachTimeout(timeout), hr.commit == nil, hr.commit)
		if err != nil {
			c.s.unfreeze()
			c.swapMu.Unlock()
			if c.s.clockNow().Sub(start) >= timeout {
				c.s.severIfStale(gen, start, recvSeq)
			}
			return
		}
		c.s.unfreeze()
		c.enqueueSwapLocked(&swapConn{tr: hr.tr, br: br, gen: newGen})
		c.swapMu.Unlock()
		if hr.commit != nil && c.cfg.OnRTT != nil {
			c.cfg.OnRTT(rtt)
		}
	}
}

// handoffHedgedLocked passes a freshly dialed transport to Run() (waking its
// retry backoff) if the session is still detached at generation gen, or closes
// it immediately otherwise. Caller must hold swapMu.
func (c *Client) handoffHedgedLocked(gen uint64, hr hedgedResult) {
	c.s.mu.Lock()
	eligible := !c.s.closed && !c.s.connected && c.s.gen == gen
	c.s.mu.Unlock()
	if !eligible {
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
	connected, openPending, frozen, g := c.s.heartbeatState()
	if !connected || g != gen {
		return false
	}
	if openPending || frozen {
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
