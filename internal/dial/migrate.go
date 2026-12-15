package dial

import (
	"context"
	"time"

	"github.com/quic-go/quic-go"
)

// maxRetiredUDP caps how many retired transports may accumulate on one live
// QUIC connection before tryActiveMigrate defers to normal redial fallback,
// bounding open UDP FDs across pathological rapid-roam loops.
const maxRetiredUDP = 16

const (
	// activeMigrateRTTMultiplier scales the active-migrate 1-RTT path probe
	// deadline with the live direct path's RTT so high-latency mobile/WAN links
	// have room for a round trip plus jitter or a single retransmit.
	activeMigrateRTTMultiplier = 3
	// maxActiveMigrateTimeout caps the RTT-scaled active-migrate probe deadline
	// so a blackholed migration socket never stalls raceMu indefinitely.
	maxActiveMigrateTimeout = 3 * time.Second
)

func (r *runner) setActiveDirect(w *winner) {
	var qp *quicPipe
	if w != nil && tierForKind(w.kind) == pathDirect {
		qp, _ = w.rw.(*quicPipe)
	}
	r.activeDirect.Store(qp)
	r.portHops.Store(0)
	if qp != nil {
		r.pathCtrl.setDirectSince(r.clockNow())
		r.resetDirectHealth(qp.activeConn(), w.rtt, w.rttPending)
		r.bind0RTTRouteReport(w, qp)
	} else {
		r.pathCtrl.setDirectSince(time.Time{})
		r.resetDirectHealth(nil, 0, false)
	}
}

func (r *runner) clearActiveDirect() {
	r.activeDirect.Store(nil)
	r.pathCtrl.setDirectSince(time.Time{})
	r.resetDirectHealth(nil, 0, false)
}

func (r *runner) currentDirectPipe() *quicPipe {
	return r.activeDirect.Load()
}

func (r *runner) activeMigrateTimeout(qconn *quic.Conn) time.Duration {
	if r.cfg.ActiveMigrateTimeout > 0 {
		return r.cfg.ActiveMigrateTimeout
	}
	r.health.mu.Lock()
	curRTT := r.health.lastRTT
	r.health.mu.Unlock()
	if qconn != nil {
		stats := qconn.ConnectionStats()
		curRTT = max(curRTT, stats.SmoothedRTT, stats.LatestRTT)
	}
	d := max(DefaultActiveMigrateTimeout, curRTT*activeMigrateRTTMultiplier)
	if d > maxActiveMigrateTimeout {
		return maxActiveMigrateTimeout
	}
	return d
}

func (r *runner) activeMigrateCooldown() time.Duration {
	if r.cfg.ActiveMigrateCooldown < 0 {
		return 0
	}
	if r.cfg.ActiveMigrateCooldown > 0 {
		return r.cfg.ActiveMigrateCooldown
	}
	return DefaultActiveMigrateCooldown
}

func (r *runner) inActiveMigrateCooldown() bool {
	return r.pathCtrl.inActiveMigrateCooldown(r.clockNow(), r.activeMigrateCooldown())
}

// tryActiveMigrate runs an ungated (gate == nil) active connection migration.
// Callers enforce ActiveMigrateCooldown when appropriate (see
// probeOnNetworkChange).
func (r *runner) tryActiveMigrate(ctx context.Context) bool {
	ok, _ := r.tryActiveMigrateEpoch(ctx, 0)
	return ok
}

func (r *runner) tryActiveMigrateEpoch(ctx context.Context, epoch uint64) (ok, contended bool) {
	_, ok, contended = r.tryActiveMigrateGateEpoch(ctx, epoch, false, nil)
	return ok, contended
}

// tryActiveMigrateGate is tryActiveMigrate with an RTT gate: after the new
// path's 1-RTT probe succeeds and BEFORE switching to it, gate(probeRTT) is
// consulted; a nil gate accepts any validated path. It returns the measured
// probe RTT (0 when the probe did not complete) and whether the migration
// landed.
func (r *runner) tryActiveMigrateGate(ctx context.Context, gate func(time.Duration) bool) (probeRTT time.Duration, ok bool) {
	probeRTT, ok, _ = r.tryActiveMigrateGateEpoch(ctx, 0, true, gate)
	return probeRTT, ok
}

