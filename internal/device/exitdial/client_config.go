package exitdial

import (
	"context"
	"io"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proxyutil"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

// DirectHosts returns a deduplicated, normalized list of always-direct hosts
// combining any caller-supplied extra hosts (e.g. a relay host) with
// stun.DefaultSecondaries. Entries are normalized via
// proxyutil.NormalizeDirectHost (stripping optional port, brackets, trailing
// dots, and lowercasing).
func DirectHosts(extra ...string) []string {
	capHint := len(extra) + len(stun.DefaultSecondaries)
	hosts := make([]string, 0, capHint)
	seen := make(map[string]struct{}, capHint)
	add := func(raw string) {
		h := proxyutil.NormalizeDirectHost(raw)
		if h == "" {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	for _, raw := range extra {
		add(raw)
	}
	for _, raw := range stun.DefaultSecondaries {
		add(raw)
	}
	return hosts
}

// MergeRelayExcludes combines peer relays currently marked degraded for target
// with any per-call excluded peer relays carried in ctx, returning a cleaned,
// deduplicated list via exit.CleanRelayNames.
func MergeRelayExcludes(ctx context.Context, target string, degradedRelays *DegradedRelayTracker) []string {
	var out []string
	if degradedRelays != nil {
		out = append(out, degradedRelays.Excluded(target)...)
	}
	out = append(out, exit.ExcludePeerRelaysFromContext(ctx)...)
	return exit.CleanRelayNames(out)
}

// ExitClientOptions configures NewExitClientConfig, assembling a 3-mode
// exit.ClientConfig (auto Dial, PeerRelayDial, DirectDial) backed by a shared
// DegradedIPTracker and DegradedRelayTracker.
type ExitClientOptions struct {
	// BuildDialConfig constructs the base dial.Config for target (already
	// normalized with the ".tunn" suffix). Required.
	BuildDialConfig func(ctx context.Context, target string) dial.Config

	// SignerSource supplies SSH signers for exit session authentication.
	// Required.
	SignerSource exit.SignerSource

	// Degraded optionally supplies a shared degraded direct-IP tracker. When
	// nil, NewExitClientConfig allocates a fresh tracker owned by the returned
	// config.
	Degraded *DegradedIPTracker

	// DegradedRelays optionally supplies a shared degraded peer-relay tracker.
	// When nil, NewExitClientConfig allocates a fresh tracker owned by the
	// returned config.
	DegradedRelays *DegradedRelayTracker

	// SubscribeRoam optionally subscribes to host network-roam events for
	// AutoMigrateOnConnected (desktop passes netmon.Subscribe; mobile leaves
	// nil).
	SubscribeRoam func(context.Context) (<-chan link.NetChange, func())

	// ConfigureExitMigrate optionally customizes dial.ExitMigrateConfig before
	// StartAutoMigrate (used by tests and simulators).
	ConfigureExitMigrate func(*dial.ExitMigrateConfig)

	// OnAuthSuccess optionally forwards matched caller key fingerprints after
	// exit Stream 0 authentication succeeds.
	OnAuthSuccess func(fp string)

	// OnAuthFailure optionally forwards exit.ErrAuth failures (e.g. to clear a
	// stale cached caller fingerprint when all keys are rejected).
	OnAuthFailure func(err error)

	// OnStatusChange optionally forwards exit.Client status transitions.
	OnStatusChange func(exit.ExitNode, exit.Status)

	// OnReset is an optional callback invoked when exit.Client.Reset runs
	// (after clearing Degraded).
	OnReset func()

	// Log receives diagnostic output; nil defaults to io.Discard.
	Log io.Writer

	// LogPrefix is passed to DialExit and AutoMigrateOnConnected.
	LogPrefix string

	// DialExitFn optionally overrides DialExit for unit testing.
	DialExitFn func(context.Context, ExitDialConfig, exit.ExitNode) (exit.DialResult, error)

	// AutoMigrateOnConnectedFn optionally overrides AutoMigrateOnConnected for
	// unit testing.
	AutoMigrateOnConnectedFn func(AutoMigrateOptions) func(*dial.ExitConn, *exit.Session) func()
}

// NewExitClientConfig builds a unified 3-mode exit.ClientConfig (Dial,
// PeerRelayDial, DirectDial) sharing one DegradedIPTracker and
// DegradedRelayTracker ledger, AutoMigrateOnConnected gating (enabled on auto
// and direct-only dials, disabled on peer-relay-only dials), ExcludePeerRelays
// merging, and OnReset clearing.
func NewExitClientConfig(opts ExitClientOptions) exit.ClientConfig {
	degraded := opts.Degraded
	if degraded == nil {
		degraded = NewDegradedIPTracker(0)
	}
	degradedRelays := opts.DegradedRelays
	if degradedRelays == nil {
		degradedRelays = NewDegradedRelayTracker(0)
	}
	logw := opts.Log
	if logw == nil {
		logw = io.Discard
	}
	dialExit := opts.DialExitFn
	if dialExit == nil {
		dialExit = DialExit
	}
	autoMigrate := opts.AutoMigrateOnConnectedFn
	if autoMigrate == nil {
		autoMigrate = AutoMigrateOnConnected
	}

	makeDial := func(directOnly, peerRelayOnly bool) exit.DialFunc {
		return func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
			var onConnected func(ec *dial.ExitConn, sess *exit.Session) func()
			if !peerRelayOnly || opts.SubscribeRoam != nil || opts.ConfigureExitMigrate != nil {
				onConnected = autoMigrate(AutoMigrateOptions{
					Target:         node.Name,
					Degraded:       degraded,
					DegradedRelays: degradedRelays,
					SubscribeRoam:  opts.SubscribeRoam,
					Configure:      opts.ConfigureExitMigrate,
					Log:            logw,
					LogPrefix:      opts.LogPrefix,
				})
			}
			var degradedForDial *DegradedIPTracker
			if !peerRelayOnly {
				degradedForDial = degraded
			}
			return dialExit(ctx, ExitDialConfig{
				BuildDialConfig: func(dctx context.Context, target string) dial.Config {
					dcfg := opts.BuildDialConfig(dctx, target)
					if peerRelayOnly {
						dcfg.PeerRelayOnly = true
						dcfg.ExcludePeerRelays = MergeRelayExcludes(dctx, target, degradedRelays)
					} else {
						dcfg.DirectOnly = directOnly
						if degraded != nil {
							dcfg.SkipDirectIPs = degraded.SkippedIPs(target)
						}
						if !directOnly {
							dcfg.ExcludePeerRelays = MergeRelayExcludes(dctx, target, degradedRelays)
						}
					}
					return dcfg
				},
				SignerSource:  opts.SignerSource,
				OnConnected:   onConnected,
				OnAuthFailure: opts.OnAuthFailure,
				Degraded:      degradedForDial,
				Log:           logw,
				LogPrefix:     opts.LogPrefix,
			}, node)
		}
	}

	return exit.ClientConfig{
		Dial:           makeDial(false, false),
		PeerRelayDial:  makeDial(false, true),
		DirectDial:     makeDial(true, false),
		DegradedRelays: degradedRelays,
		OnAuthSuccess:  opts.OnAuthSuccess,
		OnStatusChange: opts.OnStatusChange,
		OnReset: func() {
			degraded.Clear()
			if opts.OnReset != nil {
				opts.OnReset()
			}
		},
		Log: logw,
	}
}
