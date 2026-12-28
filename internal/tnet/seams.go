package tnet

// Internal-only seams on Client for cmd/libtunn and tunsession.
//
// Every exported method in this file intentionally exposes an internal/* type
// (relayssh, link, or exit) to bridge existing in-repo callers during the
// migration to tnet. None of these methods may be promoted as-is to a public
// tunn.sh/tnet API; see TestPublicAPISurface in api_surface_test.go for the
// enforced allowlist.

import (
	"context"
	"io"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

// newRelayClient is an unexported package-level test seam for constructing a
// link.RelayTransport from a RelayClientConfig.
var newRelayClient = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
}

// RelayPool returns this client's private relay connection pool.
//
// This is an internal-only seam for cmd/libtunn's roominfo/relayExec migration;
// Phase 2's public promotion drops it.
func (c *Client) RelayPool() *relayssh.RelayPool {
	return c.pool
}

// RelayTransport returns a link.RelayTransport targeting target on port (the
// node's inner ssh port; "" means 22) that rides this client's scoped relay
// pool.
func (c *Client) RelayTransport(target, port string) link.RelayTransport {
	return newRelayClient(c.relayClientConfig(target, port))
}

func (c *Client) dialExitWith(ctx context.Context, node exit.ExitNode, pick func() func(context.Context, exit.ExitNode) (exit.DialResult, error)) (exit.DialResult, error) {
	c.mu.RLock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrNotPaired
	}
	dialFn := pick()
	c.mu.RUnlock()

	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return dialFn(dialCtx, node)
}

func (c *Client) dialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return c.dialExitWith(ctx, node, func() func(context.Context, exit.ExitNode) (exit.DialResult, error) {
		return c.dialExitFn
	})
}

func (c *Client) dialExitPeerRelay(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return c.dialExitWith(ctx, node, func() func(context.Context, exit.ExitNode) (exit.DialResult, error) {
		return c.dialExitPeerRelayFn
	})
}

func (c *Client) dialExitDirect(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return c.dialExitWith(ctx, node, func() func(context.Context, exit.ExitNode) (exit.DialResult, error) {
		return c.dialExitDirectFn
	})
}

// ExitClientConfig builds an exit.ClientConfig wired to this client's 3-mode
// exit dialers (auto, peer-relay, direct), shared degraded-relay ledger, and
// reset cleanup.
func (c *Client) ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig {
	if logw == nil {
		logw = c.logOut
	}
	return exit.ClientConfig{
		Dial:           c.dialExit,
		PeerRelayDial:  c.dialExitPeerRelay,
		DirectDial:     c.dialExitDirect,
		DegradedRelays: c.degradedRelays,
		OnStatusChange: onStatusChange,
		OnReset:        c.ClearExitDegraded,
		Log:            logw,
	}
}
