package dial

import (
	"context"
	"crypto/tls"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/link"
)

// DefaultCarryoverTimeout bounds how long the relay-first race keeps the
// in-flight direct-wan attempt alive for the seamless carryover upgrade. It is
// generous enough for a slow WAN punch to settle after the relay has already
// carried the session's first bytes, and short enough that a path that never
// punches stops consuming a punch/probe budget quickly; when it elapses with no
// winner the background upgrade loop takes over on its own schedule.
const DefaultCarryoverTimeout = 2 * time.Second

// DefaultCarryoverSwapDelay is how long carryoverSwap waits after the relay
// session is Ready() before calling SwapTransport. Waiting 1.5s lets the
// initial SSH key exchange and auth finish uninterrupted on the relay (instead
// of freezing mid-auth), while staying well under the node's 5s
// directPrefaceTimeout and ahead of upgradeLoop's 2s DefaultUpgradeDelay.
const DefaultCarryoverSwapDelay = 1500 * time.Millisecond

func (r *runner) carryoverSwapDelay() time.Duration {
	if r.cfg.CarryoverSwapDelay < 0 {
		return 0
	}
	if r.cfg.CarryoverSwapDelay > 0 {
		return r.cfg.CarryoverSwapDelay
	}
	return DefaultCarryoverSwapDelay
}

// relayFirstEnabled reports whether the Relay-First race replaces the sequential
// LAN → WAN → peer-relay → relay escalation. It needs the resume engine (a
// session that can be handed to a later direct path with SwapTransport) and is
// disabled by TUNN_UPGRADE=false (no background upgrade) or
// TUNN_RELAY_FIRST=false (opt back into the sequential race).
func (r *runner) relayFirstEnabled() bool {
	return r.resumeMode && !r.cfg.DisableUpgrade && !r.cfg.DisableRelayFirst
}

func (r *runner) carryoverTimeout() time.Duration {
	if r.cfg.CarryoverTimeout > 0 {
		return r.cfg.CarryoverTimeout
	}
	return DefaultCarryoverTimeout
}

// directTracker coordinates the in-flight direct-wan carryover tracks in a
// Relay-First race. Its ctx derives from the session ctx (not raceCtx) and is
// bounded by carryoverTimeout, so a relay/peer-relay win can leave direct
// probes running while a session exit still cancels them. done and carry close
// strictly after every active direct track has finished.
type directTracker struct {
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	active    int
	closed    bool
	done      chan struct{}
	carry     chan *winner
	carrySent atomic.Bool
	onDone    func()
}

func newDirectTracker(parent context.Context, timeout time.Duration, wantCarry bool) *directTracker {
	dctx, cancel := context.WithTimeout(parent, timeout)
	dt := &directTracker{
		ctx:    dctx,
		cancel: cancel,
		done:   make(chan struct{}),
		carry:  make(chan *winner, 1),
	}
	if !wantCarry {
		// Neither a static WAN path nor a reverse-punch prflx path is possible:
		// there is nothing to carry over, so a closed carry tells pipeResume to
		// use the upgrade loop's own schedule.
		dt.closed = true
		close(dt.carry)
		close(dt.done)
	}
	return dt
}

// setOnDone registers a callback to run once all direct tracks finish (or
// immediately if they have already finished). Called only when a relay or
// peer-relay win hands carryover off to carryoverSwap.
func (d *directTracker) setOnDone(fn func()) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		fn()
		return
	}
	d.onDone = fn
	d.mu.Unlock()
}

func (d *directTracker) tryAdd() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	d.active++
	return true
}

func (d *directTracker) finish() {
	var onDone func()
	d.mu.Lock()
	d.active--
	if d.active == 0 && !d.closed {
		d.closed = true
		onDone = d.onDone
		d.onDone = nil
		close(d.done)
		close(d.carry)
	}
	d.mu.Unlock()
	if onDone != nil {
		onDone()
	}
}

