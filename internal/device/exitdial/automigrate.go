package exitdial

import (
	"context"
	"io"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// AutoMigrateOptions configures automatic active QUIC connection migration and
// source-port hopping attached to a direct/direct-wan ExitConn after exit
// session authentication succeeds.
type AutoMigrateOptions struct {
	// Target is the exit node name (normalized via NormalizeTarget).
	Target string

	// Degraded records direct peer IPs whose source-port hop recovery was
	// exhausted and is cleared on roam-migration failure. Optional.
	Degraded *DegradedIPTracker

	// DegradedRelays is cleared on roam-migration failure so subsequent
	// redials re-evaluate peer relays on the new network. Optional.
	DegradedRelays *DegradedRelayTracker

	// SubscribeRoam, when non-nil, subscribes to host network-roam / wake
	// events scoped to the ExitConn's context, wiring RoamCh and
	// CloseOnRoamFail=true and returning the release callback. Desktop CLI
	// passes netmon.Subscribe; mobile/embedded clients leave it nil and
	// drive roam resets natively.
	SubscribeRoam func(context.Context) (<-chan link.NetChange, func())

	// Configure, when non-nil, is applied to the dial.ExitMigrateConfig
	// immediately before ec.StartAutoMigrate (used by tests and simulators).
	Configure func(*dial.ExitMigrateConfig)

	// Log receives optional diagnostic lines when LogPrefix is non-empty.
	Log       io.Writer
	LogPrefix string
}

// AutoMigrateOnConnected returns an ExitDialConfig.OnConnected hook that
// attaches QUIC auto-migration and source-port hopping using opts.
func AutoMigrateOnConnected(opts AutoMigrateOptions) func(ec *dial.ExitConn, sess *exit.Session) func() {
	return func(ec *dial.ExitConn, sess *exit.Session) func() {
		return AttachAutoMigrate(ec, sess, opts)
	}
}

// AttachAutoMigrate starts QUIC active connection migration and/or source-port
// hopping on a direct or direct-wan ExitConn, and roam-triggered fail-fast
// teardown on a peer-relay ExitConn when opts.SubscribeRoam (or Configure) is
// set. For other paths (such as relay) or a nil ExitConn/Conn, it is a no-op
// returning nil. When opts.SubscribeRoam is non-nil, it subscribes using
// ec.Conn.Context() and returns the subscription release function.
func AttachAutoMigrate(ec *dial.ExitConn, sess *exit.Session, opts AutoMigrateOptions) func() {
	if ec == nil || ec.Conn == nil {
		return nil
	}
	isDirect := ec.PathKind == "direct" || ec.PathKind == "direct-wan"
	isPeerRelay := ec.PathKind == "peer-relay"
	if !isDirect && !isPeerRelay {
		return nil
	}
	if isPeerRelay && opts.SubscribeRoam == nil && opts.Configure == nil {
		return nil
	}
	target := NormalizeTarget(opts.Target)
	connCtx := ec.Conn.Context()
	mcfg := dial.ExitMigrateConfig{
		EnablePortHop:           isDirect && env.Bool("TUNN_EXIT_PORT_HOP", true),
		CloseOnPortHopExhausted: isDirect,
		OnMigrated: func(probeRTT time.Duration) {
			if sess != nil {
				sess.SetPathKind(ec.PathKind)
			}
			logf(opts.Log, opts.LogPrefix, "exit QUIC migrated target=%s in %s (%s)",
				target, probeRTT.Round(time.Millisecond), ec.PathKind)
		},
		OnPortHopExhausted: func(curRTT time.Duration, lossRate float64) {
			ip := ec.PeerIP()
			if opts.Degraded != nil {
				opts.Degraded.Mark(target, ip)
			}
			logf(opts.Log, opts.LogPrefix, "exit QUIC port-hop exhausted target=%s ip=%s rtt=%s loss=%.0f%% (closing for redial)",
				target, ip, curRTT.Round(time.Millisecond), lossRate*100)
		},
		OnFailed: func(err error) {
			if opts.Degraded != nil {
				opts.Degraded.Clear()
			}
			if opts.DegradedRelays != nil {
				opts.DegradedRelays.Clear()
			}
			logf(opts.Log, opts.LogPrefix, "exit QUIC roam migrate failed target=%s (closing for redial): %v", target, err)
		},
	}
	var releaseRoam func()
	if opts.SubscribeRoam != nil {
		mcfg.RoamCh, releaseRoam = opts.SubscribeRoam(connCtx)
		mcfg.CloseOnRoamFail = true
	}
	if opts.Configure != nil {
		opts.Configure(&mcfg)
	}
	ec.StartAutoMigrate(connCtx, mcfg)
	return releaseRoam
}
