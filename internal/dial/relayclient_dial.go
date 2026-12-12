package dial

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

// ssh443AutoHeadStart is how long RelayClient.dial gives direct TCP :22 before
// starting the :443 WebSocket fallback concurrently in auto mode. If :22 fails
// immediately (e.g. RST / connection refused), :443 starts at once; if :22 is
// silently blackholed, :443 still connects well within relaySetupTimeout.
var ssh443AutoHeadStart = 250 * time.Millisecond

func (c *RelayClient) dialTCP(ctx context.Context, addr string) (net.Conn, error) {
	if c.cfg.dialTCP != nil {
		return c.cfg.dialTCP(ctx, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// dial opens the transport to the relay: a direct TCP :22 connection normally,
// or the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) when :22 is blocked
// (auto) or forced (always). The two paths hand the same net.Conn to
// ssh.NewClientConn, so everything above is identical.
func (c *RelayClient) dial(ctx context.Context) (net.Conn, error) {
	mode := SSH443Mode()
	url, hasURL := SSH443URL(c.cfg.Relay)
	if mode == "off" || !hasURL {
		return c.dialTCP(ctx, c.addr())
	}
	if mode == "always" {
		if c.cfg.Signer == nil {
			return nil, errors.New("relay: no caller key for the :443 fallback")
		}
		return ssh443.DialURL(ctx, url, c.cfg.Signer)
	}
	return c.dialAuto(ctx, url)
}

// dialAuto runs a Happy Eyeballs staggered race between direct TCP :22 and
// :443 WebSocket: TCP :22 starts immediately; if it fails fast (RST / refused),
// :443 starts at once; if :22 is still pending after ssh443AutoHeadStart, :443
// starts concurrently. First to succeed wins; the loser's context is cancelled
// and any late-arriving loser connection is closed.
func (c *RelayClient) dialAuto(ctx context.Context, url string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
		isWS bool
	}
	tcpCtx, tcpCancel := context.WithCancel(ctx)
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer tcpCancel()
	defer wsCancel()

	resCh := make(chan result, 2)
	go func() {
		conn, err := c.dialTCP(tcpCtx, c.addr())
		resCh <- result{conn: conn, err: err, isWS: false}
	}()

	var wsStarted bool
	startWS := func() {
		if wsStarted {
			return
		}
		wsStarted = true
		go func() {
			if c.cfg.Signer == nil {
				resCh <- result{err: errors.New("relay: no caller key for the :443 fallback"), isWS: true}
				return
			}
			conn, err := ssh443.DialURL(wsCtx, url, c.cfg.Signer)
			resCh <- result{conn: conn, err: err, isWS: true}
		}()
	}

	drainLater := func(n int) {
		if n <= 0 {
			return
		}
		go func() {
			for range n {
				if late := <-resCh; late.conn != nil {
					_ = late.conn.Close()
				}
			}
		}()
	}

	timer := time.NewTimer(ssh443AutoHeadStart)
	defer timer.Stop()

	var tcpErr, wsErr error
	remaining := 1

	select {
	case r := <-resCh:
		remaining--
		if r.err == nil {
			return r.conn, nil
		}
		tcpErr = r.err
		if ctx.Err() != nil {
			return nil, tcpErr
		}
		startWS()
		remaining++
	case <-timer.C:
		startWS()
		remaining++
	case <-ctx.Done():
		tcpCancel()
		drainLater(remaining)
		return nil, ctx.Err()
	}

	for remaining > 0 {
		select {
		case r := <-resCh:
			remaining--
			if r.err == nil {
				if r.isWS {
					tcpCancel()
				} else {
					wsCancel()
				}
				drainLater(remaining)
				return r.conn, nil
			}
			if r.isWS {
				wsErr = r.err
			} else {
				tcpErr = r.err
			}
		case <-ctx.Done():
			tcpCancel()
			wsCancel()
			drainLater(remaining)
			return nil, ctx.Err()
		}
	}
	if wsErr != nil {
		return nil, wsErr
	}
	return nil, tcpErr
}
