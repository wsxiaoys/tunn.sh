package dial

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/resume"
)

// probeOnNetworkChange watches for a userspace network change or a wake from
// sleep (internal/netmon) and asks the live resume transport to prove liveness
// at once, so a Wi-Fi↔5G roam or a laptop wake redials within the probe window
// instead of waiting out the full resume DeadTimeout. A probe on a healthy
// transport costs one round trip and changes nothing.
func (r *runner) probeOnNetworkChange(ctx context.Context, cl *resume.Client) {
	changes, unsub := netmon.Subscribe(ctx)
	if unsub != nil {
		defer unsub()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			cl.ProbeNow()
		}
	}
}

// linkPollInterval is how often watchLink samples the resume transport's state.
// It is the UI's notification cadence, not a protocol timer: the resume engine
// owns the ping/dead/grace timing, and this only turns a state change into a
// callback within half a second.
const linkPollInterval = 500 * time.Millisecond

// watchLink reports the resume transport's link state through Config.OnLink.
// The first report is always up — it runs after Ready(), so a caller never sees
// a spurious "down" while the session is still being established — and after
// that only transitions are delivered, so a caller can drive a level-triggered
// indicator (the GUI's "reconnecting" notice) without debouncing.
func (r *runner) watchLink(ctx context.Context, cl *resume.Client) {
	onLink := r.cfg.OnLink
	if onLink == nil {
		return
	}
	up := true
	onLink(up)
	t := time.NewTicker(linkPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			next := cl.Connected()
			if next != up {
				up = next
				onLink(up)
			}
		}
	}
}

// redial acquires a fresh transport for a resume reconnect: a new punch (so the
// node issues a new one-time token and current candidates) and a fresh race on
// the same UDP socket, so the caller's NAT mapping is reused.
func (r *runner) redial(ctx context.Context) (net.Conn, error) {
	r.dbg("resume: transport dropped; reconnecting")
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	r.token = newToken()
	r.resetRace()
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
	if p.hostPub != nil {
		r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
	}
	// A peer-cache hit may have reestablished the direct link from the node's
	// PunchPing before the relay's PunchResp; use it and skip the race.
	if w := r.takeEarlyWinner(); w != nil {
		r.dbg("resume: reattached over %s (early punch)", w.kind)
		r.setPathTier(tierForKind(w.kind))
		r.kickUpgrade()
		r.guardEarly0RTT(ctx, w)
		return newTransportConn(w.rw), nil
	}
	w, err := r.race(ctx, p)
	if err != nil {
		return nil, err
	}
	r.dbg("resume: reattached over %s", w.kind)
	// Record the path the reconnect landed on and wake the upgrade loop at
	// once: a fall back to the relay (or peer-relay) re-arms the probe without
	// waiting out the loop's current backoff, and landing on direct idles it.
	r.setPathTier(tierForKind(w.kind))
	r.kickUpgrade()
	return newTransportConn(w.rw), nil
}

// resetRace clears the per-race state so race can run again for a reconnect: the
// previous attempt set is finished and its winner handed off, and the one-shot
// counter is reset in place (its done channel already closed) for the new race.
func (r *runner) resetRace() {
	r.mu.Lock()
	r.attempts = nil
	r.aborted = false
	r.mu.Unlock()
	r.chosen.Store(nil)
	r.earlyW = nil
	r.count.reset()
	// Bump the race sequence so any Relay-First direct track still winding down
	// from the previous race (it outlives a relay win) refuses to claim this
	// race's r.chosen or publish a stale carryover winner.
	r.raceSeq.Add(1)
}

// takeEarlyWinner returns and clears any winner learnPeer established from the
// local peer cache, recording it as the chosen path.
func (r *runner) takeEarlyWinner() *winner {
	w := r.earlyW
	r.earlyW = nil
	if w != nil {
		r.chosen.Store(w)
	}
	return w
}

// ── ssh arguments ───────────────────────────────────────────────────────────

// spawnSync starts `tunn _sync` in its own session (detached), so it survives
// the caller closing this ProxyCommand and never blocks or writes to the
// caller's stdout/stderr — this process is OpenSSH's byte pipe. It reuses the
// warm relay ControlMaster to refresh the client, the ssh config block and the
// room skill. Best effort: any failure is silent. TUNN_SYNC=false disables it.
func (r *runner) spawnSync() {
	if !env.Bool("TUNN_SYNC", true) {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Only the tunn client binary understands the `sync` subcommand; a test
	// binary (or any other host) must not be re-run with it.
	if base := filepath.Base(exe); base != "tunn" && base != "tunn.exe" {
		return
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "_sync", "--relay", r.cfg.Relay, "--cache", r.cfg.CacheDir, "--state", r.cfg.StateDir)
	cmd.Env = os.Environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		devnull.Close()
		return
	}
	go func() {
		_ = cmd.Wait() // reap the detached child
		devnull.Close()
	}()
}
