package dial

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/resume"
)

// probeOnNetworkChange watches for a userspace network change or a wake from
// sleep (internal/netmon), as well as explicit caller-triggered Probe signals
// (mobile foreground wake / OS connectivity callbacks), and asks the live
// resume transport to prove liveness at once while marking the runner's UDP
// socket to be rebound on the next redial. A probe on a healthy transport costs
// one round trip and changes nothing.
func (r *runner) probeOnNetworkChange(ctx context.Context, cl *resume.Client) {
	changes, unsub := netmon.Subscribe(ctx)
	if unsub != nil {
		defer unsub()
	}
	probe := r.cfg.Probe
	handleChange := func() {
		if r.tryActiveMigrate(ctx) {
			cl.ProbeNow()
			return
		}
		r.rebindNeeded.Store(true)
		cl.ProbeNow()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			handleChange()
		case _, ok := <-probe:
			if !ok {
				probe = nil
				continue
			}
			handleChange()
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
	r.dbg("resume: transport dropped; reconnecting")
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	r.clearActiveDirect()
	r.rebindNeeded.Store(false)
	r.rebindUDP(ctx)
	if pr, ok := r.transport.(stalePoolRetirer); ok {
		pr.RetireStalePool(r.ensureDetachTime())
	}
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
		r.reportRoute(w)
		r.setPathTier(tierForKind(w.kind))
		r.setActiveDirect(w)
		r.kickUpgrade()
		r.guardEarly0RTT(ctx, w)
		return newTransportConn(w.rw), nil
	}
	w, err := r.race(ctx, p)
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
	if base := filepath.Base(exe); base != "tunn" && !strings.EqualFold(base, "tunn.exe") {
		return
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	cmd := r.syncCmd(exe)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	detachChild(cmd)
	if err := cmd.Start(); err != nil {
		devnull.Close()
		return
	}
	go func() {
		_ = cmd.Wait() // reap the detached child
		devnull.Close()
	}()
}

func (r *runner) syncCmd(exe string) *exec.Cmd {
	cmd := exec.Command(exe, "_sync", "--relay", r.cfg.Relay, "--cache", r.cfg.CacheDir, "--state", r.cfg.StateDir)
	cmd.Env = env.SubprocessEnv()
	return cmd
}
