package webproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"
)

// Minimal RFC 1928 SOCKS5 client, stdlib only. Only the CONNECT command with
// the no-auth method is implemented. The node's sshd limits forwarding to
// loopback, so a dynamic-forward listener is dialed for a "localhost":<port>
// node-side target: a domain-name (ATYP=0x03) request lets the node's sshd
// resolve "localhost" itself, so a dev server bound only to [::1] (Vite,
// Next.js, Node 18+) reaches the browser as readily as one bound to 127.0.0.1.
const (
	socks5Version  = 0x05
	socks5NoAuth   = 0x00
	socks5CmdConn  = 0x01
	socks5AtypIPv4 = 0x01
	socks5AtypIPv6 = 0x04
	socks5AtypDom  = 0x03

	// socks5RepConnRefused is the reply code a SOCKS5 server returns when the
	// requested target port is not accepting connections (RFC 1928 §6).
	socks5RepConnRefused = 0x05

	// socks5HandshakeTimeout bounds the SOCKS5 negotiation when the caller's
	// context carries no deadline. A half-open `ssh -N -D` child can accept the
	// TCP connection yet never answer, and without a bound the request would
	// hang for the child's whole lifetime (up to the ssh ServerAliveInterval
	// dead window) instead of failing fast.
	socks5HandshakeTimeout = 10 * time.Second
)

// ReplyError is a SOCKS5 server reply carrying a non-zero status code.
type ReplyError struct {
	Rep  byte
	Text string
}

func (e *ReplyError) Error() string {
	if e.Text == "" {
		return fmt.Sprintf("socks5: server replied %#x", e.Rep)
	}
	return fmt.Sprintf("socks5: server replied %d (%s)", e.Rep, e.Text)
}

var socksReplyText = map[byte]string{
	0x01: "general SOCKS server failure",
	0x02: "connection not allowed by ruleset",
	0x03: "network unreachable",
	0x04: "host unreachable",
	0x05: "connection refused",
	0x06: "TTL expired",
	0x07: "command not supported",
	0x08: "address type not supported",
}

// socks5Dial opens a TCP connection to host:port through the SOCKS5 proxy at
// proxyAddr, using CONNECT and the no-auth method. The negotiation is bounded:
// by ctx's deadline when it has one, otherwise by socks5HandshakeTimeout, and
// it is aborted promptly if ctx is cancelled mid-handshake.
func socks5Dial(ctx context.Context, proxyAddr, host string, port int) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("socks5: dial proxy %s: %w", proxyAddr, err)
	}
	deadline := time.Now().Add(socks5HandshakeTimeout)
	if dl, ok := ctx.Deadline(); ok {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5: set handshake deadline: %w", err)
	}
	// Abort the handshake the instant ctx is cancelled, so a request the
	// browser abandoned does not pin conn until the deadline.
	abort := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-abort:
		}
	}()
	err = socks5Handshake(conn, host, port)
	close(abort)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	// Clear the handshake deadline: the tunnel itself may idle for a long time.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5: clear handshake deadline: %w", err)
	}
	return conn, nil
}

// socks5Handshake performs the method negotiation and the CONNECT request on an
// already-established proxy connection. host is encoded as RFC 1928 requires:
// an IPv4 literal (ATYP=0x01), an IPv6 literal (ATYP=0x04), or — for anything
// else, such as "localhost" — a domain name (ATYP=0x03) the proxy resolves.
func socks5Handshake(c net.Conn, host string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("socks5: port %d out of range", port)
	}
	var atyp byte
	var addr []byte
	switch {
	case net.ParseIP(host).To4() != nil:
		atyp = socks5AtypIPv4
		addr = net.ParseIP(host).To4()
	case net.ParseIP(host).To16() != nil:
		atyp = socks5AtypIPv6
		addr = net.ParseIP(host).To16()
	case len(host) > 0 && len(host) <= 255:
		atyp = socks5AtypDom
		addr = make([]byte, 0, len(host)+1)
		addr = append(addr, byte(len(host)))
		addr = append(addr, host...)
	default:
		return fmt.Errorf("socks5: invalid target host %q", host)
	}
	if _, err := c.Write([]byte{socks5Version, 0x01, socks5NoAuth}); err != nil {
		return fmt.Errorf("socks5: write greeting: %w", err)
	}
	var greet [2]byte
	if _, err := io.ReadFull(c, greet[:]); err != nil {
		return fmt.Errorf("socks5: read method: %w", err)
	}
	if greet[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected version %#x", greet[0])
	}
	if greet[1] != socks5NoAuth {
		return fmt.Errorf("socks5: proxy demands auth method %#x, want no-auth", greet[1])
	}

	req := make([]byte, 0, 4+len(addr)+2)
	req = append(req, socks5Version, socks5CmdConn, 0x00, atyp)
	req = append(req, addr...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		return fmt.Errorf("socks5: write connect: %w", err)
	}

	var reply [4]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return fmt.Errorf("socks5: read reply: %w", err)
	}
	if reply[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected reply version %#x", reply[0])
	}
	if reply[1] != 0x00 {
		return &ReplyError{Rep: reply[1], Text: socksReplyText[reply[1]]}
	}
	if err := discardSocksAddr(c, reply[3]); err != nil {
		return fmt.Errorf("socks5: read bound address: %w", err)
	}
	return nil
}

// discardSocksAddr consumes the BND.ADDR/BND.PORT fields of a reply.
func discardSocksAddr(c net.Conn, atyp byte) error {
	n := 0
	switch atyp {
	case socks5AtypIPv4:
		n = 4
	case socks5AtypIPv6:
		n = 16
	case socks5AtypDom:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return err
		}
		n = int(l[0])
	default:
		return fmt.Errorf("unknown address type %#x", atyp)
	}
	buf := make([]byte, n+2) // address + 2-byte port
	_, err := io.ReadFull(c, buf)
	return err
}
