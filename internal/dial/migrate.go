package dial

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/stun"
)

// maxRetiredUDP caps how many retired transports may accumulate on one live
// QUIC connection before tryActiveMigrate defers to normal redial fallback,
// bounding open UDP FDs across pathological rapid-roam loops.
const maxRetiredUDP = 16

// retiredUDP holds a QUIC transport + UDP socket whose close is deferred until
// the live QUIC connection that still references it closes (or the runner tears
// down all UDP state). In quic-go, calling Transport.Close on any transport
// that still has a connection registered in its handlers map destroys that
// connection — including after AddPath/Probe/Switch.
type retiredUDP struct {
	tr     *quic.Transport
	pc     net.PacketConn
	cancel context.CancelFunc
	once   sync.Once
}

func (u *retiredUDP) close() {
	u.once.Do(func() {
		if u.cancel != nil {
			u.cancel()
		}
		if u.tr != nil {
			_ = u.tr.Close()
		}
		if u.pc != nil {
			_ = u.pc.Close()
		}
	})
}

func (r *runner) setActiveDirect(w *winner) {
	var qp *quicPipe
	if w != nil && tierForKind(w.kind) == pathDirect {
		qp, _ = w.rw.(*quicPipe)
	}
	r.activeDirectMu.Lock()
	r.activeDirect = qp
	r.activeDirectMu.Unlock()
}

func (r *runner) clearActiveDirect() {
	r.activeDirectMu.Lock()
	r.activeDirect = nil
	r.activeDirectMu.Unlock()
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

// retireUDP defers closing (tr, pc) until qconn's context ends or teardownUDP
// runs. If the runner's UDP state is already shut down, it closes immediately.
func (r *runner) retireUDP(qconn *quic.Conn, tr *quic.Transport, pc net.PacketConn) {
	if tr == nil && pc == nil {
		return
	}
	watchCtx, watchCancel := context.WithCancel(context.Background())
	u := &retiredUDP{tr: tr, pc: pc, cancel: watchCancel}

	r.udpMu.Lock()
	if r.udpShutdown {
		r.udpMu.Unlock()
		u.close()
		return
	}
	r.retired = append(r.retired, u)
	r.udpMu.Unlock()

	go func() {
		select {
		case <-qconn.Context().Done():
			r.removeRetired(u)
			u.close()
		case <-watchCtx.Done():
		}
	}()
}

func (r *runner) removeRetired(u *retiredUDP) {
	r.udpMu.Lock()
	for i, x := range r.retired {
		if x == u {
			r.retired[i] = r.retired[len(r.retired)-1]
			r.retired[len(r.retired)-1] = nil
			r.retired = r.retired[:len(r.retired)-1]
			break
		}
	}
	r.udpMu.Unlock()
}

// promoteUDP installs a freshly migrated (newPC, newTR) as the runner's active
// UDP transport, stops the old non-QUIC reader immediately, and retires the old
// (tr, pc) tied to qconn's lifetime so qconn is not destroyed.
func (r *runner) promoteUDP(ctx context.Context, qconn *quic.Conn, newPC net.PacketConn, newTR *quic.Transport) bool {
	closed := make(chan struct{})
	stunCh := make(chan stun.Datagram, 32)
	stunPC := stun.NewChanConn(newTR.WriteTo, newTR.Conn.LocalAddr, stunCh, closed)
	udpCtx, udpCancel := context.WithCancel(ctx)

	r.udpMu.Lock()
	if r.udpShutdown {
		r.udpMu.Unlock()
		udpCancel()
		close(closed)
		_ = newTR.Close()
		_ = newPC.Close()
		return false
	}
	oldClosed := r.udpClosed
	oldCancel := r.udpCancel
	oldTR := r.tr
	oldPC := r.pc

	r.pc = newPC
	r.tr = newTR
	r.stunCh = stunCh
	r.stunPC = stunPC
	r.udpClosed = closed
	r.udpCtx = udpCtx
	r.udpCancel = udpCancel
	r.udpMu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldClosed != nil {
		close(oldClosed)
	}
	r.retireUDP(qconn, oldTR, oldPC)

	go r.readNonQUIC(udpCtx, newTR, stunCh)
	return true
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

	if !r.promoteUDP(ctx, qconn, newPC, newTR) {
		return false
	}
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", oldAddr, newPC.LocalAddr())
	return true
}
