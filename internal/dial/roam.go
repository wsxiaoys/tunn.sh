package dial

import (
	"context"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/resume"
)

type roamSource string

const (
	roamSourceNetmon roamSource = "netmon"
	roamSourceProbe  roamSource = "probe"
)

// roamEvent normalises both network-change sources (netmon.Subscribe and the
// caller's Probe channel) into one shape for the fingerprint-driven roam
// controller.
type roamEvent struct {
	source roamSource
	kind   netmon.Reason
	fp     string
	at     time.Time
}

// roamController owns the per-runner roam identity and coalescing state. It is
// driven strictly from the single probeOnNetworkChange goroutine.
type roamController struct {
	haveFP           bool
	lastFP           string
	lastActionAt     time.Time
	lastActionSource roamSource
	lastActionEpoch  uint64
}

// init seeds the baseline fingerprint once when probeOnNetworkChange starts,
// mirroring netmon.Watcher.loop's initial snapshot so a same-network Probe or
// ReasonWake is not misclassified as a roam.
func (c *roamController) init(fp string) {
	if c.haveFP {
		return
	}
	c.lastFP = fp
	c.haveFP = true
}

func (r *runner) snapshotFP() string {
	if r != nil {
		if r.snapshotFn != nil {
			return r.snapshotFn()
		}
		if r.cfg.snapshotFn != nil {
			return r.cfg.snapshotFn()
		}
	}
	return netmon.Fingerprint()
}

// handleRoamEvent applies the two-phase fingerprint-driven roam decision:
//
// Phase 1 (epoch and invalidation, idempotent): if the event's fingerprint
// differs from the last observed fingerprint (or no fingerprint has been
// observed yet), store it, bump r.roamEpoch, and run the full invalidation
// unconditionally (reset hedge hold, clear direct-degraded state, retire stale
// relay pool) regardless of which source arrived first. If the fingerprint is
// unchanged, do not bump and do not invalidate.
//
// Phase 2 (one action per epoch): a newly bumped epoch skips
// inActiveMigrateCooldown and executes the recovery action for the current path
// tier. An unchanged-fingerprint event from the OTHER source within
// activeChangeCoalesceWindow of the previous action's completion is dropped
// symmetrically (no ReasonIface exemption). An unchanged-fingerprint event from
// the same source, or from the other source outside the coalesce window, keeps
// the non-roam behaviour (honours inActiveMigrateCooldown and direct holds).
func (r *runner) handleRoamEvent(ctx context.Context, cl *resume.Client, ev roamEvent) {
	if r.cfg.onRoamHandled != nil {
		defer r.cfg.onRoamHandled()
	}
	if ev.fp == "" {
		ev.fp = r.snapshotFP()
	}

	newEpoch := !r.roam.haveFP || ev.fp != r.roam.lastFP
	var epoch uint64
	if newEpoch {
		r.roam.haveFP = true
		r.roam.lastFP = ev.fp
		epoch = r.roamEpoch.Add(1)
		r.resetHedgeHoldOnRoam()
		r.clearDirectDegraded()
		// A roam can leave the cached relay pool connection half-open: an
		// OpenChannel on it does not fail fast, it blocks to the relay setup
		// timeout. Retire it now, at the roam, so ProbeNow's hedged dial (which
		// borrows the pool) opens a fresh connection instead of stalling on the
		// pre-roam one — the same defence redialWithReason already applies to
		// its own dial. activeRefs-aware: in-flight streams keep running.
		if pr, ok := r.transport.(stalePoolRetirer); ok {
			pr.RetireStalePool(r.clockNow())
		}
	} else {
		epoch = r.roamEpoch.Load()
		if r.roam.lastActionSource != "" && ev.source != r.roam.lastActionSource {
			if d := ev.at.Sub(r.roam.lastActionAt); d >= 0 && d < activeChangeCoalesceWindow {
				r.dbg("resume: coalesced duplicate %s trigger (%.1fms after %s)",
					ev.source, float64(d)/float64(time.Millisecond), r.roam.lastActionSource)
				return
			}
		}
	}

	r.dbg("resume: roam action source=%s kind=%s newEpoch=%t", ev.source, ev.kind, newEpoch)
	r.runRoamAction(ctx, cl, newEpoch)
	r.roam.lastActionAt = r.clockNow()
	r.roam.lastActionSource = ev.source
	r.roam.lastActionEpoch = epoch
}

func (r *runner) runRoamAction(ctx context.Context, cl *resume.Client, newEpoch bool) {
	if r.currentTier() != pathDirect {
		r.rebindNeeded.Store(true)
		cl.ProbeNow()
		if r.directHoldRemaining(r.upgradeCooldown()) <= 0 {
			r.kickUpgrade()
		}
		return
	}
	if !newEpoch && r.inActiveMigrateCooldown() {
		r.dbg("resume: active migrate skipped (cooldown)")
		cl.ProbeNow()
		return
	}
	if r.tryActiveMigrate(ctx) {
		cl.ProbeNow()
		return
	}
	r.rebindNeeded.Store(true)
	cl.ProbeNow()
}
