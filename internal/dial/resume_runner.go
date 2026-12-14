package dial

import (
	"context"
	"errors"
	"net"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/resume"
)

// activeChangeCoalesceWindow bounds how long an unchanged-fingerprint trigger
// from the OTHER source is dropped after an action completes.
//
// Invariant: one fingerprint change is one roam epoch, and an epoch is
// invalidation-plus-one-action, whatever the arrival order of netmon and the
// caller's Probe channel. When the second signal for the same roam arrives with
// the same fingerprint, Phase 1 is a no-op and Phase 2 drops it symmetrically
// within this window (measured from when the previous handling finished, so a
// slow tryActiveMigrate does not let the queued paired signal slip past).
// netmon's own OS-event debounce is 20 ms, so 150 ms covers the pair without
// swallowing a genuinely later same-network trigger.
const activeChangeCoalesceWindow = 150 * time.Millisecond

// probeOnNetworkChange watches for a userspace network change or a wake from
// sleep (internal/netmon), as well as explicit caller-triggered Probe signals
// (mobile foreground wake / OS connectivity callbacks), normalising both
// sources into roamEvents for r.handleRoamEvent.
func (r *runner) probeOnNetworkChange(ctx context.Context, cl *resume.Client) {
	r.roam.init(r.snapshotFP())
	subscribe := r.cfg.Subscribe
	if subscribe == nil {
		subscribe = netmon.Subscribe
	}
	changes, unsub := subscribe(ctx)
	if unsub != nil {
		defer unsub()
	}
	probe := r.cfg.Probe
	for {
		select {
		case <-ctx.Done():
			return
		case c, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			r.handleRoamEvent(ctx, cl, roamEvent{
				source: roamSourceNetmon,
				kind:   c.Reason,
				fp:     c.Fingerprint,
				at:     r.clockNow(),
			})
		case _, ok := <-probe:
			if !ok {
				probe = nil
				continue
			}
			r.handleRoamEvent(ctx, cl, roamEvent{
				source: roamSourceProbe,
				at:     r.clockNow(),
			})
		}
	}
}

// ensureDetachTime returns the cutoff timestamp for the current detached
// reconnect cycle, latching time.Now() once if OnTransport(false) has not
// already recorded it (e.g. direct redial calls in unit tests).
func (r *runner) ensureDetachTime() time.Time {
	if ns := r.detachAt.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	now := time.Now()
	if r.detachAt.CompareAndSwap(0, now.UnixNano()) {
		return now
	}
	return time.Unix(0, r.detachAt.Load())
}

// redial acquires a fresh transport for a resume reconnect: always rebinding
// the UDP socket (cheap, and ensures recovery even when a network switch was
// missed by netmon/Probe), retiring this target's stale pooled relay connection
// (created before this detach cycle, without cancelling in-flight dials or
// touching other pool keys), then a new punch (so the node issues a new
// one-time token and current candidates) and a fresh race.
func (r *runner) redial(ctx context.Context) (net.Conn, error) {
	return r.redialWithReason(ctx, nil)
}

