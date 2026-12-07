package socks

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/naming"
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
}

// newTransport builds the relay transport handed to dial.Run. It is a seam: it
// lets a test stand in a fake relay and exercise the whole dial path (the pipe,
// the race, the SSH handshake) with no network. In production the client draws
// its relay connection from the process-wide dial.DefaultRelayPool, so every
// node dial for the same relay/identity/pin (and the room-info lookup) reuses
// one warm relay *ssh.Client.
var newTransport = func(cfg dial.RelayClientConfig) dial.RelayTransport {
	return dial.NewRelayClient(cfg)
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
	ctx, cancel := context.WithCancel(ctx)
	release := func() {
		cancel()
		_ = local.Close()
	}
	cfg := dial.Config{
		Relay: d.relay, Target: target, Port: "22", Log: d.log,
		Stdin: local, Stdout: local,
		RelayTransport: newTransport(dial.RelayClientConfig{
			Relay: d.relay, User: d.user, Target: target, Port: "22",
			Signer: d.signer, HostKey: d.relayKey, HostKeyPin: d.relayKeyPin,
		}),
	}
	dialErrCh := make(chan error, 1)
	go func() {
		dialErrCh <- dial.Run(ctx, cfg)
		_ = local.Close()
	}()

	auth := &ssh.ClientConfig{
		User:            d.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
	sc, chans, reqs, err := ssh.NewClientConn(remote, target, auth)
	if err != nil {
		cancel()
		_ = remote.Close()
		_ = local.Close()
		select {
		case derr := <-dialErrCh:
			if derr != nil {
				return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w (ssh: %v)", d.relay, target, derr, err)
			}
		default:
		}
		return nil, nil, err
	}
	return ssh.NewClient(sc, chans, reqs), release, nil
}

// quietDialLogs silences the standard logger, which quic-go (inside
// internal/dial) writes its buffer-size advisory to. It mirrors
// internal/dialbridge: the embedding GUI's stderr is not a debug console.
func quietDialLogs() {
	log.SetOutput(io.Discard)
}
