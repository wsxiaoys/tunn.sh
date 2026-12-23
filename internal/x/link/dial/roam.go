package dial

import (
	"context"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/netiface"
)

func (r *runner) snapshotFP() string {
	if r != nil {
		if r.snapshotFn != nil {
			return r.snapshotFn()
		}
		if r.cfg.snapshotFn != nil {
			return r.cfg.snapshotFn()
		}
		if r.cfg.NetMonitor != nil {
			return r.cfg.NetMonitor.Fingerprint()
		}
	}
	return ifaceFingerprint()
}

// handleRoamEvent consults pathController.onRoamEvent under its leaf lock and
// executes all resulting side effects (stale relay pool retirement, active
// migration, liveness ProbeNow, and upgrade kick) strictly after unlocking.
func (r *runner) handleRoamEvent(ctx context.Context, cl *resume.Client, ev roamEvent) {
	if r.cfg.onRoamHandled != nil {
		defer r.cfg.onRoamHandled()
	}
	if ev.fp == "" {
		ev.fp = r.snapshotFP()
	}
	if ev.at.IsZero() {
		ev.at = r.clockNow()
	}

	dec := r.pathCtrl.onRoamEvent(ev, roamPolicyCfg{
		migrateCooldown: r.activeMigrateCooldown(),
		upgradeCooldown: r.upgradeCooldown(),
	})

	if dec.newEpoch {
		if r.invalidateNAT64 != nil {
			r.invalidateNAT64()
		} else {
			netiface.InvalidateNAT64()
		}
		r.cancelActiveMigrate()
		if ev.fp != "" {
			r.cancelRedial()
		}
	}

	if dec.retirePool {
		// A roam can leave the cached relay pool connection half-open: an
		// OpenChannel on it does not fail fast, it blocks to the relay setup
		// timeout. Retire it now, at the roam, so ProbeNow's hedged dial (which
		// borrows the pool) opens a fresh connection instead of stalling on the
		// pre-roam one — the same defence redialWithReason already applies to
		// its own dial. activeRefs-aware: in-flight streams keep running.
		if pr, ok := r.transport.(link.StalePoolRetirer); ok {
			pr.RetireStalePool(r.clockNow())
		}
	}

	if ev.kind != "" {
		r.dbg("resume: roam action source=%s kind=%s newEpoch=%t", ev.source, ev.kind, dec.newEpoch)
	} else {
		r.dbg("resume: roam action source=%s newEpoch=%t", ev.source, dec.newEpoch)
	}
	if dec.rebindNeeded {
		r.rebindNeeded.Store(true)
	}
	if dec.tryMigrate {
		if !r.directMigrateReachable() {
			r.dbg("resume: active migrate skipped (remote addr unreachable on current network)")
			r.rebindNeeded.Store(true)
		} else {
			r.startActiveMigrate(ctx, dec.epoch)
		}
	}
	if dec.probeNow {
		if dec.kickUpgradeOnAlive {
			epoch := dec.epoch
			cl.ProbeNowWithAlive(func() {
				if r.pathCtrl.consumePendingUpgrade(epoch, r.upgradeCooldown(), r.clockNow()) {
					r.kickUpgrade()
				}
			})
		} else {
			cl.ProbeNow()
		}
	}
	if dec.kickUpgrade || dec.rearmHold {
		r.kickUpgrade()
	}
}
