package dial

import (
	"net/netip"
	"sync"
	"time"

	"tunn.sh/internal/x/link"
)

// probeDebounceWindow suppresses duplicate same-network Probe / netmon wake
// triggers arriving back-to-back while still allowing same-network wake
// liveness probes once the short window elapses.
const probeDebounceWindow = 150 * time.Millisecond

// DefaultRejectedPeerRelayCooldown bounds how long a peer/AMP relay rejected
// for insufficient latency/quality margin (in-race or via ErrSwapRejected) is
// excluded from subsequent upgrade probes so alternate relays and direct-wan
// can be explored instead of starving on the same slow relay. Cleared on roam.
const DefaultRejectedPeerRelayCooldown = 3 * time.Minute

type roamSource string

const (
	roamSourceNetmon roamSource = "netmon"
	roamSourceProbe  roamSource = "probe"
)

// roamEvent normalises both network-change sources (netmon.Subscribe and the
// caller's Probe channel) into one shape for pathController.onRoamEvent.
type roamEvent struct {
	source roamSource
	kind   link.NetChangeReason
	fp     string
	at     time.Time
}

type pathOutcome int

const (
	outcomeSuccess pathOutcome = iota
	outcomeRejected
	outcomeProbeFailed
)

type tierCooldown struct {
	until       time.Time
	failStreak  int
	lastOutcome pathOutcome
}

type roamPolicyCfg struct {
	migrateCooldown time.Duration
	upgradeCooldown time.Duration
}

type roamDecision struct {
	epoch              uint64
	newEpoch           bool
	retirePool         bool
	tryMigrate         bool
	probeNow           bool
	kickUpgrade        bool
	kickUpgradeOnAlive bool
	rearmHold          bool
}

// pathController owns the runner's active path tier, strategic cooldown ledger,
// roam epoch deduplication, and single route publication exit.
//
// Invariant (leaf lock): mu is strictly a leaf lock. Every method computes its
// decision or state transition under mu and returns pure value types (or a
// *winner to publish); callers execute all network I/O, outer locks
// (raceMu/swapMu/health.mu), and external callbacks (OnRoute/OnLink/ProbeNow)
// strictly after mu is released.
type pathController struct {
	mu sync.Mutex

	// Active path state.
	tier            pathTier
	routeKind       string
	routeAmp        bool
	activePeerRelay string
	tierChangedAt   time.Time
	lastDirectAt    time.Time

	// Single route publication exit state.
	linkDown    bool
	parkedRoute *winner

	// Persistent post-downgrade state.
	directDegraded      bool
	degradedAt          time.Time
	degradedRTT         time.Duration
	degradedLoss        bool
	degradedDirectAddrs map[netip.AddrPort]time.Time
	degradedPeerRelays  map[string]time.Time
	rejectedPeerRelays  map[string]time.Time

	// Hedged-fallback protection against short-lived direct ping-pong.
	hedgeStreak    int
	hedgeHoldUntil time.Time
	lastHedgeAt    time.Time

	// Roam & epoch deduplication state.
	haveFP              bool
	lastFP              string
	roamEpoch           uint64
	peerRelayBoundEpoch uint64
	lastPathActionEpoch uint64
	lastPathActionValid bool
	lastProbeAt         time.Time
	pendingUpgrade      bool
	pendingUpgradeEpoch uint64

	// Strategic cooldown ledger.
	migrateCooldown   tierCooldown
	upgradeFailStreak int
}

// initFP seeds the baseline interface fingerprint once at startup so a
// same-network Probe or ReasonWake is not misclassified as a roam. If a
// baseline was already seeded (e.g. before initUDP at cold start), it reports
// whether fp differs from the seeded fingerprint.
func (pc *pathController) initFP(fp string) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if !pc.haveFP {
		pc.lastFP = fp
		pc.haveFP = true
		return false
	}
	return fp != pc.lastFP
}

func (pc *pathController) currentRoamEpoch() uint64 {
	pc.mu.Lock()
	ep := pc.roamEpoch
	pc.mu.Unlock()
	return ep
}

