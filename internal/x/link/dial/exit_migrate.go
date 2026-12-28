package dial

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// ExitMigrateConfig configures automatic active QUIC connection migration on an
// ExitConn in response to network roam/wake events and optional soft-degradation
// source-port hopping.
type ExitMigrateConfig struct {
	// RoamCh receives network change / host wake events (for example from a
	// shared NetMonitor.Subscribe). When nil and EnablePortHop is false,
	// StartAutoMigrate is a no-op.
	RoamCh <-chan link.NetChange

	// EnablePortHop enables periodic QUIC stats monitoring for sustained soft
	// degradation (e.g. per-5-tuple UDP QoS throttling) and make-before-break
	// source-port hopping on direct / direct-wan ExitConns.
	EnablePortHop bool

	// PortHopInterval overrides the stats polling interval when > 0.
	// Defaults to 2s.
	PortHopInterval time.Duration

	// PortHopCooldown overrides the minimum interval between port-hop attempts
	// when > 0. Defaults to 60s.
	PortHopCooldown time.Duration

	// PortHopMaxHops overrides the maximum number of port-hop attempts between
	// successful roam migrations when > 0. Defaults to maxPortHops (2).
	PortHopMaxHops int

	// OnMigrated is invoked after a successful 1-RTT path.Switch() (from either
	// a roam migration or a source-port hop) with the measured probe RTT.
	// Optional.
	OnMigrated func(probeRTT time.Duration)

	// OnPortHopped is invoked after a successful source-port hop with the new
	// probe RTT and the previous degraded RTT. Optional.
	OnPortHopped func(probeRTT, prevRTT time.Duration)

	// OnFailed is invoked when a roam-triggered migration fails or the remote
	// address is no longer reachable on the host's current local interfaces.
	// Not invoked for port-hop failures or gate rejections. Optional.
	OnFailed func(err error)

	// CloseOnRoamFail, when true, closes the ExitConn immediately when a roam
	// event finds the remote unreachable or the 1-RTT probe fails, so upper
	// layers (such as exit.Client) lazily redial immediately instead of waiting
	// for QUIC idle timeout. Never closes on port-hop failure or rejection (see
	// CloseOnPortHopExhausted).
	CloseOnRoamFail bool

	// CloseOnPortHopExhausted, when true, closes the ExitConn once source-port
	// hop recovery is exhausted on confirmed degradation (final hop fails or is
	// rejected, sustained degradation recurs after PortHopMaxHops post-cooldown,
	// or retired UDP sockets reach maxRetiredUDP), so upper layers lazily redial
	// immediately and can pick an alternate direct candidate or peer-relay.
	CloseOnPortHopExhausted bool

	// OnPortHopExhausted is invoked when source-port hop recovery is exhausted
	// on confirmed degradation, before closing when CloseOnPortHopExhausted is
	// true (and even when CloseOnPortHopExhausted is false). Optional.
	OnPortHopExhausted func(curRTT time.Duration, lossRate float64)

	// Timeout overrides the 1-RTT path probe deadline when > 0.
	Timeout time.Duration

	// Test seams.
	localAddrsFn  func() []netiface.Addr
	remoteAddrFn  func() net.Addr
	statsFn       func() quic.ConnectionStats
	nowFn         func() time.Time
	portHopGateFn func(curRTT, probeRTT time.Duration, lossRate float64) bool
}

func (c *ExitMigrateConfig) localAddrs() []netiface.Addr {
	if c != nil && c.localAddrsFn != nil {
		return c.localAddrsFn()
	}
	return netiface.ListMonitor()
}

func (e *ExitConn) migratable() bool {
	return e != nil && e.Conn != nil && (e.PathKind == "direct" || e.PathKind == "direct-wan")
}

func (e *ExitConn) bindSocket() (net.PacketConn, error) {
	if e.newSocket != nil {
		return e.newSocket()
	}
	if e.listenUDP != nil {
		return e.listenUDP("udp", ":0")
	}
	return listenUDPWithControl("udp", ":0", e.socketControl)
}

func (e *ExitConn) ownBundle(b *udpBundle) {
	if b == nil {
		return
	}
	e.trMu.Lock()
	if e.trClosed {
		e.trMu.Unlock()
		b.close()
		return
	}
	e.bundles = append(e.bundles, b)
	e.trMu.Unlock()
}

func (e *ExitConn) trackTransport(tr *quic.Transport, pc net.PacketConn) {
	e.ownBundle(newTransportBundle(tr, pc))
}

