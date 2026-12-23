package exit

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"
)

// SOCKS5 wire constants (RFC 1928).
const (
	socks5Ver = 0x05

	socks5MethodNoAuth = 0x00
	socks5MethodNone   = 0xff

	socks5CmdConnect      = 0x01
	socks5CmdUDPAssociate = 0x03

	socks5RepSuccess              = 0x00
	socks5RepGeneralFailure       = 0x01
	socks5RepConnectionNotAllowed = 0x02
	socks5RepCommandNotSupported  = 0x07
	socks5RepAddrNotSupported     = 0x08
)

func (s *MixedServer) handleSOCKS5(conn net.Conn, br *bufio.Reader) {
	// 1. Method negotiation: [VER][NMETHODS][METHODS...]
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	if hdr[0] != socks5Ver {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	noAuthOffered := false
	for _, m := range methods {
		if m == socks5MethodNoAuth {
			noAuthOffered = true
			break
		}
	}
	if !noAuthOffered {
		_, _ = conn.Write([]byte{socks5Ver, socks5MethodNone})
		return
	}
	if _, err := conn.Write([]byte{socks5Ver, socks5MethodNoAuth}); err != nil {
		return
	}

	// 2. Request: [VER][CMD][RSV][ATYP][DST.ADDR][DST.PORT]
	var req [4]byte
	if _, err := io.ReadFull(br, req[:]); err != nil {
		return
	}
	if req[0] != socks5Ver {
		return
	}
	cmd := req[1]
	atyp := req[3]

	var host string
	switch atyp {
	case AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(br, raw[:]); err != nil {
			return
		}
		host = netip.AddrFrom4(raw).String()
	case AtypDomain:
		var lb [1]byte
		if _, err := io.ReadFull(br, lb[:]); err != nil {
			return
		}
		if lb[0] == 0 {
			writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
			return
		}
		dom := make([]byte, lb[0])
		if _, err := io.ReadFull(br, dom); err != nil {
			return
		}
		host = string(dom)
	case AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(br, raw[:]); err != nil {
			return
		}
		host = netip.AddrFrom16(raw).String()
	default:
		writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
		return
	}

	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(pb[:])

	_ = conn.SetReadDeadline(time.Time{})

	switch cmd {
	case socks5CmdConnect:
		if port == 0 {
			writeSOCKS5Reply(conn, socks5RepGeneralFailure)
			return
		}
		dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
		upstream, err := s.dialTarget(dialCtx, host, port)
		cancel()
		if err != nil {
			writeSOCKS5Reply(conn, socks5ReplyForErr(err))
			return
		}
		defer upstream.Close()

		if err := writeSOCKS5Reply(conn, socks5RepSuccess); err != nil {
			return
		}
		spliceConns(s.ctx, &bufferedConn{Conn: conn, br: br}, upstream)

	case socks5CmdUDPAssociate:
		s.handleSOCKS5UDPAssociate(conn, br, atyp, host, port)
		return

	default:
		writeSOCKS5Reply(conn, socks5RepCommandNotSupported)
		return
	}
}

func socks5ReplyForErr(err error) byte {
	switch {
	case errors.Is(err, ErrTunnNotRouted), errors.Is(err, ErrAddrNotAllowed):
		return socks5RepConnectionNotAllowed
	default:
		return socks5RepGeneralFailure
	}
}

func writeSOCKS5Reply(w io.Writer, rep byte) error {
	_, err := w.Write([]byte{socks5Ver, rep, 0x00, AtypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}