// relayFirstRace is the Relay-First variant of raceMode. After the LAN head
// start it races three concurrent tracks: the WAN punch + direct-wan probes
// under a separate directCtx (Track B), the in-room peer relay (Track C), and —
// gated on Track C resolving — the central relay (Track A). The first path to
// settle wins the session; when that is the central relay or the peer relay,
// the in-flight direct attempt keeps running and its settled winner is delivered
// on the returned carry channel so pipeResume can hand the live session over
// with a seamless SwapTransport.
//
// Track C is what makes the in-room relay the initial rung, not only a
// background upgrade (PRD #351): its signaling is fired immediately so the peer
// relay's budget is the full peerRelayWindow, and the central relay does NOT
// start until Track C resolves. A room that offers no relay resolves at once and
// starts the central relay exactly as before — before the WAN direct track, so
// the relay still wins that ordering (TestRelayFirstCarryover) and the instant
// relay property holds (TestRelayFirstInstantRelay). A room that offers one runs
// the WAN direct track concurrently, gets the window to connect, and a peer win
// returns the winner with the central relay never started.
//
// A direct (LAN or WAN) win cancels the relay and the direct budget and returns
// exactly like the sequential race — no carry. A central-relay or peer-relay
// win returns that winner and a non-nil carry channel (already closed when the
// node cannot be punched); every other attempt except the in-flight direct track
// is torn down.
func (r *runner) relayFirstRace(ctx context.Context, p peer) (*winner, <-chan *winner, error) {
	r.carryoverEpoch.Store(r.pathCtrl.currentRoamEpoch())
	r.carryoverEpochSet.Store(true)
	return r.runRace(ctx, p, raceOpts{
		allowRelay:     true,
		allowPeerRelay: true,
		relayFirst:     true,
	})
}

// escalateRelayFirst runs the post-LAN escalation for a Relay-First race:
// Track C (in-room peer relay) gates Track A (central relay), while Track B
// (IPv4 WAN punch + direct-wan probes under dt.ctx) runs concurrently with
// whichever relay track starts.
func (r *runner) escalateRelayFirst(
	raceCtx context.Context,
	dt *directTracker,
	wanUsable bool,
	wanPunch []link.Candidate,
	launched *launchedSet,
	peerRelay bool,
	prCh <-chan peerRelayResp,
	ch chan<- *winner,
	token string,
	tlsx *tls.Config,
	cnt *counter,
	run *raceRun,
) {
	trackB := func() {
		if !wanUsable {
			return
		}
		fresh := launched.filter(orderCandidates(wanPunch))
		r.spray(dt.ctx, wanPunch, token, r.wanWindow())
		if len(fresh) == 0 || !dt.tryAdd() {
			return
		}
		go func() {
			defer dt.finish()
			if r.directTrack(dt.ctx, fresh, token, tlsx, run, ch, dt.carry, &dt.carrySent) {
				dt.cancel()
			}
		}()
	}
	if !peerRelay {
		// Peer relay disabled: the central relay starts at once, exactly as
		// before Relay-First had a peer-relay track.
		r.startRelay(raceCtx, ch, cnt, run)
		trackB()
		return
	}
	// Track C: resolve the in-room peer-relay signaling first.
	offers, deadline, ok := r.resolvePeerRelay(raceCtx, prCh, nil, run)
	if !ok {
		if raceCtx.Err() != nil || run.chosen.Load() != nil {
			return
		}
		// No relay offered: start the central relay at once, exactly as before
		// (this keeps TestRelayFirstInstantRelay's <100 ms property), then run
		// the WAN direct track.
		r.startRelay(raceCtx, ch, cnt, run)
		trackB()
		return
	}
	// A relay IS offered: run the WAN direct track concurrently with the peer
	// relay, dial the relays, and hold the window before starting the central
	// relay so a working peer relay wins the initial race deterministically
	// instead of racing an already-connected relay.
	trackB()
	r.dialPeerRelays(raceCtx, offers, ch, cnt, run)
	r.holdPeerRelay(raceCtx, deadline)
	if raceCtx.Err() != nil || run.chosen.Load() != nil {
		// A peer relay (or the direct track) already won; Track A never starts,
		// so the central relay's data plane stays untouched.
		return
	}
	r.startRelay(raceCtx, ch, cnt, run)
}