func (pc *pathController) isPeerRelayRoamStale() bool {
	pc.mu.Lock()
	stale := pc.tier == pathPeerRelay && pc.roamEpoch > pc.peerRelayBoundEpoch
	pc.mu.Unlock()
	return stale
}

func (pc *pathController) releasePathAction(epoch uint64) {
	pc.mu.Lock()
	if pc.lastPathActionValid && pc.lastPathActionEpoch == epoch {
		pc.lastPathActionValid = false
	}
	pc.mu.Unlock()
}

func (pc *pathController) decayHedgeOnRoamLocked(now time.Time, cooldown time.Duration) {
	if pc.hedgeStreak <= 0 && pc.hedgeHoldUntil.IsZero() {
		return
	}
	if cooldown <= 0 {
		cooldown = DefaultUpgradeCooldown
	}
	if !pc.lastHedgeAt.IsZero() && now.Sub(pc.lastHedgeAt) >= cooldown {
		pc.hedgeStreak = 0
		pc.hedgeHoldUntil = time.Time{}
		return
	}
	if pc.hedgeStreak > 1 {
		pc.hedgeStreak--
	}
	if rem := pc.hedgeHoldUntil.Sub(now); rem > 0 {
		minHold := cooldown / 2
		if rem > minHold {
			pc.hedgeHoldUntil = now.Add(minHold)
		}
	}
}

func (pc *pathController) inMigrateCooldownLocked(now time.Time, cd time.Duration) bool {
	if cd <= 0 {
		return false
	}
	if !pc.lastDirectAt.IsZero() {
		if elapsed := now.Sub(pc.lastDirectAt); elapsed >= 0 && elapsed < cd {
			return true
		}
	}
	if !pc.migrateCooldown.until.IsZero() && now.Before(pc.migrateCooldown.until) {
		return true
	}
	return false
}

func (pc *pathController) inActiveMigrateCooldown(now time.Time, cd time.Duration) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.inMigrateCooldownLocked(now, cd)
}

func (pc *pathController) directDegradeHoldRemainingLocked(hold time.Duration, now time.Time) time.Duration {
	if hold <= 0 || !pc.directDegraded || pc.degradedAt.IsZero() {
		return 0
	}
	if rem := hold - now.Sub(pc.degradedAt); rem > 0 {
		return rem
	}
	return 0
}

func (pc *pathController) hedgeHoldRemainingLocked(now time.Time) time.Duration {
	if pc.hedgeHoldUntil.IsZero() {
		return 0
	}
	if rem := pc.hedgeHoldUntil.Sub(now); rem > 0 {
		return rem
	}
	return 0
}

func (pc *pathController) directHoldRemainingLocked(cooldown time.Duration, now time.Time) time.Duration {
	return max(pc.hedgeHoldRemainingLocked(now), pc.directDegradeHoldRemainingLocked(cooldown, now))
}

