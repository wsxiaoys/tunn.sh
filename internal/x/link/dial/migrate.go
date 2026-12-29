package dial

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/netiface"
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
	var (
		directQP *quicPipe
		prQP     *quicPipe
	)
	if w != nil {
		switch tierForKind(w.kind) {
		case pathDirect:
			directQP, _ = w.rw.(*quicPipe)
		case pathPeerRelay:
			prQP, _ = w.rw.(*quicPipe)
		}
	}
	r.activeDirect.Store(directQP)
	r.activePeerRelayPipe.Store(prQP)
	r.portHops.Store(0)
	if directQP != nil {
		r.pathCtrl.setDirectSince(r.clockNow())
		r.resetDirectHealth(directQP.activeConn(), w.rtt, w.rttPending)
		r.bind0RTTRouteReport(w, directQP)
	} else if prQP != nil {
		r.pathCtrl.setDirectSince(time.Time{})
		r.resetDirectHealth(prQP.activeConn(), w.rtt, w.rttPending)
	} else {
		r.pathCtrl.setDirectSince(time.Time{})
		r.resetDirectHealth(nil, 0, false)
	}
}

func (r *runner) clearActiveDirect() {
	r.activeDirect.Store(nil)
	r.activePeerRelayPipe.Store(nil)
	r.pathCtrl.setDirectSince(time.Time{})
	r.resetDirectHealth(nil, 0, false)
}

func (r *runner) currentDirectPipe() *quicPipe {
	return r.activeDirect.Load()
}

func (r *runner) currentPeerRelayPipe() *quicPipe {
	return r.activePeerRelayPipe.Load()
}

func (r *runner) currentHealthPipe() *quicPipe {
	if qp := r.activeDirect.Load(); qp != nil {
		return qp
	}
	return r.activePeerRelayPipe.Load()
}

