package socks

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	"tunn.sh/internal/httprewrite"
)

// SOCKS5 constants (RFC 1928 §3, RFC 1929 §2).
const (
	socksVersion = 0x05
	authVersion  = 0x01
	cmdConnect   = 0x01

	methodNoAuth   = 0x00
	methodUserPass = 0x02
	methodNone     = 0xff

	atypIPv4   = 0x01
	atypDomain = 0x03
	atypIPv6   = 0x04

	repSuccess              = 0x00
	repGeneralFailure       = 0x01
	repConnectionNotAllowed = 0x02
	repNetworkUnreachable   = 0x03
	repHostUnreachable      = 0x04
	repConnectionRefused    = 0x05
	repTTLExpired           = 0x06
	repCommandNotSupported  = 0x07
	repAddrNotSupported     = 0x08
)

// request is one parsed SOCKS5 CONNECT: a normalized host and a decimal port.
type request struct {
	host string
	port string
}

// socksError is a routing failure with the SOCKS5 reply code the client should
// see.
type socksError struct {
	code byte
	msg  string
}

func (e *socksError) Error() string { return e.msg }

// handshake runs the SOCKS5 greeting, the RFC 1929 auth exchange and the
// CONNECT request, in that order. It writes the greeting/auth replies itself,
// since the client needs them before it can proceed at all.
func (s *Server) handshake(c net.Conn) (request, error) {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return request{}, err
	}
	if head[0] != socksVersion {
		return request{}, fmt.Errorf("not SOCKS5 (version 0x%02x)", head[0])
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return request{}, err
	}
	if s.noAuth {
		switch {
		case bytes.Contains(methods, []byte{methodNoAuth}):
			if _, err := c.Write([]byte{socksVersion, methodNoAuth}); err != nil {
				return request{}, err
			}
		case bytes.Contains(methods, []byte{methodUserPass}):
			if _, err := c.Write([]byte{socksVersion, methodUserPass}); err != nil {
				return request{}, err
			}
			if _, err := s.auth(c); err != nil {
				return request{}, err
			}
		default:
			_, _ = c.Write([]byte{socksVersion, methodNone})
			return request{}, errors.New("client offered no acceptable auth method")
		}
		return s.readRequest(c)
	}
	if !bytes.Contains(methods, []byte{methodUserPass}) {
		_, _ = c.Write([]byte{socksVersion, methodNone})
		return request{}, errors.New("client offered no username/password method")
	}
	if _, err := c.Write([]byte{socksVersion, methodUserPass}); err != nil {
		return request{}, err
	}
	if _, err := s.auth(c); err != nil {
		return request{}, err
	}
	return s.readRequest(c)
}

// auth performs the RFC 1929 username/password exchange. It replies 0x00 on a
// match and 0x01 otherwise (in constant time), so a wrong password is a clean
// refusal rather than a dropped connection.
func (s *Server) auth(c net.Conn) (byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return 0, err
	}
	if head[0] != authVersion {
		return 0, fmt.Errorf("bad auth version 0x%02x", head[0])
	}
	uname := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, uname); err != nil {
		return 0, err
	}
	var plen [1]byte
	if _, err := io.ReadFull(c, plen[:]); err != nil {
		return 0, err
	}
	pass := make([]byte, int(plen[0]))
	if _, err := io.ReadFull(c, pass); err != nil {
		return 0, err
	}
	var ok bool
	if s.noAuth {
		ok = true
	} else {
		ok = subtle.ConstantTimeCompare(uname, []byte(s.user)) == 1 &&
			subtle.ConstantTimeCompare(pass, []byte(s.pass)) == 1
	}
	status := byte(0x01)
	if ok {
		status = 0x00
	}
	if _, err := c.Write([]byte{authVersion, status}); err != nil {
		return status, err
	}
	if !ok {
		return status, errors.New("bad username or password")
	}
	return status, nil
}

// readRequest parses the CONNECT request. A parse failure that the protocol
// can be told about (a non-CONNECT command, an unknown address type) comes back
// as a *socksError carrying the reply code the caller must send.
func (s *Server) readRequest(c net.Conn) (request, error) {
	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return request{}, err
	}
	if head[0] != socksVersion {
		return request{}, fmt.Errorf("bad request version 0x%02x", head[0])
	}
	if head[1] != cmdConnect {
		return request{}, &socksError{code: repCommandNotSupported, msg: fmt.Sprintf("unsupported command 0x%02x", head[1])}
	}
	host, err := readAddr(c, head[3])
	if err != nil {
		return request{}, &socksError{code: repAddrNotSupported, msg: err.Error()}
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return request{}, err
	}
	return request{
		host: httprewrite.NormalizeHost(host),
		port: strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))),
	}, nil
}

// readAddr reads a DST.ADDR of the given address type (RFC 1928 §5).
func readAddr(c net.Conn, atyp byte) (string, error) {
	switch atyp {
	case atypIPv4:
		var b [4]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		return net.IP(b[:]).String(), nil
	case atypIPv6:
		var b [16]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		return net.IP(b[:]).String(), nil
	case atypDomain:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return "", err
		}
		b := make([]byte, int(n[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		return string(b), nil
	}
	return "", fmt.Errorf("unsupported address type 0x%02x", atyp)
}

// writeReply writes a SOCKS5 reply with the conventional 0.0.0.0:0 bound
// address (RFC 1928 §6).
func writeReply(w io.Writer, rep byte) error {
	_, err := w.Write([]byte{socksVersion, rep, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

// replyCode maps a routing error to its SOCKS5 reply: a node-side failure is
// "host unreachable" and anything else (the direct dial) is "connection
// refused".
func replyCode(err error) byte {
	var se *socksError
	if errors.As(err, &se) {
		return se.code
	}
	return repConnectionRefused
}