// onRoamEvent evaluates a network-change or Probe trigger under mu and returns
// the actions to execute once mu is released.
//
// On a fingerprint change (newEpoch == true):
//   - Bumps roamEpoch and requests stale relay pool retirement.
//   - Clears stale degrade/dwell/tier-cooldown state, while decaying/preserving
//     short-cycle hedge protection so rapid roam+hedge cannot ping-pong via kickUpgrade.
//   - Allows one path action (tryActiveMigrate on direct, kickUpgrade on relay/peer-relay)
//     and a liveness ProbeNow.
//
// On an unchanged fingerprint (newEpoch == false):
//   - Suppresses duplicate tryActiveMigrate / kickUpgrade if a path action already
//     ran in this epoch or migrateCooldown is active.
//   - Still permits cl.ProbeNow() outside the 150ms probeDebounceWindow so
//     same-network wake / foreground resume keeps fast dead-link probing.
func (pc *pathController) onRoamEvent(ev roamEvent, cfg roamPolicyCfg) roamDecision {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	now := ev.at
	offline := ev.fp == ""
	newEpoch := !pc.haveFP || ev.fp != pc.lastFP
	var dec roamDecision
	dec.newEpoch = newEpoch

	if newEpoch {
		pc.pendingUpgrade = false
		pc.pendingUpgradeEpoch = 0
		prevHold := pc.directHoldRemainingLocked(cfg.upgradeCooldown, now)
		pc.haveFP = true
		pc.lastFP = ev.fp
		pc.roamEpoch++
		dec.epoch = pc.roamEpoch
		dec.retirePool = true

		pc.directDegraded = false
		pc.degradedAt = time.Time{}
		pc.degradedRTT = 0
		pc.degradedLoss = false
		pc.degradedDirectAddrs = nil
		pc.degradedPeerRelays = nil
		pc.rejectedPeerRelays = nil
		pc.tierChangedAt = time.Time{}
		pc.migrateCooldown = tierCooldown{}
		pc.upgradeFailStreak = 0
		pc.lastPathActionValid = false

		pc.decayHedgeOnRoamLocked(now, cfg.upgradeCooldown)

		if offline {
			return dec
		}

		dec.probeNow = true
		pc.lastProbeAt = now

		if pc.tier == pathDirect {
			dec.tryMigrate = true
			pc.lastPathActionEpoch = dec.epoch
			pc.lastPathActionValid = true
		} else {
			remHold := pc.directHoldRemainingLocked(cfg.upgradeCooldown, now)
			pc.lastPathActionEpoch = dec.epoch
			pc.lastPathActionValid = true
			if remHold <= 0 {
				pc.pendingUpgrade = true
				pc.pendingUpgradeEpoch = dec.epoch
				dec.kickUpgradeOnAlive = true
			} else if remHold < prevHold {
				dec.rearmHold = true
			}
		}
		return dec
	}

	dec.epoch = pc.roamEpoch
	if offline {
		return dec
	}
	actionAlreadyDone := pc.lastPathActionValid && pc.lastPathActionEpoch == dec.epoch

	// A host wake from sleep can leave the cached relay TCP pool socket
	// half-open even when the interface fingerprint is unchanged (same Wi-Fi
	// SSID/IP): retire the stale pool regardless of probe debounce order so
	// ProbeNow's hedged dial never stalls on a dead pre-sleep TCP socket.
	if ev.kind == link.NetChangeWake {
		dec.retirePool = true
	}
	if pc.lastProbeAt.IsZero() || now.Sub(pc.lastProbeAt) >= probeDebounceWindow {
		dec.probeNow = true
		pc.lastProbeAt = now
	}

	if actionAlreadyDone {
		return dec
	}

	if pc.tier == pathDirect {
		if !pc.inMigrateCooldownLocked(now, cfg.migrateCooldown) {
			dec.tryMigrate = true
			pc.lastPathActionEpoch = dec.epoch
			pc.lastPathActionValid = true
		}
		return dec
	}

	if pc.directHoldRemainingLocked(cfg.upgradeCooldown, now) <= 0 {
		dec.kickUpgrade = true
		pc.lastPathActionEpoch = dec.epoch
		pc.lastPathActionValid = true
	}
	return dec
}

// recordMigrateResult updates migrateCooldown, epoch completion, and (on
// success) lastDirectAt across success, rejection, and failure. Port-hop
// attempts (isPortHop == true) never modify migrateCooldown, lastDirectAt, or
// lastPathActionEpoch/Valid.
func (pc *pathController) recordMigrateResult(epoch uint64, isPortHop bool, outcome pathOutcome, now time.Time, cd time.Duration) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if isPortHop {
		return
	}
	if pc.tier != pathDirect {
		return
	}
	if epoch > 0 && epoch < pc.roamEpoch {
		return
	}
	if epoch > 0 {
		pc.lastPathActionEpoch = epoch
		pc.lastPathActionValid = true
	}
	pc.migrateCooldown.lastOutcome = outcome
	switch outcome {
	case outcomeSuccess:
		pc.migrateCooldown.failStreak = 0
		if cd > 0 {
			pc.migrateCooldown.until = now.Add(cd)
		} else {
			pc.migrateCooldown.until = time.Time{}
		}
		pc.lastDirectAt = now
	case outcomeProbeFailed, outcomeRejected:
		pc.migrateCooldown.failStreak++
		if cd > 0 {
			shift := min(pc.migrateCooldown.failStreak-1, 2)
			pc.migrateCooldown.until = now.Add(cd * time.Duration(1<<shift))
		}
	}
}

