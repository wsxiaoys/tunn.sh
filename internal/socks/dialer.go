package socks

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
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
}

// newTransport builds the relay transport handed to dial.Run. It is a seam: it
// lets a test stand in a fake relay and exercise the whole dial path (the pipe,
// the race, the SSH handshake) with no network. In production the client draws
// its relay connection from the process-wide dial.DefaultRelayPool, so every
// node dial for the same relay/identity/pin (and the room-info lookup) reuses
// one warm relay *ssh.Client.
var newTransport = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
}

// Dial implements Dialer.
//
// dial.Run owns one end of a net.Pipe and pipes it to the node's inner ssh port
// (the `Port: "22"` target); the SSH handshake runs on the other end, pinning
// hostKey as the node's host key. The returned client's streams therefore land
// on the node's own loopback.
func (d *dialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	target := node + naming.TargetSuffix
	local, remote := net.Pipe()
	// runCtx governs the long-lived dial.Run session after Dial returns; it is
	// decoupled from the dial-scoped ctx so cancelling ctx once openNode
	// finishes does not tear down the pooled connection. While the handshake is
	// in flight, any failure or ctx cancellation tears down runCtx via release.
	runCtx, runCancel := context.WithCancel(context.Background())
	release := func() {
		runCancel()
		_ = local.Close()
		_ = remote.Close()
	}
	cfg := dial.Config{
		Relay: d.relay, Target: target, Port: "22", Log: d.log,
		Cache: d.cache,
		Stdin: local, Stdout: local,
		RelayTransport: newTransport(relayssh.RelayClientConfig{
			Relay: d.relay, User: d.user, Target: target, Port: "22",
			Signer: d.signer, HostKey: d.relayKey, HostKeyPin: d.relayKeyPin,
		}),
	}
	device.ApplyDialEnv(&cfg, "", "")
	dialErrCh := make(chan error, 1)
	go func() {
		dialErrCh <- dial.Run(runCtx, cfg)
		_ = local.Close()
	}()

	auth := &ssh.ClientConfig{
		User:            d.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
	cl, err := dialSSHConn(ctx, remote, target, auth)
	if err != nil {
		release()
		select {
		case derr := <-dialErrCh:
			if derr != nil {
				return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w (ssh: %v)", d.relay, target, derr, err)
			}
		default:
		}
		return nil, nil, err
	}
	return cl, release, nil
}

// dialSSHConn runs ssh.NewClientConn over conn with a real handshake deadline
// and context cancellation. ssh.ClientConfig.Timeout is only honoured by
// ssh.Dial (for the TCP dial) and ignored by ssh.NewClientConn, so the deadline
// must be enforced directly on conn and cleared once the handshake succeeds.
// On any error (including deadline or cancellation), conn is closed so the
// remote end of a net.Pipe unblocks immediately.
func dialSSHConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	deadline := time.Now().Add(nodeDialTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	type result struct {
		client *ssh.Client
		err    error
	}
	resCh := make(chan result)
	abandoned := make(chan struct{})
	go func() {
		sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
		if err != nil {
			select {
			case resCh <- result{err: err}:
			case <-abandoned:
			}
			return
		}
		cl := ssh.NewClient(sc, chans, reqs)
		select {
		case resCh <- result{client: cl}:
		case <-abandoned:
			_ = cl.Close()
		}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			_ = conn.Close()
			return nil, res.err
		}
		_ = conn.SetDeadline(time.Time{})
		return res.client, nil
	case <-ctx.Done():
		close(abandoned)
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
		return nil, ctx.Err()
	}
}
