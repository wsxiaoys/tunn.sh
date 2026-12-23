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

func (r *runner) currentLocalAddr(qconn *quic.Conn) string {
	if pc := r.packetConn(); pc != nil && pc.LocalAddr() != nil {
		return pc.LocalAddr().String()
	}
	if qconn != nil && qconn.LocalAddr() != nil {
		return qconn.LocalAddr().String()
	}
	return ""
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
	if !quicConnReadyForMigrate(qconn) {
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
	if !quicConnReadyForMigrate(qconn) {
		failLocked()
		return
	}

	bindEpoch := r.pathCtrl.currentRoamEpoch()
	curAddr := r.currentLocalAddr(qconn)
	prep, status, err := prepareQUICPath(qconn, curAddr, r.bind)
	if status != quicMigrateSuccess {
		switch status {
		case quicMigrateBindFailed:
			r.dbg("resume: active migrate bind failed: %v", err)
		case quicMigrateSameLocalAddr:
			r.dbg("resume: active migrate skipped (bind returned active socket %s)", curAddr)
		case quicMigrateAddPathFailed:
			r.dbg("resume: active migrate AddPath failed: %v", err)
		}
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

		res := probeAndSwitchPreparedPath(mctx, qconn, prep, quicMigrateOpts{
			timeout:     r.activeMigrateTimeout(qconn),
			withTimeout: r.withClockTimeout,
			now:         r.clockNow,
			retire: func(tr *quic.Transport, pc net.PacketConn) {
				r.retireUDP(qconn, tr, nil, nil, pc)
			},
			beforeSwitch: func() bool {
				if mctx.Err() != nil && ctx.Err() == nil {
					r.dbg("resume: active migrate preempted before switch")
					return false
				}
				if r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn || qconn.Context().Err() != nil {
					r.dbg("resume: active migrate aborted (direct path superseded)")
					return false
				}
				return true
			},
		})
		switch res.status {
		case quicMigrateProbeFailed:
			if (mctx.Err() != nil && ctx.Err() == nil) || (errors.Is(res.err, context.Canceled) && qconn.Context().Err() != nil) {
				r.dbg("resume: active migrate preempted: %v", res.err)
				return
			}
			r.dbg("resume: active migrate probe failed: %v", res.err)
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		case quicMigrateAborted:
			return
		case quicMigrateSwitchFailed:
			if (mctx.Err() != nil && ctx.Err() == nil) || (errors.Is(res.err, context.Canceled) && qconn.Context().Err() != nil) {
				r.dbg("resume: active migrate preempted during switch: %v", res.err)
				return
			}
			r.dbg("resume: active migrate switch failed: %v", res.err)
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		}

		if !r.promoteUDP(ctx, qconn, res.newPC, res.newTR, &r.waiter) {
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
			r.rebindNeeded.Store(true)
			return
		}
		if r.currentTier() != pathDirect || r.currentDirectPipe().activeConn() != qconn {
			r.dbg("resume: active migrate superseded after promote")
			return
		}
		r.resetDirectHealth(qconn, res.probeRTT, false)
		r.portHops.Store(0)
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, false, outcomeSuccess, r.clockNow(), r.activeMigrateCooldown())
		r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", res.oldAddr, res.newPC.LocalAddr())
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
	if !quicConnReadyForMigrate(qconn) {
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
	if !quicConnReadyForMigrate(qconn) {
		return 0, false, false
	}

	bindEpoch := r.pathCtrl.currentRoamEpoch()
	res := probeAndSwitchQUICPath(ctx, qconn, quicMigrateOpts{
		bind:             r.bind,
		currentLocalAddr: r.currentLocalAddr(qconn),
		timeout:          r.activeMigrateTimeout(qconn),
		withTimeout:      r.withClockTimeout,
		now:              r.clockNow,
		gate:             gate,
		retire: func(tr *quic.Transport, pc net.PacketConn) {
			r.retireUDP(qconn, tr, nil, nil, pc)
		},
	})
	if res.status != quicMigrateSuccess {
		switch res.status {
		case quicMigrateBindFailed:
			r.dbg("resume: active migrate bind failed: %v", res.err)
		case quicMigrateSameLocalAddr:
			r.dbg("resume: active migrate skipped (bind returned active socket %s)", res.oldAddr)
		case quicMigrateAddPathFailed:
			r.dbg("resume: active migrate AddPath failed: %v", res.err)
		case quicMigrateProbeFailed:
			r.dbg("resume: active migrate probe failed: %v", res.err)
		case quicMigrateGateRejected:
			r.dbg("resume: active migrate rejected by rtt gate (probe=%s)", res.probeRTT)
			r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeRejected, r.clockNow(), r.activeMigrateCooldown())
			return res.probeRTT, false, false
		case quicMigrateSwitchFailed:
			r.dbg("resume: active migrate switch failed: %v", res.err)
		}
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}

	r.resetDirectHealth(qconn, res.probeRTT, false)

	if !r.promoteUDP(ctx, qconn, res.newPC, res.newTR, &r.waiter) {
		r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeProbeFailed, r.clockNow(), r.activeMigrateCooldown())
		return 0, false, false
	}
	if !isPortHop {
		r.portHops.Store(0)
	}
	r.pathCtrl.recordMigrateResult(epoch, bindEpoch, isPortHop, outcomeSuccess, r.clockNow(), r.activeMigrateCooldown())
	r.dbg("resume: migrated direct QUIC path in 1-RTT (%s -> %s)", res.oldAddr, res.newPC.LocalAddr())
	return res.probeRTT, true, false
}