func (pc *pathController) setDirectSince(at time.Time) {
	pc.mu.Lock()
	pc.lastDirectAt = at
	pc.mu.Unlock()
}

func (pc *pathController) directSince() time.Time {
	pc.mu.Lock()
	at := pc.lastDirectAt
	pc.mu.Unlock()
	return at
}

func (pc *pathController) setPathTier(t pathTier) {
	pc.mu.Lock()
	pc.tier = t
	if t != pathPeerRelay {
		pc.activePeerRelay = ""
		pc.peerRelayBoundEpoch = 0
	}
	pc.mu.Unlock()
}

func (pc *pathController) setActivePeerRelay(name string) {
	name = normalizePeerRelayName(name)
	pc.mu.Lock()
	pc.activePeerRelay = name
	if name != "" {
		pc.peerRelayBoundEpoch = pc.roamEpoch
	} else {
		pc.peerRelayBoundEpoch = 0
	}
	pc.mu.Unlock()
}

func (pc *pathController) activePeerRelayName() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.tier != pathPeerRelay {
		return ""
	}
	return pc.activePeerRelay
}

// skippedDirectAddrs returns the normalized direct remote AddrPorts that should
// be excluded during alt-direct degradation probes: current (when valid) plus
// any recently degraded direct remotes whose cooldown hold has not elapsed.
// Expired entries are pruned.
func (pc *pathController) skippedDirectAddrs(current netip.AddrPort, hold time.Duration, now time.Time) []netip.AddrPort {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	var (
		out  []netip.AddrPort
		seen map[netip.AddrPort]struct{}
	)
	add := func(ap netip.AddrPort) {
		if !ap.IsValid() {
			return
		}
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		if seen == nil {
			seen = make(map[netip.AddrPort]struct{})
		}
		if _, dup := seen[ap]; dup {
			return
		}
		seen[ap] = struct{}{}
		out = append(out, ap)
	}
	add(current)
	for ap, at := range pc.degradedDirectAddrs {
		if hold <= 0 || now.Sub(at) < hold {
			add(ap)
		} else {
			delete(pc.degradedDirectAddrs, ap)
		}
	}
	return out
}

// skippedPeerRelays returns the set of peer-relay names that should be skipped
// during background upgrade or downgrade probes: the currently active peer
// relay (if on pathPeerRelay and no roam has occurred since it was bound) plus
// any recently degraded peer relays whose cooldown hold has not yet elapsed.
// After a roam (roamEpoch > peerRelayBoundEpoch), the active peer relay is NOT
// skipped so a single-peer-relay room can re-dial it on a fresh UDP socket.
func (pc *pathController) skippedPeerRelays(hold time.Duration, now time.Time) map[string]bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	var skip map[string]bool
	add := func(name string) {
		name = normalizePeerRelayName(name)
		if name == "" {
			return
		}
		if skip == nil {
			skip = make(map[string]bool)
		}
		skip[name] = true
	}
	if pc.tier == pathPeerRelay && pc.activePeerRelay != "" && pc.roamEpoch <= pc.peerRelayBoundEpoch {
		add(pc.activePeerRelay)
	}
	for name, at := range pc.degradedPeerRelays {
		if hold <= 0 || now.Sub(at) < hold {
			add(name)
		} else {
			delete(pc.degradedPeerRelays, name)
		}
	}
	for name, until := range pc.rejectedPeerRelays {
		if now.Before(until) {
			add(name)
		} else {
			delete(pc.rejectedPeerRelays, name)
		}
	}
	return skip
}

// markPeerRelayRejected records relayName in the short-TTL rejection cooldown
// ledger so subsequent probes pass it in RelayReq.Exclude / skipPeerRelays.
func (pc *pathController) markPeerRelayRejected(name string, ttl time.Duration, now time.Time) {
	name = normalizePeerRelayName(name)
	if name == "" || ttl <= 0 {
		return
	}
	pc.mu.Lock()
	if pc.rejectedPeerRelays == nil {
		pc.rejectedPeerRelays = make(map[string]time.Time)
	}
	pc.rejectedPeerRelays[name] = now.Add(ttl)
	pc.mu.Unlock()
}

