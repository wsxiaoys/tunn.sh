package socks

import (
	"context"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

// dialer is the production Dialer. A node's inner sshd is reached the way the
// CLI reaches it — `tunn dial` racing LAN direct, WAN QUIC punching, peer-relay
// and the relay fallback — with the engine running in-process (no exec, no
// VPN), and the caller's own SSH session to the node layered on the pipe that
// engine exposes.
type dialer struct {
	relay       string
	user        string
	signer      ssh.Signer
	relayKey    ssh.HostKeyCallback
	relayKeyPin string
	log         io.Writer
	cache       link.CacheStore

	sharedOnce sync.Once
	sharedInst *exitdial.Dialer
}

// newTransport builds the relay transport handed to dial.Dial. It is a seam: it
// lets a test stand in a fake relay and exercise the whole dial path (the
// conn, the race, the SSH handshake) with no network. In production the client
// draws its relay connection from the process-wide relayssh.DefaultRelayPool, so
// every node dial for the same relay/identity/pin (and the room-info lookup)
// reuses one warm relay *ssh.Client.
var newTransport = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
}

func (d *dialer) shared() *exitdial.Dialer {
	d.sharedOnce.Do(func() {
		d.sharedInst = exitdial.NewDialer(exitdial.DialerConfig{
			Relay:           d.relay,
			User:            d.user,
			Signer:          d.signer,
			RelayHostKey:    d.relayKey,
			RelayHostKeyPin: d.relayKeyPin,
			Cache:           d.cache,
			Log:             d.log,
			NewTransport: func(cfg relayssh.RelayClientConfig) link.RelayTransport {
				return newTransport(cfg)
			},
			NodeDialTimeout: func() time.Duration {
				return nodeDialTimeout
			},
		})
	})
	return d.sharedInst
}

// Dial implements Dialer.
func (d *dialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	return d.shared().Dial(ctx, node, hostKey)
}

// DialExit establishes an authenticated QUIC exit session to node using the
// in-process relay transport pool and the caller's SSH signer directly (no
// os/exec), matching cmd/tunn/up_exit.go.
func (d *dialer) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.shared().DialExit(ctx, node)
}

// DialExitPeerRelay establishes a peer-relay-only QUIC exit session to node
// for high-RTT background fallback.
func (d *dialer) DialExitPeerRelay(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.shared().DialExitPeerRelay(ctx, node)
}

// DialExitDirect establishes a direct-only QUIC exit session to node for
// background recovery from peer-relay.
func (d *dialer) DialExitDirect(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.shared().DialExitDirect(ctx, node)
}

// ClearDegraded clears all tracked degraded direct IPs and peer relays on the
// underlying shared exitdial.Dialer.
func (d *dialer) ClearDegraded() {
	if d == nil {
		return
	}
	d.shared().ClearDegraded()
}

// MarkPeerRelayDegraded marks relayName as degraded for node on the underlying
// shared exitdial.Dialer.
func (d *dialer) MarkPeerRelayDegraded(node exit.ExitNode, relayName string) {
	if d == nil {
		return
	}
	d.shared().MarkPeerRelayDegraded(node, relayName)
}

// dialSSHConn delegates to exitdial.DialSSHConn using nodeDialTimeout. Kept as
// a package helper for unit tests in node_dial_test.go.
func dialSSHConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	return exitdial.DialSSHConn(ctx, conn, addr, cfg, nodeDialTimeout)
}