// directTrack races the WAN punch probes against the node's srflx candidates.
// The first candidate whose 1-RTT dial settles wins; the rest are canceled.
// When it settles before any other path it claims the session race on ch
// (exactly like a sequential-race direct win); otherwise — the relay already
// won — the winner is published on carry for the carryover swap.
//
// Because Track A (the relay) already carries the session's first byte,
// directTrack deliberately dials 1-RTT (allow0RTT=false): every winner has a
// completed QUIC handshake and a real 1-RTT sample for acceptUpgrade, avoiding
// 0-RTT false-win swaps and rejected-0-RTT stalls. It also never touches
// the race counter because it may outlive relayFirstRace after a relay win.
func (r *runner) directTrack(ctx context.Context, cands []link.Candidate, token string, tlsx *tls.Config, run *raceRun, ch, carry chan<- *winner, carrySent *atomic.Bool) bool {
	cands = orderCandidates(cands)
	if len(cands) == 0 {
		return false
	}
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan *winner, len(cands))
	dialOne := func(c link.Candidate) {
		// tctx carries a per-attempt timeout, so one unreachable candidate
		// cannot stall the track past its own dial budget.
		actx, acancel := context.WithTimeout(tctx, candidateDialTimeout)
		defer acancel()
		w, err := r.dialWinner(actx, c, "direct-wan", token, tlsx, nil, false)
		if err != nil {
			r.dbg("probe direct-wan %s: %v", c.Host, err)
			res <- nil
			return
		}
		res <- w
	}

	launchHappyEyeballs(tctx, cands, nil, func(c link.Candidate, done func()) {
		go func() {
			if done != nil {
				defer done()
			}
			dialOne(c)
		}()
	}, func(v4 []link.Candidate) {
		for range v4 {
			res <- nil
		}
	})

	var first, lossyFirst *winner
	for i := 0; i < len(cands); i++ {
		w := <-res
		if w == nil {
			continue
		}
		if w.handshakeLost == 0 && first == nil {
			first = w
			if lossyFirst != nil {
				lossyFirst.close()
				lossyFirst = nil
			}
			cancel() // stop the remaining candidates once a clean one wins
			continue
		}
		if first == nil && lossyFirst == nil {
			lossyFirst = w
			continue
		}
		w.close()
	}
	if first == nil {
		first = lossyFirst
	}
	if first == nil {
		return false
	}
	return r.deliverDirectWinner(ctx, first, run, ch, carry, carrySent)
}

// deliverDirectWinner claims the session race on ch for a settled direct
// winner or, when a relay or peer-relay already won, publishes it on carry for
// the carryover swap. Any losing, late, or superseded winner is closed. It
// returns true only when THIS call actually placed the winner on carry, so the
// caller can cancel the carryover tracker at the exact moment the winner is
// buffered — never from a losing or empty sibling track, whose premature cancel
// could make a winner lose its send to a ready ctx.Done and close carry empty.
func (r *runner) deliverDirectWinner(ctx context.Context, first *winner, run *raceRun, ch, carry chan<- *winner, carrySent *atomic.Bool) bool {
	// If this race was already aborted without a winner, or superseded by a
	// later race (e.g. after a session reconnect), refuse to claim run.chosen
	// or publish a carryover winner onto the session-long carry channel.
	run.mu.Lock()
	cur := run.chosen.Load()
	if r.curRun.Load() != run || (run.aborted && cur == nil) {
		run.mu.Unlock()
		first.close()
		return false
	}
	if first.handshakeLost > 0 && cur == nil {
		if run.lossyNotify != nil && run.lossyFallback == nil && ctx.Err() == nil {
			run.lossyFallback = first
			run.mu.Unlock()
			select {
			case run.lossyNotify <- struct{}{}:
			default:
			}
			return false
		}
		run.mu.Unlock()
		first.close()
		return false
	}
	var won bool
	if ctx.Err() == nil {
		won = run.chosen.CompareAndSwap(nil, first)
		if won {
			select {
			case ch <- first:
			default:
			}
		} else {
			cur = run.chosen.Load()
		}
	}
	run.mu.Unlock()
	if won {
		return false
	}
	// Only relay / peer-relay wins consume carry; a direct LAN win or ended
	// ctx means nobody reads carry, so close first.rw instead of leaking it.
	if cur != nil && cur.kind != "relay" && cur.kind != "peer-relay" || ctx.Err() != nil {
		first.close()
		return false
	}
	// Do not burn carrySent on a direct-wan candidate that already suffered
	// handshake packet loss: a clean sibling track under dt may still finish.
	if first.handshakeLost > 0 {
		r.dbg("carryover: dropped %s winner (handshakeLost=%d)", first.kind, first.handshakeLost)
		first.close()
		return false
	}
	// The relay (or a peer-relay) already won: publish the settled winner so the
	// live session can be handed over to it (at most one winner across tracks).
	// The CAS-winner is the sole sender, so it alone may signal the tracker
	// (via the returned true) once the winner is buffered.
	if carrySent != nil && !carrySent.CompareAndSwap(false, true) {
		_ = first.rw.Close()
		return false
	}
	if qp, ok := first.rw.(*quicPipe); ok {
		qp.ownBundle(run.carryBundle.retain())
	}
	select {
	case carry <- first:
		return true
	case <-ctx.Done():
		_ = first.rw.Close()
		return false
	}
}
