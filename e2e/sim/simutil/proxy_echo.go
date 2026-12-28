package simutil

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

func proxyDeadline(ctx context.Context, fallback time.Duration) time.Time {
	dl := time.Now().Add(fallback)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	return dl
}

// SOCKS5DialNoAuth performs a no-auth SOCKS5 CONNECT handshake to proxyAddr for
// host:port and returns the connected socket and SOCKS5 reply code.
func SOCKS5DialNoAuth(ctx context.Context, proxyAddr, host string, port uint16) (net.Conn, byte, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, 0, err
	}
	_ = conn.SetDeadline(proxyDeadline(ctx, 5*time.Second))

	// Method negotiation: VER=5, NMETHODS=1, NOAUTH=0.
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	var mresp [2]byte
	if _, err := io.ReadFull(conn, mresp[:]); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	if mresp[0] != 0x05 || mresp[1] != 0x00 {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("socks5 method rejected: %x", mresp)
	}

	// Build CONNECT request.
	req := []byte{0x05, 0x01, 0x00}
	if ip, err := netip.ParseAddr(host); err == nil {
		u := ip.Unmap()
		if u.Is4() {
			a4 := u.As4()
			req = append(req, 0x01)
			req = append(req, a4[:]...)
		} else {
			a16 := u.As16()
			req = append(req, 0x04)
			req = append(req, a16[:]...)
		}
	} else {
		if len(host) > 255 {
			_ = conn.Close()
			return nil, 0, fmt.Errorf("domain too long: %q", host)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	var addrLen int
	switch hdr[3] {
	case 0x01:
		addrLen = 4
	case 0x04:
		addrLen = 16
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			_ = conn.Close()
			return nil, 0, err
		}
		addrLen = int(l[0])
	default:
		_ = conn.Close()
		return nil, hdr[1], fmt.Errorf("unexpected atyp %d", hdr[3])
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		_ = conn.Close()
		return nil, hdr[1], err
	}
	if hdr[1] != 0x00 {
		_ = conn.Close()
		return nil, hdr[1], nil
	}
	return conn, 0x00, nil
}

// SOCKS5TCPEcho dials host:port through a no-auth SOCKS5 proxy, writes msg,
// half-closes, and returns the echoed reply and SOCKS5 reply code.
func SOCKS5TCPEcho(ctx context.Context, proxyAddr, host string, port uint16, msg string) (string, byte, error) {
	conn, rep, err := SOCKS5DialNoAuth(ctx, proxyAddr, host, port)
	if err != nil || rep != 0x00 {
		return "", rep, err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", 0, err
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		return "", 0, err
	}
	return string(got), 0x00, nil
}

// HTTPConnectEcho sends an HTTP CONNECT request for target through proxyAddr,
// writes msg, half-closes, and returns the echoed reply and HTTP status code.
func HTTPConnectEcho(ctx context.Context, proxyAddr, target, msg string) (string, int, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return "", 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(proxyDeadline(ctx, 5*time.Second))

	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	if _, err := io.WriteString(conn, req); err != nil {
		return "", 0, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, nil
	}
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", resp.StatusCode, err
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(br)
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(got), resp.StatusCode, nil
}

// SOCKS5UDPEcho opens a SOCKS5 UDP ASSOCIATE session on proxyAddr, sends msg
// to dstIP:dstPort (retrying lost datagrams until ctx deadline or 4s), and
// returns the echoed payload.
func SOCKS5UDPEcho(ctx context.Context, proxyAddr string, dstIP netip.Addr, dstPort uint16, msg string) (string, error) {
	var d net.Dialer
	ctrl, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return "", err
	}
	defer ctrl.Close()
	dl := proxyDeadline(ctx, 4*time.Second)
	_ = ctrl.SetDeadline(dl)

	if _, err := ctrl.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", err
	}
	var gResp [2]byte
	if _, err := io.ReadFull(ctrl, gResp[:]); err != nil {
		return "", err
	}
	if gResp != [2]byte{0x05, 0x00} {
		return "", fmt.Errorf("SOCKS5 UDP greeting failed: %x", gResp)
	}

	// UDP ASSOCIATE with 0.0.0.0:0.
	if _, err := ctrl.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return "", err
	}
	var rHdr [4]byte
	if _, err := io.ReadFull(ctrl, rHdr[:]); err != nil {
		return "", err
	}
	if rHdr[1] != 0x00 || rHdr[3] != 0x01 {
		return "", fmt.Errorf("SOCKS5 UDP ASSOCIATE failed: hdr=%x", rHdr)
	}
	var bnd [6]byte
	if _, err := io.ReadFull(ctrl, bnd[:]); err != nil {
		return "", err
	}
	relayIP := netip.AddrFrom4([4]byte(bnd[:4]))
	relayPort := binary.BigEndian.Uint16(bnd[4:6])

	udpConn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(relayIP, relayPort)))
	if err != nil {
		return "", err
	}
	defer udpConn.Close()

	// SOCKS5 UDP header: RSV(2)=0, FRAG=0, ATYP=1(IPv4), DST.ADDR(4), DST.PORT(2), DATA.
	ip4 := dstIP.As4()
	pkt := make([]byte, 0, 10+len(msg))
	pkt = append(pkt, 0x00, 0x00, 0x00, 0x01)
	pkt = append(pkt, ip4[:]...)
	pkt = binary.BigEndian.AppendUint16(pkt, dstPort)
	pkt = append(pkt, msg...)

	const attemptTimeout = 500 * time.Millisecond
	buf := make([]byte, 2048)
	for {
		now := time.Now()
		if !now.Before(dl) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", context.DeadlineExceeded
		}
		attemptDL := now.Add(attemptTimeout)
		if dl.Before(attemptDL) {
			attemptDL = dl
		}
		_ = udpConn.SetDeadline(attemptDL)
		if _, err := udpConn.Write(pkt); err != nil {
			var netErr net.Error
			if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
				continue
			}
			return "", err
		}
		n, err := udpConn.Read(buf)
		if err == nil {
			if n < 10 {
				return "", fmt.Errorf("short SOCKS5 UDP reply: %d bytes", n)
			}
			return string(buf[10:n]), nil
		}
		var netErr net.Error
		if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
			continue
		}
		return "", err
	}
}