func (pc *pathController) consumePendingUpgrade(epoch uint64, cooldown time.Duration, now time.Time) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if !pc.pendingUpgrade || pc.pendingUpgradeEpoch != epoch || pc.roamEpoch != epoch || pc.linkDown || pc.tier == pathDirect {
		return false
	}
	if pc.directHoldRemainingLocked(cooldown, now) > 0 {
		return false
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	return true
}

func (pc *pathController) currentTier() pathTier {
	pc.mu.Lock()
	t := pc.tier
	pc.mu.Unlock()
	return t
}

func (pc *pathController) setRouteKind(kind string) {
	pc.setRoute(kind, false)
}

func (pc *pathController) setRoute(kind string, amp bool) {
	pc.mu.Lock()
	pc.routeKind = kind
	pc.routeAmp = amp
	pc.mu.Unlock()
}

func (pc *pathController) currentRouteKind() string {
	pc.mu.Lock()
	k := pc.routeKind
	pc.mu.Unlock()
	return k
}

func (pc *pathController) liveRouteState() (kind string, amp bool, down bool) {
	pc.mu.Lock()
	kind = pc.routeKind
	amp = pc.routeAmp
	down = pc.linkDown
	pc.mu.Unlock()
	return kind, amp, down
}

func (pc *pathController) clearParkedRoute() {
	pc.mu.Lock()
	pc.parkedRoute = nil
	pc.mu.Unlock()
}

// publishRoute records routeKind and routeAmp and returns w for immediate
// emission when the link is up, or parks w when linkDown is true.
func (pc *pathController) publishRoute(w *winner) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

// parkRoute records routeKind and routeAmp immediately and parks w until
// onLinkUp flushes it.
func (pc *pathController) parkRoute(w *winner) {
	if w == nil {
		return
	}
	pc.mu.Lock()
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	pc.parkedRoute = w
	pc.mu.Unlock()
}

func (pc *pathController) reportOrPark(w *winner) *winner {
	return pc.publishRoute(w)
}

// reportOrParkIfTier records routeKind and routeAmp and returns w (or parks it
// while linkDown) only if the controller is currently on wantTier. Used by
// deferred 0-RTT handshake-complete reporting so a superseded direct dial never
// overwrites a relay/peer-relay route.
func (pc *pathController) reportOrParkIfTier(w *winner, wantTier pathTier) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.tier != wantTier {
		return nil
	}
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

func (pc *pathController) flushParkedRoute() *winner {
	pc.mu.Lock()
	p := pc.parkedRoute
	pc.parkedRoute = nil
	pc.mu.Unlock()
	return p
}

func (pc *pathController) onLinkDown() {
	pc.mu.Lock()
	pc.linkDown = true
	pc.parkedRoute = nil
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.mu.Unlock()
}

func (pc *pathController) onLinkUp() *winner {
	pc.mu.Lock()
	pc.linkDown = false
	p := pc.parkedRoute
	pc.parkedRoute = nil
	pc.mu.Unlock()
	return p
}

func (pc *pathController) directDegradedState() (directDegradeInfo, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if !pc.directDegraded {
		return directDegradeInfo{}, false
	}
	return directDegradeInfo{
		rtt:          pc.degradedRTT,
		lossDegraded: pc.degradedLoss,
	}, true
}

func (pc *pathController) directDegradeHoldRemaining(hold time.Duration, now time.Time) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.directDegradeHoldRemainingLocked(hold, now)
}

func (pc *pathController) recordHedgeFallbackLocked(directSince, now time.Time, cooldown time.Duration, holdFn func(streak int) time.Duration) time.Duration {
	if !directSince.IsZero() && now.Sub(directSince) >= 2*cooldown {
		pc.hedgeStreak = 1
	} else {
		pc.hedgeStreak++
	}
	pc.lastHedgeAt = now
	streak := pc.hedgeStreak
	if streak <= 1 {
		pc.hedgeHoldUntil = time.Time{}
		return 0
	}
	hold := holdFn(streak)
	pc.hedgeHoldUntil = now.Add(hold)
	return hold
}

func (pc *pathController) recordHedgeFallback(directSince, now time.Time, cooldown time.Duration, holdFn func(streak int) time.Duration) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.recordHedgeFallbackLocked(directSince, now, cooldown, holdFn)
}

