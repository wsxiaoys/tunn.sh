package relayssh

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/ssh443"
)

// dialRelayClient opens one relay *ssh.Client for cfg — the pool's dial path,
// shared by every RelayClient keyed to the same (relay, user, key, pin) — and
// returns the server's observed/verified host key in authorized_keys form.
func dialRelayClient(ctx context.Context, cfg RelayClientConfig) (*ssh.Client, string, error) {
	tmp := &RelayClient{cfg: cfg}
	if cfg.Signer == nil {
		return nil, "", errors.New("relay: no caller key")
	}
	dctx, cancel := context.WithTimeout(ctx, relaySetupTimeout)
	defer cancel()
	conn, err := tmp.dial(dctx)
	if err != nil {
		return nil, "", err
	}
	// Best-effort TCP keepalive on direct TCP connections (wrapped WebSocket
	// :443 conns may not implement these methods).
	if tc, ok := conn.(interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
	}); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(defaultRelayKeepAliveInterval)
	}
	// Bound the SSH handshake too: ssh.NewClientConn takes no context, and a
	// black-holed TCP never resets, so without a deadline it would stall for
	// the OS timeout. Clear it once the handshake is done, so the long-lived
	// connection is not killed by it later.
	_ = conn.SetDeadline(time.Now().Add(relaySetupTimeout))
	stop := context.AfterFunc(dctx, func() {
		_ = conn.Close()
	})
	var observedHostKey string
	verify := cfg.HostKey
	// Note: golang.org/x/crypto/ssh.ClientConfig has no KeepAlive field;
	// application-level "keepalive@openssh.com" global requests are driven by
	// relayConn.startKeepAlive on the resulting *ssh.Client instead.
	auth := &ssh.ClientConfig{
		User: tmp.user(),
		Auth: []ssh.AuthMethod{ssh.PublicKeys(cfg.Signer)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if verify != nil {
				if err := verify(hostname, remote, key); err != nil {
					return err
				}
			}
			if key != nil {
				observedHostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			}
			return nil
		},
	}
	sc, chans, reqs, err := ssh.NewClientConn(conn, tmp.addr(), auth)
	if !stop() {
		if sc != nil {
			_ = sc.Close()
		}
		_ = conn.Close()
		if dctx.Err() != nil {
			return nil, "", dctx.Err()
		}
		return nil, "", err
	}
	if err != nil {
		_ = conn.Close()
		return nil, "", err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(sc, chans, reqs), observedHostKey, nil
}

func (c *RelayClient) dialTCP(ctx context.Context, addr string) (net.Conn, error) {
	if c.cfg.dialTCP != nil {
		return c.cfg.dialTCP(ctx, addr)
	}
	d := net.Dialer{Control: c.cfg.SocketControl, Resolver: c.cfg.Resolver}
	return d.DialContext(ctx, "tcp", addr)
}

// dial opens the transport to the relay: a direct TCP :22 connection normally,
// or the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) when :22 is blocked
// (auto) or forced (always). The two paths hand the same net.Conn to
// ssh.NewClientConn, so everything above is identical.
func (c *RelayClient) dial(ctx context.Context) (net.Conn, error) {
	mode := ssh443.SSH443Mode()
	url, hasURL := ssh443.SSH443URL(c.cfg.Relay)
	if mode == "off" || !hasURL {
		return c.dialTCP(ctx, c.addr())
	}
	if mode == "always" {
		if c.cfg.Signer == nil {
			return nil, errors.New("relay: no caller key for the :443 fallback")
		}
		return ssh443.DialURLWithOptions(ctx, url, c.cfg.Signer, c.cfg.SocketControl, c.cfg.Resolver)
	}
	return c.dialAuto(ctx, url)
}

// dialAuto runs the shared Happy Eyeballs staggered race between direct TCP :22
// and :443 WebSocket (see ssh443.DialSSH443Auto).
func (c *RelayClient) dialAuto(ctx context.Context, url string) (net.Conn, error) {
	return ssh443.DialSSH443Auto(ctx,
		func(dctx context.Context) (net.Conn, error) {
			return c.dialTCP(dctx, c.addr())
		},
		func(dctx context.Context) (net.Conn, error) {
			if c.cfg.Signer == nil {
				return nil, errors.New("relay: no caller key for the :443 fallback")
			}
			return ssh443.DialURLWithOptions(dctx, url, c.cfg.Signer, c.cfg.SocketControl, c.cfg.Resolver)
		},
	)
}
