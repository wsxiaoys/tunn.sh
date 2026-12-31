package ssh443

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/crypto/ssh"
)

const defaultTCPKeepAlivePeriod = 15 * time.Second

// DialSSHConn runs ssh.NewClientConn over conn with best-effort TCP keepalive,
// a handshake deadline derived from ctx, and zero-goroutine cancellation via
// context.AfterFunc. The deadline on conn is cleared once the handshake
// succeeds so long-lived sessions are not killed later. On any error (including
// cancellation or deadline expiry), conn is closed before returning.
func DialSSHConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}

	// Best-effort TCP keepalive on direct TCP connections (wrapped WebSocket
	// :443 conns or QUIC streams may not implement these methods).
	if tc, ok := conn.(interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
	}); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(defaultTCPKeepAlivePeriod)
	}

	// Bound the SSH handshake: ssh.NewClientConn takes no context, and a
	// black-holed TCP never resets, so enforce ctx's deadline on conn and close
	// conn on cancellation via context.AfterFunc.
	dl, hasDeadline := ctx.Deadline()
	if hasDeadline {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})

	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if !stop() {
		if sc != nil {
			_ = sc.Close()
		}
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh handshake %s: %w", addr, ctx.Err())
		}
		return nil, err
	}
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ssh handshake %s: %w", addr, ctx.Err())
		}
		if hasDeadline && errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, fmt.Errorf("ssh handshake %s: %w", addr, context.DeadlineExceeded)
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(sc, chans, reqs), nil
}
