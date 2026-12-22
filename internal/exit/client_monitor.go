package exit

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

var (
	errSessionClosed     = errors.New("exit: transport closed")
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
	return func() {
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

	// For non-probed statuses (e.g. LAN StatusDirect), only watch closedCh for
	// proactive eviction (e.g. OnPortHopExhausted / CloseOnRoamFail).
	if curStatus != StatusDirectWAN && curStatus != StatusPeerRelay {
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

	tryProbeCandidate := func(
		probeFn DialFunc,
		wantPeerRelay bool,
		exclude []string,
		curSnap pathscore.Snapshot,
		opts pathscore.SwitchOpts,
	) bool {
		if probeFn == nil {
			return false
		}
		pctx, pcancel := context.WithTimeout(ctx, c.peerRelayProbeTimeout)
		if len(exclude) > 0 {
			pctx = WithExcludePeerRelays(pctx, exclude)
		}
		candRes, candErr := probeFn(pctx, node)
		pcancel()

		if candErr != nil || candRes.Session == nil {
			if candRes.Session != nil {
				_ = candRes.Session.Close()
			}
			return false
		}
		candStatus := StatusFromPathKind(candRes.PathKind)
		candRelay := strings.TrimSpace(candRes.RelayName)
		kindOK := (wantPeerRelay && candStatus == StatusPeerRelay) ||
			(!wantPeerRelay && (candStatus == StatusDirect || candStatus == StatusDirectWAN))
		if wantPeerRelay && curStatus == StatusPeerRelay && curRelayName != "" && candRelay != "" && candRelay == curRelayName {
			kindOK = false
		}
		// Refresh live metrics right before the switch gate if stats are available.
		if hasStats {
			liveRTT, liveLoss, _, _ := stats.sample(curMS.sess)
			if liveRTT > 0 {
				curSnap.RTT = liveRTT
			}
			if liveLoss > curSnap.LossRate {
				curSnap.LossRate = liveLoss
			}
		}
		candSnap := pathscore.Snapshot{
			Kind:    string(candStatus),
			RTT:     candRes.RTT,
			LossDeg: candRes.HandshakeLost > 0,
		}
		if kindOK && candRes.RTT > 0 && candRes.HandshakeLost == 0 && pathscore.ShouldSwitch(curSnap, candSnap, opts) {
			candRemoteIP := resolveDialRemoteIP(candRes)
			c.swapSession(myGen, curMS, candRes.Session, candStatus, candRelay, candRemoteIP, candRes.RTT, curSnap.RTT)
			return true
		}
		_ = candRes.Session.Close()
		return false
	}

	for {
		now = c.now()
		var nextWake time.Time
		if !nextHealthAt.IsZero() {
			nextWake = nextHealthAt
		}
		if !nextProbeAt.IsZero() && (nextWake.IsZero() || nextProbeAt.Before(nextWake)) {
			nextWake = nextProbeAt
		}

		if nextWake.IsZero() {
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
			c.evictActiveSession(myGen, curMS, errSessionClosed)
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		now = c.now()
		healthDue := !nextHealthAt.IsZero() && !now.Before(nextHealthAt)
		probeDue := !nextProbeAt.IsZero() && !now.Before(nextProbeAt)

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

			if curStatus == StatusDirectWAN && c.peerRelayDialFn != nil {
				if curRTT >= c.peerRelayRTTThreshold || curLoss >= DefaultSoftLossRate {
					if nextProbeAt.IsZero() {
						nextProbeAt = now.Add(c.probeDelay)
						probeDue = !now.Before(nextProbeAt)
					}
				} else {
					nextProbeAt = time.Time{}
					probeAttempt = 0
					probeDue = false
				}
			}

			if curStatus == StatusPeerRelay && degradedTrigger {
				stats.suspectWindows = 0
				if curRelayName != "" {
					c.markRelayDegraded(node, curRelayName)
				}
				if !nextDegradeProbeAt.IsZero() && now.Before(nextDegradeProbeAt) {
					continue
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
					c.evictActiveSession(myGen, curMS, errPeerRelayDegraded)
					return
				}
				if tryProbeCandidate(c.directDialFn, false, nil, degradedCur, opts) {
					return
				}
				if ctx.Err() != nil {
					return
				}
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				if tryProbeCandidate(c.peerRelayDialFn, true, exclude, degradedCur, opts) {
					return
				}
				if ctx.Err() != nil {
					return
				}
				degradeAttempt++
				backoff := c.probeBackoffFor(degradeAttempt - 1)
				nextDegradeProbeAt = c.now().Add(backoff)
				nextProbeAt = nextDegradeProbeAt
				continue
			}
		}

		if !probeDue {
			continue
		}

		if hasStats && !healthDue {
			curRTT, curLoss, _, _ = stats.sample(curMS.sess)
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
		switch curStatus {
		case StatusDirectWAN:
			exclude := c.excludedRelaysFor(node.Name, "")
			if tryProbeCandidate(c.peerRelayDialFn, true, exclude, curSnap, opts) {
				return
			}
		case StatusPeerRelay:
			if tryProbeCandidate(c.directDialFn, false, nil, curSnap, opts) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if c.peerRelayDialFn != nil && curRelayName != "" {
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				if tryProbeCandidate(c.peerRelayDialFn, true, exclude, curSnap, opts) {
					return
				}
			}
		}

		if ctx.Err() != nil {
			return
		}
		probeAttempt++
		nextProbeAt = c.now().Add(c.probeBackoffFor(probeAttempt - 1))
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
	c.relayName = strings.TrimSpace(newRelayName)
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
		if oldMS.active == 0 {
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