func (r *runner) activeMigrateTimeout(qconn *quic.Conn) time.Duration {
	r.health.mu.Lock()
	curRTT := r.health.lastRTT
	r.health.mu.Unlock()
	return quicActiveMigrateTimeout(qconn, r.cfg.ActiveMigrateTimeout, curRTT)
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

// remoteAddrReachableForMigrate reports whether remote is plausibly reachable
// on the host's current local addresses for 1-RTT QUIC active migration.
// Loopback, globally routable public IPs, and nil/unparseable addresses are
// always allowed; private (RFC1918, IPv6 ULA) and link-local addresses must
// share a subnet with one of localAddrs.
func remoteAddrReachableForMigrate(remote net.Addr, localAddrs []netiface.Addr) bool {
	if remote == nil {
		return true
	}
	var ip netip.Addr
	if ua, ok := remote.(*net.UDPAddr); ok && ua != nil {
		ip, _ = netip.AddrFromSlice(ua.IP)
	}
	if !ip.IsValid() {
		if ap, err := netip.ParseAddrPort(remote.String()); err == nil {
			ip = ap.Addr()
		}
	}
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() {
		return true
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		_, ok := netiface.SameSubnet(localAddrs, ip)
		return ok
	}
	return true
}

func (r *runner) localAddrs() []netiface.Addr {
	if r != nil {
		if r.localAddrsFn != nil {
			return r.localAddrsFn()
		}
		if r.cfg.localAddrsFn != nil {
			return r.cfg.localAddrsFn()
		}
	}
	return netiface.ListMonitor()
}

func (r *runner) directMigrateReachable() bool {
	qconn := r.currentDirectPipe().activeConn()
	if qconn == nil {
		return true
	}
	remote := qconn.RemoteAddr()
	if r.directRemoteAddrFn != nil {
		remote = r.directRemoteAddrFn()
	} else if r.cfg.directRemoteAddrFn != nil {
		remote = r.cfg.directRemoteAddrFn()
	}
	return remoteAddrReachableForMigrate(remote, r.localAddrs())
}

// cancelActiveMigrate cancels any in-flight background active migration and
// waits for its goroutine to exit (releasing raceMu). Must never be called
// while holding r.raceMu. activeMigrateDone is cleared only by the migration
// goroutine's defer (before closing done) so concurrent callers all join it.
func (r *runner) cancelActiveMigrate() {
	r.activeMigrateMu.Lock()
	cancel := r.activeMigrateCancel
	done := r.activeMigrateDone
	r.activeMigrateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// tryLockActiveMigrate checks direct-path migration eligibility before and
// after acquiring r.raceMu via TryLock. When ok is true, the caller owns
// r.raceMu and must unlock it.
func (r *runner) tryLockActiveMigrate() (qp *quicPipe, qconn *quic.Conn, ok, contended bool) {
	if r.currentTier() != pathDirect || !quicConnReadyForMigrate(r.currentDirectPipe().activeConn()) {
		return nil, nil, false, false
	}
	if !r.raceMu.TryLock() {
		return nil, nil, false, true
	}
	// Re-check under raceMu in case redial or an upgrade just changed the path.
	if r.currentTier() == pathDirect {
		qp = r.currentDirectPipe()
		qconn = qp.activeConn()
	}
	if !quicConnReadyForMigrate(qconn) {
		r.raceMu.Unlock()
		return nil, nil, false, false
	}
	if n := qp.bundleCount(); n >= 1+maxRetiredUDP {
		r.dbg("resume: active migrate skipped (bundles=%d >= %d)", n, 1+maxRetiredUDP)
		r.raceMu.Unlock()
		return nil, nil, false, false
	}
	return qp, qconn, true, false
}

func (r *runner) activeMigrateOpts(qp *quicPipe, qconn *quic.Conn, curAddr string, beforeSwitch func() bool, gate func(time.Duration) bool) quicMigrateOpts {
	return quicMigrateOpts{
		bind:             r.bind,
		currentLocalAddr: curAddr,
		timeout:          r.activeMigrateTimeout(qconn),
		withTimeout:      r.withClockTimeout,
		now:              r.clockNow,
		beforeSwitch:     beforeSwitch,
		gate:             gate,
		retire:           func(tr *quic.Transport, pc net.PacketConn) { qp.ownBundle(newTransportBundle(tr, pc)) },
	}
}

func (r *runner) logMigrateFailure(status quicMigrateStatus, oldAddr string, probeRTT time.Duration, err error) {
	switch status {
	case quicMigrateBindFailed:
		r.dbg("resume: active migrate bind failed: %v", err)
	case quicMigrateSameLocalAddr:
		r.dbg("resume: active migrate skipped (bind returned active socket %s)", oldAddr)
	case quicMigrateAddPathFailed:
		r.dbg("resume: active migrate AddPath failed: %v", err)
	case quicMigrateProbeFailed:
		r.dbg("resume: active migrate probe failed: %v", err)
	case quicMigrateGateRejected:
		r.dbg("resume: active migrate rejected by rtt gate (probe=%s)", probeRTT)
	case quicMigrateSwitchFailed:
		r.dbg("resume: active migrate switch failed: %v", err)
	}
}

func (r *runner) commitActiveMigrate(qp *quicPipe, qconn *quic.Conn, res quicMigrateResult, epoch uint64, isPortHop, checkSuperseded bool) bool {
	if !qp.ownBundle(newTransportBundle(res.newTR, res.newPC)) {
		r.pathCtrl.recordMigrateResult(epoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return false
	}
	if res.newPC != nil && res.newPC.LocalAddr() != nil {
		qp.setLocalAddr(res.newPC.LocalAddr().String())
	}
	if checkSuperseded && (r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn) {
		r.dbg("resume: active migrate superseded after switch")
		return false
	}
	r.resetDirectHealth(qconn, res.probeRTT, false)
	if !isPortHop {
		r.portHops.Store(0)
	}
	r.pathCtrl.recordMigrateResult(epoch, isPortHop, outcomeSuccess, r.clockNow(), r.activeMigrateCooldown())
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", res.oldAddr, res.newPC.LocalAddr())
	return true
}

// startActiveMigrate performs fast synchronous eligibility, raceMu.TryLock,
// socket bind, and qconn.AddPath setup, then runs path.Probe + path.Switch in
// a preemptible background goroutine so handleRoamEvent never stalls behind
// ActiveMigrateTimeout. Migrated or retired probe transports are attached
// directly to the live *quicPipe via ownBundle.
func (r *runner) startActiveMigrate(ctx context.Context, epoch uint64) {
	started := false
	defer func() {
		if !started && r.cfg.onActiveMigrate != nil {
			r.cfg.onActiveMigrate(false)
		}
	}()
	qp, qconn, locked, contended := r.tryLockActiveMigrate()
	if !locked {
		if contended {
			r.pathCtrl.releasePathAction(epoch)
		}
		return
	}
	curAddr := qp.currentLocalAddr()
	prep, status, err := prepareQUICPath(qconn, curAddr, r.bind)
	if status != quicMigrateSuccess {
		r.logMigrateFailure(status, curAddr, 0, err)
		r.pathCtrl.recordMigrateResult(epoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		r.raceMu.Unlock()
		return
	}
	mctx, mcancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.activeMigrateMu.Lock()
	r.activeMigrateSeq++
	seq := r.activeMigrateSeq
	r.activeMigrateCancel, r.activeMigrateDone = mcancel, done
	r.activeMigrateMu.Unlock()
	started = true
	go func() {
		var ok bool
		defer close(done)
		defer func() {
			r.raceMu.Unlock()
			r.activeMigrateMu.Lock()
			if r.activeMigrateSeq == seq {
				r.activeMigrateCancel, r.activeMigrateDone = nil, nil
			}
			r.activeMigrateMu.Unlock()
			mcancel()
			if r.cfg.onActiveMigrate != nil {
				r.cfg.onActiveMigrate(ok)
			}
		}()
		res := probeAndSwitchPreparedPath(mctx, qconn, prep, r.activeMigrateOpts(qp, qconn, curAddr, func() bool {
			if mctx.Err() != nil && ctx.Err() == nil {
				r.dbg("resume: active migrate preempted before switch")
				return false
			}
			if r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn || qconn.Context().Err() != nil {
				r.dbg("resume: active migrate aborted (direct path superseded)")
				return false
			}
			return true
		}, nil))
		if res.status != quicMigrateSuccess {
			if res.status == quicMigrateAborted {
				return
			}
			if (mctx.Err() != nil && ctx.Err() == nil) || (errors.Is(res.err, context.Canceled) && qconn.Context().Err() != nil) {
				if res.status == quicMigrateSwitchFailed {
					r.dbg("resume: active migrate preempted during switch: %v", res.err)
				} else {
					r.dbg("resume: active migrate preempted: %v", res.err)
				}
				return
			}
			r.logMigrateFailure(res.status, res.oldAddr, res.probeRTT, res.err)
			r.pathCtrl.recordMigrateResult(epoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			return
		}
		ok = r.commitActiveMigrate(qp, qconn, res, epoch, false, true)
	}()
}

// tryActiveMigrateEpoch runs an ungated (gate == nil) active connection
// migration. Callers enforce ActiveMigrateCooldown when appropriate (see
// probeOnNetworkChange).
func (r *runner) tryActiveMigrateEpoch(ctx context.Context, epoch uint64) (ok, contended bool) {
	_, ok, contended = r.tryActiveMigrateGateEpoch(ctx, epoch, false, nil)
	return ok, contended
}

// tryActiveMigrateGateEpoch runs active connection migration with an optional
// RTT gate: after the new path's 1-RTT probe succeeds and BEFORE switching to
// it, gate(probeRTT) is consulted; a nil gate accepts any validated path. It
// returns the measured probe RTT (0 when the probe did not complete), whether
// the migration landed, and whether raceMu was contended.
func (r *runner) tryActiveMigrateGateEpoch(ctx context.Context, epoch uint64, isPortHop bool, gate func(time.Duration) bool) (probeRTT time.Duration, ok bool, contended bool) {
	if r.cfg.onActiveMigrate != nil {
		defer func() { r.cfg.onActiveMigrate(ok) }()
	}
	qp, qconn, locked, contended := r.tryLockActiveMigrate()
	if !locked {
		return 0, false, contended
	}
	defer r.raceMu.Unlock()
	res := probeAndSwitchQUICPath(ctx, qconn, r.activeMigrateOpts(qp, qconn, qp.currentLocalAddr(), nil, gate))
	if res.status != quicMigrateSuccess {
		r.logMigrateFailure(res.status, res.oldAddr, res.probeRTT, res.err)
		outcome := outcomeProbeFailed
		if res.status == quicMigrateGateRejected {
			outcome = outcomeRejected
			probeRTT = res.probeRTT
		}
		r.pathCtrl.recordMigrateResult(epoch, isPortHop, outcome, r.clockNow(), r.activeMigrateCooldown())
		return probeRTT, false, false
	}
	if !r.commitActiveMigrate(qp, qconn, res, epoch, isPortHop, false) {
		return 0, false, false
	}
	return res.probeRTT, true, false
}
