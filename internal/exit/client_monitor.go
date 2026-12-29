package exit

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

var (
	errSessionClosed     = errors.New("exit: transport closed")
	errSessionBlackholed = errors.New("exit: transport blackholed")
	errPeerRelayDegraded = errors.New("exit: peer-relay degraded")
)

func (c *Client) probeBackoffFor(attempt int) time.Duration {
	if len(c.probeBackoff) == 0 {
		return DefaultProbeBackoff[0]
	}
	var d time.Duration
	if attempt >= len(c.probeBackoff) {
		d = c.probeBackoff[len(c.probeBackoff)-1]
	} else {
		d = c.probeBackoff[attempt]
	}
	if d <= 0 {
		return DefaultProbeBackoff[0]
	}
	return d
}

func sessionClosedChan(sess ExitSession) <-chan struct{} {
	if cp, ok := sess.(sessionClosedProvider); ok {
		return cp.Closed()
	}
	return nil
}

func sessionHasStats(sess ExitSession) bool {
	_, ok := sess.(sessionStatsProvider)
	return ok
}

type sessionRoamCloseProvider interface {
	ClosedByRoam() bool
}

func sessionClosedByRoam(sess ExitSession) bool {
	if rp, ok := sess.(sessionRoamCloseProvider); ok {
		return rp.ClosedByRoam()
	}
	return false
}