func (r *runner) redialWithReason(ctx context.Context, dropErr error) (net.Conn, error) {
	r.cancelUpgradeProbe()
	if dropErr != nil {
		r.dbg("resume: transport dropped (%v); reconnecting", dropErr)
	} else {
		r.dbg("resume: transport dropped; reconnecting")
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	r.clearActiveDirect()
	r.rebindNeeded.Store(false)
	r.rebind(ctx)
	if pr, ok := r.transport.(stalePoolRetirer); ok {
		pr.RetireStalePool(r.ensureDetachTime())
	}
	r.token = newToken()
	r.earlyW = nil
	r.curRun.Store(nil)
	r.parkedRoute.Store(nil)
	defer r.clearPendingPunch()
	p, err := r.learn(ctx)
	if err != nil {
		// A failed re-punch (a transient relay outage, or the caller having been
		// revoked) must not strand an established session retrying the relay:
		// fall back to the candidates already learned, so the reattach can still
		// be attempted — and a revoked session learns INVALID_SESSION from the
		// node instead of hanging until the grace window.
		if len(r.lastPeer.cands) == 0 {
			return nil, err
		}
		r.dbg("resume: punch failed (%v); retrying known candidates", err)
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.token != "" {
		r.token = p.token
	}
	if p.hostPub != nil {
		r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
	}
	// A peer-cache hit may have reestablished the direct link from the node's
	// PunchPing before the relay's PunchResp; use it and skip the race.
	if w := r.takeEarlyWinner(); w != nil {
		r.dbg("resume: reattached over %s (early punch)", w.kind)
		r.parkRoute(w)
		r.setPathTier(tierForKind(w.kind))
		r.setActiveDirect(w)
		if tierForKind(w.kind) == pathDirect {
			r.clearDirectDegraded()
		}
		r.kickUpgrade()
		r.guardEarly0RTT(ctx, w)
		return newTransportConn(w.rw), nil
	}
	if r.transportDead() {
		r.dbg("resume: UDP transport died during learn; rebinding before race")
		r.rebind(ctx)
	}
	w, err := r.raceRedial(ctx, p)
	if err != nil {
		r.rebindNeeded.Store(true)
		return nil, err
	}
	r.dbg("resume: reattached over %s", w.kind)
	// Record the path the reconnect landed on and wake the upgrade loop at
	// once: a fall back to the relay (or peer-relay) re-arms the probe without
	// waiting out the loop's current backoff, and landing on direct idles it.
	r.setPathTier(tierForKind(w.kind))
	r.setActiveDirect(w)
	if tierForKind(w.kind) == pathDirect {
		r.clearDirectDegraded()
	}
	r.kickUpgrade()
	return newTransportConn(w.rw), nil
}

// hedgeDial opens a fresh central-relay transport for ProbeNow's speculative
// hedged dial without touching the live UDP socket, active direct link, pooled
// relay connections, or runner route state. The returned commit closure updates
// runner tier/route state and kicks the upgrade loop only once the resume
// engine has actually installed the hedged transport.
func (r *runner) hedgeDial(ctx context.Context) (net.Conn, func(), error) {
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if start := r.cfg.startRelayFn; start != nil {
		ch := make(chan *winner, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			start(ctx, ch)
		}()
		var w *winner
		select {
		case w = <-ch:
		case <-done:
			select {
			case w = <-ch:
			default:
				return nil, nil, errors.New("relay unavailable")
			}
		case <-ctx.Done():
			go func() {
				<-done
				select {
				case stale := <-ch:
					if stale != nil && stale.rw != nil {
						_ = stale.rw.Close()
					}
				default:
				}
			}()
			return nil, nil, ctx.Err()
		}
		if w == nil || w.rw == nil {
			return nil, nil, errors.New("relay unavailable")
		}
		if ctx.Err() != nil {
			_ = w.rw.Close()
			return nil, nil, ctx.Err()
		}
		commit := func() {
			r.commitHedgeFallback(w)
		}
		return newTransportConn(w.rw), commit, nil
	}
	if r.transport == nil {
		return nil, nil, errors.New("no relay transport")
	}
	if rt, ok := r.transport.(resumeFallbackTransport); ok {
		rt.SetResumeFallback(r.resumeMode)
	}
	// Dial on a detached context so cancelling ctx after hedgeDial returns
	// cannot kill an ssh -W child process that the session is actively using;
	// forward ctx cancellation only while DialRelay is in flight, and cancel
	// dctx when the returned conn is closed.
	dctx, dcancel := context.WithCancel(context.Background())
	dialDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			dcancel()
		case <-dialDone:
		}
	}()
	rw, err := r.transport.DialRelay(dctx)
	close(dialDone)
	<-watchDone
	if err != nil {
		dcancel()
		return nil, nil, err
	}
	if dctx.Err() != nil {
		_ = rw.Close()
		dcancel()
		return nil, nil, ctx.Err()
	}
	w := &winner{kind: "relay", rw: rw}
	commit := func() {
		r.commitHedgeFallback(w)
	}
	return &cancelOnCloseConn{Conn: newTransportConn(rw), cancel: dcancel}, commit, nil
}

func (r *runner) commitHedgeFallback(w *winner) {
	wasDirect := r.currentTier() == pathDirect
	var directSince time.Time
	if ns := r.lastDirectChange.Load(); ns != 0 {
		directSince = time.Unix(0, ns)
	}
	r.setPathTier(pathRelay)
	r.clearActiveDirect()
	r.rebindNeeded.Store(true)
	r.reportRoute(w)
	if wasDirect {
		if hold := r.recordHedgeFallback(directSince); hold > 0 {
			r.dbg("resume: hedged reattach over %s (holding direct upgrade for %s)", w.kind, hold)
			return
		}
	}
	r.dbg("resume: hedged reattach over %s", w.kind)
	r.kickUpgrade()
}

type cancelOnCloseConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *cancelOnCloseConn) Close() error {
	err := c.Conn.Close()
	c.cancel()
	return err
}

// takeEarlyWinner returns and clears any winner learnPeer established from the
// local peer cache, recording it as the chosen path on a fresh raceRun.
func (r *runner) takeEarlyWinner() *winner {
	w := r.earlyW
	r.earlyW = nil
	if w != nil {
		run := r.newRace()
		run.chosen.Store(w)
	}
	return w
}
