package socks

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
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

// newTransport builds the relay transport handed to dial.Dial. It is a seam: it
// lets a test stand in a fake relay and exercise the whole dial path (the
// conn, the race, the SSH handshake) with no network. In production the client
// draws its relay connection from the process-wide relayssh.DefaultRelayPool, so
// every node dial for the same relay/identity/pin (and the room-info lookup)
// reuses one warm relay *ssh.Client.
var newTransport = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
}

// Dial implements Dialer.
//
// dial.Dial returns a net.Conn directly to the node's inner ssh port (the
// `Port: "22"` target); the SSH handshake runs on that conn, pinning hostKey as
// the node's host key. The returned client's streams therefore land on the
// node's own loopback, and release closes the conn (synchronously tearing down
// the link session and UDP transport).
func (d *dialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	target := node + naming.TargetSuffix
	cfg := dial.Config{
		Relay: d.relay, Target: target, Port: "22", Log: d.log,
		Cache: d.cache,
		RelayTransport: newTransport(relayssh.RelayClientConfig{
			Relay: d.relay, User: d.user, Target: target, Port: "22",
			Signer: d.signer, HostKey: d.relayKey, HostKeyPin: d.relayKeyPin,
		}),
	}
	device.ApplyDialEnv(&cfg, "", "")
	dialCtx, dialCancel := context.WithTimeout(ctx, nodeDialTimeout)
	defer dialCancel()
	conn, err := dial.Dial(dialCtx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w", d.relay, target, err)
	}
	release := func() {
		_ = conn.Close()
	}

	auth := &ssh.ClientConfig{
		User:            d.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
	cl, err := dialSSHConn(dialCtx, conn, target, auth)
	if err != nil {
		release()
		return nil, nil, err
	}
	return cl, release, nil
}

// dialSSHConn runs ssh.NewClientConn over conn with a real handshake deadline
// and context cancellation. ssh.ClientConfig.Timeout is only honoured by
// ssh.Dial (for the TCP dial) and ignored by ssh.NewClientConn, so the deadline
// must be enforced directly on conn and cleared once the handshake succeeds.
// On any error (including deadline or cancellation), conn is closed so any
// blocked handshake Read/Write unblocks immediately.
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

// exitConnSession wraps an authenticated *exit.Session and its owning
// *dial.ExitConn so Close tears down both the session and underlying UDP/QUIC
// transports cleanly.
type exitConnSession struct {
	sess *exit.Session
	ec   *dial.ExitConn
}

func (w *exitConnSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return w.sess.DialTCP(ctx, host, port)
}

func (w *exitConnSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return w.sess.OpenUDP()
}

func (w *exitConnSession) RemoteIP() netip.Addr {
	if w == nil || w.ec == nil || w.ec.Conn == nil {
		return netip.Addr{}
	}
	return netAddrIP(w.ec.Conn.RemoteAddr())
}

func (w *exitConnSession) Close() error {
	serr := w.sess.Close()
	cerr := w.ec.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

func netAddrIP(addr net.Addr) netip.Addr {
	if addr == nil {
		return netip.Addr{}
	}
	switch a := addr.(type) {
	case *net.UDPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	case *net.TCPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	default:
		if host, _, err := net.SplitHostPort(addr.String()); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
				return ip.Unmap()
			}
		}
	}
	return netip.Addr{}
}

// DialExit establishes an authenticated QUIC exit session to node using the
// in-process relay transport pool and the caller's SSH signer directly (no
// os/exec), matching cmd/tunn/up_exit.go.
func (d *dialer) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	target := strings.TrimSpace(node.Name)
	if target == "" {
		return exit.DialResult{}, exit.ErrNoExitNode
	}
	if !strings.HasSuffix(strings.ToLower(target), naming.TargetSuffix) {
		target += naming.TargetSuffix
	}
	dcfg := dial.Config{
		Relay:  d.relay,
		Target: target,
		Port:   "22",
		Log:    d.log,
		Cache:  d.cache,
		RelayTransport: newTransport(relayssh.RelayClientConfig{
			Relay: d.relay, User: d.user, Target: target, Port: "22",
			Signer: d.signer, HostKey: d.relayKey, HostKeyPin: d.relayKeyPin,
		}),
	}
	device.ApplyDialEnv(&dcfg, "", "")
	ec, err := dial.DialExitQUIC(ctx, dcfg)
	if err != nil {
		if strings.Contains(err.Error(), "no path to ") {
			return exit.DialResult{}, fmt.Errorf("%w: %v", exit.ErrUDPBlocked, err)
		}
		return exit.DialResult{}, err
	}
	signerSource := func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{d.signer}, nil, nil
	}
	sess, err := exit.DialSession(ctx, ec.Conn, nil, signerSource)
	if err != nil {
		_ = ec.Close()
		return exit.DialResult{}, err
	}
	sess.SetPathKind(ec.PathKind)
	return exit.DialResult{
		Session:  &exitConnSession{sess: sess, ec: ec},
		PathKind: ec.PathKind,
		RemoteIP: netAddrIP(ec.Conn.RemoteAddr()),
	}, nil
}