func (c *Client) prepareProbeLocked(
	node ExitNode,
	myGen uint64,
	ms *managedSession,
	st Status,
	relayName string,
	curRTT time.Duration,
	switchedAt time.Time,
) func() {
	closedCh := sessionClosedChan(ms.sess)
	hasStats := sessionHasStats(ms.sess)

	needMonitor := closedCh != nil
	switch st {
	case StatusDirect:
		if hasStats {
			needMonitor = true
		}
	case StatusDirectWAN:
		if c.peerRelayDialFn != nil && (curRTT >= c.peerRelayRTTThreshold || hasStats) {
			needMonitor = true
		}
	case StatusPeerRelay:
		if c.directDialFn != nil || (c.peerRelayDialFn != nil && relayName != "") || hasStats {
			needMonitor = true
		}
	}
	c.cancelProbeLocked()
	if !needMonitor {
		return nil
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	c.probeCancel = loopCancel
	c.monitorWG.Add(1)
	return func() {
		defer c.monitorWG.Done()
		c.sessionMonitorLoop(loopCtx, loopCancel, node, myGen, ms, st, relayName, curRTT, switchedAt, closedCh, hasStats)
	}
}

func (c *Client) sessionMonitorLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	node ExitNode,
	myGen uint64,
	curMS *managedSession,
	curStatus Status,
	curRelayName string,
	initialRTT time.Duration,
	switchedAt time.Time,
	closedCh <-chan struct{},
	hasStats bool,
) {
	defer cancel()

	// For non-monitored statuses (or LAN StatusDirect without live QUIC stats),
	// only watch closedCh for proactive eviction (e.g. OnPortHopExhausted /
	// CloseOnRoamFail). When StatusDirect has live QUIC stats, run periodic
	// silent-blackhole health checks without WAN->peer-relay lateral probing.
	if (curStatus != StatusDirectWAN && curStatus != StatusPeerRelay && curStatus != StatusDirect) ||
		(curStatus == StatusDirect && !hasStats) {
		if closedCh == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-closedCh:
			c.evictActiveSession(myGen, curMS, errSessionClosed)
			return
		}
	}

	stats := newSessionStatsTracker(initialRTT)
	curRTT, curLoss, _, _ := stats.sample(curMS.sess)

	now := c.now()
	var (
		nextHealthAt       time.Time
		nextProbeAt        time.Time
		nextDegradeProbeAt time.Time
		probeAttempt       int
		degradeAttempt     int
	)
	if hasStats {
		nextHealthAt = now.Add(c.healthCheckInterval)
	}
	switch curStatus {
	case StatusDirectWAN:
		if c.peerRelayDialFn != nil && (curRTT >= c.peerRelayRTTThreshold || curLoss >= DefaultSoftLossRate) {
			nextProbeAt = now.Add(c.probeDelay)
		}
	case StatusPeerRelay:
		if c.directDialFn != nil || (c.peerRelayDialFn != nil && curRelayName != "") {
			nextProbeAt = now.Add(c.probeDelay)
		}
	}

	makeSwitchOpts := func(now time.Time, emergency bool) pathscore.SwitchOpts {
		if emergency || switchedAt.IsZero() {
			return pathscore.SwitchOpts{IgnoreDwell: true}
		}
		return pathscore.SwitchOpts{
			Elapsed:  now.Sub(switchedAt),
			MinDwell: c.minDwell,
		}
	}

	type probeOutcome struct {
		seq           uint64
		emergency     bool
		wantPeerRelay bool
		curSnap       pathscore.Snapshot
		opts          pathscore.SwitchOpts
		res           DialResult
		err           error
	}

	var (
		probeCh            = make(chan probeOutcome)
		probeSeq           uint64
		probePending       int
		probeEmergency     bool
		probeTryRelayAfter bool
		probeSnap          pathscore.Snapshot
		probeOpts          pathscore.SwitchOpts
		activeProbeCancel  context.CancelFunc
	)
	cancelActiveProbe := func() {
		if activeProbeCancel != nil {
			activeProbeCancel()
			activeProbeCancel = nil
		}
	}
	newProbeContext := func() context.Context {
		cancelActiveProbe()
		pctx, cancel := context.WithCancel(ctx)
		activeProbeCancel = cancel
		return pctx
	}
	defer cancelActiveProbe()

	launchProbe := func(
		seq uint64,
		pctx context.Context,
		probeFn DialFunc,
		wantPeerRelay bool,
		emergency bool,
		exclude []string,
		curSnap pathscore.Snapshot,
		opts pathscore.SwitchOpts,
	) {
		probePending++
		c.monitorWG.Add(1)
		go func() {
			defer c.monitorWG.Done()
			dctx, dcancel := context.WithTimeout(pctx, c.peerRelayProbeTimeout)
			if len(exclude) > 0 {
				dctx = WithExcludePeerRelays(dctx, exclude)
			}
			candRes, candErr := probeFn(dctx, node)
			dcancel()

			out := probeOutcome{
				seq:           seq,
				emergency:     emergency,
				wantPeerRelay: wantPeerRelay,
				curSnap:       curSnap,
				opts:          opts,
				res:           candRes,
				err:           candErr,
			}
			select {
			case probeCh <- out:
			case <-pctx.Done():
				if candRes.Session != nil {
					_ = candRes.Session.Close()
				}
			}
		}()
	}

	acceptProbeOutcome := func(out probeOutcome) bool {
		if out.err != nil || out.res.Session == nil {
			if out.res.Session != nil {
				_ = out.res.Session.Close()
			}
			return false
		}
		candStatus := StatusFromPathKind(out.res.PathKind)
		candRelay := normalizeRelayName(out.res.RelayName)
		kindOK := (out.wantPeerRelay && candStatus == StatusPeerRelay) ||
			(!out.wantPeerRelay && (candStatus == StatusDirect || candStatus == StatusDirectWAN))
		if out.wantPeerRelay && curStatus == StatusPeerRelay && curRelayName != "" && candRelay != "" && candRelay == normalizeRelayName(curRelayName) {
			kindOK = false
		}
		curSnap := out.curSnap
		forceCloseOld := curSnap.LossRate >= 1.0
		// Refresh live metrics right before the switch gate without advancing
		// the periodic packet-loss/silent-blackhole evaluation window.
		if hasStats {
			liveRTT, liveLoss := stats.liveSnapshot(curMS.sess)
			if liveRTT > 0 {
				curSnap.RTT = liveRTT
			}
			if curSnap.LossRate >= 1.0 && liveLoss < 1.0 {
				// Live inbound packets arrived while the probe was in flight,
				// disproving a silent blackhole. Drop the stale 100% loss
				// snapshot so a recovered fast path is not downgraded and a
				// still-alive degraded session drains in-flight streams cleanly.
				curSnap.LossRate = liveLoss
				curSnap.LossDeg = pathscore.IsLossDegraded(liveLoss, curSnap.RTT)
			} else if liveLoss > curSnap.LossRate {
				curSnap.LossRate = liveLoss
			}
			forceCloseOld = liveLoss >= 1.0
		}
		candSnap := pathscore.Snapshot{
			Kind:    string(candStatus),
			RTT:     out.res.RTT,
			LossDeg: out.res.HandshakeLost > 0,
		}
		if kindOK && out.res.RTT > 0 && out.res.HandshakeLost == 0 && pathscore.ShouldSwitch(curSnap, candSnap, out.opts) {
			cancelActiveProbe()
			candRemoteIP := resolveDialRemoteIP(out.res)
			c.swapSessionWithClose(myGen, curMS, out.res.Session, candStatus, candRelay, candRemoteIP, out.res.RTT, curSnap.RTT, forceCloseOld)
			return true
		}
		_ = out.res.Session.Close()
		return false
	}

	handleClosed := func() {
		if ctx.Err() != nil {
			return
		}
		cancelActiveProbe()
		if curStatus == StatusPeerRelay && curRelayName != "" && !sessionClosedByRoam(curMS.sess) {
			c.markRelayDegraded(node, curRelayName)
		}
		c.evictActiveSession(myGen, curMS, errSessionClosed)
	}

	handleProbeOutcome := func(out probeOutcome) bool {
		if out.seq != probeSeq {
			if out.res.Session != nil {
				_ = out.res.Session.Close()
			}
			return false
		}
		if probePending > 0 {
			probePending--
		}
		if acceptProbeOutcome(out) {
			return true
		}
		if probePending > 0 {
			return false
		}
		if !out.emergency && probeTryRelayAfter {
			probeTryRelayAfter = false
			if c.peerRelayDialFn != nil && curRelayName != "" {
				probeSeq++
				pctx := newProbeContext()
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				launchProbe(probeSeq, pctx, c.peerRelayDialFn, true, false, exclude, probeSnap, probeOpts)
				return false
			}
		}
		cancelActiveProbe()
		if out.emergency {
			probeEmergency = false
			degradeAttempt++
			backoff := c.probeBackoffFor(degradeAttempt - 1)
			nextDegradeProbeAt = c.now().Add(backoff)
			nextProbeAt = nextDegradeProbeAt
		} else {
			probeAttempt++
			nextProbeAt = c.now().Add(c.probeBackoffFor(probeAttempt - 1))
		}
		return false
	}

	for {
		now = c.now()
		var nextWake time.Time
		if !nextHealthAt.IsZero() {
			nextWake = nextHealthAt
		}
		if probePending == 0 && !nextProbeAt.IsZero() && (nextWake.IsZero() || nextProbeAt.Before(nextWake)) {
			nextWake = nextProbeAt
		}

		if nextWake.IsZero() {
			if closedCh == nil && probePending == 0 {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-closedCh:
				handleClosed()
				return
			case out := <-probeCh:
				if handleProbeOutcome(out) {
					return
				}
				continue
			}
		}

		wait := nextWake.Sub(now)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-closedCh:
			timer.Stop()
			handleClosed()
			return
		case out := <-probeCh:
			timer.Stop()
			if handleProbeOutcome(out) {
				return
			}
			continue
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		now = c.now()
		healthDue := !nextHealthAt.IsZero() && !now.Before(nextHealthAt)
		probeDue := probePending == 0 && !nextProbeAt.IsZero() && !now.Before(nextProbeAt)

		if healthDue {
			var (
				degradedTrigger bool
				healthyWindow   bool
			)
			curRTT, curLoss, degradedTrigger, healthyWindow = stats.sample(curMS.sess)
			nextHealthAt = now.Add(c.healthCheckInterval)

			if healthyWindow {
				degradeAttempt = 0
				nextDegradeProbeAt = time.Time{}
			}

			if curStatus == StatusDirect && degradedTrigger && stats.tr.SilentConfirmed() {
				c.logf("exit: direct session silent blackhole node=%s rtt=%s",
					node.Name, curRTT.Round(time.Millisecond))
				cancelActiveProbe()
				c.evictActiveSession(myGen, curMS, errSessionBlackholed)
				return
			}

			if curStatus == StatusDirectWAN && degradedTrigger {
				stats.tr.ResetSuspect()
				if c.peerRelayDialFn != nil && !(probePending > 0 && probeEmergency) &&
					(nextDegradeProbeAt.IsZero() || !now.Before(nextDegradeProbeAt)) {
					c.logf("exit: direct-wan degraded node=%s rtt=%s loss=%.0f%%",
						node.Name, curRTT.Round(time.Millisecond), curLoss*100)
					degradedCur := pathscore.Snapshot{
						Kind:     string(StatusDirectWAN),
						RTT:      curRTT,
						LossRate: curLoss,
						LossDeg:  pathscore.IsLossDegraded(curLoss, curRTT),
					}
					opts := makeSwitchOpts(now, true)
					probeSeq++
					probePending = 0
					probeEmergency = true
					probeTryRelayAfter = false
					pctx := newProbeContext()
					exclude := c.excludedRelaysFor(node.Name, "")
					launchProbe(probeSeq, pctx, c.peerRelayDialFn, true, true, exclude, degradedCur, opts)
					continue
				}
			}

			if curStatus == StatusDirectWAN && c.peerRelayDialFn != nil {
				if curRTT >= c.peerRelayRTTThreshold || curLoss >= DefaultSoftLossRate {
					if nextProbeAt.IsZero() {
						nextProbeAt = now.Add(c.probeDelay)
						probeDue = probePending == 0 && !now.Before(nextProbeAt)
					}
				} else {
					nextProbeAt = time.Time{}
					probeAttempt = 0
					probeDue = false
				}
			}

			if curStatus == StatusPeerRelay && degradedTrigger {
				stats.tr.ResetSuspect()
				if probePending > 0 && probeEmergency {
					continue
				}
				if !nextDegradeProbeAt.IsZero() && now.Before(nextDegradeProbeAt) {
					continue
				}
				if curRelayName != "" {
					c.markRelayDegraded(node, curRelayName)
				}
				c.logf("exit: peer-relay degraded node=%s relay=%s rtt=%s loss=%.0f%%",
					node.Name, curRelayName, curRTT.Round(time.Millisecond), curLoss*100)

				degradedCur := pathscore.Snapshot{
					Kind:     string(StatusPeerRelay),
					RTT:      curRTT,
					LossRate: curLoss,
					LossDeg:  pathscore.IsLossDegraded(curLoss, curRTT),
				}
				opts := makeSwitchOpts(now, true)
				if c.directDialFn == nil && c.peerRelayDialFn == nil {
					cancelActiveProbe()
					c.evictActiveSession(myGen, curMS, errPeerRelayDegraded)
					return
				}
				// Supersede any slow normal probe and race direct + alternate AMP
				// in parallel so a blocked direct path cannot stall AMP failover.
				probeSeq++
				probePending = 0
				probeEmergency = true
				probeTryRelayAfter = false
				pctx := newProbeContext()
				if c.directDialFn != nil {
					launchProbe(probeSeq, pctx, c.directDialFn, false, true, nil, degradedCur, opts)
				}
				if c.peerRelayDialFn != nil {
					exclude := c.excludedRelaysFor(node.Name, curRelayName)
					launchProbe(probeSeq, pctx, c.peerRelayDialFn, true, true, exclude, degradedCur, opts)
				}
				continue
			}
		}

		if !probeDue {
			continue
		}

		if hasStats && !healthDue {
			curRTT, curLoss = stats.liveSnapshot(curMS.sess)
		}
		curSnap := pathscore.Snapshot{
			Kind:     string(curStatus),
			RTT:      curRTT,
			LossRate: curLoss,
		}

		// Re-check direct-wan trigger condition after refreshing live stats.
		if curStatus == StatusDirectWAN && curRTT < c.peerRelayRTTThreshold && curLoss < DefaultSoftLossRate {
			nextProbeAt = time.Time{}
			probeAttempt = 0
			continue
		}

		// Enforce minimum dwell before non-emergency switches.
		emergency := curSnap.IsLossDegraded() || curSnap.RTT >= pathscore.DegradeHardRTT
		if !emergency && !switchedAt.IsZero() {
			if rem := c.minDwell - now.Sub(switchedAt); rem > 0 {
				nextProbeAt = now.Add(rem)
				continue
			}
		}

		opts := makeSwitchOpts(now, emergency)
		probeSeq++
		probePending = 0
		probeEmergency = false
		probeTryRelayAfter = false
		probeSnap = curSnap
		probeOpts = opts
		pctx := newProbeContext()

		switch curStatus {
		case StatusDirectWAN:
			if c.peerRelayDialFn != nil {
				exclude := c.excludedRelaysFor(node.Name, "")
				launchProbe(probeSeq, pctx, c.peerRelayDialFn, true, false, exclude, curSnap, opts)
			}
		case StatusPeerRelay:
			if c.directDialFn != nil {
				probeTryRelayAfter = c.peerRelayDialFn != nil && curRelayName != ""
				launchProbe(probeSeq, pctx, c.directDialFn, false, false, nil, curSnap, opts)
			} else if c.peerRelayDialFn != nil && curRelayName != "" {
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				launchProbe(probeSeq, pctx, c.peerRelayDialFn, true, false, exclude, curSnap, opts)
			}
		}
		if probePending == 0 {
			cancelActiveProbe()
			probeAttempt++
			nextProbeAt = c.now().Add(c.probeBackoffFor(probeAttempt - 1))
		}
	}
}