func (pc *pathController) hedgeHoldRemaining(now time.Time) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.hedgeHoldRemainingLocked(now)
}

func (pc *pathController) directHoldRemaining(cooldown time.Duration, now time.Time) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.directHoldRemainingLocked(cooldown, now)
}

func (pc *pathController) dwellRemaining(minDwell time.Duration, now time.Time) time.Duration {
	if minDwell <= 0 {
		minDwell = DefaultMinDwell
	}
	pc.mu.Lock()
	changedAt := pc.tierChangedAt
	pc.mu.Unlock()
	if changedAt.IsZero() {
		return 0
	}
	if rem := minDwell - now.Sub(changedAt); rem > 0 {
		return rem
	}
	return 0
}

func (pc *pathController) canCarryoverTo(cand pathSnapshot, curRTT time.Duration) bool {
	pc.mu.Lock()
	cur := pathSnapshot{
		Tier: pc.tier,
		Kind: pc.routeKind,
		RTT:  curRTT,
	}
	pc.mu.Unlock()
	return shouldSwitch(cur, cand, switchOpts{IgnoreDwell: true})
}

func (pc *pathController) canSwitchTo(cand pathSnapshot, curRTT time.Duration, haveCur bool, minDwell time.Duration, now time.Time) bool {
	ok, _ := pc.canSwitchToDetailed(cand, curRTT, haveCur, 0, minDwell, now)
	return ok
}

func (pc *pathController) canSwitchToWithLoss(cand pathSnapshot, curRTT time.Duration, haveCur bool, curLossRate float64, minDwell time.Duration, now time.Time) bool {
	ok, _ := pc.canSwitchToDetailed(cand, curRTT, haveCur, curLossRate, minDwell, now)
	return ok
}

// canSwitchToDetailed evaluates shouldSwitch and also reports when a false
// result was blocked by an active MinDwell window (rather than candidate
// RTT/loss quality).
func (pc *pathController) canSwitchToDetailed(cand pathSnapshot, curRTT time.Duration, haveCur bool, curLossRate float64, minDwell time.Duration, now time.Time) (ok bool, dwellBlocked bool) {
	pc.mu.Lock()
	curTier := pc.tier
	curKind := pc.routeKind
	changedAt := pc.tierChangedAt
	isDeg := pc.directDegraded
	pc.mu.Unlock()

	if !haveCur {
		curRTT = 0
		if isDeg && cand.ResolvedTier() == pathDirect && cand.RTT >= DirectDegradeRTTThreshold {
			return false, false
		}
	}
	opts := switchOpts{
		MinDwell:    minDwell,
		IgnoreDwell: changedAt.IsZero(),
	}
	if !changedAt.IsZero() {
		opts.Elapsed = now.Sub(changedAt)
	}
	cur := pathSnapshot{
		Tier:     curTier,
		Kind:     curKind,
		RTT:      curRTT,
		LossRate: curLossRate,
	}
	if shouldSwitch(cur, cand, opts) {
		return true, false
	}
	if !opts.IgnoreDwell && cur.RTT > 0 && cur.RTT < DirectDegradeHardRTT && !cur.IsLossDegraded() &&
		!cand.IsLossDegraded() && cand.RTT < DirectDegradeHardRTT {
		effMinDwell := minDwell
		if effMinDwell <= 0 {
			effMinDwell = DefaultMinDwell
		}
		if opts.Elapsed < effMinDwell {
			return false, true
		}
	}
	return false, false
}

func (pc *pathController) canDowngradeTo(info directDegradeInfo, cand pathSnapshot, minDwell time.Duration, now time.Time) bool {
	return pc.canDowngradeFromTo(pathDirect, info, cand, minDwell, now)
}

func (pc *pathController) canDowngradeFromTo(fromTier pathTier, info directDegradeInfo, cand pathSnapshot, minDwell time.Duration, now time.Time) bool {
	ok, _ := pc.canDowngradeFromToDetailed(fromTier, info, cand, minDwell, now)
	return ok
}

