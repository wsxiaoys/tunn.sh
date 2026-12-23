package exit

import (
	"context"
	"strings"
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

func normalizeNodeKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".tunn")
	return n
}

func (c *Client) markRelayDegraded(node ExitNode, relayName string) {
	name := strings.TrimSpace(relayName)
	key := normalizeNodeKey(node.Name)
	if name == "" || key == "" {
		return
	}
	c.mu.Lock()
	if c.degradedRelays == nil {
		c.degradedRelays = make(map[string]map[string]time.Time)
	}
	relays := c.degradedRelays[key]
	if relays == nil {
		relays = make(map[string]time.Time)
		c.degradedRelays[key] = relays
	}
	relays[name] = c.now().Add(c.degradedRelayTTL)
	cb := c.onPeerRelayDegraded
	c.mu.Unlock()
	if cb != nil {
		cb(node, name)
	}
}

func (c *Client) excludedRelaysFor(nodeName, extra string) []string {
	key := normalizeNodeKey(nodeName)
	now := c.now()
	var names []string
	if extra = strings.TrimSpace(extra); extra != "" {
		names = append(names, extra)
	}
	c.mu.Lock()
	if key != "" && len(c.degradedRelays[key]) > 0 {
		relays := c.degradedRelays[key]
		for name, exp := range relays {
			if !now.Before(exp) {
				delete(relays, name)
				continue
			}
			names = append(names, name)
		}
		if len(relays) == 0 {
			delete(c.degradedRelays, key)
		}
	}
	c.mu.Unlock()
	return cleanRelayNames(names)
}

func (c *Client) contextWithExcludedRelays(ctx context.Context, nodeName, extra string) context.Context {
	names := c.excludedRelaysFor(nodeName, extra)
	if len(names) == 0 {
		return ctx
	}
	return WithExcludePeerRelays(ctx, names)
}

type sessionStatsTracker struct {
	initialRTT      time.Duration
	hasStats        bool
	prevSent        uint64
	prevLost        uint64
	prevRecv        uint64
	sawRecv         bool
	lastRTT         time.Duration
	lastLossRate    float64
	baselineRTT     time.Duration
	suspectWindows  int
	silentWindows   int
	silentConfirmed bool
}

func newSessionStatsTracker(initialRTT time.Duration) *sessionStatsTracker {
	t := &sessionStatsTracker{
		initialRTT: initialRTT,
		lastRTT:    initialRTT,
	}
	if initialRTT > 0 && initialRTT < pathscore.DegradeHardRTT {
		t.baselineRTT = initialRTT
	}
	return t
}

// liveSnapshot refreshes live RTT and returns the latest confirmed loss rate
// without advancing the packet-loss/silent-blackhole evaluation window. Used on
// off-cadence probe gates (probeDue / acceptProbeOutcome) so a sub-RTT burst
// right after a health tick cannot falsely look like a silent blackhole.
func (t *sessionStatsTracker) liveSnapshot(sess ExitSession) (curRTT time.Duration, lossRate float64) {
	sp, ok := sess.(sessionStatsProvider)
	if !ok {
		return t.initialRTT, 0
	}
	st, ok := sp.Stats()
	if !ok {
		return t.initialRTT, 0
	}
	liveRTT := max(st.SmoothedRTT, st.LatestRTT)
	if liveRTT <= 0 {
		liveRTT = st.MinRTT
	}
	if liveRTT > 0 {
		t.lastRTT = liveRTT
	}
	curRTT = t.lastRTT
	if curRTT <= 0 {
		curRTT = t.initialRTT
	}
	if st.PacketsReceived > 0 {
		t.sawRecv = true
	}
	if t.hasStats && st.PacketsReceived > t.prevRecv {
		if t.silentWindows > 0 {
			t.suspectWindows = 0
		}
		t.silentWindows = 0
		if t.silentConfirmed {
			t.silentConfirmed = false
			t.lastLossRate = 0
		}
	}
	return curRTT, t.lastLossRate
}

func (t *sessionStatsTracker) sample(sess ExitSession) (curRTT time.Duration, lossRate float64, degradedTrigger bool, healthyWindow bool) {
	sp, ok := sess.(sessionStatsProvider)
	if !ok {
		return t.initialRTT, 0, false, false
	}
	st, ok := sp.Stats()
	if !ok {
		return t.initialRTT, 0, false, false
	}
	liveRTT := max(st.SmoothedRTT, st.LatestRTT)
	if liveRTT <= 0 {
		liveRTT = st.MinRTT
	}
	if liveRTT > 0 {
		t.lastRTT = liveRTT
	}
	curRTT = t.lastRTT
	if curRTT <= 0 {
		curRTT = t.initialRTT
	}

	if st.PacketsReceived > 0 {
		t.sawRecv = true
	}
	if !t.hasStats {
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.prevRecv = st.PacketsReceived
		t.hasStats = true
		if t.baselineRTT <= 0 && curRTT > 0 && curRTT < pathscore.DegradeHardRTT {
			t.baselineRTT = curRTT
		}
		return curRTT, 0, false, false
	}
	if st.PacketsSent < t.prevSent {
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.prevRecv = st.PacketsReceived
		t.lastLossRate = 0
		t.silentWindows = 0
		t.silentConfirmed = false
		return curRTT, 0, false, false
	}
	deltaSent := st.PacketsSent - t.prevSent
	if deltaSent < DefaultDegradeMinPackets {
		if st.PacketsReceived > t.prevRecv {
			t.prevRecv = st.PacketsReceived
			if t.silentWindows > 0 {
				t.suspectWindows = 0
			}
			t.silentWindows = 0
			if t.silentConfirmed {
				t.silentConfirmed = false
				t.lastLossRate = 0
			}
		}
		return curRTT, t.lastLossRate, false, false
	}
	var deltaLost uint64
	if st.PacketsLost > t.prevLost {
		deltaLost = st.PacketsLost - t.prevLost
	}
	if deltaLost > deltaSent {
		deltaLost = deltaSent
	}
	var deltaRecv uint64
	if st.PacketsReceived > t.prevRecv {
		deltaRecv = st.PacketsReceived - t.prevRecv
	}
	t.prevSent = st.PacketsSent
	t.prevLost = st.PacketsLost
	t.prevRecv = st.PacketsReceived

	lossRate = float64(deltaLost) / float64(deltaSent)
	silentWindow := t.sawRecv && deltaRecv == 0
	if silentWindow {
		t.silentWindows++
		if t.silentWindows >= DefaultDegradeConfirmWindows {
			t.silentConfirmed = true
			lossRate = 1.0
		}
	} else {
		t.silentWindows = 0
		t.silentConfirmed = false
	}
	t.lastLossRate = lossRate

	suspect := silentWindow || pathscore.IsLossDegraded(lossRate, curRTT) || pathscore.IsRTTSuspect(curRTT, t.baselineRTT)
	if !suspect {
		t.suspectWindows = 0
		if curRTT > 0 && (t.baselineRTT == 0 || curRTT < t.baselineRTT) {
			t.baselineRTT = curRTT
		}
		return curRTT, lossRate, false, true
	}
	t.suspectWindows++
	return curRTT, lossRate, t.suspectWindows >= DefaultDegradeConfirmWindows, false
}
