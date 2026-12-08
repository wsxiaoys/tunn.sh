package dial

import (
	"context"
	"crypto/tls"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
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
	return r.resumeMode && env.Bool("TUNN_UPGRADE", true) && env.Bool("TUNN_RELAY_FIRST", true)
}

func (r *runner) carryoverTimeout() time.Duration {
	if r.cfg.CarryoverTimeout > 0 {
		return r.cfg.CarryoverTimeout
	}
	return DefaultCarryoverTimeout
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
	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()
	// directCtx is bounded by the carryover budget but derives from the session
	// ctx, so a session exit (e.g. `ssh host true`) cancels it and closes any
	// late winner. It is deliberately not a child of raceCtx: a relay/peer-relay
	// win must leave the direct attempt running.
	directCtx, cancelDirect := context.WithTimeout(ctx, r.carryoverTimeout())
	// handoff records that the direct track outlives this race (a relay or
	// peer-relay win), so its budget must NOT be canceled here; every other path
	// releases it.
	handoff := false
	defer func() {
		if !handoff {
			cancelDirect()
		}
	}()

	// Clear the relay fallback's error so this race's "no path" report only ever
	// reflects its own relay attempt.
	r.recordRelayErr(nil)

	// Snapshot the per-race material once, so a later reconnect mutation of
	// r.token / r.tlsx cannot race a probe goroutine still winding down.
	token := r.token
	tlsx := r.tlsx

	lan := lanHostCandidates(p.cands)
	lanLocal := hasLocalLan(netiface.List(), lan)
	wanDirect := wanDirectCandidates(p.cands)
	wanPunch := wanPunchCandidates(p.cands)
	wanUsable := p.wan && len(wanPunch) > 0
	wantWan := wanUsable || len(wanDirect) > 0

	ch := make(chan *winner, 8)
	carry := make(chan *winner, 1)
	directDone := make(chan struct{})
	var (
		directWG  sync.WaitGroup
		carrySent atomic.Bool
	)
	if !wantWan {
		// No WAN path is possible: there is nothing to carry over, so a closed
		// carry tells pipeResume to use the upgrade loop's own schedule.
		close(carry)
		close(directDone)
	}
	cnt := newCounter()
	seq := r.raceSeq.Load()

	for _, c := range orderCandidates(lan) {
		r.launchProbeOpts(raceCtx, c, "direct", ch, token, tlsx, lanDialTimeout, false, cnt, seq)
	}

	// Launch public-unicast host candidates (global IPv6 / public IPv4) and
	// IPv6 srflx immediately alongside LAN probes under directCtx, without
	// waiting on lanLocal head start or IPv4 NAT gates.
	if len(wanDirect) > 0 {
		r.launchSpray(directCtx, wanDirect, token, r.wanWindow())
		directWG.Add(1)
		go func() {
			defer directWG.Done()
			r.directTrack(directCtx, wanDirect, token, tlsx, seq, ch, carry, &carrySent)
		}()
	}

	// Track C's signaling is fired immediately — before the LAN head start and
	// without waiting out the WAN window — so the in-room peer relay's budget is
	// the full peerRelayWindow (PRD #351 §3B). Snapshot the caller's candidates
	// here, on the race goroutine, so the signaling never reads runner state a
	// later reconnect might mutate. The answer is consumed by the peer-relay
	// stage below, which gates Track A.
	peerRelay := r.peerRelayEnabled()
	var prCh chan peerRelayResp
	if peerRelay {
		prCh = make(chan peerRelayResp, 1)
		go r.signalPeerRelay(raceCtx, prCh, r.callerCandidates(r.srflx, r.srflx6))
	}

	if wantWan {
		// Hold one count until the escalation goroutine has either launched
		// trackB (wanPunch) or exited without launching it, so directDone and
		// carry close strictly after every active direct track finishes.
		directWG.Add(1)
		go func() {
			directWG.Wait()
			close(directDone)
			close(carry)
		}()
	}

	go func() {
		if wantWan {
			defer directWG.Done()
		}
		// Give the LAN candidates a head start only when one is on the caller's
		// own link; a LAN win here returns without ever touching the relay.
		if lanLocal {
			if !sleepCtx(raceCtx, r.headStart()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		// trackB launches the IPv4 WAN punch + direct-wan probes under directCtx.
		trackB := func() {
			if !wanUsable {
				return
			}
			r.launchSpray(directCtx, wanPunch, token, r.wanWindow())
			directWG.Add(1)
			go func() {
				defer directWG.Done()
				r.directTrack(directCtx, wanPunch, token, tlsx, seq, ch, carry, &carrySent)
			}()
		}
		if !peerRelay {
			// Peer relay disabled: the central relay starts at once, exactly as
			// before Relay-First had a peer-relay track.
			r.startRelay(raceCtx, ch, cnt, seq)
			trackB()
			return
		}
		// Track C: resolve the in-room peer-relay signaling first.
		offers, deadline, ok := r.resolvePeerRelay(raceCtx, prCh)
		if !ok {
			if raceCtx.Err() != nil || r.chosen.Load() != nil {
				return
			}
			// No relay offered: start the central relay at once, exactly as
			// before (this keeps TestRelayFirstInstantRelay's <100 ms property),
			// then run the WAN direct track.
			r.startRelay(raceCtx, ch, cnt, seq)
			trackB()
			return
		}
		// A relay IS offered: run the WAN direct track concurrently with the
		// peer relay, dial the relays, and hold the window before starting the
		// central relay so a working peer relay wins the initial race
		// deterministically instead of racing an already-connected relay.
		trackB()
		r.dialPeerRelays(raceCtx, offers, ch, cnt, seq)
		r.holdPeerRelay(raceCtx, deadline)
		if raceCtx.Err() != nil || r.chosen.Load() != nil {
			// A peer relay (or the direct track) already won; Track A never
			// starts, so the central relay's data plane stays untouched.
			return
		}
		r.startRelay(raceCtx, ch, cnt, seq)
	}()

	select {
	case w := <-ch:
		r.chosen.Store(w)
		r.reportRoute(w)
		r.abortLosers(w)
		if (w.kind == "relay" || w.kind == "peer-relay") && wantWan {
			// Keep the in-flight direct track alive for the carryover swap: a
			// peer relay can be upgraded straight to a settled direct-wan path
			// without waiting out the upgrade loop, exactly like the relay.
			handoff = true
			return w, carry, nil
		}
		return w, nil, nil
	case <-cnt.done:
		// All LAN + relay attempts finished without winning. If Track B
		// (direct-wan) is still running, wait for it to either win on ch or
		// finish on directDone before declaring no path.
		select {
		case w := <-ch:
			r.chosen.Store(w)
			r.reportRoute(w)
			r.abortLosers(w)
			if (w.kind == "relay" || w.kind == "peer-relay") && wantWan {
				handoff = true
				return w, carry, nil
			}
			return w, nil, nil
		case <-directDone:
			select {
			case w := <-ch:
				r.chosen.Store(w)
				r.reportRoute(w)
				r.abortLosers(w)
				return w, nil, nil
			default:
			}
		case <-ctx.Done():
			r.abortLosers(nil)
			return nil, nil, ctx.Err()
		}
		r.abortLosers(nil)
		if rerr := r.relayFailure(); rerr != nil {
			return nil, nil, rerr
		}
		return nil, nil, fmt.Errorf("tunn.sh: no path to %s (no candidate answered and the relay failed)", r.cfg.Target)
	case <-ctx.Done():
		r.abortLosers(nil)
		return nil, nil, ctx.Err()
	}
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
func (r *runner) directTrack(ctx context.Context, cands []proto.Candidate, token string, tlsx *tls.Config, seq uint64, ch, carry chan<- *winner, carrySent *atomic.Bool) {
	cands = orderCandidates(cands)
	if len(cands) == 0 {
		return
	}
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan *winner, len(cands))
	for _, c := range cands {
		go func(c proto.Candidate) {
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
		}(c)
	}
	var first *winner
	for i := 0; i < len(cands); i++ {
		w := <-res
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.rw.Close()
	}
	if first == nil {
		return
	}
	// A later race may have reset the shared state (the session reconnected
	// while this track was still dialing), or this race was already aborted
	// without a winner: refuse to claim r.chosen or publish a carryover winner.
	r.mu.Lock()
	cur := r.chosen.Load()
	if r.raceSeq.Load() != seq || (r.aborted && cur == nil) {
		r.mu.Unlock()
		_ = first.rw.Close()
		return
	}
	won := r.chosen.CompareAndSwap(nil, first)
	if !won {
		cur = r.chosen.Load()
	}
	r.mu.Unlock()
	if won {
		if ctx.Err() != nil {
			_ = first.rw.Close()
			return
		}
		// The direct path won the session race before the relay settled.
		select {
		case ch <- first:
		case <-ctx.Done():
			_ = first.rw.Close()
		}
		return
	}
	// Only relay / peer-relay wins consume carry; a direct LAN win or ended
	// ctx means nobody reads carry, so close first.rw instead of leaking it.
	if cur != nil && cur.kind != "relay" && cur.kind != "peer-relay" || ctx.Err() != nil {
		_ = first.rw.Close()
		return
	}
	// The relay (or a peer-relay) already won: publish the settled winner so the
	// live session can be handed over to it (at most one winner across tracks).
	if carrySent != nil && !carrySent.CompareAndSwap(false, true) {
		_ = first.rw.Close()
		return
	}
	select {
	case carry <- first:
	case <-ctx.Done():
		_ = first.rw.Close()
	}
}