func (pc *pathController) canDowngradeFromToDetailed(fromTier pathTier, info directDegradeInfo, cand pathSnapshot, minDwell time.Duration, now time.Time) (ok bool, dwellBlocked bool) {
	pc.mu.Lock()
	curKind := pc.routeKind
	changedAt := pc.tierChangedAt
	pc.mu.Unlock()

	if curKind == "" {
		curKind = fromTier.String()
	}
	opts := switchOpts{
		MinDwell:    minDwell,
		IgnoreDwell: changedAt.IsZero(),
	}
	if !changedAt.IsZero() {
		opts.Elapsed = now.Sub(changedAt)
	}
	cur := pathSnapshot{
		Tier:    fromTier,
		Kind:    curKind,
		RTT:     info.rtt,
		LossDeg: info.lossDegraded,
	}
	if shouldSwitch(cur, cand, opts) {
		return true, false
	}
	if !opts.IgnoreDwell && cur.RTT > 0 && cur.RTT < DirectDegradeHardRTT && !cur.IsLossDegraded() &&
		!cand.IsLossDegraded() && cand.RTT < DirectDegradeHardRTT {
		effMinDwell := minDwell
		if effMinDwell <= 0 {
			effMinDwell = DefaultMinDwell
		}
		if opts.Elapsed < effMinDwell {
			return false, true
		}
	}
	return false, false
}

