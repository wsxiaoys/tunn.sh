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

func (r *runner) setActiveDirect(w *winner) {
	var qp *quicPipe
	if w != nil && tierForKind(w.kind) == pathDirect {
		qp, _ = w.rw.(*quicPipe)
	}
	r.activeDirectMu.Lock()
	r.activeDirect = qp
	r.activeDirectMu.Unlock()
	r.portHops.Store(0)
	if qp != nil {
		r.resetDirectHealth(qp.activeConn(), w.rtt, w.rttPending)
	} else {
		r.resetDirectHealth(nil, 0, false)
	}
}

func (r *runner) clearActiveDirect() {
	r.activeDirectMu.Lock()
	r.activeDirect = nil
	r.activeDirectMu.Unlock()
	r.resetDirectHealth(nil, 0, false)
}

func (r *runner) currentDirectPipe() *quicPipe {
	r.activeDirectMu.Lock()
	qp := r.activeDirect
	r.activeDirectMu.Unlock()
	return qp
}

func (r *runner) activeMigrateTimeout() time.Duration {
	if r.cfg.ActiveMigrateTimeout > 0 {
		return r.cfg.ActiveMigrateTimeout
	}
	return DefaultActiveMigrateTimeout
}

// tryActiveMigrate keeps its current signature/behaviour (gate == nil).
func (r *runner) tryActiveMigrate(ctx context.Context) bool {
	_, ok := r.tryActiveMigrateGate(ctx, nil)
	return ok
}

// tryActiveMigrateGate is tryActiveMigrate with an RTT gate: after the new
// path's 1-RTT probe succeeds and BEFORE switching to it, gate(probeRTT) is
// consulted; a nil gate accepts any validated path. It returns the measured
// probe RTT (0 when the probe failed or the gate rejected it) and whether the
// migration landed.
func (r *runner) tryActiveMigrateGate(ctx context.Context, gate func(time.Duration) bool) (probeRTT time.Duration, ok bool) {
	if r.cfg.onActiveMigrate != nil {
		defer func() { r.cfg.onActiveMigrate(ok) }()
	}
	if r.currentTier() != pathDirect {
		return 0, false
	}
	qp := r.currentDirectPipe()
	qconn := qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return 0, false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return 0, false
	}
	if !r.raceMu.TryLock() {
		return 0, false
	}
	defer r.raceMu.Unlock()

	r.udpMu.RLock()
	retiredCount := len(r.retired)
	r.udpMu.RUnlock()
	if retiredCount >= maxRetiredUDP {
		r.dbg("resume: active migrate skipped (retired=%d >= %d)", retiredCount, maxRetiredUDP)
		return 0, false
	}

	// Re-check under raceMu in case redial or an upgrade just changed the path.
	if r.currentTier() != pathDirect {
		return 0, false
	}
	qp = r.currentDirectPipe()
	qconn = qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return 0, false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return 0, false
	}

	oldAddr := qconn.LocalAddr().String()
	newPC, err := r.bind()
	if err != nil {
		r.dbg("resume: active migrate bind failed: %v", err)
		return 0, false
	}
	if newPC.LocalAddr() != nil && newPC.LocalAddr().String() == oldAddr {
		r.dbg("resume: active migrate skipped (bind returned active socket %s)", oldAddr)
		return 0, false
	}
	newTR := &quic.Transport{Conn: newPC}

	path, err := qconn.AddPath(newTR)
	if err != nil {
		r.dbg("resume: active migrate AddPath failed: %v", err)
		_ = newTR.Close()
		_ = newPC.Close()
		return 0, false
	}

	pctx, pcancel := r.withClockTimeout(ctx, r.activeMigrateTimeout())
	// Abort the probe immediately if qconn dies mid-probe so raceMu is not
	// held for the remainder of ActiveMigrateTimeout while redial waits.
	stopCancel := context.AfterFunc(qconn.Context(), pcancel)
	start := r.clockNow()
	err = path.Probe(pctx)
	probeRTT = r.clockNow().Sub(start)
	stopCancel()
	pcancel()
	if err != nil {
		r.dbg("resume: active migrate probe failed: %v", err)
		_ = path.Close()
		// Probe registered qconn in newTR.handlers; closing newTR immediately
		// would destroy qconn. Retire it tied to qconn's lifetime instead.
		r.retireUDP(qconn, newTR, newPC)
		return 0, false
	}

	if gate != nil && !gate(probeRTT) {
		r.dbg("resume: active migrate rejected by rtt gate (probe=%s)", probeRTT)
		_ = path.Close()
		r.retireUDP(qconn, newTR, newPC)
		return 0, false
	}

	if err := path.Switch(); err != nil {
		r.dbg("resume: active migrate switch failed: %v", err)
		_ = path.Close()
		r.retireUDP(qconn, newTR, newPC)
		return 0, false
	}
	r.resetDirectHealth(qconn, 0, false)

	if !r.promoteUDP(ctx, qconn, newPC, newTR, &r.waiter) {
		return 0, false
	}
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", oldAddr, newPC.LocalAddr())
	return probeRTT, true
}