func (c *Client) swapSession(
	myGen uint64,
	expectedOld *managedSession,
	newSess ExitSession,
	newStatus Status,
	newRelayName string,
	newRemoteIP netip.Addr,
	newRTT time.Duration,
	oldRTT time.Duration,
) {
	c.swapSessionWithClose(myGen, expectedOld, newSess, newStatus, newRelayName, newRemoteIP, newRTT, oldRTT, false)
}

func (c *Client) swapSessionWithClose(
	myGen uint64,
	expectedOld *managedSession,
	newSess ExitSession,
	newStatus Status,
	newRelayName string,
	newRemoteIP netip.Addr,
	newRTT time.Duration,
	oldRTT time.Duration,
	forceCloseOld bool,
) {
	var (
		closeOld    ExitSession
		probeLaunch func()
	)
	c.mu.Lock()
	if c.closed || c.gen != myGen || c.sess != expectedOld {
		c.mu.Unlock()
		_ = newSess.Close()
		return
	}
	oldMS := c.sess
	newMS := &managedSession{sess: newSess}
	now := c.now()
	c.sess = newMS
	c.status = newStatus
	c.relayName = normalizeRelayName(newRelayName)
	c.switchedAt = now
	if newRemoteIP.IsValid() {
		c.remoteIP = newRemoteIP
	}
	c.lastActive = now
	node := c.node
	remoteIP := c.remoteIP
	relayName := c.relayName
	if oldMS != nil {
		oldMS.retiring = true
		if oldMS.active == 0 || forceCloseOld {
			closeOld = oldMS.sess
		} else {
			if c.retiring == nil {
				c.retiring = make(map[*managedSession]struct{})
			}
			c.retiring[oldMS] = struct{}{}
		}
	}
	probeLaunch = c.prepareProbeLocked(node, myGen, newMS, newStatus, relayName, newRTT, now)
	c.mu.Unlock()

	if closeOld != nil {
		_ = closeOld.Close()
	}
	c.drainNotify()
	if probeLaunch != nil {
		go probeLaunch()
	}
	c.logf("exit: switched node=%s path=%s remote=%s rtt=%s (was %s)",
		node.Name, newStatus, formatRemoteIP(remoteIP), newRTT.Round(time.Millisecond), oldRTT.Round(time.Millisecond))
}