func (pc *pathController) commitSwap(w *winner, now time.Time) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	newTier := tierForKind(w.kind)
	pc.tier = newTier
	pc.tierChangedAt = now
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	if newTier == pathPeerRelay {
		pc.activePeerRelay = normalizePeerRelayName(w.relayName)
		pc.peerRelayBoundEpoch = pc.roamEpoch
	} else {
		pc.activePeerRelay = ""
		pc.peerRelayBoundEpoch = 0
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.upgradeFailStreak = 0
	if newTier == pathDirect {
		pc.directDegraded = false
		pc.degradedAt = time.Time{}
		pc.degradedRTT = 0
		pc.degradedLoss = false
		pc.lastDirectAt = now
	} else {
		pc.lastDirectAt = time.Time{}
	}
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

// commitAltDirectDegrade commits a swap onto an alternate direct candidate
// while recording degradedAddr in degradedDirectAddrs so subsequent
// degradation within cooldown cannot ping-pong back to the previous direct
// address (e.g. IPv6 <-> IPv4 flapping under sustained upload stall).
func (pc *pathController) commitAltDirectDegrade(w *winner, degradedAddr netip.AddrPort, now time.Time) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	newTier := tierForKind(w.kind)
	pc.tier = newTier
	pc.tierChangedAt = now
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	pc.activePeerRelay = ""
	pc.peerRelayBoundEpoch = 0
	if degradedAddr.IsValid() {
		ap := netip.AddrPortFrom(degradedAddr.Addr().Unmap(), degradedAddr.Port())
		if pc.degradedDirectAddrs == nil {
			pc.degradedDirectAddrs = make(map[netip.AddrPort]time.Time)
		}
		pc.degradedDirectAddrs[ap] = now
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.upgradeFailStreak = 0
	if newTier == pathDirect {
		pc.directDegraded = false
		pc.degradedAt = time.Time{}
		pc.degradedRTT = 0
		pc.degradedLoss = false
		pc.lastDirectAt = now
	} else {
		pc.lastDirectAt = time.Time{}
	}
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

func (pc *pathController) commitDowngrade(w *winner, info directDegradeInfo, now time.Time) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	newTier := tierForKind(w.kind)
	pc.tier = newTier
	pc.tierChangedAt = now
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	if newTier == pathPeerRelay {
		pc.activePeerRelay = normalizePeerRelayName(w.relayName)
		pc.peerRelayBoundEpoch = pc.roamEpoch
	} else {
		pc.activePeerRelay = ""
		pc.peerRelayBoundEpoch = 0
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.directDegraded = true
	pc.degradedAt = now
	pc.degradedRTT = info.rtt
	pc.degradedLoss = info.lossDegraded
	pc.lastDirectAt = time.Time{}
	pc.upgradeFailStreak = 0
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

func (pc *pathController) commitPeerRelayDegrade(w *winner, degradedRelay string, info directDegradeInfo, now time.Time) *winner {
	if w == nil {
		return nil
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	newTier := tierForKind(w.kind)
	pc.tier = newTier
	pc.tierChangedAt = now
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	activeName := normalizePeerRelayName(w.relayName)
	if newTier == pathPeerRelay {
		pc.activePeerRelay = activeName
		pc.peerRelayBoundEpoch = pc.roamEpoch
	} else {
		pc.activePeerRelay = ""
		pc.peerRelayBoundEpoch = 0
	}
	degradedRelay = normalizePeerRelayName(degradedRelay)
	if degradedRelay != "" && (newTier != pathPeerRelay || activeName != degradedRelay) {
		if pc.degradedPeerRelays == nil {
			pc.degradedPeerRelays = make(map[string]time.Time)
		}
		pc.degradedPeerRelays[degradedRelay] = now
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.upgradeFailStreak = 0
	if newTier == pathDirect {
		pc.directDegraded = false
		pc.degradedAt = time.Time{}
		pc.degradedRTT = 0
		pc.degradedLoss = false
		pc.lastDirectAt = now
	} else {
		pc.lastDirectAt = time.Time{}
	}
	if pc.linkDown {
		pc.parkedRoute = w
		return nil
	}
	return w
}

// commitHedgeFallback transitions the session onto the hedged relay route under
// mu, recording any direct hedge hold and returning (w, hold) where w is non-nil
// only if linkDown is false (when linkDown is true, w is parked for onLinkUp).
func (pc *pathController) commitHedgeFallback(w *winner, now time.Time, cooldown time.Duration, holdFn func(streak int) time.Duration) (toPublish *winner, hold time.Duration) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	wasDirect := pc.tier == pathDirect
	directSince := pc.lastDirectAt
	pc.tier = pathRelay
	pc.activePeerRelay = ""
	pc.peerRelayBoundEpoch = 0
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	pc.lastDirectAt = time.Time{}
	pc.upgradeFailStreak = 0
	if w != nil {
		pc.routeKind = w.kind
		pc.routeAmp = w.amp
		if pc.linkDown {
			pc.parkedRoute = w
		} else {
			toPublish = w
		}
	} else {
		pc.routeAmp = false
	}
	if wasDirect {
		hold = pc.recordHedgeFallbackLocked(directSince, now, cooldown, holdFn)
	}
	if hold > 0 {
		pc.tierChangedAt = now
	} else {
		pc.tierChangedAt = time.Time{}
	}
	return toPublish, hold
}

// commitRedial atomically updates path tier, route kind (and optionally parks
// the route), degraded state, and dwell anchor after a resume redial lands on w.
// Falling back to relay/peer-relay clears tierChangedAt so kickUpgrade() can
// re-probe immediately without being stalled by the dead path's minDwell.
func (pc *pathController) commitRedial(w *winner, park bool, now time.Time) {
	if w == nil {
		return
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	newTier := tierForKind(w.kind)
	pc.tier = newTier
	pc.routeKind = w.kind
	pc.routeAmp = w.amp
	if newTier == pathPeerRelay {
		pc.activePeerRelay = normalizePeerRelayName(w.relayName)
		pc.peerRelayBoundEpoch = pc.roamEpoch
	} else {
		pc.activePeerRelay = ""
		pc.peerRelayBoundEpoch = 0
	}
	pc.pendingUpgrade = false
	pc.pendingUpgradeEpoch = 0
	if park {
		pc.parkedRoute = w
	}
	pc.upgradeFailStreak = 0
	if newTier == pathDirect {
		pc.directDegraded = false
		pc.degradedAt = time.Time{}
		pc.degradedRTT = 0
		pc.degradedLoss = false
		pc.tierChangedAt = now
		pc.lastDirectAt = now
	} else {
		pc.tierChangedAt = time.Time{}
		pc.lastDirectAt = time.Time{}
	}
}

func (pc *pathController) recordUpgradeResult(backoffFn func(idx int) time.Duration) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.upgradeFailStreak++
	return backoffFn(pc.upgradeFailStreak - 1)
}

func (pc *pathController) resetUpgradeBackoff() {
	pc.mu.Lock()
	pc.upgradeFailStreak = 0
	pc.mu.Unlock()
}
