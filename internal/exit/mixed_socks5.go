package exit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"tunn.sh/internal/proxyutil"
)

// SOCKS5 wire constants (RFC 1928 / RFC 1929).
const (
	socks5Ver     = 0x05
	socks5AuthVer = 0x01

	socks5MethodNoAuth   = 0x00
	socks5MethodUserPass = 0x02
	socks5MethodNone     = 0xff

	socks5CmdConnect      = 0x01
	socks5CmdUDPAssociate = 0x03

	// Exported SOCKS5 reply codes for DialTunn / SOCKS5ReplyError callers.
	SOCKS5RepSuccess              byte = 0x00
	SOCKS5RepGeneralFailure       byte = 0x01
	SOCKS5RepConnectionNotAllowed byte = 0x02
	SOCKS5RepNetworkUnreachable   byte = 0x03
	SOCKS5RepHostUnreachable      byte = 0x04
	SOCKS5RepConnectionRefused    byte = 0x05
	SOCKS5RepTTLExpired           byte = 0x06
	SOCKS5RepCommandNotSupported  byte = 0x07
	SOCKS5RepAddrNotSupported     byte = 0x08

	socks5RepSuccess              = SOCKS5RepSuccess
	socks5RepGeneralFailure       = SOCKS5RepGeneralFailure
	socks5RepConnectionNotAllowed = SOCKS5RepConnectionNotAllowed
	socks5RepCommandNotSupported  = SOCKS5RepCommandNotSupported
	socks5RepAddrNotSupported     = SOCKS5RepAddrNotSupported
)

// SOCKS5ReplyError attaches an explicit RFC 1928 reply code to a dial error.
type SOCKS5ReplyError struct {
	Code byte
	Err  error
}

func (e *SOCKS5ReplyError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "socks5 error"
}

func (e *SOCKS5ReplyError) Unwrap() error { return e.Err }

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
	if !s.negotiateSOCKS5Auth(conn, br, methods) {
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

	host, err := proxyutil.ReadSOCKS5Addr(br, atyp)
	if err != nil {
		if errors.Is(err, proxyutil.ErrUnsupportedAddrType) || errors.Is(err, proxyutil.ErrEmptyDomain) {
			_ = writeSOCKS5Reply(conn, socks5RepAddrNotSupported)
		}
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
			_ = writeSOCKS5Reply(conn, socks5RepGeneralFailure)
			return
		}
		dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
		upstream, err := s.dialTarget(dialCtx, host, port)
		cancel()
		if err != nil {
			_ = writeSOCKS5Reply(conn, socks5ReplyForErr(err))
			return
		}
		defer upstream.Close()

		if err := writeSOCKS5Reply(conn, socks5RepSuccess); err != nil {
			return
		}
		s.spliceTunnel(conn, br, upstream, host, port)

	case socks5CmdUDPAssociate:
		if s.cfg.DisableUDP {
			_ = writeSOCKS5Reply(conn, socks5RepCommandNotSupported)
			return
		}
		s.handleSOCKS5UDPAssociate(conn, br, atyp, host, port)
		return

	default:
		_ = writeSOCKS5Reply(conn, socks5RepCommandNotSupported)
		return
	}
}

func (s *MixedServer) negotiateSOCKS5Auth(conn net.Conn, br *bufio.Reader, methods []byte) bool {
	if s.requiresAuth() {
		if !bytes.Contains(methods, []byte{socks5MethodUserPass}) {
			_, _ = conn.Write([]byte{socks5Ver, socks5MethodNone})
			return false
		}
		if _, err := conn.Write([]byte{socks5Ver, socks5MethodUserPass}); err != nil {
			return false
		}
		return s.handleSOCKS5UserPass(conn, br, false)
	}
	if s.cfg.AcceptAnyAuth {
		switch {
		case bytes.Contains(methods, []byte{socks5MethodNoAuth}):
			_, err := conn.Write([]byte{socks5Ver, socks5MethodNoAuth})
			return err == nil
		case bytes.Contains(methods, []byte{socks5MethodUserPass}):
			if _, err := conn.Write([]byte{socks5Ver, socks5MethodUserPass}); err != nil {
				return false
			}
			return s.handleSOCKS5UserPass(conn, br, true)
		default:
			_, _ = conn.Write([]byte{socks5Ver, socks5MethodNone})
			return false
		}
	}
	if !bytes.Contains(methods, []byte{socks5MethodNoAuth}) {
		_, _ = conn.Write([]byte{socks5Ver, socks5MethodNone})
		return false
	}
	_, err := conn.Write([]byte{socks5Ver, socks5MethodNoAuth})
	return err == nil
}

func (s *MixedServer) handleSOCKS5UserPass(conn net.Conn, br *bufio.Reader, acceptAny bool) bool {
	var head [2]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return false
	}
	if head[0] != socks5AuthVer {
		return false
	}
	uname := make([]byte, int(head[1]))
	if _, err := io.ReadFull(br, uname); err != nil {
		return false
	}
	var plen [1]byte
	if _, err := io.ReadFull(br, plen[:]); err != nil {
		return false
	}
	pass := make([]byte, int(plen[0]))
	if _, err := io.ReadFull(br, pass); err != nil {
		return false
	}
	ok := acceptAny
	if !ok {
		ok = subtle.ConstantTimeCompare(uname, []byte(s.cfg.Username)) == 1 &&
			subtle.ConstantTimeCompare(pass, []byte(s.cfg.Password)) == 1
	}
	status := byte(0x01)
	if ok {
		status = 0x00
	}
	if _, err := conn.Write([]byte{socks5AuthVer, status}); err != nil {
		return false
	}
	return ok
}

func socks5ReplyForErr(err error) byte {
	var se *SOCKS5ReplyError
	if errors.As(err, &se) {
		return se.Code
	}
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