func (e *ExitConn) retiredCount() int {
	e.trMu.Lock()
	n := len(e.bundles)
	e.trMu.Unlock()
	return n
}

// MigrateNow performs a single 1-RTT QUIC active connection migration
// (bind -> AddPath -> Probe -> Switch) on a direct or direct-wan ExitConn.
//
// For non-migratable paths (such as peer-relay) or once the retired UDP socket
// cap (maxRetiredUDP) has been reached, MigrateNow is a clean no-op returning
// (0, false, nil).
//
// Concurrent calls are serialized: a newer call preempts any in-flight probe,
// waits for it to retire its transport cleanly, and then runs its own probe.
func (e *ExitConn) MigrateNow(ctx context.Context) (time.Duration, bool, error) {
	return e.migrateWithGate(ctx, nil)
}

func (e *ExitConn) migrateWithGate(ctx context.Context, gate func(probeRTT time.Duration) bool) (time.Duration, bool, error) {
	if !e.migratable() {
		return 0, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if !quicConnReadyForMigrate(e.Conn) {
		if err := e.Conn.Context().Err(); err != nil {
			return 0, false, err
		}
		return 0, false, errConnNotReady
	}

	var (
		mctx    context.Context
		mcancel context.CancelFunc
		done    chan struct{}
	)
	for {
		e.migMu.Lock()
		if e.migClosed {
			e.migMu.Unlock()
			if err := e.Conn.Context().Err(); err != nil {
				return 0, false, err
			}
			return 0, false, context.Canceled
		}
		if e.migDone != nil {
			prevCancel := e.migCancel
			prevDone := e.migDone
			e.migMu.Unlock()
			if prevCancel != nil {
				prevCancel()
			}
			select {
			case <-prevDone:
			case <-ctx.Done():
				return 0, false, ctx.Err()
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			e.migMu.Unlock()
			return 0, false, err
		}
		mctx, mcancel = context.WithCancel(ctx)
		done = make(chan struct{})
		e.migCancel = mcancel
		e.migDone = done
		e.migMu.Unlock()
		break
	}
	defer func() {
		e.migMu.Lock()
		if e.migDone == done {
			e.migCancel = nil
			e.migDone = nil
		}
		e.migMu.Unlock()
		mcancel()
		close(done)
	}()

	e.trMu.Lock()
	closed := e.trClosed
	retiredCount := len(e.bundles)
	curLocalAddr := e.activeLocalAddr
	e.trMu.Unlock()
	if closed {
		return 0, false, context.Canceled
	}
	if retiredCount >= maxRetiredUDP {
		return 0, false, nil
	}

	e.migMu.Lock()
	timeout := e.migrateTimeout
	e.migMu.Unlock()

	res := probeAndSwitchQUICPath(mctx, e.Conn, quicMigrateOpts{
		bind:             e.bindSocket,
		currentLocalAddr: curLocalAddr,
		timeout:          quicActiveMigrateTimeout(e.Conn, timeout, 0),
		beforeSwitch:     func() bool { return mctx.Err() == nil },
		gate:             gate,
		retire:           e.trackTransport,
	})
	if res.status != quicMigrateSuccess {
		if res.status == quicMigrateAborted && res.err == nil {
			return 0, false, mctx.Err()
		}
		if res.status == quicMigrateGateRejected {
			return res.probeRTT, false, nil
		}
		return 0, false, res.err
	}
	if res.newPC != nil && res.newPC.LocalAddr() != nil {
		e.trMu.Lock()
		e.activeLocalAddr = res.newPC.LocalAddr().String()
		e.trMu.Unlock()
	}
	e.trackTransport(res.newTR, res.newPC)
	return res.probeRTT, true, nil
}

// StartAutoMigrate starts a background goroutine that listens on cfg.RoamCh for
// roam/wake migrations and, when cfg.EnablePortHop is true on direct /
// direct-wan paths, periodically checks QUIC stats for sustained soft
// degradation to trigger make-before-break source-port hopping.
//
// For peer-relay ExitConns, QUIC active migration and source-port hopping do
// not apply, but cfg.RoamCh is still watched so network roams immediately
// trigger OnFailed and (when CloseOnRoamFail is true) proactive roam-marked
// closure for fast redial without falsely poisoning degraded-relay caches.
//
// It is a clean no-op when ExitConn or Conn is nil, for non-direct non-peer-relay
// paths, when neither RoamCh nor direct EnablePortHop is active, when ExitConn
// is already closed, or if StartAutoMigrate was already called on this ExitConn.
func (e *ExitConn) StartAutoMigrate(ctx context.Context, cfg ExitMigrateConfig) {
	if e == nil || e.Conn == nil {
		return
	}
	isDirect := e.migratable()
	isPeerRelay := e.PathKind == "peer-relay"
	if !isDirect && !isPeerRelay {
		return
	}
	enablePortHop := isDirect && cfg.EnablePortHop
	if cfg.RoamCh == nil && !enablePortHop {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.autoMu.Lock()
	if e.autoStarted || e.closed.Load() {
		e.autoMu.Unlock()
		return
	}
	if cfg.Timeout > 0 {
		e.migMu.Lock()
		e.migrateTimeout = cfg.Timeout
		e.migMu.Unlock()
	}
	autoCtx, autoCancel := context.WithCancel(ctx)
	autoDone := make(chan struct{})
	e.autoStarted = true
	e.autoCancel = autoCancel
	e.autoDone = autoDone
	e.autoMu.Unlock()

	portHopInterval := cfg.PortHopInterval
	if portHopInterval <= 0 {
		portHopInterval = defaultPortHopInterval
	}
	portHopCooldown := cfg.PortHopCooldown
	if portHopCooldown <= 0 {
		portHopCooldown = defaultPortHopCooldown
	}
	portHopMaxHops := cfg.PortHopMaxHops
	if portHopMaxHops <= 0 {
		portHopMaxHops = maxPortHops
	}
	nowFn := cfg.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	statsFn := cfg.statsFn
	if statsFn == nil {
		statsFn = func() quic.ConnectionStats {
			return e.Conn.ConnectionStats()
		}
	}
	gateFn := cfg.portHopGateFn
	if gateFn == nil {
		gateFn = shouldExitPortHop
	}

	go func() {
		defer close(autoDone)
		defer autoCancel()

		type migrateKind uint8
		const (
			migrateKindRoam migrateKind = iota + 1
			migrateKindPortHop
		)
		type migrateOutcome struct {
			seq      uint64
			kind     migrateKind
			probeRTT time.Duration
			prevRTT  time.Duration
			lossRate float64
			ok       bool
			err      error
		}
		var (
			seq                  uint64
			inFlight             bool
			inCancel             context.CancelFunc
			outcomeCh            = make(chan migrateOutcome, 2)
			roamCh               = cfg.RoamCh
			portHops             int
			portHopCooldownUntil time.Time
			tracker              exitDegradeTracker
			hopTicker            *time.Ticker
			hopTickCh            <-chan time.Time
		)
		if enablePortHop {
			tracker.anchor(statsFn(), 0)
			hopTicker = time.NewTicker(portHopInterval)
			hopTickCh = hopTicker.C
			defer hopTicker.Stop()
		}
		cancelInFlight := func() {
			if inCancel != nil {
				inCancel()
				inCancel = nil
			}
		}
		defer cancelInFlight()

		exhaustPortHop := func(curRTT time.Duration, lossRate float64) bool {
			if cfg.OnPortHopExhausted != nil {
				cfg.OnPortHopExhausted(curRTT, lossRate)
			}
			if cfg.CloseOnPortHopExhausted {
				_ = e.closeCore()
				return true
			}
			return false
		}

		for {
			select {
			case <-autoCtx.Done():
				return
			case <-e.Conn.Context().Done():
				return
			case res := <-outcomeCh:
				if res.seq != seq {
					continue
				}
				inFlight = false
				cancelInFlight()
				if res.kind == migrateKindPortHop {
					if autoCtx.Err() != nil || e.Conn.Context().Err() != nil {
						return
					}
					portHops++
					if res.ok {
						// Only arm the full 60s port-hop cooldown when a hop
						// actually succeeded.
						portHopCooldownUntil = nowFn().Add(portHopCooldown)
						tracker.anchor(statsFn(), res.probeRTT)
						if cfg.OnMigrated != nil {
							cfg.OnMigrated(res.probeRTT)
						}
						if cfg.OnPortHopped != nil {
							cfg.OnPortHopped(res.probeRTT, res.prevRTT)
						}
					} else {
						tracker.resetSuspect()
						// A transport/timeout error on a fresh source port
						// proves the remote IP itself is unreachable/blackholed
						// rather than per-5-tuple throttled: exhaust immediately
						// instead of stalling behind a 60s cooldown. On a
						// gate-rejected hop (res.err == nil), use a short retry
						// cooldown so active degradation retries/exhausts promptly.
						failCD := min(portHopCooldown, defaultPortHopFailCooldown)
						portHopCooldownUntil = nowFn().Add(failCD)
						if res.err != nil || portHops >= portHopMaxHops || e.retiredCount() >= maxRetiredUDP {
							if exhaustPortHop(res.prevRTT, res.lossRate) {
								return
							}
						}
					}
					continue
				}
				if res.ok {
					portHops = 0
					portHopCooldownUntil = time.Time{}
					if enablePortHop {
						tracker.anchor(statsFn(), res.probeRTT)
					}
					if cfg.OnMigrated != nil {
						cfg.OnMigrated(res.probeRTT)
					}
					continue
				}
				if res.err == nil {
					// Cap reached or skipped cleanly; keep connection open.
					continue
				}
				if autoCtx.Err() != nil || e.Conn.Context().Err() != nil {
					return
				}
				if cfg.OnFailed != nil {
					cfg.OnFailed(res.err)
				}
				if cfg.CloseOnRoamFail {
					e.roamClosed.Store(true)
					_ = e.closeCore()
					return
				}
			case ev, ok := <-roamCh:
				if !ok {
					if !enablePortHop {
						return
					}
					roamCh = nil
					continue
				}
				if isPeerRelay {
					// Peer-relay / AMP Geneve bindings are tied to the pre-roam
					// 5-tuple and cannot 1-RTT QUIC migrate: fail fast on roam
					// so degraded caches clear and upper layers redial
					// immediately without a 60s blackout or false relay poisoning.
					err := fmt.Errorf("dial: peer-relay exit requires redial after roam (%s)", ev.Reason)
					if cfg.OnFailed != nil {
						cfg.OnFailed(err)
					}
					if cfg.CloseOnRoamFail {
						e.roamClosed.Store(true)
						_ = e.closeCore()
						return
					}
					continue
				}
				if inFlight {
					seq++
					cancelInFlight()
					inFlight = false
				}

				remote := e.remoteAddr
				if remote == nil {
					remote = e.Conn.RemoteAddr()
				}
				if cfg.remoteAddrFn != nil {
					remote = cfg.remoteAddrFn()
				}
				if !remoteAddrReachableForMigrate(remote, cfg.localAddrs()) {
					err := fmt.Errorf("dial: exit remote %v unreachable after roam (%s)", remote, ev.Reason)
					if cfg.OnFailed != nil {
						cfg.OnFailed(err)
					}
					if cfg.CloseOnRoamFail {
						e.roamClosed.Store(true)
						_ = e.closeCore()
						return
					}
					continue
				}

				seq++
				mySeq := seq
				inFlight = true
				pctx, pcancel := context.WithCancel(autoCtx)
				inCancel = pcancel
				go func(pctx context.Context, mySeq uint64) {
					rtt, migrated, err := e.MigrateNow(pctx)
					select {
					case outcomeCh <- migrateOutcome{
						seq:      mySeq,
						kind:     migrateKindRoam,
						probeRTT: rtt,
						ok:       migrated,
						err:      err,
					}:
					case <-autoCtx.Done():
					}
				}(pctx, mySeq)
			case <-hopTickCh:
				if autoCtx.Err() != nil || e.Conn.Context().Err() != nil {
					return
				}
				if inFlight {
					continue
				}
				eval := tracker.observe(statsFn())
				if !eval.trigger {
					continue
				}
				if e.retiredCount() >= maxRetiredUDP {
					tracker.resetSuspect()
					if exhaustPortHop(eval.curRTT, eval.lossRate) {
						return
					}
					continue
				}
				if !portHopCooldownUntil.IsZero() && nowFn().Before(portHopCooldownUntil) {
					continue
				}
				if portHops >= portHopMaxHops {
					tracker.resetSuspect()
					if exhaustPortHop(eval.curRTT, eval.lossRate) {
						return
					}
					continue
				}

				seq++
				mySeq := seq
				inFlight = true
				pctx, pcancel := context.WithCancel(autoCtx)
				inCancel = pcancel
				curRTT := eval.curRTT
				lossRate := eval.lossRate
				go func(pctx context.Context, mySeq uint64, curRTT time.Duration, lossRate float64) {
					rtt, migrated, err := e.migrateWithGate(pctx, func(probeRTT time.Duration) bool {
						return gateFn(curRTT, probeRTT, lossRate)
					})
					select {
					case outcomeCh <- migrateOutcome{
						seq:      mySeq,
						kind:     migrateKindPortHop,
						probeRTT: rtt,
						prevRTT:  curRTT,
						lossRate: lossRate,
						ok:       migrated,
						err:      err,
					}:
					case <-autoCtx.Done():
					}
				}(pctx, mySeq, curRTT, lossRate)
			}
		}
	}()
}