func (r *runner) tryActiveMigrateGateEpoch(ctx context.Context, epoch uint64, isPortHop bool, gate func(time.Duration) bool) (probeRTT time.Duration, ok bool, contended bool) {
	if r.cfg.onActiveMigrate != nil {
		defer func() { r.cfg.onActiveMigrate(ok) }()
	}
	if r.currentTier() != pathDirect {
		return 0, false, false
	}
	qp := r.currentDirectPipe()
	qconn := qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return 0, false, false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return 0, false, false
	}
	if !r.raceMu.TryLock() {
		return 0, false, true
	}
	defer r.raceMu.Unlock()

	r.udpMu.RLock()
	retiredCount := len(r.retired)
	r.udpMu.RUnlock()
	if retiredCount >= maxRetiredUDP {
		r.dbg("resume: active migrate skipped (retired=%d >= %d)", retiredCount, maxRetiredUDP)
		return 0, false, false
	}

	// Re-check under raceMu in case redial or an upgrade just changed the path.
	if r.currentTier() != pathDirect {
		return 0, false, false
	}
	qp = r.currentDirectPipe()
	qconn = qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return 0, false, false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return 0, false, false
	}

	oldAddr := qconn.LocalAddr().String()
	bindEpoch := r.pathCtrl.currentRoamEpoch()
	newPC, err := r.bind()
	if err != nil {
		r.dbg("resume: active migrate bind failed: %v", err)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}
	if newPC.LocalAddr() != nil && newPC.LocalAddr().String() == oldAddr {
		r.dbg("resume: active migrate skipped (bind returned active socket %s)", oldAddr)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}
	newTR := &quic.Transport{Conn: newPC}

	path, err := qconn.AddPath(newTR)
	if err != nil {
		r.dbg("resume: active migrate AddPath failed: %v", err)
		_ = newTR.Close()
		_ = newPC.Close()
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}

	pctx, pcancel := r.withClockTimeout(ctx, r.activeMigrateTimeout(qconn))
	// Abort the probe immediately if qconn dies mid-probe so raceMu is not
	// held for the remainder of ActiveMigrateTimeout while redial waits.
	stopCancel := context.AfterFunc(qconn.Context(), pcancel)
	start := r.clockNow()
	err = path.Probe(pctx)
	probeRTT = clampRTT(r.clockNow().Sub(start))
	stopCancel()
	pcancel()
	if err != nil {
		r.dbg("resume: active migrate probe failed: %v", err)
		_ = path.Close()
		// Probe registered qconn in newTR.handlers; closing newTR immediately
		// would destroy qconn. Retire it tied to qconn's lifetime instead.
		r.retireUDP(qconn, newTR, nil, nil, newPC)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}

	if gate != nil && !gate(probeRTT) {
		r.dbg("resume: active migrate rejected by rtt gate (probe=%s)", probeRTT)
		_ = path.Close()
		r.retireUDP(qconn, newTR, nil, nil, newPC)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeRejected, r.clockNow(), r.activeMigrateCooldown())
		return probeRTT, false, false
	}

	if err := path.Switch(); err != nil {
		r.dbg("resume: active migrate switch failed: %v", err)
		_ = path.Close()
		r.retireUDP(qconn, newTR, nil, nil, newPC)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}
	r.resetDirectHealth(qconn, probeRTT, false)

	if !r.promoteUDP(ctx, qconn, newPC, newTR, &r.waiter) {
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}
	if !isPortHop {
		r.portHops.Store(0)
	}
	r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeSuccess, r.clockNow(), r.activeMigrateCooldown())
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", oldAddr, newPC.LocalAddr())
	return probeRTT, true, false
}
