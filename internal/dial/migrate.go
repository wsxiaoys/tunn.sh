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

// tryActiveMigrate attempts a make-before-break 1-RTT QUIC active connection
// migration onto a freshly bound UDP socket when the session is riding a live
// direct QUIC path whose handshake has completed.
//
// On success it promotes the new socket onto the runner (retiring the old one
// until qconn closes) and returns true. On any failure — or when not on a live
// direct path — it leaves the existing connection untouched and returns false
// so the caller can fall back to rebindNeeded + cl.ProbeNow().
func (r *runner) tryActiveMigrate(ctx context.Context) bool {
	if r.currentTier() != pathDirect {
		return false
	}
	qp := r.currentDirectPipe()
	qconn := qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return false
	}
	if !r.raceMu.TryLock() {
		return false
	}
	defer r.raceMu.Unlock()

	r.udpMu.RLock()
	retiredCount := len(r.retired)
	r.udpMu.RUnlock()
	if retiredCount >= maxRetiredUDP {
		r.dbg("resume: active migrate skipped (retired=%d >= %d)", retiredCount, maxRetiredUDP)
		return false
	}

	// Re-check under raceMu in case redial or an upgrade just changed the path.
	if r.currentTier() != pathDirect {
		return false
	}
	qp = r.currentDirectPipe()
	qconn = qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		return false
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		return false
	}

	oldAddr := qconn.LocalAddr().String()
	newPC, err := r.bind()
	if err != nil {
		r.dbg("resume: active migrate bind failed: %v", err)
		return false
	}
	newTR := &quic.Transport{Conn: newPC}

	path, err := qconn.AddPath(newTR)
	if err != nil {
		r.dbg("resume: active migrate AddPath failed: %v", err)
		_ = newTR.Close()
		_ = newPC.Close()
		return false
	}

	pctx, pcancel := context.WithTimeout(ctx, r.activeMigrateTimeout())
	// Abort the probe immediately if qconn dies mid-probe so raceMu is not
	// held for the remainder of ActiveMigrateTimeout while redial waits.
	stopCancel := context.AfterFunc(qconn.Context(), pcancel)
	err = path.Probe(pctx)
	stopCancel()
	pcancel()
	if err != nil {
		r.dbg("resume: active migrate probe failed: %v", err)
		_ = path.Close()
		// Probe registered qconn in newTR.handlers; closing newTR immediately
		// would destroy qconn. Retire it tied to qconn's lifetime instead.
		r.retireUDP(qconn, newTR, newPC)
		return false
	}

	if err := path.Switch(); err != nil {
		r.dbg("resume: active migrate switch failed: %v", err)
		_ = path.Close()
		r.retireUDP(qconn, newTR, newPC)
		return false
	}
	r.resetDirectHealth(qconn, 0, false)

	if !r.promoteUDP(ctx, qconn, newPC, newTR, &r.waiter) {
		return false
	}
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", oldAddr, newPC.LocalAddr())
	return true
}
