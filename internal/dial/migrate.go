package dial

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netiface"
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

// startActiveMigrate performs fast synchronous eligibility, raceMu.TryLock,
// socket bind, and qconn.AddPath setup, then runs path.Probe + path.Switch +
// promoteUDP in a preemptible background goroutine so handleRoamEvent never
// stalls behind ActiveMigrateTimeout.
func (r *runner) startActiveMigrate(ctx context.Context, epoch uint64) {
	failSync := func() {
		r.rebindNeeded.Store(true)
		if r.cfg.onActiveMigrate != nil {
			r.cfg.onActiveMigrate(false)
		}
	}
	if r.currentTier() != pathDirect {
		failSync()
		return
	}
	qp := r.currentDirectPipe()
	qconn := qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		failSync()
		return
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		failSync()
		return
	}
	if !r.raceMu.TryLock() {
		r.pathCtrl.releasePathAction(epoch)
		failSync()
		return
	}

	failLocked := func() {
		r.raceMu.Unlock()
		failSync()
	}

	r.udpMu.RLock()
	retiredCount := len(r.retired)
	r.udpMu.RUnlock()
	if retiredCount >= maxRetiredUDP {
		r.dbg("resume: active migrate skipped (retired=%d >= %d)", retiredCount, maxRetiredUDP)
		failLocked()
		return
	}

	// Re-check under raceMu in case redial or an upgrade just changed the path.
	if r.currentTier() != pathDirect {
		failLocked()
		return
	}
	qp = r.currentDirectPipe()
	qconn = qp.activeConn()
	if qconn == nil || qconn.Context().Err() != nil {
		failLocked()
		return
	}
	select {
	case <-qconn.HandshakeComplete():
	default:
		failLocked()
		return
	}

	oldAddr := qconn.LocalAddr().String()
	bindEpoch := r.pathCtrl.currentRoamEpoch()
	newPC, err := r.bind()
	if err != nil {
		r.dbg("resume: active migrate bind failed: %v", err)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		failLocked()
		return
	}
	if newPC.LocalAddr() != nil && newPC.LocalAddr().String() == oldAddr {
		r.dbg("resume: active migrate skipped (bind returned active socket %s)", oldAddr)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		failLocked()
		return
	}
	newTR := &quic.Transport{Conn: newPC}

	path, err := qconn.AddPath(newTR)
	if err != nil {
		r.dbg("resume: active migrate AddPath failed: %v", err)
		_ = newTR.Close()
		_ = newPC.Close()
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		failLocked()
		return
	}

	mctx, mcancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.activeMigrateMu.Lock()
	r.activeMigrateSeq++
	seq := r.activeMigrateSeq
	r.activeMigrateCancel = mcancel
	r.activeMigrateDone = done
	r.activeMigrateMu.Unlock()

	go func() {
		var ok bool
		defer close(done)
		defer func() {
			if r.cfg.onActiveMigrate != nil {
				r.cfg.onActiveMigrate(ok)
			}
		}()
		defer func() {
			r.activeMigrateMu.Lock()
			if r.activeMigrateSeq == seq {
				r.activeMigrateCancel = nil
				r.activeMigrateDone = nil
			}
			r.activeMigrateMu.Unlock()
			mcancel()
		}()
		defer r.raceMu.Unlock()

		pctx, pcancel := r.withClockTimeout(mctx, r.activeMigrateTimeout(qconn))
		stopCancel := context.AfterFunc(qconn.Context(), pcancel)
		start := r.clockNow()
		err := path.Probe(pctx)
		probeRTT := clampRTT(r.clockNow().Sub(start))
		stopCancel()
		pcancel()
		if err != nil {
			_ = path.Close()
			// Probe registered qconn in newTR.handlers; closing newTR immediately
			// would destroy qconn. Retire it tied to qconn's lifetime instead.
			r.retireUDP(qconn, newTR, nil, nil, newPC)
			if mctx.Err() != nil && ctx.Err() == nil {
				r.dbg("resume: active migrate preempted: %v", err)
				return
			}
			r.dbg("resume: active migrate probe failed: %v", err)
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		}

		if mctx.Err() != nil && ctx.Err() == nil {
			r.dbg("resume: active migrate preempted before switch")
			_ = path.Close()
			r.retireUDP(qconn, newTR, nil, nil, newPC)
			return
		}
		if r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn || qconn.Context().Err() != nil {
			r.dbg("resume: active migrate aborted (direct path superseded)")
			_ = path.Close()
			r.retireUDP(qconn, newTR, nil, nil, newPC)
			return
		}

		if err := path.Switch(); err != nil {
			_ = path.Close()
			r.retireUDP(qconn, newTR, nil, nil, newPC)
			if mctx.Err() != nil && ctx.Err() == nil {
				r.dbg("resume: active migrate preempted during switch: %v", err)
				return
			}
			r.dbg("resume: active migrate switch failed: %v", err)
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		}

		if !r.promoteUDP(ctx, qconn, newPC, newTR, &r.waiter) {
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		}
		if r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn {
			r.dbg("resume: active migrate superseded after promote")
			return
		}
		r.resetDirectHealth(qconn, probeRTT, false)
		r.portHops.Store(0)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeSuccess, r.clockNow(), r.activeMigrateCooldown())
		r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", oldAddr, newPC.LocalAddr())
		ok = true
	}()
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
