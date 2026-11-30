package dial

import (
	"context"
	"os"
	"time"

	"tunn.sh/internal/resume"
)

// Background path upgrade: when a resumed session lands on the central relay
// (Fly), tunn dial keeps probing in the background for a faster direct (LAN/WAN)
// or in-room peer-relay path, and hands the live session to it with a seamless
// transport swap (resume.Client.SwapTransport) — zero disconnect, zero dropped
// bytes. The probe is speed-aware: it never switches to a path that is slower
// than the relay it is already using.
const (
	// DefaultUpgradeDelay is how long the first probe waits after landing on
	// the relay, so SSH auth and startup finish cleanly first.
	DefaultUpgradeDelay = 2 * time.Second
	// DefaultUpgradeWindow bounds one upgrade race: the LAN head start, the WAN
	// punch window and the peer-relay window together.
	DefaultUpgradeWindow = 1500 * time.Millisecond
	// DefaultUpgradeCooldown is how long the loop waits before re-probing after
	// the session was found detached (the reconnect owns recovery then).
	DefaultUpgradeCooldown = 30 * time.Second

	// PeerRelayRTTMargin: a peer relay must be within this of the live relay
	// RTT to win, so a nearby peer offloads the edge but a slow cross-ocean peer
	// never degrades a fast local edge. Both sides are 1-RTT path samples: the
	// peer-relay candidate RTT is the post-handshake preface round trip (see
	// probeQUIC), and the relay RTT is resume.Client.SampleRTT's PING/PONG.
	PeerRelayRTTMargin = 25 * time.Millisecond
	// DirectRTTMargin: a direct path wins unless it is dramatically slower,
	// protecting against bizarre asymmetric routing while never rejecting a
	// normal LAN/WAN direct link. The direct candidate RTT is likewise a 1-RTT
	// post-handshake preface sample, comparable to the relay's 1-RTT PING/PONG.
	DirectRTTMargin = 50 * time.Millisecond
)

// DefaultUpgradeBackoff is the retry schedule after a failed or rejected
// upgrade probe; the last entry repeats.
var DefaultUpgradeBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

func (r *runner) upgradeDelay() time.Duration {
	if r.cfg.UpgradeDelay > 0 {
		return r.cfg.UpgradeDelay
	}
	return DefaultUpgradeDelay
}

func (r *runner) upgradeWindow() time.Duration {
	if r.cfg.UpgradeWindow > 0 {
		return r.cfg.UpgradeWindow
	}
	return DefaultUpgradeWindow
}

func (r *runner) upgradeCooldown() time.Duration {
	if r.cfg.UpgradeCooldown > 0 {
		return r.cfg.UpgradeCooldown
	}
	return DefaultUpgradeCooldown
}

func (r *runner) upgradeBackoff(idx int) time.Duration {
	b := r.cfg.UpgradeBackoff
	if len(b) == 0 {
		b = DefaultUpgradeBackoff
	}
	if idx >= len(b) {
		return b[len(b)-1]
	}
	return b[idx]
}

// acceptUpgrade is the speed-selection policy: never switch to a path slower
// than the live relay. A direct LAN/WAN path is preferred unless it is
// dramatically slower; a peer relay is preferred only when it is at least as
// fast as the relay (within a small margin). With no relay RTT sample yet, any
// answer is accepted (a direct/peer-relay path is generally preferable).
func acceptUpgrade(kind string, candRTT, flyRTT time.Duration, haveFly bool) bool {
	if !haveFly {
		return true
	}
	switch kind {
	case "peer-relay":
		return candRTT <= flyRTT+PeerRelayRTTMargin
	default: // direct, direct-wan
		return candRTT <= flyRTT*2+DirectRTTMargin
	}
}

// startUpgrade launches the background path-upgrade loop for a resumed session
// that landed on the relay. TUNN_NO_UPGRADE disables it.
func (r *runner) startUpgrade(ctx context.Context, cl *resume.Client) {
	if os.Getenv("TUNN_NO_UPGRADE") != "" {
		return
	}
	go r.upgradeLoop(ctx, cl)
}

// upgradeLoop probes for a faster path and swaps to it. It stops once it has
// upgraded (or the session ends); while the session is detached it waits out a
// cooldown so a later fall back to the relay re-arms the probe.
func (r *runner) upgradeLoop(ctx context.Context, cl *resume.Client) {
	delay := r.upgradeDelay()
	backoff := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if r.upgraded.Load() {
			return
		}
		if !cl.Connected() {
			// Detached: the resume reconnect owns recovery. Re-arm after a
			// cooldown so a fall back to the relay is picked up later.
			delay = r.upgradeCooldown()
			continue
		}
		w, err := r.probeUpgrade(ctx)
		if err != nil || w == nil {
			backoff++
			delay = r.upgradeBackoff(backoff - 1)
			continue
		}
		flyRTT, ok := cl.LastRTT()
		if !ok {
			sctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
			flyRTT, ok = cl.SampleRTT(sctx)
			cancel()
		}
		if !acceptUpgrade(w.kind, w.rtt, flyRTT, ok) {
			r.dbg("upgrade: rejected %s (cand=%s vs relay=%s)", w.kind, w.rtt, flyRTT)
			_ = w.rw.Close()
			backoff++
			delay = r.upgradeBackoff(backoff - 1)
			continue
		}
		if err := cl.SwapTransport(ctx, newTransportConn(w.rw)); err != nil {
			r.dbg("upgrade: swap to %s failed: %v", w.kind, err)
			backoff++
			delay = r.upgradeBackoff(backoff - 1)
			continue
		}
		r.upgraded.Store(true)
		r.dbg("upgraded relay → %s (cand=%s vs fly=%s)", w.kind, w.rtt, flyRTT)
		// The swap has landed, so the live path really is w.kind now.
		r.reportRoute(w)
		// Keep the loop alive but idle: redial clears the upgraded flag if the
		// session later falls back to the relay, so the probe re-arms then.
		backoff = 0
		delay = r.upgradeCooldown()
	}
}

// probeUpgrade runs one upgrade race: a fresh punch (so the candidate probes
// carry a current token) and a direct + peer-relay race with no central-relay
// fallback, bounded by the upgrade window. It holds raceMu so it never shares
// the reconnect race's one-shot state.
func (r *runner) probeUpgrade(ctx context.Context) (*winner, error) {
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	r.token = newToken()
	r.resetRace()
	p, err := r.learn(ctx)
	if err != nil {
		if len(r.lastPeer.cands) == 0 {
			return nil, err
		}
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.hostPub != nil {
		r.tlsx = pinTLS(p.hostPub)
	}
	rctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
	defer cancel()
	return r.raceMode(rctx, p, false)
}
